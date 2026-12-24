// Package store 는 작업 테이블과 상태 전이를 소유. SQL 은 이 패키지에만 위치.
package store

import (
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

	"github.com/zzzinho/local-hostess/internal/api"
	_ "modernc.org/sqlite"
)

var (
	ErrNotFound    = errors.New("job not found")
	ErrKeyConflict = errors.New("idempotency key reused with different content")
	ErrLeaseLost   = errors.New("lease token is not current")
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

// State 는 로그에 남겨도 되는 작업 정보.
type State struct {
	Model  string
	Status api.Status
	// Attempts 는 차감된 시도 횟수.
	Attempts int
}

const schema = `
CREATE TABLE IF NOT EXISTS jobs (
	id                TEXT PRIMARY KEY,
	idempotency_key   TEXT UNIQUE,
	request_hash      TEXT NOT NULL,
	model             TEXT NOT NULL,
	system            TEXT NOT NULL,
	prompt            TEXT NOT NULL,
	json_schema       BLOB,
	status            TEXT NOT NULL CHECK (status IN ('queued','running','succeeded','failed')),
	attempts          INTEGER NOT NULL DEFAULT 0,
	lease_token       TEXT,
	lease_until       INTEGER,
	created_at        INTEGER NOT NULL,
	expires_at        INTEGER NOT NULL,
	result            TEXT,
	structured_output BLOB,
	reason            TEXT NOT NULL DEFAULT ''
);
CREATE INDEX IF NOT EXISTS jobs_status ON jobs (status, created_at);`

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
	if _, err := db.Exec(schema); err != nil {
		db.Close()
		return nil, fmt.Errorf("create schema: %w", err)
	}
	return &Store{db: db, opts: opts}, nil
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
	fnErr := fn(tx, now)
	// 거절된 요청이어도 sweep 결과는 유지. fn 은 오류를 내기 전에 쓰지 않음.
	if fnErr != nil && !errors.Is(fnErr, ErrLeaseLost) && !errors.Is(fnErr, ErrNotFound) && !errors.Is(fnErr, ErrKeyConflict) {
		return fnErr
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	return fnErr
}

func (s *Store) sweep(ctx context.Context, tx *sql.Tx, now time.Time) error {
	exhausted := fmt.Sprintf("%d회 시도 소진: 임대 만료", s.opts.MaxAttempts)
	_, err := tx.ExecContext(ctx, `
		UPDATE jobs SET
			attempts = attempts + 1,
			status = CASE WHEN attempts + 1 >= ? THEN 'failed' ELSE 'queued' END,
			reason = CASE WHEN attempts + 1 >= ? THEN ? ELSE '임대 만료' END,
			lease_token = NULL, lease_until = NULL
		WHERE status = 'running' AND lease_until <= ?`,
		s.opts.MaxAttempts, s.opts.MaxAttempts, exhausted, now.UnixNano())
	if err != nil {
		return err
	}
	_, err = tx.ExecContext(ctx,
		`UPDATE jobs SET status = 'failed', reason = 'expired' WHERE status = 'queued' AND expires_at <= ?`,
		now.UnixNano())
	return err
}

func (s *Store) Create(ctx context.Context, req api.JobRequest, key string) (string, error) {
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
			err := tx.QueryRowContext(ctx, `SELECT id, request_hash FROM jobs WHERE idempotency_key = ?`, key).Scan(&id, &oldHash)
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
			INSERT INTO jobs (id, idempotency_key, request_hash, model, system, prompt, json_schema, status, created_at, expires_at)
			VALUES (?, ?, ?, ?, ?, ?, ?, 'queued', ?, ?)`,
			id, sql.NullString{String: key, Valid: key != ""}, hash, req.Model, req.System, req.Prompt, []byte(req.JSONSchema),
			now.UnixNano(), now.Add(s.opts.TTL).UnixNano())
		return err
	})
	if err != nil {
		return "", err
	}
	return id, nil
}

func (s *Store) Get(ctx context.Context, id string) (api.Job, error) {
	var job api.Job
	err := s.tx(ctx, func(tx *sql.Tx, _ time.Time) error {
		var result sql.NullString
		var structured []byte
		err := tx.QueryRowContext(ctx, `SELECT status, result, structured_output, reason FROM jobs WHERE id = ?`, id).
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

// Claim 은 가장 오래된 queued 작업을 임대. 없으면 nil.
func (s *Store) Claim(ctx context.Context) (*api.Claim, State, error) {
	var claim *api.Claim
	var state State
	err := s.tx(ctx, func(tx *sql.Tx, now time.Time) error {
		c := api.Claim{LeaseToken: rand.Text()}
		var jsonSchema []byte
		err := tx.QueryRowContext(ctx, `
			UPDATE jobs SET status = 'running', lease_token = ?, lease_until = ?
			WHERE id = (SELECT id FROM jobs WHERE status = 'queued' ORDER BY created_at, rowid LIMIT 1)
			RETURNING id, model, system, prompt, json_schema, attempts`,
			c.LeaseToken, now.Add(s.opts.Lease).UnixNano()).
			Scan(&c.ID, &c.Request.Model, &c.Request.System, &c.Request.Prompt, &jsonSchema, &state.Attempts)
		if errors.Is(err, sql.ErrNoRows) {
			return nil
		}
		if err != nil {
			return err
		}
		c.Request.JSONSchema = jsonSchema
		state.Model, state.Status = c.Request.Model, api.Running
		claim = &c
		return nil
	})
	if err != nil {
		return nil, State{}, err
	}
	return claim, state, nil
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
	err := s.tx(ctx, func(tx *sql.Tx, _ time.Time) error {
		err := tx.QueryRowContext(ctx,
			`SELECT model, attempts FROM jobs WHERE id = ? AND status = 'running' AND lease_token = ?`, id, token).
			Scan(&state.Model, &state.Attempts)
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
		_, err = tx.ExecContext(ctx, `
			UPDATE jobs SET status = ?, attempts = ?, result = ?, structured_output = ?, reason = ?,
				lease_token = NULL, lease_until = NULL
			WHERE id = ?`, state.Status, state.Attempts, result, structured, reason, id)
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
