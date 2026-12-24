package store

import (
	"context"
	"database/sql"
	"errors"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"github.com/zzzinho/squidward/internal/api"
)

func cancel(want error) step {
	return func(h *harness) {
		if _, err := h.s.Cancel(context.Background(), h.id); !errors.Is(err, want) {
			h.t.Fatalf("cancel: got %v, want %v", err, want)
		}
	}
}

func retry(want error) step {
	return func(h *harness) {
		if _, err := h.s.Retry(context.Background(), h.id); !errors.Is(err, want) {
			h.t.Fatalf("retry: got %v, want %v", err, want)
		}
	}
}

func TestOperatorTransitions(t *testing.T) {
	const day = 24 * time.Hour
	tests := []struct {
		name     string
		steps    []step
		status   api.Status
		reason   string
		attempts int
		history  []api.OutcomeKind
	}{
		{"queued 작업의 취소는 failed(canceled)", []step{cancel(nil), noClaim}, api.Failed, "canceled", 0, nil},
		{"running 작업의 취소는 거절", []step{claim, cancel(ErrStateChanged)}, api.Running, "", 0, []api.OutcomeKind{""}},
		{"succeeded 작업의 취소는 거절", []step{claim, finish(0, api.Success, nil), cancel(ErrStateChanged)}, api.Succeeded, "", 0, []api.OutcomeKind{api.Success}},
		{"만료된 작업의 취소는 거절", []step{advance(day), cancel(ErrStateChanged)}, api.Failed, "expired", 0, nil},
		{"queued 작업의 다시 실행은 거절", []step{retry(ErrStateChanged)}, api.Queued, "", 0, nil},
		{"running 작업의 다시 실행은 거절", []step{claim, retry(ErrStateChanged)}, api.Running, "", 0, []api.OutcomeKind{""}},
		{"succeeded 작업의 다시 실행은 거절", []step{claim, finish(0, api.Success, nil), retry(ErrStateChanged)}, api.Succeeded, "", 0, []api.OutcomeKind{api.Success}},
		{"다시 실행은 차감을 비우고 이력을 유지한 채 다시 배정", []step{
			claim, finish(0, api.TransientError, nil),
			claim, finish(1, api.TaskError, nil),
			retry(nil), claim,
		}, api.Running, "", 0, []api.OutcomeKind{api.TransientError, api.TaskError, ""}},
		{"만료된 작업의 다시 실행은 만료 시각을 새로 설정", []step{advance(day), retry(nil), advance(day - time.Second), claim}, api.Running, "", 0, []api.OutcomeKind{""}},
		{"임대 만료는 시도 하나의 끝", []step{claim, advance(2 * time.Minute), claim}, api.Running, "임대 만료", 1, []api.OutcomeKind{LeaseExpired, ""}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			h := newHarness(t)
			for _, s := range tt.steps {
				s(h)
			}
			d, err := h.s.Detail(context.Background(), h.id)
			if err != nil {
				t.Fatal(err)
			}
			var history []api.OutcomeKind
			for _, a := range d.History {
				history = append(history, a.Kind)
				if (a.Kind == "") != a.EndedAt.IsZero() {
					t.Errorf("attempt %q ended at %v", a.Kind, a.EndedAt)
				}
			}
			if d.Status != tt.status || d.Reason != tt.reason || d.Attempts != tt.attempts || !slices.Equal(history, tt.history) {
				t.Errorf("got (%s, %q, %d, %q), want (%s, %q, %d, %q)", d.Status, d.Reason, d.Attempts, history, tt.status, tt.reason, tt.attempts, tt.history)
			}
			if done := d.Status == api.Succeeded || d.Status == api.Failed; done == d.FinishedAt.IsZero() {
				t.Errorf("status %s, finished at %v", d.Status, d.FinishedAt)
			}
		})
	}
}

func TestOperatorActionsOnMissingJob(t *testing.T) {
	tests := []struct {
		name string
		act  func(*Store) error
	}{
		{"없는 작업의 취소", func(s *Store) error { _, err := s.Cancel(context.Background(), "none"); return err }},
		{"없는 작업의 다시 실행", func(s *Store) error { _, err := s.Retry(context.Background(), "none"); return err }},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if err := tt.act(newHarness(t).s); !errors.Is(err, ErrNotFound) {
				t.Errorf("err = %v", err)
			}
		})
	}
}

