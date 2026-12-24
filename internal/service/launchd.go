package service

import (
	"bytes"
	"context"
	"encoding/xml"
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"
)

const (
	// exitTimeout 은 SIGTERM 뒤 SIGKILL 까지의 시간. 하던 작업의 반납 재시도가 들어갈 길이.
	exitTimeout = 30 * time.Second
	// notFound 는 launchctl print 가 없는 서비스에 내는 exit code.
	notFound = 113
)

// Launchd 는 사용자 도메인 gui/<uid> 의 LaunchAgent.
type Launchd struct {
	Label string
	// Plist 가 ~/Library/LaunchAgents 안에 있어야 로그인 때 자동 실행.
	Plist string
	UID   int
	// Ctl 은 launchctl 실행. exit 는 종료 코드, err 는 실행 자체의 실패.
	Ctl func(ctx context.Context, args ...string) (out []byte, exit int, err error)
}

func NewLaunchd(label, plist string) *Launchd {
	return &Launchd{Label: label, Plist: plist, UID: os.Getuid(), Ctl: launchctl}
}

func launchctl(ctx context.Context, args ...string) ([]byte, int, error) {
	out, err := exec.CommandContext(ctx, "/bin/launchctl", args...).CombinedOutput()
	var exit *exec.ExitError
	if errors.As(err, &exit) {
		return out, exit.ExitCode(), nil
	}
	return out, 0, err
}

func (l *Launchd) domain() string { return "gui/" + strconv.Itoa(l.UID) }
func (l *Launchd) target() string { return l.domain() + "/" + l.Label }

var pidLine = regexp.MustCompile(`(?m)^\tpid = (\d+)$`)

func (l *Launchd) Info(ctx context.Context) (Info, error) {
	out, exit, err := l.Ctl(ctx, "print", l.target())
	switch {
	case err != nil:
		return Info{}, err
	case exit == notFound:
		return Info{}, nil
	case exit != 0:
		return Info{}, l.failed("print", out, exit)
	}
	info := Info{Loaded: true}
	if m := pidLine.FindSubmatch(out); m != nil {
		info.PID, _ = strconv.Atoi(string(m[1]))
	}
	return info, nil
}

func (l *Launchd) Install(ctx context.Context, spec Spec) error {
	if err := l.unload(ctx); err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(l.Plist), 0o700); err != nil {
		return err
	}
	if err := os.WriteFile(l.Plist+".tmp", Plist(l.Label, spec), 0o600); err != nil {
		return err
	}
	if err := os.Rename(l.Plist+".tmp", l.Plist); err != nil {
		return err
	}
	out, exit, err := l.Ctl(ctx, "bootstrap", l.domain(), l.Plist)
	if err == nil && exit != 0 {
		err = l.failed("bootstrap", out, exit)
	}
	if err != nil {
		// 등록에 실패한 정의가 다음 로그인에 실행되지 않도록 삭제.
		os.Remove(l.Plist)
	}
	return err
}

func (l *Launchd) Uninstall(ctx context.Context) error {
	if err := l.unload(ctx); err != nil {
		return err
	}
	if err := os.Remove(l.Plist); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	return nil
}

// unload 는 bootout 이 프로세스 종료 전에 돌아올 수 있어 사라질 때까지 확인.
func (l *Launchd) unload(ctx context.Context) error {
	info, err := l.Info(ctx)
	if err != nil || !info.Loaded {
		return err
	}
	out, exit, err := l.Ctl(ctx, "bootout", l.target())
	if err != nil {
		return err
	}
	deadline := time.Now().Add(exitTimeout + 5*time.Second)
	for {
		info, err := l.Info(ctx)
		if err != nil || !info.Loaded {
			return err
		}
		if time.Now().After(deadline) {
			if exit != 0 {
				return l.failed("bootout", out, exit)
			}
			return errStillLoaded
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(100 * time.Millisecond):
		}
	}
}

func (l *Launchd) failed(verb string, out []byte, exit int) error {
	return fmt.Errorf("launchctl %s 실패 (exit %d): %s", verb, exit, strings.TrimSpace(string(out)))
}

// Plist 는 비정상 종료만 다시 시작하는 LaunchAgent 정의.
func Plist(label string, spec Spec) []byte {
	var b bytes.Buffer
	str := func(s string) {
		b.WriteString("<string>")
		xml.EscapeText(&b, []byte(s))
		b.WriteString("</string>\n")
	}
	key := func(k string) {
		b.WriteString("<key>")
		xml.EscapeText(&b, []byte(k))
		b.WriteString("</key>\n")
	}
	b.WriteString(`<?xml version="1.0" encoding="UTF-8"?>
<!DOCTYPE plist PUBLIC "-//Apple//DTD PLIST 1.0//EN" "http://www.apple.com/DTDs/PropertyList-1.0.dtd">
<plist version="1.0">
<dict>
`)
	key("Label")
	str(label)
	key("ProgramArguments")
	b.WriteString("<array>\n")
	for _, a := range spec.Args {
		str(a)
	}
	b.WriteString("</array>\n")
	key("EnvironmentVariables")
	b.WriteString("<dict>\n")
	for _, name := range slices.Sorted(maps.Keys(spec.Env)) {
		key(name)
		str(spec.Env[name])
	}
	b.WriteString("</dict>\n")
	key("RunAtLoad")
	b.WriteString("<true/>\n")
	key("KeepAlive")
	b.WriteString("<dict>\n<key>SuccessfulExit</key>\n<false/>\n</dict>\n")
	key("ExitTimeOut")
	fmt.Fprintf(&b, "<integer>%d</integer>\n", int(exitTimeout.Seconds()))
	key("StandardOutPath")
	str(spec.ErrorLog)
	key("StandardErrorPath")
	str(spec.ErrorLog)
	b.WriteString("</dict>\n</plist>\n")
	return b.Bytes()
}
