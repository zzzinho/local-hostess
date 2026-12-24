package workerctl

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/url"
	"strings"
	"time"
)

var errTokenRejected = errors.New("서버가 워커 토큰을 거절")

// parseServer 의 오류에는 입력값을 담지 않음. 토큰을 잘못 넣은 경우의 노출 방지.
func parseServer(raw string) (string, error) {
	raw = strings.TrimRight(strings.TrimSpace(raw), "/")
	u, err := url.Parse(raw)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" || u.User != nil || u.RawQuery != "" || u.Fragment != "" {
		return "", errors.New("서버 주소 형식 오류. 예: https://squidward.example.com")
	}
	return raw, nil
}

// plaintextWarning 은 loopback 이 아닌 평문 주소의 경고. 해당 없으면 빈 값.
func plaintextWarning(server string) string {
	u, err := url.Parse(server)
	if err != nil || u.Scheme != "http" {
		return ""
	}
	host := u.Hostname()
	if ip := net.ParseIP(host); host == "localhost" || (ip != nil && ip.IsLoopback()) {
		return ""
	}
	return "경고: 평문 http 주소. 토큰, 프롬프트, 결과가 네트워크에 그대로 노출됨. https 권장"
}

// Ping 은 작업을 가져오지 않고 접속과 워커 토큰을 확인.
func Ping(ctx context.Context, server, token string) error {
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, server+"/v1/worker/ping", nil)
	if err != nil {
		return err
	}
	req.Header.Set("Authorization", "Bearer "+token)
	// 워커의 POST 는 redirect 를 따라가면 GET 이 되므로 여기서도 따라가지 않음.
	client := http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	resp, err := client.Do(req)
	if err != nil {
		return fmt.Errorf("서버 접속 불가: %w", err)
	}
	resp.Body.Close()
	switch resp.StatusCode {
	case http.StatusNoContent:
		return nil
	case http.StatusUnauthorized:
		return errTokenRejected
	case http.StatusNotFound:
		return errors.New("서버에 확인 API 없음. 주소 확인 또는 서버 업그레이드 필요")
	}
	return fmt.Errorf("서버의 예상 밖 응답: %s. 주소 확인 필요", resp.Status)
}
