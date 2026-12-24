// Package store 는 작업 테이블과 상태 전이, 호출자 키를 소유. SQL 은 이 패키지에만 위치.
package store

import (
	"cmp"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"time"
	"unicode/utf8"

	"github.com/zzzinho/squidward/internal/api"
	_ "modernc.org/sqlite"
)

var (
	ErrNotFound    = errors.New("job not found")
	ErrKeyConflict = errors.New("idempotency key reused with different content")
	ErrLeaseLost   = errors.New("lease token is not current")
	// ErrStateChanged 는 작업 상태가 조작의 전제와 다름.
	ErrStateChanged = errors.New("job status changed")
)

type Options struct {
	Lease       time.Duration
	TTL         time.Duration
	MaxAttempts int
	// Now 가 nil 이면 time.Now.
	Now func() time.Time
}

type Store struct {
	db   *sql.DB
	opts Options
}

// State 는 로그에 남겨도 되는 작업 정보. Status 는 Finish 에서만 설정.
type State struct {
	Caller api.Caller
	Target api.Target
	Model  string
	Status api.Status
	// Attempts 는 차감된 시도 횟수.
	Attempts int
}

// schemaVersion 은 PRAGMA user_version 값. 이전 기능이 없어 다른 버전의 파일은 거절.
const schemaVersion = 3

const schema = `
CREATE TABLE jobs (
	id                TEXT PRIMARY KEY,
	caller            TEXT NOT NULL,
	idempotency_key   TEXT,
	request_hash      TEXT NOT NULL,
	target            TEXT NOT NULL CHECK (target IN ('worker','session')),
	model             TEXT NOT NULL,
	system            TEXT NOT NULL,
	prompt            TEXT NOT NULL,
	json_schema       BLOB,
	status            TEXT NOT NULL CHECK (status IN ('queued','running','succeeded','failed')),
	attempts          INTEGER NOT NULL DEFAULT 0,
	lease_token       TEXT,
	lease_until       INTEGER,
	created_at        INTEGER NOT NULL,
	queued_at         INTEGER NOT NULL,
	expires_at        INTEGER NOT NULL,
	finished_at       INTEGER,
	result            TEXT,
	structured_output BLOB,
	reason            TEXT NOT NULL DEFAULT '',
	UNIQUE (caller, idempotency_key)
);
CREATE INDEX jobs_status ON jobs (status, created_at);
CREATE INDEX jobs_created ON jobs (created_at);
CREATE INDEX jobs_caller ON jobs (caller, created_at);
-- 배정이 호출자별 첫 대기 작업만 읽도록.
CREATE INDEX jobs_queue ON jobs (target, caller, created_at) WHERE status = 'queued';
-- 거의 모든 요청에서 도는 만료 확인이 대기 작업 전체를 읽지 않도록.
CREATE INDEX jobs_expiry ON jobs (expires_at) WHERE status = 'queued';
CREATE TABLE turns (
	target TEXT NOT NULL,
	caller TEXT NOT NULL,
	seq    INTEGER NOT NULL,
	PRIMARY KEY (target, caller)
);
CREATE TABLE attempts (
	job_id        TEXT NOT NULL REFERENCES jobs (id),
	worker_name   TEXT NOT NULL,
	started_at    INTEGER NOT NULL,
	ended_at      INTEGER,
	kind          TEXT NOT NULL DEFAULT '',
	reason        TEXT NOT NULL DEFAULT '',
	input_tokens  INTEGER NOT NULL DEFAULT 0,
	output_tokens INTEGER NOT NULL DEFAULT 0
);
CREATE INDEX attempts_job ON attempts (job_id);
CREATE TABLE workers (
	id               TEXT PRIMARY KEY,
	name             TEXT NOT NULL,
	version          TEXT NOT NULL,
	runner_version   TEXT NOT NULL,
	login_expires_at INTEGER,
	state            TEXT NOT NULL,
	state_until      INTEGER,
	reason           TEXT NOT NULL,
	last_seen        INTEGER NOT NULL
);
CREATE TABLE keys (
	id           TEXT PRIMARY KEY,
	caller       TEXT NOT NULL,
	hash         TEXT NOT NULL UNIQUE,
	hint         TEXT NOT NULL,
	created_at   INTEGER NOT NULL,
	last_used_at INTEGER,
	revoked_at   INTEGER
);`

