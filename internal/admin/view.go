package admin

import (
	"cmp"
	"context"
	"fmt"
	"net/url"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/zzzinho/squidward/internal/api"
	"github.com/zzzinho/squidward/internal/store"
)

type actFunc func(ctx context.Context, id string) (api.Caller, error)

// loginSoon 안에 끝나는 로그인은 주의 표시.
const loginSoon = 72 * time.Hour

var statusLabels = map[api.Status]string{
	api.Queued: "대기", api.Running: "실행 중", api.Succeeded: "성공", api.Failed: "실패",
}

var targetLabels = map[api.Target]string{api.TargetWorker: "워커", api.TargetSession: "세션"}

var kindLabels = map[api.OutcomeKind]string{
	"": "실행 중", api.Success: "성공", api.TaskError: "요청 오류", api.TransientError: "일시 오류",
	api.WorkerError: "작업 반납", store.LeaseExpired: "임대 만료",
}

// stamp 는 상대 시각과 정확한 시각. 빈 값은 Exact 가 빈 문자열.
type stamp struct {
	Relative, Exact, ISO string
}

func stampOf(t, now time.Time) stamp {
	if t.IsZero() {
		return stamp{}
	}
	relative := "방금"
	switch d := now.Sub(t); {
	case d >= time.Second:
		relative = span(d) + " 전"
	case d <= -time.Second:
		relative = span(-d) + " 후"
	}
	return stamp{relative, t.Format("2006-01-02 15:04:05 MST"), t.Format(time.RFC3339)}
}

// span 은 큰 단위 둘까지의 기간.
func span(d time.Duration) string {
	s := int(d.Seconds())
	switch {
	case s < 60:
		return fmt.Sprintf("%d초", max(s, 0))
	case s < 3600:
		return fmt.Sprintf("%d분", s/60)
	case s < 86400:
		return join(s/3600, "시간", s%3600/60, "분")
	}
	return join(s/86400, "일", s%86400/3600, "시간")
}

func join(major int, majorUnit string, minor int, minorUnit string) string {
	out := strconv.Itoa(major) + majorUnit
	if minor > 0 {
		out += " " + strconv.Itoa(minor) + minorUnit
	}
	return out
}

type workerRow struct {
	Name, Version, RunnerVersion string
	State, Level, Reason         string
	Until, LastSeen, Login       stamp
	LoginLevel                   string
	connected                    bool
	state                        api.WorkerState
}

func workerOf(w store.Worker, now time.Time) workerRow {
	row := workerRow{
		Name: w.Name, Version: w.Version, RunnerVersion: w.RunnerVersion, Reason: w.Reason,
		Until: stampOf(w.Until, now), LastSeen: stampOf(w.LastSeen, now), Login: stampOf(w.LoginExpiresAt, now),
		connected: now.Sub(w.LastSeen) <= store.WorkerTimeout, state: w.State,
	}
	if !w.LoginExpiresAt.IsZero() && w.LoginExpiresAt.Sub(now) < loginSoon {
		row.LoginLevel = "warn"
	}
	switch {
	case w.State == api.Stopped:
		row.State, row.Level = "멈춤", "bad"
	case !row.connected:
		row.State, row.Level = "연결 끊김", "bad"
	case w.State == api.Busy:
		row.State, row.Level = "실행 중", "ok"
	case w.State == api.Resting:
		row.State, row.Level = "한도로 쉼", "warn"
	default:
		row.State, row.Level = "대기", "ok"
	}
	return row
}

// headline 은 지금 일이 되고 있는지에 대한 한 줄. workers 는 최근 접속 순.
func headline(workers []workerRow) (text, level string) {
	var resting *workerRow
	idle := false
	for i, w := range workers {
		if !w.connected || w.state == api.Stopped {
			continue
		}
		switch w.state {
		case api.Busy:
			return "작업 처리 중", "ok"
		case api.Resting:
			resting = &workers[i]
		default:
			idle = true
		}
	}
	switch {
	case idle:
		return "처리 가능: 워커가 작업을 기다리는 중", "ok"
	case resting != nil:
		return "처리 중단: 한도 초과로 워커가 쉬는 중, " + resting.Until.Relative + " 재개", "warn"
	case len(workers) == 0:
		return "처리 불가: 접속한 워커 없음", "bad"
	case workers[0].state == api.Stopped:
		return "처리 불가: 워커 멈춤 (" + workers[0].Reason + ")", "bad"
	}
	return "처리 불가: 워커 연결 끊김, 마지막 접속 " + workers[0].LastSeen.Relative, "bad"
}

