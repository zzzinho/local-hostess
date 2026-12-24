package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"strings"
	"time"

	"github.com/zzzinho/squidward/internal/api"
)

// LeaseExpired 는 보고 없이 임대가 끝난 시도의 결과 종류. 나머지 종류는 api.OutcomeKind.
const LeaseExpired api.OutcomeKind = "lease_expired"

const (
	PageSize    = 50
	recentLimit = 10
)

// JobSummary 는 본문을 뺀 작업 정보. 진행 중인 작업의 FinishedAt 은 빈 값.
type JobSummary struct {
	ID       string
	Caller   api.Caller
	Target   api.Target
	Model    string
	Status   api.Status
	Attempts int
	Reason   string
	// QueuedAt 은 등록 또는 마지막 다시 실행 시각.
	CreatedAt, QueuedAt, FinishedAt time.Time
}

// Attempt 는 시도 하나. 실행 중인 시도의 Kind 와 EndedAt 은 빈 값.
type Attempt struct {
	WorkerName                string
	StartedAt, EndedAt        time.Time
	Kind                      api.OutcomeKind
	Reason                    string
	InputTokens, OutputTokens int
}

type JobDetail struct {
	JobSummary
	ExpiresAt        time.Time
	Request          api.JobRequest
	Result           *string
	StructuredOutput json.RawMessage
	History          []Attempt
}

// Backlog 의 Oldest 는 가장 오래 기다린 작업의 QueuedAt.
type Backlog struct {
	Count  int
	Oldest time.Time
}

type Overview struct {
	Counts map[api.Status]int
	// Queued 는 대상별 대기 작업. 대기 작업이 없는 대상은 항목 없음.
	Queued map[api.Target]Backlog
	// QueuedByCaller 는 두 대상을 합친 호출자별 대기 수. 이름순.
	QueuedByCaller []api.CallerBacklog
	Workers        []Worker
	RecentFailed   []JobSummary
}

func (s *Store) Overview(ctx context.Context) (Overview, error) {
	o := Overview{Counts: map[api.Status]int{}}
	err := s.tx(ctx, func(tx *sql.Tx, _ time.Time) error {
		rows, err := tx.QueryContext(ctx, `SELECT status, count(*) FROM jobs GROUP BY status`)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var status api.Status
			var n int
			if err := rows.Scan(&status, &n); err != nil {
				return err
			}
			o.Counts[status] = n
		}
		if err := rows.Err(); err != nil {
			return err
		}
		if o.Queued, err = backlogs(ctx, tx); err != nil {
			return err
		}
		if o.QueuedByCaller, err = callerBacklogs(ctx, tx, ""); err != nil {
			return err
		}
		if o.Workers, err = s.workers(ctx, tx); err != nil {
			return err
		}
		o.RecentFailed, err = summaries(ctx, tx, `WHERE status = 'failed' ORDER BY finished_at DESC, rowid DESC LIMIT ?`, recentLimit)
		return err
	})
	return o, err
}

func backlogs(ctx context.Context, tx *sql.Tx) (map[api.Target]Backlog, error) {
	rows, err := tx.QueryContext(ctx, `SELECT target, count(*), min(queued_at) FROM jobs WHERE status = 'queued' GROUP BY target`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	queued := map[api.Target]Backlog{}
	for rows.Next() {
		var target api.Target
		var b Backlog
		var oldest sql.NullInt64
		if err := rows.Scan(&target, &b.Count, &oldest); err != nil {
			return nil, err
		}
		b.Oldest = fromNanos(oldest)
		queued[target] = b
	}
	return queued, rows.Err()
}

// Filter 의 빈 값은 전체.
type Filter struct {
	Status api.Status
	Caller api.Caller
}

// List 는 최신순 한 쪽. page 는 1부터. more 는 다음 쪽 존재 여부.
func (s *Store) List(ctx context.Context, f Filter, page int) (jobs []JobSummary, more bool, err error) {
	err = s.tx(ctx, func(tx *sql.Tx, _ time.Time) error {
		var conditions []string
		var args []any
		if f.Status != "" {
			conditions, args = append(conditions, "status = ?"), append(args, f.Status)
		}
		if f.Caller != "" {
			conditions, args = append(conditions, "caller = ?"), append(args, f.Caller)
		}
		where := ""
		if len(conditions) > 0 {
			where = "WHERE " + strings.Join(conditions, " AND ") + " "
		}
		args = append(args, PageSize+1, (max(page, 1)-1)*PageSize)
		jobs, err = summaries(ctx, tx, where+`ORDER BY created_at DESC, rowid DESC LIMIT ? OFFSET ?`, args...)
		return err
	})
	if len(jobs) > PageSize {
		jobs, more = jobs[:PageSize], true
	}
	return jobs, more, err
}

// Callers 는 작업이 남아 있는 호출자. 키를 폐기한 호출자도 포함. 이름순.
func (s *Store) Callers(ctx context.Context) ([]api.Caller, error) {
	var callers []api.Caller
	err := s.tx(ctx, func(tx *sql.Tx, _ time.Time) error {
		rows, err := tx.QueryContext(ctx, `SELECT DISTINCT caller FROM jobs ORDER BY caller`)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var c api.Caller
			if err := rows.Scan(&c); err != nil {
				return err
			}
			callers = append(callers, c)
		}
		return rows.Err()
	})
	return callers, err
}

