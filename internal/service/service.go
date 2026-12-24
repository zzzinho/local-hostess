// Package service 는 워커를 백그라운드에서 실행하는 운영체제 서비스 관리자.
package service

import (
	"context"
	"errors"
)

// Spec 은 서비스 하나의 실행 정의. 비밀 값을 넣지 않음.
type Spec struct {
	Args []string
	Env  map[string]string
	// ErrorLog 는 표준 출력과 표준 오류를 받는 파일. panic 처럼 워커 로그에 남지 않는 출력용.
	ErrorLog string
}

type Info struct {
	// Loaded 는 서비스 관리자에 등록된 상태.
	Loaded bool
	// PID 는 실행 중인 프로세스. 0 은 없음.
	PID int
}

type Manager interface {
	Info(ctx context.Context) (Info, error)
	// Install 은 정의를 쓰고 등록해 실행. 다음 로그인에도 실행.
	Install(ctx context.Context, spec Spec) error
	// Uninstall 은 프로세스의 정상 종료를 기다린 뒤 등록과 정의를 삭제. 없으면 아무 일도 안 함.
	Uninstall(ctx context.Context) error
}

var errStillLoaded = errors.New("서비스가 제한 시간 안에 내려가지 않음")
