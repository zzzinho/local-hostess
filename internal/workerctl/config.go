package workerctl

import (
	"cmp"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
)

const (
	serverEnv     = "SQUIDWARD_SERVER"
	tokenEnv      = "SQUIDWARD_WORKER_TOKEN"
	nameEnv       = "SQUIDWARD_WORKER_NAME"
	defaultServer = "http://127.0.0.1:8080"
)

type Config struct {
	Server string `json:"server"`
	Token  string `json:"token"`
	Name   string `json:"name"`
	// Revision 은 저장 내용이 바뀔 때마다 새 값. 실행 중인 워커의 설정이 옛것인지 판단용.
	Revision string `json:"revision"`
}

// loadConfig 는 저장된 설정. 파일이 없으면 빈 값.
func loadConfig(p Paths) (Config, error) {
	var c Config
	b, err := os.ReadFile(p.Config())
	if errors.Is(err, fs.ErrNotExist) {
		return c, nil
	}
	if err != nil {
		return c, err
	}
	if err := json.Unmarshal(b, &c); err != nil {
		// 해석 오류의 본문에 토큰이 섞일 수 있어 감싸지 않음.
		return Config{}, fmt.Errorf("설정 파일 해석 불가: %s", p.Config())
	}
	return c, nil
}

// withEnv 는 환경 변수가 있는 항목을 파일보다 우선.
func (c Config) withEnv(getenv func(string) string) Config {
	c.Server = cmp.Or(getenv(serverEnv), c.Server)
	c.Token = cmp.Or(getenv(tokenEnv), c.Token)
	c.Name = cmp.Or(getenv(nameEnv), c.Name)
	return c
}

func saveConfig(p Paths, c Config) error {
	old, err := loadConfig(p)
	c.Revision = old.Revision
	if err != nil || c != old || c.Revision == "" {
		c.Revision = rand.Text()
	}
	b, err := json.MarshalIndent(c, "", "  ")
	if err != nil {
		return err
	}
	return writeFile(p.Config(), append(b, '\n'))
}
