// Package server 는 호출자 API 와 워커 API. 작업 세션도 워커 API 를 사용.
package server

import (
	"bytes"
	"cmp"
	"context"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"strconv"
	"strings"
	"time"
	"unicode"

	"github.com/zzzinho/squidward/internal/api"
	"github.com/zzzinho/squidward/internal/store"
)

const (
	maxWait = 30 * time.Second
	// 요청 상한은 claude -p 의 stdin 상한(10MB)보다 작게.
	maxRequestBody = 4 << 20
	maxFinishBody  = 16 << 20
	maxStatusBody  = 16 << 10
	// json_schema 는 명령 인자로 전달되므로 별도 상한.
	maxSchema    = 64 << 10
	pollInterval = 200 * time.Millisecond
)

type Config struct {
	Callers     []Caller
	WorkerToken string
}

type server struct {
	store *store.Store
	log   *slog.Logger
}

func New(st *store.Store, cfg Config, log *slog.Logger) (http.Handler, error) {
	if len(cfg.Callers) == 0 || cfg.WorkerToken == "" {
		return nil, errors.New("at least one caller and a worker token are required")
	}
	for _, c := range cfg.Callers {
		if c.Token == cfg.WorkerToken {
			return nil, fmt.Errorf("호출자 %s 의 토큰이 워커 토큰과 같음", c.Name)
		}
	}
	s := &server{store: st, log: log}
	mux := http.NewServeMux()
	caller, worker := requireCaller(cfg.Callers), requireToken(cfg.WorkerToken)
	mux.Handle("POST /v1/jobs", caller(s.create))
	mux.Handle("GET /v1/jobs/{id}", caller(s.get))
	// seen 을 거치지 않아 워커 목록에 흔적이 없는 접속·토큰 확인용.
	mux.Handle("GET /v1/worker/ping", worker(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusNoContent)
	}))
	mux.Handle("POST /v1/worker/status", worker(s.status))
	mux.Handle("POST /v1/worker/claim", worker(s.seen(s.claim)))
	mux.Handle("POST /v1/worker/jobs/{id}/heartbeat", worker(s.seen(s.heartbeat)))
	mux.Handle("POST /v1/worker/jobs/{id}/finish", worker(s.seen(s.finish)))
	return mux, nil
}

func requireToken(token string) func(http.HandlerFunc) http.Handler {
	want := sha256.Sum256([]byte(token))
	return func(next http.HandlerFunc) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			given, ok := bearer(r)
			if !ok || subtle.ConstantTimeCompare(given[:], want[:]) != 1 {
				writeError(w, http.StatusUnauthorized, "unauthorized")
				return
			}
			next(w, r)
		})
	}
}

// requireCaller 는 토큰의 주인을 handler 에 전달. 모든 토큰과 비교해 걸린 시간에 위치가 드러나지 않음.
func requireCaller(callers []Caller) func(callerHandler) http.Handler {
	want := make([][sha256.Size]byte, len(callers))
	for i, c := range callers {
		want[i] = sha256.Sum256([]byte(c.Token))
	}
	return func(next callerHandler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			given, ok := bearer(r)
			found := -1
			for i := range want {
				found = subtle.ConstantTimeSelect(subtle.ConstantTimeCompare(given[:], want[i][:]), i, found)
			}
			if !ok || found < 0 {
				writeError(w, http.StatusUnauthorized, "unauthorized")
				return
			}
			next(w, r, callers[found].Name)
		})
	}
}

type callerHandler func(w http.ResponseWriter, r *http.Request, caller api.Caller)

// bearer 는 요청 토큰의 해시.
func bearer(r *http.Request) ([sha256.Size]byte, bool) {
	given, ok := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer ")
	return sha256.Sum256([]byte(given)), ok
}

// seen 은 워커 요청을 받을 때마다 마지막 접속 시각 갱신.
func (s *server) seen(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if id := r.Header.Get(api.WorkerHeader); id != "" {
			if err := s.store.Touch(r.Context(), id); err != nil {
				s.log.Warn("touch worker failed", "error", err)
			}
		}
		next(w, r)
	}
}

