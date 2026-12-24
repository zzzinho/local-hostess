package store

import (
	"context"
	"database/sql"
	"fmt"
	"path/filepath"
	"testing"
	"time"

	"github.com/zzzinho/squidward/internal/api"
)

// seed 는 완료 작업(시도 1회씩)과 대기 작업을 callers 에 고르게 생성.
func seed(b *testing.B, s *Store, done, queued, callers int) {
	tx, err := s.db.Begin()
	if err != nil {
		b.Fatal(err)
	}
	defer tx.Rollback()
	insert := func(i int, status api.Status) {
		now := time.Now().UnixNano()
		id := fmt.Sprintf("%s-%d", status, i)
		finished := sql.NullInt64{Int64: now, Valid: status == api.Succeeded}
		if _, err := tx.Exec(`
			INSERT INTO jobs (id, caller, request_hash, target, model, system, prompt, status, created_at, queued_at, expires_at, finished_at)
			VALUES (?, ?, '', 'worker', 'm', '', ?, ?, ?, ?, ?, ?)`,
			id, fmt.Sprintf("caller%d", i%callers), "prompt of about a few dozen bytes", status, now, now, now+int64(time.Hour), finished); err != nil {
			b.Fatal(err)
		}
		if status == api.Succeeded {
			if _, err := tx.Exec(`INSERT INTO attempts (job_id, worker_name, started_at, ended_at, kind) VALUES (?, 'w', ?, ?, 'success')`, id, now, now); err != nil {
				b.Fatal(err)
			}
		}
	}
	for i := range done {
		insert(i, api.Succeeded)
	}
	for i := range queued {
		insert(i, api.Queued)
	}
	if err := tx.Commit(); err != nil {
		b.Fatal(err)
	}
}

// BenchmarkClaim 은 쌓인 작업에서의 배정 한 건. 반납 시간은 제외해 대기 수를 유지.
func BenchmarkClaim(b *testing.B) {
	for _, size := range []struct{ done, queued, callers int }{
		{0, 1, 1}, {50000, 5000, 3}, {50000, 5000, 100},
	} {
		b.Run(fmt.Sprintf("done=%d/queued=%d/callers=%d", size.done, size.queued, size.callers), func(b *testing.B) {
			s, err := Open(filepath.Join(b.TempDir(), "jobs.db"), Options{Lease: time.Hour, TTL: time.Hour, MaxAttempts: 3})
			if err != nil {
				b.Fatal(err)
			}
			defer s.Close()
			seed(b, s, size.done, size.queued, size.callers)
			ctx := context.Background()
			for b.Loop() {
				claim, _, err := s.Claim(ctx, api.TargetWorker, "", "")
				if err != nil || claim == nil {
					b.Fatal(claim, err)
				}
				b.StopTimer()
				if _, err := s.Finish(ctx, claim.ID, claim.LeaseToken, api.Outcome{Kind: api.WorkerError}); err != nil {
					b.Fatal(err)
				}
				b.StartTimer()
			}
		})
	}
}