func Open(path string, opts Options) (*Store, error) {
	if opts.Now == nil {
		opts.Now = time.Now
	}
	// 프롬프트가 평문으로 저장되므로 소유자 전용 권한.
	f, err := os.OpenFile(path, os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return nil, err
	}
	if err := f.Close(); err != nil {
		return nil, err
	}
	db, err := sql.Open("sqlite", path+"?_pragma=journal_mode(WAL)&_pragma=busy_timeout(5000)")
	if err != nil {
		return nil, err
	}
	// 연결 하나로 모든 트랜잭션을 직렬화.
	db.SetMaxOpenConns(1)
	if err := initSchema(db); err != nil {
		db.Close()
		return nil, fmt.Errorf("database %s: %w", path, err)
	}
	return &Store{db: db, opts: opts}, nil
}

// initSchema 는 빈 파일에만 스키마를 생성.
func initSchema(db *sql.DB) error {
	tx, err := db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	var version, objects int
	if err := tx.QueryRow(`PRAGMA user_version`).Scan(&version); err != nil {
		return err
	}
	if err := tx.QueryRow(`SELECT count(*) FROM sqlite_schema`).Scan(&objects); err != nil {
		return err
	}
	switch {
	case version == schemaVersion:
		return nil
	case version != 0 || objects != 0:
		return fmt.Errorf("스키마 버전 %d 은 지원하지 않음 (필요한 버전 %d). 이전 기능이 없으므로 파일을 옮기거나 지운 뒤 다시 실행 필요", version, schemaVersion)
	}
	if _, err := tx.Exec(schema + fmt.Sprintf("\nPRAGMA user_version = %d;", schemaVersion)); err != nil {
		return fmt.Errorf("create schema: %w", err)
	}
	return tx.Commit()
}

func (s *Store) Close() error { return s.db.Close() }

// tx 는 지난 임대와 만료를 먼저 반영한 트랜잭션 안에서 fn 실행.
func (s *Store) tx(ctx context.Context, fn func(tx *sql.Tx, now time.Time) error) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	now := s.opts.Now()
	if err := s.sweep(ctx, tx, now); err != nil {
		return fmt.Errorf("sweep: %w", err)
	}
	// 거절 시에는 sweep 도 되돌림. 다음 호출이 같은 결과로 다시 반영.
	if err := fn(tx, now); err != nil {
		return err
	}
	return tx.Commit()
}

func (s *Store) sweep(ctx context.Context, tx *sql.Tx, now time.Time) error {
	exhausted := fmt.Sprintf("%d회 시도 소진: 임대 만료", s.opts.MaxAttempts)
	// 임대 만료도 시도 하나의 끝. 작업 상태를 바꾸기 전에 반영.
	if _, err := tx.ExecContext(ctx, `
		UPDATE attempts SET kind = ?, reason = '임대 만료',
			ended_at = (SELECT lease_until FROM jobs WHERE jobs.id = attempts.job_id)
		WHERE ended_at IS NULL AND job_id IN (SELECT id FROM jobs WHERE status = 'running' AND lease_until <= ?)`,
		LeaseExpired, now.UnixNano()); err != nil {
		return err
	}
	_, err := tx.ExecContext(ctx, `
		UPDATE jobs SET
			attempts = attempts + 1,
			finished_at = CASE WHEN attempts + 1 >= ? THEN lease_until END,
			status = CASE WHEN attempts + 1 >= ? THEN 'failed' ELSE 'queued' END,
			reason = CASE WHEN attempts + 1 >= ? THEN ? ELSE '임대 만료' END,
			lease_token = NULL, lease_until = NULL
		WHERE status = 'running' AND lease_until <= ?`,
		s.opts.MaxAttempts, s.opts.MaxAttempts, s.opts.MaxAttempts, exhausted, now.UnixNano())
	if err != nil {
		return err
	}
	_, err = tx.ExecContext(ctx,
		`UPDATE jobs INDEXED BY jobs_expiry SET status = 'failed', reason = 'expired', finished_at = expires_at WHERE status = 'queued' AND expires_at <= ?`,
		now.UnixNano())
	return err
}

// Create 는 작업 등록. 멱등 키의 범위는 caller 하나.
func (s *Store) Create(ctx context.Context, caller api.Caller, req api.JobRequest, key string) (string, error) {
	// 생략과 명시를 같은 요청으로 비교.
	req.Target = cmp.Or(req.Target, api.TargetWorker)
	body, err := json.Marshal(req)
	if err != nil {
		return "", err
	}
	sum := sha256.Sum256(body)
	hash := hex.EncodeToString(sum[:])
	var id string
	err = s.tx(ctx, func(tx *sql.Tx, now time.Time) error {
		if key != "" {
			var oldHash string
			err := tx.QueryRowContext(ctx, `SELECT id, request_hash FROM jobs WHERE caller = ? AND idempotency_key = ?`, caller, key).Scan(&id, &oldHash)
			switch {
			case err == nil && oldHash != hash:
				return ErrKeyConflict
			case err == nil:
				return nil
			case !errors.Is(err, sql.ErrNoRows):
				return err
			}
		}
		id = rand.Text()
		_, err := tx.ExecContext(ctx, `
			INSERT INTO jobs (id, caller, idempotency_key, request_hash, target, model, system, prompt, json_schema, status, created_at, queued_at, expires_at)
			VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, 'queued', ?, ?, ?)`,
			id, caller, sql.NullString{String: key, Valid: key != ""}, hash, req.Target, req.Model, req.System, req.Prompt, []byte(req.JSONSchema),
			now.UnixNano(), now.UnixNano(), now.Add(s.opts.TTL).UnixNano())
		return err
	})
	if err != nil {
		return "", err
	}
	return id, nil
}

