package workerctl

import (
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/zzzinho/squidward/internal/api"
	"github.com/zzzinho/squidward/internal/llm"
	"github.com/zzzinho/squidward/internal/service"
	"github.com/zzzinho/squidward/internal/worker"
)

const testToken = "tok-4f1d9c-secret"

// world 는 CLI 바깥의 가짜. 서비스 Install 은 워커가 뜬 것처럼 lock 과 상태 파일을 남김.
type world struct {
	t   *testing.T
	cli *CLI
	out bytes.Buffer
	env map[string]string

	info      service.Info
	installed []service.Spec
	removed   bool
	// starts 는 Install 뒤 새 워커가 남기는 상태를 고침.
	starts func(*State)

	claudeMissing bool
	loggedOut     bool
	pingErr       error
	pinged        []string
	exeID         string
	release       func()
}

func newWorld(t *testing.T) *world {
	w := &world{t: t, env: map[string]string{"PATH": "/usr/bin:relative:/bin"}, exeID: "v1"}
	dir := t.TempDir()
	w.cli = &CLI{
		Paths:   Paths{Home: dir, Dir: dir, Plist: filepath.Join(dir, "a.plist"), Label: "test"},
		Service: w,
		Claude:  func(string) Claude { return w },
		LookPath: func(name string) (string, error) {
			if w.claudeMissing {
				return "", errors.New("not found")
			}
			if name == "claude" {
				return "/opt/bin/claude", nil
			}
			return name, nil
		},
		Ping: func(_ context.Context, server, token string) error {
			w.pinged = append(w.pinged, server+" "+token)
			return w.pingErr
		},
		Getenv:     func(k string) string { return w.env[k] },
		Out:        &w.out,
		Executable: func() (string, string, error) { return "/opt/bin/squidward", w.exeID, nil },
		StartWait:  200 * time.Millisecond,
	}
	t.Cleanup(w.die)
	return w
}

func (w *world) Info(context.Context) (service.Info, error) { return w.info, nil }

func (w *world) Install(_ context.Context, spec service.Spec) error {
	w.die()
	w.installed = append(w.installed, spec)
	cfg, err := loadConfig(w.cli.Paths)
	if err != nil {
		return err
	}
	s := w.running(cfg)
	if w.starts != nil {
		w.starts(&s)
	}
	w.live(s)
	return nil
}

func (w *world) Uninstall(context.Context) error {
	w.die()
	w.removed, w.info = true, service.Info{}
	return nil
}

func (w *world) LoggedIn(context.Context) (bool, error) { return !w.loggedOut, nil }
func (w *world) Describe(context.Context) llm.Info      { return llm.Info{Version: "fake 1"} }

func (w *world) running(cfg Config) State {
	return State{PID: 42, StartedAt: time.Now(), Service: true, Server: cfg.Server, Claude: "/opt/bin/claude",
		Executable: w.exeID, ConfigRevision: cfg.Revision,
		Snapshot: worker.Snapshot{State: api.Idle, Connected: true}}
}

// live 는 상태 파일을 쓰고, 멈춘 상태가 아니면 lock 도 쥠.
func (w *world) live(s State) {
	if err := writeState(w.cli.Paths, s); err != nil {
		w.t.Fatal(err)
	}
	if s.State != api.Stopped {
		release, err := acquireLock(w.cli.Paths)
		if err != nil || release == nil {
			w.t.Fatal("lock", err)
		}
		w.release = release
		w.info = service.Info{Loaded: true, PID: s.PID}
	}
}

func (w *world) die() {
	if w.release != nil {
		w.release()
		w.release = nil
	}
}

func (w *world) save(c Config) Config {
	w.t.Helper()
	if err := saveConfig(w.cli.Paths, c); err != nil {
		w.t.Fatal(err)
	}
	c, err := loadConfig(w.cli.Paths)
	if err != nil {
		w.t.Fatal(err)
	}
	return c
}

func (w *world) stdin(input string) {
	file := filepath.Join(w.t.TempDir(), "stdin")
	if err := os.WriteFile(file, []byte(input), 0o600); err != nil {
		w.t.Fatal(err)
	}
	f, err := os.Open(file)
	if err != nil {
		w.t.Fatal(err)
	}
	w.t.Cleanup(func() { f.Close() })
	w.cli.In = f
}

