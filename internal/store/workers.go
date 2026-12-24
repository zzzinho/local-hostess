package store

import (
	"context"
	"database/sql"
	"time"

	"github.com/zzzinho/local-hostess/internal/api"
)

// WorkerTimeout 을 넘겨 접속이 없는 워커는 연결 끊김. 워커의 보고 간격과 long poll 은 30초.
const WorkerTimeout = 90 * time.Second

// Worker 의 빈 LoginExpiresAt, Until 은 값 없음.
type Worker struct {
	Name           string
	Version        string
	RunnerVersion  string
	LoginExpiresAt time.Time
	State          api.WorkerState
	Until          time.Time
	Reason         string
	LastSeen       time.Time
}

// ReportWorker 는 워커 상태를 저장. 같은 이름의 멈췄거나 끊긴 워커는 재시작 전의 흔적이라 삭제.
func (s *Store) ReportWorker(ctx context.Context, w api.WorkerStatus) error {
	return s.tx(ctx, func(tx *sql.Tx, now time.Time) error {
		name := truncate(w.Name, 200)
		if _, err := tx.ExecContext(ctx,
			`DELETE FROM workers WHERE name = ? AND id <> ? AND (state = ? OR last_seen < ?)`,
			name, w.ID, api.Stopped, now.Add(-WorkerTimeout).UnixNano()); err != nil {
			return err
		}
		_, err := tx.ExecContext(ctx, `
			INSERT OR REPLACE INTO workers (id, name, version, runner_version, login_expires_at, state, state_until, reason, last_seen)
			VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?)`,
			w.ID, name, truncate(w.Version, 200), truncate(w.RunnerVersion, 200), nanos(w.LoginExpiresAt),
			w.State, nanos(w.Until), truncate(w.Reason, 500), now.UnixNano())
		return err
	})
}

// Touch 는 워커의 마지막 접속 시각 갱신. 보고한 적 없는 ID 는 무시.
func (s *Store) Touch(ctx context.Context, id string) error {
	return s.tx(ctx, func(tx *sql.Tx, now time.Time) error {
		_, err := tx.ExecContext(ctx, `UPDATE workers SET last_seen = ? WHERE id = ?`, now.UnixNano(), id)
		return err
	})
}

func (s *Store) workers(ctx context.Context, tx *sql.Tx) ([]Worker, error) {
	rows, err := tx.QueryContext(ctx, `
		SELECT name, version, runner_version, login_expires_at, state, state_until, reason, last_seen
		FROM workers ORDER BY last_seen DESC, name`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var workers []Worker
	for rows.Next() {
		var w Worker
		var login, until, seen sql.NullInt64
		if err := rows.Scan(&w.Name, &w.Version, &w.RunnerVersion, &login, &w.State, &until, &w.Reason, &seen); err != nil {
			return nil, err
		}
		w.LoginExpiresAt, w.Until, w.LastSeen = fromNanos(login), fromNanos(until), fromNanos(seen)
		workers = append(workers, w)
	}
	return workers, rows.Err()
}

func nanos(t *time.Time) sql.NullInt64 {
	if t == nil || t.IsZero() {
		return sql.NullInt64{}
	}
	return sql.NullInt64{Int64: t.UnixNano(), Valid: true}
}

func fromNanos(n sql.NullInt64) time.Time {
	if !n.Valid {
		return time.Time{}
	}
	return time.Unix(0, n.Int64)
}
