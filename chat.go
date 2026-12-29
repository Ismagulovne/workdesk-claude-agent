package main

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

// claudeBin — путь к CLI Claude Code; в тестах подменяется.
var claudeBin = "claude"

// chatSession — режим chat: на каждое сообщение запускается `claude -p` с --resume (docs/CLAUDE_RELAY.md).
type chatSession struct {
	sid        string
	cwd        string
	permission string
	send       func(map[string]any)

	mu        sync.Mutex
	sessionID string
	allowed   map[string]bool
	asks      map[string]string // id запроса разрешения -> инструмент
	cancel    context.CancelFunc
	running   bool
	queue     []string
	closed    bool
	loops     sync.WaitGroup
}

// stopGrace — сколько ждать, пока claude сам завершится и остановит свои команды.
const stopGrace = 3 * time.Second

func newChatSession(sid, cwd, permission, resume string, send func(map[string]any)) *chatSession {
	return &chatSession{sid: sid, cwd: cwd, permission: permission, sessionID: resume, send: send,
		allowed: map[string]bool{}, asks: map[string]string{}}
}

// args не содержит текст сообщения: он идет в stdin, иначе «- исправь» или «--version» claude принял бы за параметр.
func (s *chatSession) args() []string {
	a := []string{"-p", "--output-format", "stream-json", "--verbose", "--permission-mode", s.permission}
	if s.sessionID != "" {
		a = append(a, "--resume", s.sessionID)
	}
	a = append(a, mcpConfigArgs()...)
	if len(s.allowed) > 0 {
		tools := make([]string, 0, len(s.allowed))
		for t := range s.allowed {
			tools = append(tools, t)
		}
		sort.Strings(tools)
		a = append(a, "--allowedTools", strings.Join(tools, ","))
	}
	return a
}

// Input ставит сообщение в очередь: одновременно идет один запуск claude на сеанс.
func (s *chatSession) Input(text string) {
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		return
	}
	if s.running {
		s.queue = append(s.queue, text)
		s.mu.Unlock()
		return
	}
	s.running = true
	s.loops.Add(1)
	s.mu.Unlock()
	go s.loop(text)
}

func (s *chatSession) loop(text string) {
	defer s.loops.Done()
	for {
		s.runOnce(text)
		s.mu.Lock()
		if len(s.queue) == 0 {
			s.running = false
			s.mu.Unlock()
			return
		}
		text = s.queue[0]
		s.queue = s.queue[1:]
		s.mu.Unlock()
	}
}

func (s *chatSession) runOnce(text string) {
	ctx, cancel := context.WithCancel(context.Background())
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		cancel()
		return
	}
	args := s.args()
	s.cancel = cancel
	s.mu.Unlock()
	defer cancel()

	cmd := exec.Command(claudeBin, args...)
	cmd.Dir = s.cwd
	cmd.WaitDelay = stopGrace // фоновая команда, держащая stderr, не должна подвесить Wait
	hideWindow(cmd)
	ownGroup(cmd)
	cmd.Stdin = strings.NewReader(text)
	stdout, pw, err := os.Pipe()
	if err != nil {
		s.fail(err)
		return
	}
	cmd.Stdout = pw
	var stderr strings.Builder
	cmd.Stderr = &limitWriter{w: &stderr, n: 8 << 10}
	err = cmd.Start()
	pw.Close()
	if err != nil {
		stdout.Close()
		s.fail(fmt.Errorf("не удалось запустить Claude Code (%s): %w", claudeBin, err))
		return
	}
	var waitErr error
	var reading atomic.Bool
	exited, readAll, stopped := make(chan struct{}), make(chan struct{}), make(chan struct{})
	go func() {
		waitErr = cmd.Wait()
		close(exited)
	}()
	go func() {
		defer close(stopped)
		select {
		case <-ctx.Done():
			stopTree(cmd.Process, stopGrace)
		case <-exited:
			// Ждем конца вывода. Срок идет, только пока читать нечего: если медленно уходит на сервер
			// уже прочитанное, закрывать рано, иначе пропадет последний ответ.
			const tick = 50 * time.Millisecond
			for idle := time.Duration(0); idle < stopGrace; idle += tick {
				select {
				case <-readAll:
					idle = stopGrace
				case <-ctx.Done():
					stopTree(cmd.Process, stopGrace)
					idle = stopGrace
				case <-time.After(tick):
					if !reading.Load() {
						idle = 0
					}
				}
			}
		}
		_ = stdout.Close() // вывод мог остаться открытым у фоновой команды, запущенной claude
	}()
	r := bufio.NewReaderSize(stdout, 64<<10)
	for {
		reading.Store(true)
		line, err := readLine(r, maxEvent)
		reading.Store(false)
		if err != nil {
			break
		}
		var ev map[string]any
		if json.Unmarshal(line, &ev) != nil {
			continue
		}
		s.send(map[string]any{"t": "event", "sid": s.sid, "event": ev})
		s.observe(ev)
	}
	close(readAll)
	<-exited
	<-stopped
	err = waitErr
	if errors.Is(err, exec.ErrWaitDelay) {
		err = nil
	}
	if ctx.Err() != nil {
		s.send(map[string]any{"t": "event", "sid": s.sid, "event": map[string]any{"type": "workdesk", "subtype": "interrupted"}})
		return
	}
	if err != nil {
		msg := strings.TrimSpace(stderr.String())
		if msg == "" {
			msg = err.Error()
		}
		s.fail(fmt.Errorf("Claude Code завершился с ошибкой: %s", msg))
	}
}