// Get 은 caller 의 작업만 조회. 다른 호출자의 작업은 없는 작업과 같은 ErrNotFound.
func (s *Store) Get(ctx context.Context, caller api.Caller, id string) (api.Job, error) {
	var job api.Job
	err := s.tx(ctx, func(tx *sql.Tx, _ time.Time) error {
		var result sql.NullString
		var structured []byte
		err := tx.QueryRowContext(ctx, `SELECT status, result, structured_output, reason FROM jobs WHERE id = ? AND caller = ?`, id, caller).
			Scan(&job.Status, &result, &structured, &job.Reason)
		if errors.Is(err, sql.ErrNoRows) {
			return ErrNotFound
		}
		if err != nil {
			return err
		}
		if result.Valid {
			job.Result = &result.String
		}
		job.StructuredOutput = structured
		return nil
	})
	return job, err
}

// nextJobRow 는 차례인 호출자의 가장 먼저 등록된 queued 작업. ?1 은 target.
// 대기 중인 호출자를 jobs_queue 에서 하나씩 건너뛰며 찾아, 비용이 대기 작업 수가 아닌 호출자 수에 비례.
const nextJobRow = `
	WITH RECURSIVE waiting (caller) AS (
		SELECT min(caller) FROM jobs WHERE status = 'queued' AND target = ?1
		UNION ALL
		SELECT (SELECT min(caller) FROM jobs WHERE status = 'queued' AND target = ?1 AND caller > waiting.caller)
		FROM waiting WHERE caller IS NOT NULL
	)
	SELECT j.rowid FROM waiting
	JOIN jobs j ON j.rowid = (
		SELECT rowid FROM jobs WHERE status = 'queued' AND target = ?1 AND caller = waiting.caller
		ORDER BY created_at, rowid LIMIT 1)
	LEFT JOIN turns t ON t.target = ?1 AND t.caller = waiting.caller
	ORDER BY COALESCE(t.seq, 0), j.created_at, j.rowid LIMIT 1`

// Claim 은 target 의 queued 작업 하나를 임대. 없으면 nil.
// only 가 비면 호출자를 번갈아 배정. 마지막 배정이 가장 오래된 호출자(없으면 먼저)의 등록 순서상 첫 작업.
func (s *Store) Claim(ctx context.Context, target api.Target, only api.Caller, workerID string) (*api.Claim, State, error) {
	var claim *api.Claim
	var state State
	err := s.tx(ctx, func(tx *sql.Tx, now time.Time) error {
		c := api.Claim{LeaseToken: rand.Text()}
		var row int64
		query, args := nextJobRow, []any{target}
		if only != "" {
			query, args = `SELECT rowid FROM jobs WHERE status = 'queued' AND target = ? AND caller = ? ORDER BY created_at, rowid LIMIT 1`,
				append(args, only)
		}
		err := tx.QueryRowContext(ctx, query, args...).Scan(&row)
		if errors.Is(err, sql.ErrNoRows) {
			return nil
		}
		if err != nil {
			return err
		}
		var jsonSchema []byte
		if err := tx.QueryRowContext(ctx, `
			UPDATE jobs SET status = 'running', lease_token = ?, lease_until = ? WHERE rowid = ?
			RETURNING id, caller, target, model, system, prompt, json_schema, attempts`,
			c.LeaseToken, now.Add(s.opts.Lease).UnixNano(), row).
			Scan(&c.ID, &c.Caller, &c.Request.Target, &c.Request.Model, &c.Request.System, &c.Request.Prompt, &jsonSchema, &state.Attempts); err != nil {
			return err
		}
		// 시각 대신 순번. 시계가 되돌아가거나 같은 값이어도 차례가 유지됨.
		if _, err := tx.ExecContext(ctx, `
			INSERT INTO turns (target, caller, seq) VALUES (?, ?, (SELECT COALESCE(max(seq), 0) + 1 FROM turns))
			ON CONFLICT (target, caller) DO UPDATE SET seq = excluded.seq`, target, c.Caller); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `
			INSERT INTO attempts (job_id, worker_name, started_at)
			VALUES (?, COALESCE((SELECT name FROM workers WHERE id = ?), ''), ?)`,
			c.ID, workerID, now.UnixNano()); err != nil {
			return err
		}
		c.Request.JSONSchema = jsonSchema
		state.Caller, state.Target, state.Model = c.Caller, c.Request.Target, c.Request.Model
		claim = &c
		return nil
	})
	if err != nil {
		return nil, State{}, err
	}
	return claim, state, nil
}