func (s *server) status(w http.ResponseWriter, r *http.Request) {
	var req api.WorkerStatus
	if !decode(w, r, maxStatusBody, &req) {
		return
	}
	switch req.State {
	case api.Idle, api.Busy, api.Resting, api.Stopped:
	default:
		writeError(w, http.StatusBadRequest, "unknown worker state")
		return
	}
	if req.ID == "" || len(req.ID) > 64 {
		writeError(w, http.StatusBadRequest, "worker id is required, at most 64 bytes")
		return
	}
	if err := s.store.ReportWorker(r.Context(), req); err != nil {
		s.fail(w, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func (s *server) create(w http.ResponseWriter, r *http.Request, caller api.Caller) {
	var req api.JobRequest
	if !decode(w, r, maxRequestBody, &req) {
		return
	}
	if string(req.JSONSchema) == "null" {
		req.JSONSchema = nil
	}
	key := r.Header.Get("Idempotency-Key")
	if msg := invalid(req, key); msg != "" {
		writeError(w, http.StatusBadRequest, msg)
		return
	}
	id, err := s.store.Create(r.Context(), caller, req, key)
	if err != nil {
		s.fail(w, err)
		return
	}
	s.log.Info("job accepted", "job", id, "caller", caller, "target", cmp.Or(req.Target, api.TargetWorker), "model", req.Model)
	writeJSON(w, http.StatusAccepted, api.Created{ID: id})
}

func invalid(req api.JobRequest, key string) string {
	switch req.Target {
	case "", api.TargetWorker:
		if req.Model == "" || len(req.Model) > 200 || strings.ContainsFunc(req.Model, unicode.IsControl) {
			return "model is required, at most 200 bytes, without control characters"
		}
	case api.TargetSession:
		if req.Model != "" || req.System != "" || len(req.JSONSchema) > 0 {
			return "target session accepts prompt only: model, system and json_schema cannot be honored by an already running session"
		}
	default:
		return "target must be worker or session"
	}
	switch {
	case strings.TrimSpace(req.Prompt) == "":
		return "prompt is required"
	case len(req.JSONSchema) > maxSchema:
		return "json_schema is too large"
	case len(req.JSONSchema) > 0 && !bytes.HasPrefix(bytes.TrimSpace(req.JSONSchema), []byte("{")):
		return "json_schema must be an object"
	case len(key) > 200:
		return "Idempotency-Key is too long"
	}
	return ""
}

func (s *server) get(w http.ResponseWriter, r *http.Request, caller api.Caller) {
	var job api.Job
	err := poll(r, func() (bool, error) {
		var err error
		job, err = s.store.Get(r.Context(), caller, r.PathValue("id"))
		return job.Status == api.Succeeded || job.Status == api.Failed, err
	})
	if err != nil {
		s.fail(w, err)
		return
	}
	writeJSON(w, http.StatusOK, job)
}

func (s *server) claim(w http.ResponseWriter, r *http.Request) {
	target := api.Target(cmp.Or(r.URL.Query().Get("target"), string(api.TargetWorker)))
	if target != api.TargetWorker && target != api.TargetSession {
		writeError(w, http.StatusBadRequest, "target must be worker or session")
		return
	}
	only := api.Caller(r.URL.Query().Get("caller"))
	var claim *api.Claim
	var state store.State
	err := poll(r, func() (bool, error) {
		// 끊긴 연결에는 작업을 배정하지 않음.
		if r.Context().Err() != nil {
			return true, nil
		}
		var err error
		claim, state, err = s.store.Claim(r.Context(), target, only, r.Header.Get(api.WorkerHeader))
		return claim != nil, err
	})
	if err != nil {
		s.fail(w, err)
		return
	}
	if claim == nil {
		var waiting []api.CallerBacklog
		if only != "" {
			if waiting, err = s.store.Waiting(r.Context(), target); err != nil {
				s.fail(w, err)
				return
			}
		}
		if len(waiting) == 0 {
			w.WriteHeader(http.StatusNoContent)
			return
		}
		writeJSON(w, http.StatusOK, api.ClaimMiss{Waiting: waiting})
		return
	}
	s.log.Info("job claimed", "job", claim.ID, "caller", state.Caller, "target", state.Target, "model", state.Model, "attempts", state.Attempts)
	writeJSON(w, http.StatusOK, claim)
}

func (s *server) heartbeat(w http.ResponseWriter, r *http.Request) {
	var req api.Heartbeat
	if !decode(w, r, maxRequestBody, &req) {
		return
	}
	if err := s.store.Heartbeat(r.Context(), r.PathValue("id"), req.LeaseToken); err != nil {
		s.fail(w, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func (s *server) finish(w http.ResponseWriter, r *http.Request) {
	var req api.Finish
	if !decode(w, r, maxFinishBody, &req) {
		return
	}
	switch req.Outcome.Kind {
	case api.Success, api.TaskError, api.TransientError, api.WorkerError:
	default:
		writeError(w, http.StatusBadRequest, "unknown outcome kind")
		return
	}
	id := r.PathValue("id")
	state, err := s.store.Finish(r.Context(), id, req.LeaseToken, req.Outcome)
	if err != nil {
		s.fail(w, err)
		return
	}
	s.log.Info("job finished", "job", id, "caller", state.Caller, "target", state.Target, "model", state.Model, "outcome", req.Outcome.Kind,
		"status", state.Status, "attempts", state.Attempts)
	w.WriteHeader(http.StatusNoContent)
}

// poll 은 done 이 참이 되거나 wait 초가 지날 때까지 check 반복.
func poll(r *http.Request, check func() (done bool, err error)) error {
	seconds, _ := strconv.Atoi(r.URL.Query().Get("wait"))
	wait := min(time.Duration(max(seconds, 0))*time.Second, maxWait)
	ctx, cancel := context.WithTimeout(r.Context(), wait)
	defer cancel()
	for {
		done, err := check()
		if done || err != nil {
			return err
		}
		select {
		case <-ctx.Done():
			return nil
		case <-time.After(pollInterval):
		}
	}
}

func (s *server) fail(w http.ResponseWriter, err error) {
	switch {
	case errors.Is(err, store.ErrNotFound):
		writeError(w, http.StatusNotFound, err.Error())
	case errors.Is(err, store.ErrKeyConflict), errors.Is(err, store.ErrLeaseLost):
		writeError(w, http.StatusConflict, err.Error())
	case errors.Is(err, context.Canceled):
		writeError(w, http.StatusServiceUnavailable, "request canceled")
	default:
		s.log.Error("request failed", "error", err)
		writeError(w, http.StatusInternalServerError, "internal error")
	}
}

// decode 는 모르는 필드를 거절. 지원하지 않는 옵션을 받고 무시하지 않기 위함.
func decode(w http.ResponseWriter, r *http.Request, limit int64, v any) bool {
	dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, limit))
	dec.DisallowUnknownFields()
	err := dec.Decode(v)
	if err == nil {
		if _, end := dec.Token(); end != io.EOF {
			err = errors.New("unexpected data after JSON body")
		}
	}
	if err == nil {
		return true
	}
	var tooLarge *http.MaxBytesError
	if errors.As(err, &tooLarge) {
		writeError(w, http.StatusRequestEntityTooLarge, "request body too large")
	} else {
		writeError(w, http.StatusBadRequest, "invalid JSON body: "+err.Error())
	}
	return false
}

func writeJSON(w http.ResponseWriter, code int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	json.NewEncoder(w).Encode(v)
}

func writeError(w http.ResponseWriter, code int, msg string) {
	writeJSON(w, code, map[string]string{"error": msg})
}
