package workerctl

import (
	"context"
	"errors"
	"fmt"
	"os"
	"slices"
	"strings"
	"time"

	"github.com/zzzinho/squidward/internal/api"
	"github.com/zzzinho/squidward/internal/service"
	"github.com/zzzinho/squidward/internal/worker"
)

// expiryWarning 은 로그인 만료를 미리 알리는 기간.
const expiryWarning = 7 * 24 * time.Hour

// facts 는 상태 판정의 재료.
type facts struct {
	now    time.Time
	config Config
	// service 가 nil 이면 서비스 관리자 없음.
	service *service.Info
	// alive 는 살아 있는 워커가 lock 을 보유.
	alive bool
	state *State
	// ping 은 지금 이 명령에서 확인한 결과.
	ping   error
	pinged bool
	// claude 확인. claudeFound 가 거짓이면 나머지는 빈 값.
	claudeFound  bool
	loggedIn     bool
	loginErr     error
	loginExpires time.Time
}

type report struct {
	ok       bool
	headline string
	warnings []string
	// fixes 는 차례대로 실행할 해결 명령.
	fixes []string
}

// problem 은 일할 수 없는 이유 하나와 사람이 먼저 할 일.
type problem struct {
	reason string
	fix    string
	// restart 는 해결 뒤 워커를 다시 시작해야 하는 문제.
	restart bool
}

// evaluate 는 첫 줄의 "지금 일할 수 있는가" 를 결정. 첫 이유는 워커가 죽었으면 워커,
// 살아 있으면 claude 와 서버 쪽.
func evaluate(f facts) report {
	restart := "squidward worker start"
	if f.service == nil {
		restart = "squidward worker run"
	}
	var problems []problem
	switch {
	case !f.alive && (f.config.Server == "" || f.config.Token == ""):
		problems = []problem{{reason: "저장된 설정 없음", fix: "squidward worker setup", restart: true}}
	case f.alive:
		problems = append(environmentProblems(f), workerProblems(f)...)
	default:
		problems = append(workerProblems(f), environmentProblems(f)...)
	}

	var r report
	needRestart := false
	addFix := func(fix string) {
		if fix != "" && !slices.Contains(r.fixes, fix) {
			r.fixes = append(r.fixes, fix)
		}
	}
	for i, p := range problems {
		// 멈춘 원인이 지금도 남아 있으면 첫 줄과 같은 이유라 생략.
		if i > 0 && !strings.HasSuffix(problems[0].reason, p.reason) {
			r.warnings = append(r.warnings, p.reason)
		}
		addFix(p.fix)
		needRestart = needRestart || p.restart
	}
	if f.claudeFound && f.loggedIn && f.loginExpires.After(f.now) && f.loginExpires.Sub(f.now) < expiryWarning {
		r.warnings = append(r.warnings, "로그인 만료 임박: "+f.loginExpires.Format("2006-01-02 15:04"))
		addFix("claude auth login")
	}
	if f.alive && f.state != nil && f.state.Service && f.config.Revision != "" && f.state.ConfigRevision != f.config.Revision {
		r.warnings = append(r.warnings, "저장한 설정이 실행 중인 워커에 미반영")
		needRestart = true
	}
	if needRestart {
		addFix(restart)
	}

	switch {
	case len(problems) > 0:
		r.headline = "일할 수 없음: " + problems[0].reason
	case f.state.State == api.Busy:
		r.ok, r.headline = true, "일할 수 있음: 작업 실행 중"
	default:
		r.ok, r.headline = true, "일할 수 있음: 작업 대기 중"
	}
	return r
}

func environmentProblems(f facts) []problem {
	var problems []problem
	// 죽은 워커는 고친 뒤 어차피 다시 시작.
	switch {
	case !f.claudeFound:
		problems = append(problems, problem{reason: "claude 실행 파일 없음", fix: "Claude Code 설치", restart: true})
	case f.loginErr != nil:
		problems = append(problems, problem{reason: "claude 로그인 확인 실패: " + f.loginErr.Error(), fix: "claude auth status"})
	case !f.loggedIn:
		problems = append(problems, problem{reason: "claude 로그아웃 상태", fix: "claude auth login"})
	case !f.loginExpires.IsZero() && !f.loginExpires.After(f.now):
		problems = append(problems, problem{reason: "claude 로그인 만료", fix: "claude auth login"})
	}
	switch {
	case errors.Is(f.ping, errTokenRejected):
		problems = append(problems, problem{reason: errTokenRejected.Error(), fix: "squidward worker setup", restart: true})
	case f.ping != nil:
		problems = append(problems, problem{reason: f.ping.Error(), fix: "서버 " + f.config.Server + " 실행 확인"})
	}
	return problems
}

func workerProblems(f facts) []problem {
	st := f.state
	switch {
	case f.alive && (st == nil || st.State == api.Stopped):
		return []problem{{reason: "워커가 시작 또는 종료 중", fix: "squidward worker status"}}
	case f.alive:
		var problems []problem
		if st.State == api.Resting {
			problems = append(problems, problem{reason: "한도 초과로 휴식 중, " + st.Until.Format("15:04") + " 까지"})
		}
		if !st.Connected && f.ping == nil {
			problems = append(problems, problem{reason: "워커의 마지막 서버 요청 실패", fix: "squidward worker logs"})
		}
		return problems
	case st != nil && st.State == api.Stopped && st.Cause != worker.CauseShutdown:
		p := problem{reason: "워커 멈춤: " + st.Reason, restart: true}
		switch st.Cause {
		case worker.CauseToken:
			p.fix = "squidward worker setup"
		case worker.CauseLogin:
			p.fix = "claude auth login"
		}
		return []problem{p}
	case st != nil && st.State != api.Stopped:
		reason := "워커가 비정상 종료. 상태 파일만 남음"
		if f.service != nil && f.service.Loaded && st.Service {
			reason += " (launchd 가 다시 시작할 수 있음)"
		}
		return []problem{{reason: reason, restart: true}}
	}
	return []problem{{reason: "워커가 실행 중이 아님", restart: true}}
}

