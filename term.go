package main

import (
	"encoding/base64"
	"os"
	"sync"

	"github.com/aymanbagabas/go-pty"
)

// termSession — режим term: интерактивный Claude Code в псевдотерминале (ConPTY на Windows, pty на Linux/macOS).
type termSession struct {
	sid  string
	p    pty.Pty
	cmd  *pty.Cmd
	tree *procTree
	once sync.Once
	in   chan []byte
	quit chan struct{} // сеанс закрывают: писать больше некому
	done chan struct{} // claude завершился сам или остановлен
}

func startTerm(sid, cwd string, cols, rows int, send func(map[string]any)) (*termSession, error) {
	p, err := pty.New()
	if err != nil {
		return nil, err
	}
	if err := p.Resize(cols, rows); err != nil {
		p.Close()
		return nil, err
	}
	cmd := p.Command(claudeBin, mcpConfigArgs()...)
	cmd.Dir = cwd
	tree := newTree()
	cmd.SysProcAttr = tree.attr()
	cmd.Env = tree.env(append(os.Environ(), "TERM=xterm-256color", "COLORTERM=truecolor"))
	if err := cmd.Start(); err != nil {
		p.Close()
		return nil, err
	}
	if err := tree.started(cmd.Process); err != nil {
		_ = cmd.Wait()
		p.Close()
		return nil, err
	}
	t := &termSession{sid: sid, p: p, cmd: cmd, tree: tree, done: make(chan struct{}),
		in: make(chan []byte, 256), quit: make(chan struct{})}
	go func() {
		for {
			select {
			case b := <-t.in:
				if _, err := p.Write(b); err != nil {
					return
				}
			case <-t.quit:
				return
			}
		}
	}()
	go func() {
		buf := make([]byte, 32<<10)
		for {
			n, err := p.Read(buf)
			if n > 0 {
				send(map[string]any{"t": "out", "sid": sid, "data": base64.StdEncoding.EncodeToString(buf[:n])})
			}
			if err != nil {
				break
			}
		}
	}()
	go func() {
		code := 0
		if err := cmd.Wait(); err != nil {
			code = 1
			if cmd.ProcessState != nil {
				code = cmd.ProcessState.ExitCode()
			}
		}
		close(t.done)
		t.Close()
		send(map[string]any{"t": "exit", "sid": sid, "code": code})
	}()
	return t, nil
}

// In не ждет: программа, которая не читает ввод, иначе остановила бы прием команд сервера и завершение агента.
// Если она не разобрала уже 256 сообщений, новые отбрасываются.
func (t *termSession) In(b64 string) {
	b, err := base64.StdEncoding.DecodeString(b64)
	if err != nil || len(b) == 0 {
		return
	}
	select {
	case t.in <- b:
	default:
	}
}

func (t *termSession) Resize(cols, rows int) { _ = t.p.Resize(cols, rows) }

func (t *termSession) Close() {
	t.once.Do(func() {
		close(t.quit)
		t.tree.stop(stopGrace) // и фоновые команды, если claude вышел сам
		_ = t.p.Close()
	})
}