func TestList(t *testing.T) {
	h := newHarness(t)
	for range PageSize {
		if _, err := h.s.Create(context.Background(), blog, api.JobRequest{Model: "m", Prompt: "p"}, ""); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := h.s.Create(context.Background(), report, api.JobRequest{Model: "m", Prompt: "p"}, ""); err != nil {
		t.Fatal(err)
	}
	claim(h)
	tests := []struct {
		name   string
		filter Filter
		page   int
		count  int
		more   bool
	}{
		{"첫 쪽은 50개와 다음 쪽 있음", Filter{}, 1, PageSize, true},
		{"마지막 쪽은 나머지", Filter{}, 2, 2, false},
		{"상태 필터", Filter{Status: api.Running}, 1, 1, false},
		{"호출자 필터", Filter{Caller: report}, 1, 1, false},
		{"상태와 호출자를 함께 만족하는 작업만", Filter{Status: api.Running, Caller: report}, 1, 0, false},
		{"호출자 필터의 다음 쪽", Filter{Caller: blog}, 2, 1, false},
		{"범위 밖의 쪽은 빈 목록", Filter{}, 9, 0, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			jobs, more, err := h.s.List(context.Background(), tt.filter, tt.page)
			if err != nil || len(jobs) != tt.count || more != tt.more {
				t.Errorf("got (%d, %v, %v), want (%d, %v)", len(jobs), more, err, tt.count, tt.more)
			}
		})
	}
}

func TestReportWorkerReplacesLeftovers(t *testing.T) {
	report := func(id, name string, state api.WorkerState) step {
		return func(h *harness) {
			if err := h.s.ReportWorker(context.Background(), api.WorkerStatus{ID: id, Name: name, State: state}); err != nil {
				h.t.Fatal(err)
			}
		}
	}
	tests := []struct {
		name  string
		steps []step
		count int
	}{
		{"같은 ID 는 갱신", []step{report("1", "a", api.Idle), report("1", "a", api.Busy)}, 1},
		{"같은 이름의 멈춘 워커는 삭제", []step{report("1", "a", api.Stopped), report("2", "a", api.Idle)}, 1},
		{"같은 이름의 끊긴 워커는 삭제", []step{report("1", "a", api.Idle), advance(WorkerTimeout + time.Second), report("2", "a", api.Idle)}, 1},
		{"같은 이름이라도 접속 중인 워커는 유지", []step{report("1", "a", api.Idle), report("2", "a", api.Idle)}, 2},
		{"다른 이름의 멈춘 워커는 유지", []step{report("1", "a", api.Stopped), report("2", "b", api.Idle)}, 2},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			h := newHarness(t)
			for _, s := range tt.steps {
				s(h)
			}
			o, err := h.s.Overview(context.Background())
			if err != nil || len(o.Workers) != tt.count {
				t.Errorf("workers = %+v, %v, want %d", o.Workers, err, tt.count)
			}
		})
	}
}

func TestOpenSchemaVersion(t *testing.T) {
	tests := []struct {
		name    string
		prepare string
		wantErr bool
	}{
		{"빈 파일은 생성", "", false},
		{"버전 없는 기존 테이블은 거절", "CREATE TABLE jobs (id TEXT)", true},
		{"다른 버전은 거절", "PRAGMA user_version = 99", true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "jobs.db")
			db, err := sql.Open("sqlite", path)
			if err != nil {
				t.Fatal(err)
			}
			if _, err := db.Exec(tt.prepare); err != nil {
				t.Fatal(err)
			}
			db.Close()
			s, err := Open(path, Options{})
			if (err != nil) != tt.wantErr {
				t.Fatalf("Open() = %v", err)
			}
			if err != nil {
				return
			}
			s.Close()
			// 다시 열기도 성공.
			if s, err = Open(path, Options{}); err != nil {
				t.Fatal(err)
			}
			s.Close()
		})
	}
}
