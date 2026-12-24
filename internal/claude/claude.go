// Package claude 는 `claude -p` 를 쓰는 llm.Runner.
package claude

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"github.com/zzzinho/squidward/internal/api"
	"github.com/zzzinho/squidward/internal/llm"
)

const (
	defaultSystemPrompt = "You are a helpful assistant."
	maxRetries          = "2"
	maxOutput           = 8 << 20
	// --tools "" 만으로는 프롬프트의 @경로가 파일 내용으로 펼쳐짐. 차단용 규칙.
	denyReads = `{"permissions":{"deny":["Read(//**)","Read(~/**)","Read(**)"]}}`
)

var envAllowlist = []string{"HOME", "PATH", "USER"}

type Runner struct {
	// Path 는 claude 실행 파일의 절대 경로.
	Path string
}

func (r Runner) Run(ctx context.Context, req api.JobRequest) llm.Result {
	dir, err := os.MkdirTemp("", "squidward-*")
	if err != nil {
		return llm.Result{Verdict: llm.Unavailable, Reason: "임시 디렉터리 생성 실패: " + err.Error()}
	}
	defer os.RemoveAll(dir)

	// system 은 인자 대신 파일로 전달. 작업 디렉터리는 비워 둠.
	cwd, systemFile := filepath.Join(dir, "cwd"), filepath.Join(dir, "system.txt")
	system := req.System
	if system == "" {
		system = defaultSystemPrompt
	}
	if err := errors.Join(os.Mkdir(cwd, 0o700), os.WriteFile(systemFile, []byte(system), 0o600)); err != nil {
		return llm.Result{Verdict: llm.Unavailable, Reason: "작업 디렉터리 준비 실패: " + err.Error()}
	}

	args := []string{
		"-p", "--safe-mode", "--restricted", "--tools", "", "--strict-mcp-config",
		"--no-session-persistence", "--output-format", "json",
		"--settings=" + denyReads,
		"--model=" + req.Model,
		"--system-prompt-file=" + systemFile,
	}
	if len(req.JSONSchema) > 0 {
		args = append(args, "--json-schema="+string(req.JSONSchema))
	}
	prompt := req.Prompt
	// "/" 로 시작하는 입력은 모델에 닿지 않고 CLI 명령으로 처리됨.
	if strings.HasPrefix(prompt, "/") {
		prompt = "\n" + prompt
	}

	stdout, stderr, err := r.exec(ctx, cwd, strings.NewReader(prompt), args...)
	if err != nil && ctx.Err() != nil {
		return llm.Result{Verdict: llm.Transient, Reason: "실행 시간 상한 초과 또는 중단"}
	}
	var notStarted *startError
	if errors.As(err, &notStarted) {
		return llm.Result{Verdict: llm.Unavailable, Reason: "claude 실행 실패: " + err.Error()}
	}

	result, needsAuthCheck := classify(stdout, stderr, len(req.JSONSchema) > 0)
	if needsAuthCheck {
		// 확인 자체의 실패는 로그아웃으로 보지 않음.
		if in, err := r.loggedIn(ctx, cwd); err == nil && !in {
			result.Verdict = llm.LoggedOut
			result.Reason = "로그인 필요: claude auth status 가 로그아웃 상태"
		}
	}
	return result
}

// LoggedIn 은 `claude auth status` 의 exit code 0 을 로그인, 1 을 로그아웃으로 판정. 그 밖은 오류.
func (r Runner) LoggedIn(ctx context.Context) (bool, error) {
	return r.loggedIn(ctx, os.TempDir())
}

func (r Runner) loggedIn(ctx context.Context, cwd string) (bool, error) {
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	_, _, err := r.exec(ctx, cwd, nil, "auth", "status")
	var exit *exec.ExitError
	if errors.As(err, &exit) && exit.ExitCode() == 1 {
		return false, nil
	}
	return err == nil, err
}

// Describe 는 claude 의 버전과 로그인 만료 시각.
// auth status 출력의 계정 정보는 만료 시각 외에 읽지도 남기지도 않음.
func (r Runner) Describe(ctx context.Context) llm.Info {
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	var info llm.Info
	cwd := os.TempDir()
	if out, _, err := r.exec(ctx, cwd, nil, "--version"); err == nil {
		info.Version, _, _ = strings.Cut(strings.TrimSpace(string(out)), "\n")
	}
	if out, _, err := r.exec(ctx, cwd, nil, "auth", "status"); err == nil {
		var status struct {
			LoginExpiresAt string `json:"loginExpiresAt"`
		}
		if json.Unmarshal(out, &status) == nil {
			if t, err := time.Parse(time.RFC3339, status.LoginExpiresAt); err == nil {
				info.LoginExpiresAt = t
			}
		}
	}
	return info
}

