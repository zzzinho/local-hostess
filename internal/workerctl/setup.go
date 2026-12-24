package workerctl

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"strings"
	"unicode"

	"golang.org/x/term"
)

// setup 은 접속과 토큰을 확인한 설정만 저장. 빈 입력은 기본값.
func (c *CLI) setup(ctx context.Context, server, name string) error {
	saved, err := loadConfig(c.Paths)
	if err != nil {
		c.say("%v. 새로 작성", err)
	}
	def := saved.withEnv(c.Getenv)
	def.Server = cmp.Or(def.Server, defaultServer)
	if def.Name == "" {
		if def.Name, err = os.Hostname(); err != nil {
			def.Name = "worker"
		}
	}

	next := Config{Server: server, Name: name}
	if next.Server == "" {
		if next.Server, err = c.ask(ctx, fmt.Sprintf("서버 주소 [%s]: ", def.Server), false); err != nil {
			return err
		}
		next.Server = cmp.Or(next.Server, def.Server)
	}
	if next.Server, err = parseServer(next.Server); err != nil {
		return err
	}
	if warning := plaintextWarning(next.Server); warning != "" {
		c.say("%s", warning)
	}

	label := "워커 토큰: "
	switch {
	case c.Getenv(tokenEnv) != "":
		label = "워커 토큰 [환경 변수]: "
	case def.Token != "":
		label = "워커 토큰 [저장됨]: "
	}
	if next.Token, err = c.ask(ctx, label, true); err != nil {
		return err
	}
	next.Token = cmp.Or(next.Token, def.Token)
	if next.Token == "" {
		return errors.New("워커 토큰 필요. 서버의 SQUIDWARD_WORKER_TOKEN 값")
	}
	if strings.ContainsFunc(next.Token, unicode.IsControl) {
		return errors.New("워커 토큰에 제어 문자 포함")
	}

	if next.Name == "" {
		if next.Name, err = c.ask(ctx, fmt.Sprintf("워커 이름 [%s]: ", def.Name), false); err != nil {
			return err
		}
		next.Name = cmp.Or(next.Name, def.Name)
	}

	if err := c.Ping(ctx, next.Server, next.Token); err != nil {
		return fmt.Errorf("저장하지 않음. %w", err)
	}
	if err := saveConfig(c.Paths, next); err != nil {
		return err
	}
	c.say("접속과 토큰 확인. 저장: %s", c.Paths.Config())
	if c.Service != nil {
		c.say("다음: squidward worker start")
	} else {
		c.say("다음: squidward worker run")
	}
	return nil
}

// ask 는 한 줄 입력. 뒤의 질문이 쓸 stdin 을 남기도록 한 바이트씩 읽음.
func (c *CLI) ask(ctx context.Context, label string, secret bool) (string, error) {
	fmt.Fprint(c.Out, label)
	if !c.interactive() {
		line, err := readLine(c.In)
		c.say("")
		return line, err
	}
	fd := int(c.In.Fd())
	state, err := term.GetState(fd)
	if err != nil {
		return "", err
	}
	type answer struct {
		line string
		err  error
	}
	done := make(chan answer, 1)
	go func() {
		if !secret {
			line, err := readLine(c.In)
			done <- answer{line, err}
			return
		}
		b, err := term.ReadPassword(fd)
		done <- answer{strings.TrimSpace(string(b)), err}
	}()
	select {
	case a := <-done:
		if secret {
			c.say("")
		}
		return a.line, a.err
	case <-ctx.Done():
		// Ctrl-C 뒤 터미널의 echo 가 꺼진 채 남지 않도록 복원.
		term.Restore(fd, state)
		c.say("")
		return "", ctx.Err()
	}
}

func readLine(r io.Reader) (string, error) {
	var line []byte
	b := make([]byte, 1)
	for len(line) < 4096 {
		n, err := r.Read(b)
		if n == 1 && b[0] == '\n' {
			break
		}
		line = append(line, b[:n]...)
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return "", err
		}
	}
	return strings.TrimSpace(string(line)), nil
}