func summaries(ctx context.Context, tx *sql.Tx, clause string, args ...any) ([]JobSummary, error) {
	rows, err := tx.QueryContext(ctx,
		`SELECT id, caller, target, model, status, attempts, reason, created_at, queued_at, finished_at FROM jobs `+clause, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var jobs []JobSummary
	for rows.Next() {
		var j JobSummary
		var created, queued, finished sql.NullInt64
		if err := rows.Scan(&j.ID, &j.Caller, &j.Target, &j.Model, &j.Status, &j.Attempts, &j.Reason, &created, &queued, &finished); err != nil {
			return nil, err
		}
		j.CreatedAt, j.QueuedAt, j.FinishedAt = fromNanos(created), fromNanos(queued), fromNanos(finished)
		jobs = append(jobs, j)
	}
	return jobs, rows.Err()
}

func (s *Store) Detail(ctx context.Context, id string) (JobDetail, error) {
	var d JobDetail
	err := s.tx(ctx, func(tx *sql.Tx, _ time.Time) error {
		jobs, err := summaries(ctx, tx, `WHERE id = ?`, id)
		if err != nil {
			return err
		}
		if len(jobs) == 0 {
			return ErrNotFound
		}
		d.JobSummary = jobs[0]
		var expires sql.NullInt64
		var result sql.NullString
		var schema, structured []byte
		if err := tx.QueryRowContext(ctx,
			`SELECT system, prompt, json_schema, expires_at, result, structured_output FROM jobs WHERE id = ?`, id).
			Scan(&d.Request.System, &d.Request.Prompt, &schema, &expires, &result, &structured); err != nil {
			return err
		}
		d.Request.Target, d.Request.Model, d.Request.JSONSchema = d.Target, d.Model, schema
		d.ExpiresAt, d.StructuredOutput = fromNanos(expires), structured
		if result.Valid {
			d.Result = &result.String
		}
		rows, err := tx.QueryContext(ctx, `
			SELECT worker_name, started_at, ended_at, kind, reason, input_tokens, output_tokens
			FROM attempts WHERE job_id = ? ORDER BY rowid`, id)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var a Attempt
			var started, ended sql.NullInt64
			if err := rows.Scan(&a.WorkerName, &started, &ended, &a.Kind, &a.Reason, &a.InputTokens, &a.OutputTokens); err != nil {
				return err
			}
			a.StartedAt, a.EndedAt = fromNanos(started), fromNanos(ended)
			d.History = append(d.History, a)
		}
		return rows.Err()
	})
	return d, err
}

// Cancel 은 queued 작업만 failed(canceled) 로 전이. 반환값은 작업의 호출자.
func (s *Store) Cancel(ctx context.Context, id string) (api.Caller, error) {
	return s.change(ctx, id, func(now time.Time) (string, []any) {
		return `UPDATE jobs SET status = 'failed', reason = 'canceled', finished_at = ? WHERE id = ? AND status = 'queued'`,
			[]any{now.UnixNano(), id}
	})
}

// Retry 는 failed 작업만 같은 ID 의 queued 로 전이. 시도 이력은 유지.
func (s *Store) Retry(ctx context.Context, id string) (api.Caller, error) {
	return s.change(ctx, id, func(now time.Time) (string, []any) {
		return `UPDATE jobs SET status = 'queued', attempts = 0, reason = '', result = NULL, structured_output = NULL,
				finished_at = NULL, queued_at = ?, expires_at = ?
			WHERE id = ? AND status = 'failed'`,
			[]any{now.UnixNano(), now.Add(s.opts.TTL).UnixNano(), id}
	})
}

// change 는 갱신된 행이 없는 이유를 ErrNotFound 와 ErrStateChanged 로 구분.
func (s *Store) change(ctx context.Context, id string, update func(now time.Time) (string, []any)) (api.Caller, error) {
	var caller api.Caller
	err := s.tx(ctx, func(tx *sql.Tx, now time.Time) error {
		query, args := update(now)
		err := tx.QueryRowContext(ctx, query+` RETURNING caller`, args...).Scan(&caller)
		if !errors.Is(err, sql.ErrNoRows) {
			return err
		}
		var one int
		err = tx.QueryRowContext(ctx, `SELECT 1 FROM jobs WHERE id = ?`, id).Scan(&one)
		switch {
		case errors.Is(err, sql.ErrNoRows):
			return ErrNotFound
		case err != nil:
			return err
		}
		return ErrStateChanged
	})
	if err != nil {
		return "", err
	}
	return caller, nil
}