type startError struct{ error }

func (r Runner) exec(ctx context.Context, cwd string, stdin io.Reader, args ...string) (stdout, stderr []byte, err error) {
	cmd := exec.CommandContext(ctx, r.Path, args...)
	cmd.Dir = cwd
	cmd.Stdin = stdin
	cmd.Env = []string{"CLAUDE_CODE_MAX_RETRIES=" + maxRetries}
	for _, name := range envAllowlist {
		if v, ok := os.LookupEnv(name); ok {
			cmd.Env = append(cmd.Env, name+"="+v)
		}
	}
	out, errOut := &capped{max: maxOutput}, &capped{max: 64 << 10}
	cmd.Stdout, cmd.Stderr = out, errOut
	// claude 가 띄운 프로세스까지 함께 끝내기 위한 프로세스 그룹.
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.Cancel = func() error { return syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL) }
	cmd.WaitDelay = 5 * time.Second
	if err := cmd.Start(); err != nil {
		return nil, nil, &startError{err}
	}
	err = cmd.Wait()
	return out.buf.Bytes(), errOut.buf.Bytes(), err
}

// capped 는 상한을 넘는 출력을 버림.
type capped struct {
	buf bytes.Buffer
	max int
}

func (c *capped) Write(p []byte) (int, error) {
	c.buf.Write(p[:min(len(p), c.max-c.buf.Len())])
	return len(p), nil
}

type message struct {
	Type             string          `json:"type"`
	IsError          bool            `json:"is_error"`
	APIErrorStatus   *int            `json:"api_error_status"`
	Result           string          `json:"result"`
	StructuredOutput json.RawMessage `json:"structured_output"`
	Usage            struct {
		InputTokens         int `json:"input_tokens"`
		CacheCreationTokens int `json:"cache_creation_input_tokens"`
		CacheReadTokens     int `json:"cache_read_input_tokens"`
		OutputTokens        int `json:"output_tokens"`
	} `json:"usage"`
}

// parseOutput 은 결과 객체 하나와 메시지 배열을 모두 허용. 사용자 설정의 verbose 가 켜져 있으면 배열.
func parseOutput(stdout []byte) (message, bool) {
	var messages []message
	if err := json.Unmarshal(stdout, &messages); err != nil {
		var single message
		if err := json.Unmarshal(stdout, &single); err != nil {
			return message{}, false
		}
		messages = []message{single}
	}
	for i := len(messages) - 1; i >= 0; i-- {
		if messages[i].Type == "result" {
			return messages[i], true
		}
	}
	return message{}, false
}

// classify 의 needsAuthCheck 는 상태 코드 없는 오류라 로그인 확인이 필요하다는 표시.
// subtype 은 오류에서도 "success" 라 판정에 쓰지 않음.
func classify(stdout, stderr []byte, wantSchema bool) (result llm.Result, needsAuthCheck bool) {
	m, ok := parseOutput(stdout)
	if !ok {
		if bytes.Contains(stderr, []byte("--json-schema is not a valid JSON Schema")) {
			return llm.Result{Verdict: llm.TaskFailed, Reason: "json_schema 가 올바른 JSON Schema 가 아님"}, false
		}
		return llm.Result{Verdict: llm.Transient, Reason: "claude 출력 해석 불가"}, true
	}
	result = llm.Result{
		InputTokens:  m.Usage.InputTokens + m.Usage.CacheCreationTokens + m.Usage.CacheReadTokens,
		OutputTokens: m.Usage.OutputTokens,
	}
	if !m.IsError {
		if wantSchema && (len(m.StructuredOutput) == 0 || string(m.StructuredOutput) == "null") {
			result.Verdict, result.Reason = llm.Transient, "structured_output 없음"
			return result, false
		}
		result.Verdict, result.Output, result.StructuredOutput = llm.Succeeded, m.Result, m.StructuredOutput
		return result, false
	}
	result.Reason = m.Result
	if m.APIErrorStatus == nil {
		result.Verdict = llm.Transient
		return result, true
	}
	switch *m.APIErrorStatus {
	case 400, 404, 413:
		result.Verdict = llm.TaskFailed
	case 401:
		result.Verdict, result.Reason = llm.LoggedOut, "로그인 필요: API 가 401 응답"
	case 429:
		result.Verdict = llm.RateLimited
	default:
		result.Verdict = llm.Transient
	}
	return result, false
}
