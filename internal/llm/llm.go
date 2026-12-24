// Package llm 은 교체 가능한 LLM 실행부의 경계. 실행부 고유의 오류 형식은 Verdict 로 변환.
package llm

import (
	"context"
	"encoding/json"
	"time"

	"github.com/zzzinho/local-hostess/internal/api"
)

type Verdict string

const (
	Succeeded Verdict = "succeeded"
	// TaskFailed 는 같은 요청을 다시 보내도 실패.
	TaskFailed Verdict = "task_failed"
	Transient  Verdict = "transient"
	// LoggedOut 과 Unavailable 은 어떤 작업도 처리할 수 없는 상태.
	LoggedOut   Verdict = "logged_out"
	Unavailable Verdict = "unavailable"
	RateLimited Verdict = "rate_limited"
)

type Result struct {
	Verdict          Verdict
	Output           string
	StructuredOutput json.RawMessage
	Reason           string
	InputTokens      int
	OutputTokens     int
}

// Info 의 빈 값은 알 수 없음.
type Info struct {
	Version        string
	LoginExpiresAt time.Time
}

// Runner 의 Run 은 ctx 가 끝나면 실행을 중단하고 반환.
type Runner interface {
	Run(ctx context.Context, req api.JobRequest) Result
	Describe(ctx context.Context) Info
}