func (w *world) command(args ...string) (string, error) {
	w.out.Reset()
	err := w.cli.Command(context.Background(), args)
	text := w.out.String()
	if err != nil && !Reported(err) {
		text += err.Error()
	}
	return text, err
}

var saved = Config{Server: "https://sq.example.com", Token: testToken, Name: "box"}

func TestSetup(t *testing.T) {
	tests := []struct {
		name  string
		old   *Config
		env   map[string]string
		args  []string
		stdin string
		ping  error
		want  Config
		says  []string
	}{
		{name: "stdin 의 주소, 토큰, 이름을 저장",
			stdin: "https://sq.example.com/\n" + testToken + "\nbox\n", want: saved},
		{name: "빈 입력은 저장된 값 유지", old: &saved, stdin: "\n\n\n", want: saved, says: []string{"[저장됨]", "[box]"}},
		{name: "플래그로 받은 항목은 묻지 않고 stdin 의 첫 줄이 토큰",
			args: []string{"--server", saved.Server, "--name", "box"}, stdin: testToken, want: saved},
		{name: "환경 변수의 토큰이 저장된 값보다 우선", old: &Config{Server: saved.Server, Token: "old", Name: "box"},
			env: map[string]string{tokenEnv: testToken}, stdin: "\n\n\n", want: saved},
		{name: "loopback 이 아닌 http 주소는 경고", stdin: "http://10.0.0.2:8080\n" + testToken + "\nbox\n",
			want: Config{Server: "http://10.0.0.2:8080", Token: testToken, Name: "box"}, says: []string{"평문 http"}},
		{name: "토큰이 거절되면 저장하지 않음", ping: errTokenRejected,
			stdin: saved.Server + "\n" + testToken + "\nbox\n", says: []string{"저장하지 않음"}},
		{name: "주소 자리에 넣은 토큰은 오류에 되비추지 않음", stdin: testToken + "\n", says: []string{"주소 형식 오류"}},
		{name: "토큰이 없으면 거절", stdin: "\n\n\n", says: []string{"워커 토큰 필요"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			w := newWorld(t)
			if tt.old != nil {
				w.save(*tt.old)
			}
			for k, v := range tt.env {
				w.env[k] = v
			}
			w.pingErr = tt.ping
			w.stdin(tt.stdin)
			text, _ := w.command(append([]string{"setup"}, tt.args...)...)
			got, err := loadConfig(w.cli.Paths)
			if err != nil {
				t.Fatal(err)
			}
			got.Revision = ""
			if got != tt.want {
				t.Errorf("config = %+v\n%s", got, text)
			}
			for _, s := range tt.says {
				if !strings.Contains(text, s) {
					t.Errorf("출력에 %q 없음:\n%s", s, text)
				}
			}
			if strings.Contains(text, testToken) {
				t.Errorf("출력에 토큰:\n%s", text)
			}
		})
	}
}

func TestSavedFilesArePrivate(t *testing.T) {
	w := newWorld(t)
	w.cli.Paths.Dir = filepath.Join(w.cli.Paths.Dir, "new")
	w.save(saved)
	for path, want := range map[string]os.FileMode{w.cli.Paths.Dir: 0o700, w.cli.Paths.Config(): 0o600} {
		st, err := os.Stat(path)
		if err != nil || st.Mode().Perm() != want {
			t.Errorf("%s mode = %v, %v", filepath.Base(path), st.Mode().Perm(), err)
		}
	}
}

