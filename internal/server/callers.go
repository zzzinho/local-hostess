package server

import (
	"errors"
	"fmt"
	"regexp"
	"strings"
	"unicode"

	"github.com/zzzinho/squidward/internal/api"
)

// Caller 는 호출 프로그램 하나의 이름과 토큰.
type Caller struct {
	Name  api.Caller
	Token string
}

// 이름은 로그, 화면, 세션의 안내에 그대로 표시.
var callerName = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]{0,31}$`)

// ParseCallers 는 "이름=토큰,이름=토큰" 형식의 해석. 토큰의 "=" 는 값의 일부.
// 잘못 적은 토큰이 이름 자리에 올 수 있으므로 오류에는 입력 대신 항목의 순번만 표시.
func ParseCallers(spec string) ([]Caller, error) {
	if strings.TrimSpace(spec) == "" {
		return nil, errors.New("호출자 없음. 형식: 이름=토큰,이름=토큰")
	}
	var callers []Caller
	names, tokens := map[api.Caller]int{}, map[string]int{}
	for i, item := range strings.Split(spec, ",") {
		n := i + 1
		name, token, found := strings.Cut(item, "=")
		name, token = strings.TrimSpace(name), strings.TrimSpace(token)
		switch {
		case !found:
			return nil, fmt.Errorf("%d번째 항목: \"=\" 없음. 형식: 이름=토큰,이름=토큰", n)
		case !callerName.MatchString(name):
			return nil, fmt.Errorf("%d번째 항목: 이름은 영문, 숫자로 시작하는 32자 이하의 영문, 숫자, \".\", \"_\", \"-\"", n)
		case token == "":
			return nil, fmt.Errorf("%d번째 항목: 토큰 없음", n)
		case strings.ContainsFunc(token, func(r rune) bool { return unicode.IsSpace(r) || unicode.IsControl(r) }):
			return nil, fmt.Errorf("%d번째 항목: 토큰에 공백이나 제어 문자", n)
		case names[api.Caller(name)] != 0:
			return nil, fmt.Errorf("%d번째와 %d번째 항목의 이름 중복", names[api.Caller(name)], n)
		case tokens[token] != 0:
			return nil, fmt.Errorf("%d번째와 %d번째 항목의 토큰 중복. 호출자마다 다른 토큰 필요", tokens[token], n)
		}
		names[api.Caller(name)], tokens[token] = n, n
		callers = append(callers, Caller{Name: api.Caller(name), Token: token})
	}
	return callers, nil
}
