package store

import (
	"context"
	"path/filepath"
	"testing"

	"github.com/zzzinho/squidward/internal/api"
)

// queue 는 프롬프트를 이름 삼아 작업을 구분하는 harness.
type queue struct {
	t      *testing.T
	s      *Store
	path   string
	claims map[string]*api.Claim
}

func (q *queue) open() {
	s, err := Open(q.path, Options{Lease: 1e12, TTL: 1e15, MaxAttempts: 3})
	if err != nil {
		q.t.Fatal(err)
	}
	q.s = s
}

type op func(*queue)

func add(caller api.Caller, target api.Target, names ...string) op {
	return func(q *queue) {
		for _, name := range names {
			if _, err := q.s.Create(context.Background(), caller, api.JobRequest{Target: target, Prompt: name}, ""); err != nil {
				q.t.Fatal(err)
			}
		}
	}
}

// take 는 target 의 배정 순서. "" 은 배정할 작업 없음.
func take(target api.Target, names ...string) op {
	return func(q *queue) {
		q.t.Helper()
		for _, want := range names {
			claim, _, err := q.s.Claim(context.Background(), target, "", "")
			if err != nil {
				q.t.Fatal(err)
			}
			got := ""
			if claim != nil {
				got = claim.Request.Prompt
				q.claims[got] = claim
			}
			if got != want {
				q.t.Fatalf("claimed %q, want %q", got, want)
			}
		}
	}
}

// takeFrom 은 호출자를 지정한 배정.
func takeFrom(caller api.Caller, name string) op {
	return func(q *queue) {
		q.t.Helper()
		claim, _, err := q.s.Claim(context.Background(), api.TargetWorker, caller, "")
		if err != nil {
			q.t.Fatal(err)
		}
		got := ""
		if claim != nil {
			got = claim.Request.Prompt
		}
		if got != name {
			q.t.Fatalf("claimed %q from %s, want %q", got, caller, name)
		}
	}
}

func giveBack(name string, kind api.OutcomeKind) op {
	return func(q *queue) {
		c := q.claims[name]
		if _, err := q.s.Finish(context.Background(), c.ID, c.LeaseToken, api.Outcome{Kind: kind}); err != nil {
			q.t.Fatal(err)
		}
	}
}

func restart(q *queue) {
	q.s.Close()
	q.open()
}

func TestClaimTakesTurnsAmongCallers(t *testing.T) {
	const w, sess = api.TargetWorker, api.TargetSession
	many := []string{"b1", "b2", "b3", "b4", "b5", "b6", "b7", "b8", "b9", "b10", "b11", "b12", "b13", "b14", "b15",
		"b16", "b17", "b18", "b19", "b20", "b21", "b22", "b23", "b24", "b25", "b26", "b27", "b28", "b29", "b30"}
	tests := []struct {
		name string
		ops  []op
	}{
		{"호출자가 하나면 등록 순서", []op{add(blog, w, "b1", "b2", "b3"), take(w, "b1", "b2", "b3", "")}},
		{"한 곳이 30건을 먼저 넣어도 다른 곳의 1건은 두 번째", []op{
			add(blog, w, many...), add(report, w, "r1"), take(w, "b1", "r1", "b2", "b3"),
		}},
		{"마지막 배정이 가장 오래된 호출자가 다음", []op{
			add("c", w, "c1", "c2"), add(blog, w, "b1", "b2"), add(report, w, "r1", "r2"),
			take(w, "c1", "b1", "r1", "c2", "b2", "r2"),
		}},
		{"배정받은 적 없는 호출자는 더 늦게 등록해도 먼저", []op{
			add(blog, w, "b1", "b2"), take(w, "b1"), add(report, w, "r1"), take(w, "r1", "b2"),
		}},
		{"작업 반납으로 돌아온 작업은 다른 호출자 다음, 자기 호출자의 첫 번째", []op{
			add(blog, w, "b1", "b2"), add(report, w, "r1"), take(w, "b1"), giveBack("b1", api.WorkerError),
			take(w, "r1", "b1", "b2"),
		}},
		{"일시 오류로 재시도하는 작업도 같은 규칙", []op{
			add(blog, w, "b1", "b2"), add(report, w, "r1", "r2"), take(w, "b1", "r1"), giveBack("b1", api.TransientError),
			take(w, "b1", "r2", "b2"),
		}},
		{"호출자를 지정하면 그 호출자의 작업만, 없으면 빈손", []op{
			add(blog, w, "b1"), add(report, w, "r1", "r2"), takeFrom(report, "r1"), takeFrom("c", ""),
		}},
		{"지정한 배정도 차례에 반영", []op{
			add(blog, w, "b1"), add(report, w, "r1", "r2"), takeFrom(report, "r1"), take(w, "b1", "r2"),
		}},
		{"worker 배정은 session 의 차례를 바꾸지 않음", []op{
			add(blog, w, "bw"), add(blog, sess, "bs"), add(report, sess, "rs"),
			take(w, "bw"), take(sess, "bs", "rs"),
		}},
		{"session 의 차례는 session 배정만으로 결정", []op{
			add(blog, sess, "bs1"), take(sess, "bs1"), add(blog, w, "bw"), add(report, w, "rw"), take(w, "bw", "rw"),
			add(blog, sess, "bs2"), add(report, sess, "rs"), take(sess, "rs", "bs2"),
		}},
		{"서버를 다시 시작해도 차례 유지", []op{
			add(blog, w, "b1", "b2"), add(report, w, "r1"), take(w, "b1"), restart, take(w, "r1", "b2"),
		}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			q := &queue{t: t, path: filepath.Join(t.TempDir(), "jobs.db"), claims: map[string]*api.Claim{}}
			q.open()
			t.Cleanup(func() { q.s.Close() })
			for _, o := range tt.ops {
				o(q)
			}
		})
	}
}