func TestStartPreflight(t *testing.T) {
	// 앞 항목이 실패하면 뒤 항목의 고장은 알리지 않음.
	tests := []struct {
		name  string
		setup func(*world)
		says  []string
		pings int
	}{
		{"설정이 없으면 setup 안내", func(w *world) { w.claudeMissing = true }, []string{"저장된 설정 없음", "squidward worker setup"}, 0},
		{"claude 가 없으면 설치 안내", func(w *world) { w.save(saved); w.claudeMissing, w.loggedOut = true, true }, []string{"claude 실행 파일 없음", "--claude"}, 0},
		{"로그아웃이면 로그인 안내", func(w *world) { w.save(saved); w.loggedOut, w.pingErr = true, errTokenRejected }, []string{"claude 로그아웃 상태", "claude auth login"}, 0},
		{"서버에 접속할 수 없으면 서버 확인 안내", func(w *world) { w.save(saved); w.pingErr = errors.New("서버 접속 불가: refused") }, []string{"서버 접속 불가", "실행 확인"}, 1},
		{"토큰이 거절되면 setup 안내", func(w *world) { w.save(saved); w.pingErr = errTokenRejected }, []string{"토큰을 거절", "squidward worker setup"}, 1},
		{"환경 변수의 토큰은 백그라운드 점검에 쓰지 않음", func(w *world) { w.env[tokenEnv], w.env[serverEnv] = testToken, saved.Server }, []string{"저장된 설정 없음"}, 0},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			w := newWorld(t)
			tt.setup(w)
			text, err := w.command("start")
			if err == nil || len(w.installed) != 0 || len(w.pinged) != tt.pings {
				t.Fatalf("err = %v, install %d, ping %d", err, len(w.installed), len(w.pinged))
			}
			for _, s := range tt.says {
				if !strings.Contains(text, s) {
					t.Errorf("출력에 %q 없음:\n%s", s, text)
				}
			}
		})
	}
}

func TestStartRegistersWithoutSecrets(t *testing.T) {
	w := newWorld(t)
	w.save(saved)
	text, err := w.command("start")
	if err != nil || !strings.Contains(text, "서버 접속 확인") {
		t.Fatalf("start = %v\n%s", err, text)
	}
	if st, err := os.Stat(w.cli.Paths.CrashLog()); err != nil || st.Mode().Perm() != 0o600 {
		t.Errorf("crash log = %v, %v", st, err)
	}
	spec := w.installed[0]
	want := []string{"/opt/bin/squidward", "worker", "run", "--service", "--claude=/opt/bin/claude"}
	if strings.Join(spec.Args, " ") != strings.Join(want, " ") || spec.Env["PATH"] != "/usr/bin:/bin" || spec.Env[homeEnv] != w.cli.Paths.Home {
		t.Errorf("spec = %+v", spec)
	}
	if plist := string(service.Plist("test", spec)); strings.Contains(plist, testToken) {
		t.Errorf("plist 에 토큰:\n%s", plist)
	}
}

func TestStartAgain(t *testing.T) {
	tests := []struct {
		name     string
		change   func(*world)
		installs int
		says     string
	}{
		{"바뀐 것이 없으면 그대로 둠", func(*world) {}, 0, "이미 실행 중"},
		{"서버가 잠시 안 닿아도 그대로 둠", func(w *world) { w.pingErr = errors.New("down") }, 0, "이미 실행 중"},
		{"같은 값으로 다시 setup 해도 그대로 둠", func(w *world) { w.save(saved) }, 0, "이미 실행 중"},
		{"설정이 바뀌면 다시 시작", func(w *world) { w.save(Config{Server: saved.Server, Token: "new", Name: "box"}) }, 1, "다시 시작"},
		{"squidward 가 바뀌면 다시 시작", func(w *world) { w.exeID = "v2" }, 1, "다시 시작"},
		{"점검에 실패하면 실행 중인 워커를 내리지 않음", func(w *world) { w.exeID, w.loggedOut = "v2", true }, 0, "claude auth login"},
		{"죽은 워커는 다시 시작", func(w *world) { w.die(); w.info.PID = 0 }, 1, "워커 시작"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			w := newWorld(t)
			w.live(w.running(w.save(saved)))
			tt.change(w)
			text, _ := w.command("start")
			if len(w.installed) != tt.installs || !strings.Contains(text, tt.says) || w.removed {
				t.Errorf("install %d, removed %v\n%s", len(w.installed), w.removed, text)
			}
		})
	}
}