func (c *CLI) status(ctx context.Context) error {
	f := facts{now: time.Now()}
	saved, err := loadConfig(c.Paths)
	if err != nil {
		return err
	}
	f.config = saved
	if c.Service != nil {
		info, err := c.Service.Info(ctx)
		if err != nil {
			return err
		}
		f.service = &info
	}
	// 백그라운드 워커는 저장된 값만 사용. 터미널 워커는 환경 변수가 우선.
	if f.service == nil || !f.service.Loaded {
		f.config = saved.withEnv(c.Getenv)
	}
	f.alive = locked(c.Paths)
	if f.state, err = readState(c.Paths); err != nil {
		return err
	}
	server := f.config.Server
	if f.alive && f.state != nil {
		server = f.state.Server
		f.config.Server = server
	}
	if server != "" && f.config.Token != "" {
		f.ping, f.pinged = c.Ping(ctx, server, f.config.Token), true
	}

	claudePath := ""
	if f.state != nil {
		claudePath = f.state.Claude
	}
	if _, err := os.Stat(claudePath); claudePath == "" || (!f.alive && err != nil) {
		claudePath, _ = c.LookPath("claude")
	}
	var version string
	if claudePath != "" {
		if path, err := c.LookPath(claudePath); err == nil {
			f.claudeFound = true
			runner := c.Claude(path)
			f.loggedIn, f.loginErr = runner.LoggedIn(ctx)
			info := runner.Describe(ctx)
			f.loginExpires, version = info.LoginExpiresAt, info.Version
		}
	}

	r := evaluate(f)
	c.say("%s", r.headline)
	c.print(f, server, version)
	for _, w := range r.warnings {
		c.say("주의: %s", w)
	}
	if len(r.fixes) > 0 {
		c.say("해결:")
		for _, fix := range r.fixes {
			c.say("  %s", fix)
		}
	}
	if !r.ok {
		return errReported
	}
	return nil
}

// print 는 첫 줄 아래의 세부 항목.
func (c *CLI) print(f facts, server, claudeVersion string) {
	row := func(label, value string) { c.say("  %s%s%s", label, strings.Repeat(" ", 12-width(label)), value) }
	st := f.state

	state := "실행 중이 아님"
	switch {
	case f.alive && st != nil:
		state = map[api.WorkerState]string{api.Idle: "대기", api.Busy: "실행", api.Resting: "휴식", api.Stopped: "종료 중"}[st.State]
		mode := "터미널"
		if st.Service {
			mode = "백그라운드"
		}
		state += fmt.Sprintf(" (pid %d, %s)", st.PID, mode)
	case st != nil && st.State == api.Stopped:
		state = "멈춤"
	}
	row("상태", state)

	job := "없음"
	if f.alive && st != nil && st.JobID != "" {
		job = fmt.Sprintf("%s (%s 경과)", st.JobID, f.now.Sub(st.JobStarted).Round(time.Second))
	}
	row("현재 작업", job)

	switch {
	case server == "":
		row("서버", "설정 없음")
	case !f.pinged:
		row("서버", server+" (확인 불가: 토큰 없음)")
	case f.ping != nil:
		row("서버", server+" ("+f.ping.Error()+")")
	default:
		row("서버", server+" (접속 가능, 토큰 확인)")
	}

	login := "알 수 없음"
	switch {
	case f.claudeFound && f.loginErr == nil && !f.loggedIn:
		login = "로그아웃"
	case !f.loginExpires.IsZero():
		days := int(f.loginExpires.Sub(f.now).Hours() / 24)
		login = fmt.Sprintf("만료 %s (%d일 남음)", f.loginExpires.Format("2006-01-02"), max(days, 0))
	case f.loggedIn:
		login = "로그인됨, 만료일 알 수 없음"
	}
	row("로그인", login)

	version := "squidward " + worker.Version()
	if f.alive && st != nil {
		version = "squidward " + st.Version
	}
	if claudeVersion != "" {
		version += ", claude " + claudeVersion
	}
	row("버전", version)

	logs := c.Paths.Log()
	if f.alive && st != nil && !st.Service {
		logs = "`worker run` 을 실행한 터미널"
	}
	row("로그", logs)
	if info, err := os.Stat(c.Paths.CrashLog()); err == nil && info.Size() > 0 {
		row("오류 출력", c.Paths.CrashLog())
	}
}

// width 는 한글을 두 칸으로 센 화면 폭.
func width(s string) int {
	n := 0
	for _, r := range s {
		n++
		if r >= 0x1100 {
			n++
		}
	}
	return n
}

func (c *CLI) logs(ctx context.Context, follow bool) error {
	if !follow {
		if _, err := os.Stat(c.Paths.Log()); errors.Is(err, os.ErrNotExist) {
			c.say("로그 없음: %s. `worker run` 의 로그는 실행한 터미널에 출력", c.Paths.Log())
			return nil
		}
	}
	return showLogs(ctx, c.Out, c.Paths.Log(), follow)
}
