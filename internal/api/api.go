// Package api 는 서버와 워커가 공유하는 요청·응답 타입.
package api

import "encoding/json"

type JobRequest struct {
	Model      string          `json:"model"`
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
	LeaseToken string     `json:"lease_token"`
	Request    JobRequest `json:"request"`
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
}

type Finish struct {
	LeaseToken string  `json:"lease_token"`
	Outcome    Outcome `json:"outcome"`
}