// Waiting 은 target 의 대기 작업이 있는 호출자와 그 수. 이름순.
func (s *Store) Waiting(ctx context.Context, target api.Target) ([]api.CallerBacklog, error) {
	var waiting []api.CallerBacklog
	err := s.tx(ctx, func(tx *sql.Tx, _ time.Time) (err error) {
		waiting, err = callerBacklogs(ctx, tx, target)
		return err
	})
	return waiting, err
}

// callerBacklogs 의 빈 target 은 전체.
func callerBacklogs(ctx context.Context, tx *sql.Tx, target api.Target) ([]api.CallerBacklog, error) {
	rows, err := tx.QueryContext(ctx,
		`SELECT caller, count(*) FROM jobs WHERE status = 'queued' AND ?1 IN ('', target) GROUP BY caller ORDER BY caller`, target)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var waiting []api.CallerBacklog
	for rows.Next() {
		var b api.CallerBacklog
		if err := rows.Scan(&b.Caller, &b.Count); err != nil {
			return nil, err
		}
		waiting = append(waiting, b)
	}
	return waiting, rows.Err()
}

func (s *Store) Heartbeat(ctx context.Context, id, token string) error {
	return s.tx(ctx, func(tx *sql.Tx, now time.Time) error {
		res, err := tx.ExecContext(ctx,
			`UPDATE jobs SET lease_until = ? WHERE id = ? AND status = 'running' AND lease_token = ?`,
			now.Add(s.opts.Lease).UnixNano(), id, token)
		if err != nil {
			return err
		}
		n, err := res.RowsAffected()
		if err != nil {
			return err
		}
		if n == 0 {
			return ErrLeaseLost
		}
		return nil
	})
}

func (s *Store) Finish(ctx context.Context, id, token string, o api.Outcome) (State, error) {
	var state State
	err := s.tx(ctx, func(tx *sql.Tx, now time.Time) error {
		err := tx.QueryRowContext(ctx,
			`SELECT caller, target, model, attempts FROM jobs WHERE id = ? AND status = 'running' AND lease_token = ?`, id, token).
			Scan(&state.Caller, &state.Target, &state.Model, &state.Attempts)
		if errors.Is(err, sql.ErrNoRows) {
			return ErrLeaseLost
		}
		if err != nil {
			return err
		}
		var result sql.NullString
		var structured []byte
		reason := truncate(o.Reason, 500)
		switch o.Kind {
		case api.Success:
			state.Status, reason = api.Succeeded, ""
			result = sql.NullString{String: o.Result, Valid: true}
			structured = o.StructuredOutput
		case api.TaskError:
			state.Status = api.Failed
		case api.TransientError:
			state.Attempts++
			state.Status = api.Queued
			if state.Attempts >= s.opts.MaxAttempts {
				state.Status = api.Failed
				reason = fmt.Sprintf("%d회 시도 소진: %s", s.opts.MaxAttempts, reason)
			}
		case api.WorkerError:
			state.Status = api.Queued
		default:
			return fmt.Errorf("unknown outcome kind %q", o.Kind)
		}
		var finished sql.NullInt64
		if state.Status != api.Queued {
			finished = sql.NullInt64{Int64: now.UnixNano(), Valid: true}
		}
		if _, err := tx.ExecContext(ctx, `
			UPDATE attempts SET ended_at = ?, kind = ?, reason = ?, input_tokens = ?, output_tokens = ?
			WHERE job_id = ? AND ended_at IS NULL`,
			now.UnixNano(), o.Kind, truncate(o.Reason, 500), max(o.InputTokens, 0), max(o.OutputTokens, 0), id); err != nil {
			return err
		}
		_, err = tx.ExecContext(ctx, `
			UPDATE jobs SET status = ?, attempts = ?, finished_at = ?, result = ?, structured_output = ?, reason = ?,
				lease_token = NULL, lease_until = NULL
			WHERE id = ?`, state.Status, state.Attempts, finished, result, structured, reason, id)
		return err
	})
	if err != nil {
		return State{}, err
	}
	return state, nil
}

func truncate(s string, max int) string {
	if len(s) <= max {
		return s
	}
	for max > 0 && !utf8.RuneStart(s[max]) {
		max--
	}
	return s[:max]
}