func TestStartReportsFailedLaunch(t *testing.T) {
	tests := []struct {
		name   string
		starts func(*State)
		says   string
	}{
		{"바로 멈춘 워커는 이유를 알림", func(s *State) { s.State, s.Reason = api.Stopped, "claude 실행 실패" }, "claude 실행 실패"},
		{"접속하지 못한 워커는 확인 명령을 알림", func(s *State) { s.Connected = false }, "squidward worker logs"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			w := newWorld(t)
			w.save(saved)
			w.starts = tt.starts
			text, err := w.command("start")
			if err == nil || !strings.Contains(text, tt.says) {
				t.Errorf("start = %v\n%s", err, text)
			}
		})
	}
}

func TestStop(t *testing.T) {
	tests := []struct {
		name    string
		running bool
		says    string
	}{
		{"실행 중이면 정지", true, "워커 정지"},
		{"떠 있지 않으면 그렇게 알림", false, "실행 중이 아님"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			w := newWorld(t)
			if tt.running {
				w.live(w.running(w.save(saved)))
			}
			text, err := w.command("stop")
			if err != nil || !w.removed || !strings.Contains(text, tt.says) {
				t.Errorf("stop = %v, removed %v\n%s", err, w.removed, text)
			}
		})
	}
}

func TestUnsupportedOS(t *testing.T) {
	for _, name := range []string{"start", "stop"} {
		t.Run(name+" 은 worker run 안내", func(t *testing.T) {
			w := newWorld(t)
			w.cli.Service = nil
			if text, err := w.command(name); err == nil || !strings.Contains(text, "worker run") {
				t.Errorf("%s = %v\n%s", name, err, text)
			}
		})
	}
}

func TestUsage(t *testing.T) {
	tests := []struct {
		name string
		args []string
	}{
		{"하위 명령이 없으면 사용법", nil},
		{"모르는 명령이면 사용법", []string{"restart"}},
		{"남는 인자가 있으면 사용법", []string{"stop", "now"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := newWorld(t).cli.Command(context.Background(), tt.args)
			if err == nil || !strings.HasPrefix(err.Error(), "usage:") {
				t.Errorf("Command(%q) = %v", tt.args, err)
			}
		})
	}
}

func TestStatusCommand(t *testing.T) {
	tests := []struct {
		name  string
		setup func(*world)
		ok    bool
		says  []string
	}{
		{"정상 워커", func(w *world) {
			s := w.running(w.save(saved))
			s.State, s.JobID, s.JobStarted = api.Busy, "JOB1", time.Now().Add(-time.Minute)
			w.live(s)
		}, true, []string{"일할 수 있음: 작업 실행 중", "JOB1 (1m0s 경과)", "접속 가능", "claude fake 1", "worker.log"}},
		{"실행 중으로 남은 상태 파일만 있으면 살아 있다고 하지 않음", func(w *world) {
			w.live(w.running(w.save(saved)))
			w.die()
			w.info = service.Info{}
		}, false, []string{"비정상 종료", "실행 중이 아님", "squidward worker start"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			w := newWorld(t)
			tt.setup(w)
			text, err := w.command("status")
			if (err == nil) != tt.ok || strings.Contains(text, testToken) {
				t.Fatalf("status = %v\n%s", err, text)
			}
			for _, s := range tt.says {
				if !strings.Contains(text, s) {
					t.Errorf("출력에 %q 없음:\n%s", s, text)
				}
			}
		})
	}
}

func TestResolvePaths(t *testing.T) {
	home := t.TempDir()
	p, err := ResolvePaths(func(k string) string { return map[string]string{homeEnv: home}[k] })
	if err != nil {
		t.Fatal(err)
	}
	for _, path := range []string{p.Config(), p.State(), p.Lock(), p.Log(), p.CrashLog(), p.Plist} {
		if filepath.Dir(path) != home {
			t.Errorf("SQUIDWARD_HOME 밖의 파일: %s", path)
		}
	}
	def, err := ResolvePaths(func(string) string { return "" })
	if err != nil {
		t.Fatal(err)
	}
	if def.Label != serviceName || p.Label == def.Label || !strings.HasPrefix(p.Label, serviceName+".") {
		t.Errorf("label = %q, %q", p.Label, def.Label)
	}
}
