// Package workerapi 는 워커 API 의 HTTP 클라이언트. 워커와 작업 세션이 공유.
package workerapi

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"

	"github.com/zzzinho/squidward/internal/api"
)

var (
	ErrUnauthorized = errors.New("서버가 워커 토큰을 거절")
	ErrLeaseLost    = errors.New("lease lost")
)

// POST 는 redirect 를 따라가면 GET 이 되어 보고가 사라진 채 성공으로 보임.
var client = &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}

type Client struct {
	// Server 는 끝의 "/" 가 없는 주소.
	Server string
	Token  string
	// WorkerID 가 비면 헤더 생략.
	WorkerID string
}

// Post 는 in 을 JSON 으로 보내고 200 응답이면 out 에 해석. 대기 상한은 ctx 의 몫.
func (c Client) Post(ctx context.Context, path string, in, out any) (int, error) {
	var body io.Reader
	if in != nil {
		b, err := json.Marshal(in)
		if err != nil {
			return 0, err
		}
		body = bytes.NewReader(b)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.Server+path, body)
	if err != nil {
		return 0, err
	}
	req.Header.Set("Authorization", "Bearer "+c.Token)
	if c.WorkerID != "" {
		req.Header.Set(api.WorkerHeader, c.WorkerID)
	}
	resp, err := client.Do(req)
	if err != nil {
		return 0, err
	}
	defer resp.Body.Close()
	switch {
	case resp.StatusCode == http.StatusUnauthorized:
		return resp.StatusCode, ErrUnauthorized
	case resp.StatusCode == http.StatusConflict:
		return resp.StatusCode, ErrLeaseLost
	case resp.StatusCode >= 300:
		return resp.StatusCode, fmt.Errorf("server responded %s", resp.Status)
	case out != nil && resp.StatusCode == http.StatusOK:
		return resp.StatusCode, json.NewDecoder(resp.Body).Decode(out)
	}
	return resp.StatusCode, nil
}
