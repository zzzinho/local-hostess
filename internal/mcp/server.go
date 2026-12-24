// Package mcp 는 session 작업을 Claude Code 세션에 연결하는 stdio MCP 서버.
// 필요한 만큼의 JSON-RPC 만 구현. Out 에는 프로토콜 메시지만 쓰고, 로그에는 프롬프트, 결과, 토큰이 없음.
package mcp

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/zzzinho/squidward/internal/worker"
)

const (
	clientName = "claude-code"
	// 이보다 낮거나 다른 클라이언트는 finish_job 의 승인 표시를 무시해 승인 없이 전송할 수 있음.
	minClientVersion = "2.1.246"

	codeParseError     = -32700
	codeMethodNotFound = -32601
	codeInvalidParams  = -32602
	codeNotInitialized = -32002
)

var protocolVersions = []string{"2025-11-25", "2025-06-18", "2025-03-26", "2024-11-05"}

type Config struct {
	In  io.Reader
	Out io.Writer
	// Connect 는 작업을 가져올 때마다 읽는 서버 주소와 워커 토큰. 오류 문구는 도구 결과에 그대로 표시.
	Connect func() (server, token string, err error)
	// MaxHold 를 넘겨 가진 작업은 반납.
	MaxHold   time.Duration
	Heartbeat time.Duration
	Log       *slog.Logger
}

type request struct {
	ID     json.RawMessage `json:"id"`
	Method string          `json:"method"`
	Params json.RawMessage `json:"params"`
}

type response struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id"`
	Result  any             `json:"result,omitempty"`
	Error   *rpcError       `json:"error,omitempty"`
}

type rpcError struct {
	Code    int    `json:"code"`
	Message string `json:"message"`
}

// Serve 는 In 이 닫히거나 ctx 가 끝날 때까지 요청을 처리하고, 가진 작업을 반납한 뒤 반환.
// 요청, 하트비트, 시간 상한을 고루틴 하나에서 처리해 가진 작업에 잠금이 없음.
func Serve(ctx context.Context, cfg Config) error {
	if cfg.MaxHold <= 0 || cfg.Heartbeat <= 0 {
		return errors.New("max hold and heartbeat must be positive")
	}
	s := &session{cfg: cfg}
	defer s.close(context.WithoutCancel(ctx))

	lines := make(chan []byte)
	go func() {
		defer close(lines)
		in := bufio.NewReader(cfg.In)
		for {
			line, err := in.ReadBytes('\n')
			if len(bytes.TrimSpace(line)) > 0 {
				select {
				case lines <- line:
				case <-ctx.Done():
					return
				}
			}
			if err != nil {
				return
			}
		}
	}()

	ticker := time.NewTicker(min(cfg.Heartbeat, cfg.MaxHold))
	defer ticker.Stop()
	out := json.NewEncoder(cfg.Out)
	initialized := false
	for {
		select {
		case <-ctx.Done():
			return nil
		case <-ticker.C:
			s.tick(ctx)
		case line, ok := <-lines:
			if !ok {
				return nil
			}
			res := s.handle(ctx, line, &initialized)
			if res == nil {
				continue
			}
			if err := out.Encode(res); err != nil {
				return fmt.Errorf("write response: %w", err)
			}
		}
	}
}

// handle 은 요청 하나의 응답. 응답이 필요 없는 메시지면 nil.
func (s *session) handle(ctx context.Context, line []byte, initialized *bool) *response {
	var req request
	if err := json.Unmarshal(line, &req); err != nil {
		return &response{JSONRPC: "2.0", ID: json.RawMessage("null"), Error: &rpcError{codeParseError, "parse error"}}
	}
	// 알림과 클라이언트의 응답은 무시.
	if len(req.ID) == 0 || req.Method == "" {
		return nil
	}
	res := &response{JSONRPC: "2.0", ID: req.ID}
	fail := func(code int, message string) *response {
		res.Error = &rpcError{code, message}
		return res
	}
	switch req.Method {
	case "initialize":
		var p struct {
			ProtocolVersion string `json:"protocolVersion"`
			ClientInfo      struct {
				Name    string `json:"name"`
				Version string `json:"version"`
			} `json:"clientInfo"`
		}
		if err := json.Unmarshal(req.Params, &p); err != nil {
			return fail(codeInvalidParams, "invalid initialize params")
		}
		if err := checkClient(p.ClientInfo.Name, p.ClientInfo.Version); err != nil {
			*initialized = false
			s.cfg.Log.Warn("client rejected", "reason", err)
			return fail(codeInvalidParams, err.Error())
		}
		*initialized = true
		version := p.ProtocolVersion
		if !slices.Contains(protocolVersions, version) {
			version = protocolVersions[0]
		}
		res.Result = map[string]any{
			"protocolVersion": version,
			"capabilities":    map[string]any{"tools": map[string]any{}},
			"serverInfo":      map[string]any{"name": "squidward", "version": worker.Version()},
		}
	case "ping":
		res.Result = struct{}{}
	case "tools/list", "tools/call":
		if !*initialized {
			return fail(codeNotInitialized, "initialize 필요. Claude Code "+minClientVersion+" 이상만 지원")
		}
		if req.Method == "tools/list" {
			res.Result = map[string]any{"tools": tools}
			break
		}
		var p struct {
			Name      string          `json:"name"`
			Arguments json.RawMessage `json:"arguments"`
		}
		if err := json.Unmarshal(req.Params, &p); err != nil || !slices.ContainsFunc(tools, func(t tool) bool { return t.Name == p.Name }) {
			return fail(codeInvalidParams, "unknown tool")
		}
		text, err := s.call(ctx, p.Name, p.Arguments)
		if err != nil {
			text = err.Error()
		}
		res.Result = map[string]any{
			"content": []any{map[string]any{"type": "text", "text": text}},
			"isError": err != nil,
		}
	default:
		return fail(codeMethodNotFound, "method not found")
	}
	return res
}

func checkClient(name, version string) error {
	if name != clientName {
		return fmt.Errorf("squidward mcp 는 Claude Code %s 이상 전용. 연결한 클라이언트: %q. 다른 클라이언트는 전송 승인 없이 결과를 보낼 수 있어 거절", minClientVersion, name)
	}
	got, ok := parseVersion(version)
	want, _ := parseVersion(minClientVersion)
	if !ok || slices.Compare(got, want) < 0 {
		return fmt.Errorf("Claude Code %s 이상 필요. 연결한 버전: %q. 낮은 버전은 전송 승인 없이 결과를 보낼 수 있어 거절", minClientVersion, version)
	}
	return nil
}

// parseVersion 은 "2.1.358" 형식. "-" 뒤의 접미사는 무시.
func parseVersion(v string) ([]int, bool) {
	core, _, _ := strings.Cut(v, "-")
	parts := strings.Split(core, ".")
	if len(parts) != 3 {
		return nil, false
	}
	numbers := make([]int, 3)
	for i, p := range parts {
		n, err := strconv.Atoi(p)
		if err != nil {
			return nil, false
		}
		numbers[i] = n
	}
	return numbers, true
}
