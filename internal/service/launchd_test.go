package service

import (
	"context"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"slices"
	"testing"
)

// plutil 로 다시 읽은 값이 원본과 같은지 확인.
func TestPlistEscaping(t *testing.T) {
	plutil, err := exec.LookPath("plutil")
	if err != nil {
		t.Skip("plutil 없음")
	}
	tests := []struct{ name, value string }{
		{"공백이 있는 경로", "/Users/a b/Application Support/claude"},
		{"XML 특수 문자", `/tmp/<a>&"b"'c'/claude`},
		{"태그처럼 보이는 값", "</string><key>Label</key><string>x"},
		{"한글 경로", "/tmp/작업/claude"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			file := filepath.Join(t.TempDir(), "a.plist")
			spec := Spec{Args: []string{tt.value}, Env: map[string]string{"PATH": tt.value}, ErrorLog: tt.value}
			if err := os.WriteFile(file, Plist("label", spec), 0o600); err != nil {
				t.Fatal(err)
			}
			out, err := exec.Command(plutil, "-convert", "json", "-o", "-", file).Output()
			if err != nil {
				t.Fatal(err)
			}
			var got struct {
				Label                string
				ProgramArguments     []string
				EnvironmentVariables map[string]string
				StandardErrorPath    string
				KeepAlive            map[string]bool
			}
			if err := json.Unmarshal(out, &got); err != nil {
				t.Fatal(err)
			}
			if got.Label != "label" || !slices.Equal(got.ProgramArguments, spec.Args) ||
				!reflect.DeepEqual(got.EnvironmentVariables, spec.Env) || got.StandardErrorPath != tt.value ||
				!reflect.DeepEqual(got.KeepAlive, map[string]bool{"SuccessfulExit": false}) {
				t.Errorf("plist = %+v", got)
			}
		})
	}
}

// fakeCtl 은 launchctl 의 등록 여부만 흉내.
type fakeCtl struct {
	loaded        bool
	bootstrapExit int
}

func (f *fakeCtl) run(_ context.Context, args ...string) ([]byte, int, error) {
	switch args[0] {
	case "print":
		if !f.loaded {
			return nil, notFound, nil
		}
		return []byte("x = {\n\tpid = 42\n}\n"), 0, nil
	case "bootstrap":
		f.loaded = f.bootstrapExit == 0
		return nil, f.bootstrapExit, nil
	case "bootout":
		f.loaded = false
	}
	return nil, 0, nil
}

func TestLaunchd(t *testing.T) {
	tests := []struct {
		name    string
		ctl     fakeCtl
		act     func(*Launchd) error
		want    Info
		plist   bool
		wantErr bool
	}{
		{name: "Install 은 정의를 쓰고 등록", act: install, want: Info{Loaded: true, PID: 42}, plist: true},
		{name: "Install 은 이미 등록된 것을 바꿔 등록", ctl: fakeCtl{loaded: true}, act: install, want: Info{Loaded: true, PID: 42}, plist: true},
		{name: "등록에 실패하면 정의를 남기지 않음", ctl: fakeCtl{bootstrapExit: 5}, act: install, wantErr: true},
		{name: "Uninstall 은 등록과 정의를 삭제", ctl: fakeCtl{loaded: true}, act: uninstall},
		{name: "등록이 없어도 Uninstall 은 성공", act: uninstall},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			l := NewLaunchd("label", filepath.Join(t.TempDir(), "LaunchAgents", "a.plist"))
			l.Ctl = tt.ctl.run
			if err := tt.act(l); (err != nil) != tt.wantErr {
				t.Fatalf("err = %v", err)
			}
			info, err := l.Info(context.Background())
			if err != nil || info != tt.want {
				t.Errorf("Info() = %+v, %v", info, err)
			}
			st, err := os.Stat(l.Plist)
			if (err == nil) != tt.plist {
				t.Fatalf("plist 존재 = %v", err == nil)
			}
			if tt.plist && st.Mode().Perm() != 0o600 {
				t.Errorf("plist mode = %v", st.Mode())
			}
		})
	}
}

func install(l *Launchd) error {
	return l.Install(context.Background(), Spec{Args: []string{"/bin/x"}})
}

func uninstall(l *Launchd) error { return l.Uninstall(context.Background()) }