type jobRow struct {
	ID, Caller, Target, Model, Status, Label, Reason, Elapsed string
	Attempts                                                  int
	Created, Finished                                         stamp
}

func jobOf(j store.JobSummary, now time.Time) jobRow {
	end := j.FinishedAt
	if end.IsZero() {
		end = now
	}
	return jobRow{
		ID: j.ID, Caller: string(j.Caller), Target: targetLabels[j.Target], Model: j.Model, Status: string(j.Status), Label: statusLabels[j.Status], Reason: j.Reason,
		Attempts: j.Attempts, Elapsed: span(end.Sub(j.QueuedAt)),
		Created: stampOf(j.CreatedAt, now), Finished: stampOf(j.FinishedAt, now),
	}
}

func jobsOf(jobs []store.JobSummary, now time.Time) []jobRow {
	rows := make([]jobRow, len(jobs))
	for i, j := range jobs {
		rows[i] = jobOf(j, now)
	}
	return rows
}

type statusCount struct {
	Status, Label string
	Count         int
}

// link 는 작업 목록의 거르기와 쪽 이동. 빈 Href 는 링크 없음.
type link struct {
	Label, Href string
	Active      bool
}

type callerCount struct {
	Name, Href string
	Count      int
}

func jobsURL(f store.Filter, page int) string {
	q := url.Values{}
	if f.Status != "" {
		q.Set("status", string(f.Status))
	}
	if f.Caller != "" {
		q.Set("caller", string(f.Caller))
	}
	if page > 1 {
		q.Set("page", strconv.Itoa(page))
	}
	if len(q) == 0 {
		return "/jobs"
	}
	return "/jobs?" + q.Encode()
}

type overviewPage struct {
	Headline, Level string
	// Waiting 은 워커 대상, SessionWaiting 은 작업 세션 대상. 대기 작업이 없으면 빈 문자열.
	Waiting, SessionWaiting string
	Callers                 []callerCount
	Workers                 []workerRow
	Counts                  []statusCount
	RecentFailed            []jobRow
}

// waiting 은 대기 작업이 없으면 빈 문자열.
func waiting(b store.Backlog, now time.Time) string {
	if b.Count == 0 {
		return ""
	}
	return fmt.Sprintf("대기 작업 %d개, 가장 오래된 것 %s", b.Count, span(now.Sub(b.Oldest)))
}

func overviewOf(o store.Overview, now time.Time) overviewPage {
	p := overviewPage{RecentFailed: jobsOf(o.RecentFailed, now)}
	for _, b := range o.QueuedByCaller {
		p.Callers = append(p.Callers, callerCount{
			Name: string(b.Caller), Count: b.Count, Href: jobsURL(store.Filter{Status: api.Queued, Caller: b.Caller}, 1),
		})
	}
	for _, w := range o.Workers {
		p.Workers = append(p.Workers, workerOf(w, now))
	}
	p.Headline, p.Level = headline(p.Workers)
	p.Waiting = waiting(o.Queued[api.TargetWorker], now)
	p.SessionWaiting = waiting(o.Queued[api.TargetSession], now)
	for _, s := range []api.Status{api.Queued, api.Running, api.Succeeded, api.Failed} {
		p.Counts = append(p.Counts, statusCount{Status: string(s), Label: statusLabels[s], Count: o.Counts[s]})
	}
	return p
}

type listPage struct {
	// Statuses 와 Callers 는 서로의 선택을 유지하는 거르기. 작업이 없으면 Callers 는 빈 목록.
	Statuses, Callers []link
	Jobs              []jobRow
	Page              int
	// Prev 와 Next 는 해당 쪽이 없으면 빈 문자열.
	Prev, Next string
}