// maxEvent — предел одной строки вывода claude.
const maxEvent = 8 << 20

// readLine читает строку; слишком длинную пропускает целиком (пустой ответ), чтобы claude не встал на записи.
func readLine(r *bufio.Reader, limit int) ([]byte, error) {
	var line []byte
	skip := false
	for {
		part, more, err := r.ReadLine()
		if err != nil {
			return nil, err
		}
		if skip = skip || len(line)+len(part) > limit; skip {
			line = nil
		} else {
			line = append(line, part...)
		}
		if !more {
			return line, nil
		}
	}
}

// observe запоминает session_id и превращает отказы в разрешениях в запросы на телефон.
func (s *chatSession) observe(ev map[string]any) {
	if id, ok := ev["session_id"].(string); ok && id != "" {
		s.mu.Lock()
		s.sessionID = id
		s.mu.Unlock()
	}
	if ev["type"] != "result" {
		return
	}
	denials, _ := ev["permission_denials"].([]any)
	for _, d := range denials {
		m, _ := d.(map[string]any)
		tool, _ := m["tool_name"].(string)
		id, _ := m["tool_use_id"].(string)
		if tool == "" || id == "" {
			continue
		}
		s.mu.Lock()
		s.asks[id] = tool
		s.mu.Unlock()
		s.send(map[string]any{"t": "ask", "sid": s.sid, "id": id, "tool": tool, "input": m["tool_input"],
			"reason": "Claude Code запросил действие, которое не разрешено в этом сеансе"})
	}
}

// Answer: при разрешении инструмент добавляется в --allowedTools и Claude продолжает работу.
func (s *chatSession) Answer(id string, allow bool) {
	s.mu.Lock()
	tool, ok := s.asks[id]
	delete(s.asks, id)
	if ok && allow {
		s.allowed[tool] = true
	}
	s.mu.Unlock()
	if !ok {
		return
	}
	if allow {
		s.Input(fmt.Sprintf("Пользователь разрешил инструмент %s. Продолжай задачу.", tool))
	} else {
		s.Input(fmt.Sprintf("Пользователь запретил инструмент %s. Не используй его; предложи другой способ или остановись.", tool))
	}
}

func (s *chatSession) Interrupt() {
	s.mu.Lock()
	s.queue = nil
	if s.cancel != nil {
		s.cancel()
	}
	s.mu.Unlock()
}

// Close останавливает claude и ждет, пока он и его команды завершатся.
func (s *chatSession) Close() {
	s.mu.Lock()
	s.closed = true
	s.mu.Unlock()
	s.Interrupt()
	s.loops.Wait()
}

func (s *chatSession) fail(err error) {
	s.send(map[string]any{"t": "event", "sid": s.sid, "event": map[string]any{"type": "workdesk", "subtype": "error", "message": err.Error()}})
}

type limitWriter struct {
	w interface{ Write([]byte) (int, error) }
	n int
}

func (l *limitWriter) Write(p []byte) (int, error) {
	if l.n <= 0 {
		return len(p), nil
	}
	q := p
	if len(q) > l.n {
		q = q[:l.n]
	}
	l.n -= len(q)
	_, err := l.w.Write(q)
	return len(p), err
}
