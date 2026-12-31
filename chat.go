package main

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"strconv"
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
	asks      map[string]chan bool // запросы разрешения, которые ждут ответа телефона
	cancel    context.CancelFunc
	left      []*procTree // claude вышел, а его фоновые команды ещё работают: завершаются вместе с сеансом
	running   bool
	queue     []string
	closed    bool
	loops     sync.WaitGroup
}

// stopGrace — сколько ждать, пока claude сам завершится и остановит свои команды.
const stopGrace = 3 * time.Second

func newChatSession(sid, cwd, permission, resume string, send func(map[string]any)) *chatSession {
	return &chatSession{sid: sid, cwd: cwd, permission: safePermission(permission), sessionID: safeResume(resume), send: send,
		asks: map[string]chan bool{}}
}

// args не содержит текст сообщения: он идет в stdin, иначе «- исправь» или «--version» claude принял бы за параметр.
func (s *chatSession) args(self, sock string) []string {
	a := []string{"-p", "--output-format", "stream-json", "--verbose", "--permission-mode", s.permission}
	if s.sessionID != "" {
		a = append(a, "--resume", s.sessionID)
	}
	servers := map[string]any{permServer: map[string]any{"type": "stdio", "command": self, "args": []string{permServerCmd, sock}}}
	if workdeskBin != "" {
		servers["workdesk"] = workdeskServer()
	}
	b, _ := json.Marshal(map[string]any{"mcpServers": servers})
	// Настройки проекта не берем: его hooks, .mcp.json и правила allow выполнили бы команды без вопроса на телефоне.
	// AskUserQuestion выключен: выбрать вариант на телефоне нельзя, а без него Claude спрашивает обычным текстом
	return append(a, "--mcp-config", string(b), "--permission-prompt-tool", permTool,
		"--disallowedTools", "AskUserQuestion", "--setting-sources", "user", "--settings", askSettings)
}

// askSettings: удаление файлов и команды git подтверждает человек, в любом режиме сеанса.
// Автоматическая проверка Claude Code вместо человека не решает.
const askSettings = `{"permissions":{"ask":["Bash(rm:*)","Bash(rmdir:*)","Bash(git:*)","PowerShell(Remove-Item:*)","PowerShell(git:*)"],"disableAutoMode":"disable"},"useAutoModeDuringPlan":false}`

// gitEnv дополняет настройки git для команд Claude, не теряя заданных пользователем.
func gitEnv(env []string) []string {
	n := 0
	for _, kv := range env {
		if v, ok := strings.CutPrefix(kv, "GIT_CONFIG_COUNT="); ok {
			if n, _ = strconv.Atoi(v); n < 0 {
				n = 0
			}
		}
	}
	i := strconv.Itoa(n)
	return append(env, "GIT_CONFIG_COUNT="+strconv.Itoa(n+1), "GIT_CONFIG_KEY_"+i+"=core.fsmonitor", "GIT_CONFIG_VALUE_"+i+"=false")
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
	ctx := s.newRun()
	s.mu.Unlock()
	go s.loop(ctx, text)
}

// newRun вызывается под s.mu: «Стоп», пришедший сразу после сообщения, должен остановить именно его.
func (s *chatSession) newRun() context.Context {
	ctx, cancel := context.WithCancel(context.Background())
	s.cancel = cancel
	return ctx
}

func (s *chatSession) loop(ctx context.Context, text string) {
	defer s.loops.Done()
	for {
		s.runOnce(ctx, text)
		s.mu.Lock()
		s.cancel()
		if len(s.queue) == 0 {
			s.running = false
			s.mu.Unlock()
			return
		}
		text = s.queue[0]
		s.queue = s.queue[1:]
		ctx = s.newRun()
		s.mu.Unlock()
	}
}

func (s *chatSession) runOnce(ctx context.Context, text string) {
	if ctx.Err() != nil {
		s.interrupted()
		return
	}
	self, err := os.Executable()
	if err != nil {
		s.fail(err)
		return
	}
	sock, stopPermissions, err := s.servePermissions(ctx)
	if err != nil {
		s.fail(err)
		return
	}
	defer stopPermissions()
	s.mu.Lock()
	args := s.args(self, sock)
	s.mu.Unlock()

	cmd := exec.Command(claudeBin, args...)
	cmd.Dir = s.cwd
	cmd.WaitDelay = stopGrace // фоновая команда, держащая stderr, не должна подвесить Wait
	hideWindow(cmd)
	tree := newTree()
	tree.prepare(cmd)
	cmd.Env = tree.env(gitEnv(cmd.Environ()))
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
	if err == nil {
		if err = tree.started(cmd.Process); err != nil {
			_ = cmd.Wait()
		}
	}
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
			tree.stop(stopGrace)
		case <-exited:
			// Ждем конца вывода. Срок идет, только пока читать нечего: если медленно уходит на сервер
			// уже прочитанное, закрывать рано, иначе пропадет последний ответ.
			const tick = 50 * time.Millisecond
			for idle := time.Duration(0); idle < stopGrace; idle += tick {
				select {
				case <-readAll:
					idle = stopGrace
				case <-ctx.Done():
					tree.stop(stopGrace)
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
		tree.stop(stopGrace)
		s.interrupted()
		return
	}
	if tree.left() {
		s.mu.Lock()
		s.left = append(s.left, tree)
		s.mu.Unlock()
	} else {
		tree.release()
	}
	if err != nil {
		msg := strings.TrimSpace(stderr.String())
		if msg == "" {
			msg = err.Error()
		}
		s.fail(fmt.Errorf("Claude Code завершился с ошибкой: %s", msg))
	}
}

func (s *chatSession) interrupted() {
	s.send(map[string]any{"t": "event", "sid": s.sid, "event": map[string]any{"type": "workdesk", "subtype": "interrupted"}})
}

// fitMessage: сервер разрывает связь со всеми сеансами, если сообщение больше 1 МБ (например, результат чтения картинки),
// поэтому вместо такого события отправляем короткое.
func fitMessage(m map[string]any) []byte {
	b, _ := json.Marshal(m)
	if len(b) <= maxMessage {
		return b
	}
	ev, _ := m["event"].(map[string]any)
	short := map[string]any{"type": ev["type"], "subtype": ev["subtype"], "session_id": ev["session_id"], "too_large": true}
	if ev["type"] == "result" {
		short["is_error"], short["result"] = true, "Ответ слишком большой, чтобы показать его на телефоне"
	}
	b, _ = json.Marshal(map[string]any{"t": m["t"], "sid": m["sid"], "event": short})
	return b
}

const maxMessage = 1_000_000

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

// observe запоминает session_id для --resume.
func (s *chatSession) observe(ev map[string]any) {
	if id, _ := ev["session_id"].(string); safeResume(id) != "" {
		s.mu.Lock()
		s.sessionID = id
		s.mu.Unlock()
	}
}

// Interrupt останавливает текущий ответ и фоновые команды прежних. Не ждёт: вызывается из приёма команд сервера.
func (s *chatSession) Interrupt() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.queue = nil
	if s.cancel != nil {
		s.cancel()
	}
	for _, t := range s.left {
		s.loops.Add(1)
		go func() {
			defer s.loops.Done()
			t.stop(stopGrace)
		}()
	}
	s.left = nil
}

// Close останавливает claude и ждет, пока он и его команды завершатся.
func (s *chatSession) Close() {
	s.mu.Lock()
	s.closed = true
	s.mu.Unlock()
	s.Interrupt()
	s.loops.Wait()
	s.Interrupt() // ответ мог закончиться сам в момент закрытия и оставить фоновую команду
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
