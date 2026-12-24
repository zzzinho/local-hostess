// Package api 는 서버, 워커, 작업 세션이 공유하는 요청·응답 타입.
package api

import (
	"encoding/json"
	"time"
)

// Target 은 작업을 처리하는 곳. 서로의 작업은 가져가지 않음.
type Target string

const (
	TargetWorker Target = "worker"
	// TargetSession 은 사용자가 열어 둔 Claude Code 세션. Prompt 만 사용.
	TargetSession Target = "session"
)

// Caller 는 작업을 등록한 호출 프로그램의 이름. API 키를 발급할 때 정함.
type Caller string

type JobRequest struct {
	// 빈 Target 은 TargetWorker.
	Target     Target          `json:"target,omitempty"`
	Model      string          `json:"model,omitempty"`
	System     string          `json:"system,omitempty"`
	Prompt     string          `json:"prompt"`
	JSONSchema json.RawMessage `json:"json_schema,omitempty"`
}

type Created struct {
	ID string `json:"id"`
}

type Status string

const (
	Queued    Status = "queued"
	Running   Status = "running"
	Succeeded Status = "succeeded"
	Failed    Status = "failed"
)

type Job struct {
	Status           Status          `json:"status"`
	Result           *string         `json:"result,omitempty"`
	StructuredOutput json.RawMessage `json:"structured_output,omitempty"`
	Reason           string          `json:"reason,omitempty"`
}

type Claim struct {
	ID         string     `json:"id"`
	Caller     Caller     `json:"caller"`
	LeaseToken string     `json:"lease_token"`
	Request    JobRequest `json:"request"`
}

// CallerBacklog 는 호출자 하나의 대기 작업 수.
type CallerBacklog struct {
	Caller Caller `json:"caller"`
	Count  int    `json:"count"`
}

// ClaimMiss 는 호출자를 지정한 claim 에 그 호출자의 작업이 없고 다른 대기 작업은 있을 때의 200 응답.
type ClaimMiss struct {
	Waiting []CallerBacklog `json:"waiting"`
}

type Heartbeat struct {
	LeaseToken string `json:"lease_token"`
}

type OutcomeKind string

const (
	Success OutcomeKind = "success"
	// TaskError 는 재시도 없이 failed.
	TaskError OutcomeKind = "task_error"
	// TransientError 는 시도를 차감하고 queued.
	TransientError OutcomeKind = "transient_error"
	// WorkerError 는 시도 차감 없이 queued.
	WorkerError OutcomeKind = "worker_error"
)

// Outcome 의 Result 와 StructuredOutput 은 Success 전용, Reason 은 나머지 전용.
type Outcome struct {
	Kind             OutcomeKind     `json:"kind"`
	Result           string          `json:"result,omitempty"`
	StructuredOutput json.RawMessage `json:"structured_output,omitempty"`
	Reason           string          `json:"reason,omitempty"`
	InputTokens      int             `json:"input_tokens,omitempty"`
	OutputTokens     int             `json:"output_tokens,omitempty"`
}

// WorkerHeader 는 워커 API 요청에 워커 ID 를 싣는 헤더.
const WorkerHeader = "Squidward-Worker"

type WorkerState string

const (
	Idle    WorkerState = "idle"
	Busy    WorkerState = "running"
	Resting WorkerState = "resting"
	Stopped WorkerState = "stopped"
)

// WorkerStatus 는 워커의 자기 보고. 빈 LoginExpiresAt 은 알 수 없음.
type WorkerStatus struct {
	ID             string      `json:"id"`
	Name           string      `json:"name"`
	Version        string      `json:"version"`
	RunnerVersion  string      `json:"runner_version,omitempty"`
	LoginExpiresAt *time.Time  `json:"login_expires_at,omitempty"`
	State          WorkerState `json:"state"`
	// Until 은 Resting 이 끝나는 시각.
	Until  *time.Time `json:"until,omitempty"`
	Reason string     `json:"reason,omitempty"`
}

type Finish struct {
	LeaseToken string  `json:"lease_token"`
	Outcome    Outcome `json:"outcome"`
}