func listOf(jobs []store.JobSummary, f store.Filter, callers []api.Caller, page int, more bool, now time.Time) listPage {
	p := listPage{Jobs: jobsOf(jobs, now), Page: page}
	if page > 1 {
		p.Prev = jobsURL(f, page-1)
	}
	if more {
		p.Next = jobsURL(f, page+1)
	}
	for _, s := range []api.Status{"", api.Queued, api.Running, api.Succeeded, api.Failed} {
		label := cmp.Or(statusLabels[s], "전체")
		p.Statuses = append(p.Statuses, link{label, jobsURL(store.Filter{Status: s, Caller: f.Caller}, 1), f.Status == s})
	}
	if len(callers) > 0 {
		for _, c := range append([]api.Caller{""}, callers...) {
			label := cmp.Or(string(c), "전체")
			p.Callers = append(p.Callers, link{label, jobsURL(store.Filter{Status: f.Status, Caller: c}, 1), f.Caller == c})
		}
	}
	return p
}

// bodies 는 작업의 긴 본문. 키는 raw 경로의 이름.
func bodies(d store.JobDetail) map[string]string {
	m := map[string]string{"prompt": d.Request.Prompt}
	if d.Request.System != "" {
		m["system"] = d.Request.System
	}
	if len(d.Request.JSONSchema) > 0 {
		m["json_schema"] = string(d.Request.JSONSchema)
	}
	if len(d.StructuredOutput) > 0 {
		m["structured_output"] = string(d.StructuredOutput)
	} else if d.Result != nil {
		m["result"] = *d.Result
	}
	return m
}

type block struct {
	Name, Preview string
	Truncated     bool
	Size          int
}

func blocksOf(all map[string]string, names ...string) []block {
	var blocks []block
	for _, name := range names {
		body, ok := all[name]
		if !ok {
			continue
		}
		b := block{Name: name, Preview: body, Size: utf8.RuneCountInString(body)}
		if len(body) > previewBytes {
			end := previewBytes
			for !utf8.RuneStart(body[end]) {
				end--
			}
			b.Preview, b.Truncated = strings.ToValidUTF8(body[:end], ""), true
		}
		blocks = append(blocks, b)
	}
	return blocks
}

type attemptRow struct {
	Number                    int
	Worker, Kind, Level       string
	Reason, Elapsed           string
	Started, Ended            stamp
	InputTokens, OutputTokens int
}

type detailPage struct {
	Job                       jobRow
	Notice                    string
	Expires                   stamp
	Request, Response         []block
	History                   []attemptRow
	InputTokens, OutputTokens int
	CanCancel, CanRetry       bool
}

func detailOf(d store.JobDetail, now time.Time) detailPage {
	all := bodies(d)
	p := detailPage{
		Job:       jobOf(d.JobSummary, now),
		Request:   blocksOf(all, "system", "prompt", "json_schema"),
		Response:  blocksOf(all, "result", "structured_output"),
		CanCancel: d.Status == api.Queued,
		CanRetry:  d.Status == api.Failed,
	}
	if d.Status == api.Queued {
		p.Expires = stampOf(d.ExpiresAt, now)
	}
	for i, a := range d.History {
		end := a.EndedAt
		if end.IsZero() {
			end = now
		}
		level := "bad"
		switch a.Kind {
		case "", api.Success:
			level = "ok"
		case api.WorkerError:
			level = "warn"
		}
		// 세션은 워커로 보고하지 않아 이름이 없음. 대상이 섞이지 않으므로 작업의 대상으로 판단.
		name := a.WorkerName
		if d.Target == api.TargetSession {
			name = targetLabels[api.TargetSession]
		}
		p.History = append(p.History, attemptRow{
			Number: i + 1, Worker: name, Kind: kindLabels[a.Kind], Level: level, Reason: a.Reason,
			Elapsed: span(end.Sub(a.StartedAt)), Started: stampOf(a.StartedAt, now), Ended: stampOf(a.EndedAt, now),
			InputTokens: a.InputTokens, OutputTokens: a.OutputTokens,
		})
		p.InputTokens += a.InputTokens
		p.OutputTokens += a.OutputTokens
	}
	return p
}

type keyRow struct {
	ID, Caller, Hint           string
	Created, LastUsed, Revoked stamp
}

type keysPage struct {
	Notice, Error string
	Keys          []keyRow
}

func keysOf(keys []store.APIKey, now time.Time) []keyRow {
	rows := make([]keyRow, len(keys))
	for i, k := range keys {
		rows[i] = keyRow{
			ID: k.ID, Caller: string(k.Caller), Hint: k.Hint,
			Created: stampOf(k.CreatedAt, now), LastUsed: stampOf(k.LastUsedAt, now), Revoked: stampOf(k.RevokedAt, now),
		}
	}
	return rows
}
