package main

import (
	"bufio"
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"net"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"sync"
	"time"
)

// Разрешения в режиме chat. Claude Code перед каждым действием, которое требует согласия, вызывает инструмент
// permTool (--permission-prompt-tool). Его MCP-сервер — этот же бинарник с командой permServerCmd: он передает запрос
// агенту через сокет, агент спрашивает телефон. Ответ относится к одному вызову с показанными на телефоне параметрами.
const (
	permServer    = "workdesk_permission"
	permTool      = "mcp__" + permServer + "__approve"
	permServerCmd = "permission-server"
)

// askTimeout — сколько ждать ответа с телефона; дальше запрет.
var askTimeout = 5 * time.Minute

type permRequest struct {
	Tool  string          `json:"tool_name"`
	Input json.RawMessage `json:"input"`
	ID    string          `json:"tool_use_id"`
}

// permDecision — ответ, который ждет Claude Code.
type permDecision struct {
	Behavior string          `json:"behavior"`
	Input    json.RawMessage `json:"updatedInput,omitempty"`
	Message  string          `json:"message,omitempty"`
}

func deny(msg string) permDecision { return permDecision{Behavior: "deny", Message: msg} }

// safePermission: режим приходит с сервера; все, что отключает запросы, превращаем в обычный режим.
func safePermission(mode string) string {
	switch mode {
	case "acceptEdits", "plan":
		return mode
	}
	return "default"
}

var sessionIDRe = regexp.MustCompile(`^[0-9A-Za-z][0-9A-Za-z_-]{0,127}$`)

// safeResume: значение с «-» в начале claude принял бы за отдельный параметр, например отключающий запросы.
func safeResume(id string) string {
	if sessionIDRe.MatchString(id) {
		return id
	}
	return ""
}

func randomID() string {
	b := make([]byte, 12)
	_, _ = rand.Read(b)
	return base64.RawURLEncoding.EncodeToString(b)
}

// ask показывает действие на телефоне и ждет ответа. Все, кроме явного «разрешить», — запрет.
func (s *chatSession) ask(ctx context.Context, r permRequest) permDecision {
	if r.Tool == "" || !json.Valid(r.Input) {
		return deny(msg("unclear"))
	}
	id := randomID() // свой у каждого вопроса: опоздавший ответ не должен подойти к другому действию
	question := map[string]any{"t": "ask", "sid": s.sid, "id": id, "tool_use_id": r.ID, "tool": r.Tool, "input": r.Input,
		"reason": "Claude Code запросил действие, которое не разрешено в этом сеансе"}
	if b, err := json.Marshal(question); err != nil || len(b) > maxMessage {
		return deny("Действие слишком большое, чтобы показать его на телефоне целиком. Раздели его на части.")
	}
	answer := make(chan bool, 1)
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		return deny(msg("session_closed"))
	}
	s.asks[id] = answer
	s.mu.Unlock()
	// вопрос закрыт без ответа: телефон должен убрать его, нажатие уже ничего не изменит
	// code - для приложения (покажет причину на своём языке), reason - текст для прежних версий приложения
	expire := func(code string) permDecision {
		s.mu.Lock()
		delete(s.asks, id)
		s.mu.Unlock()
		reason := msg(code)
		s.send(map[string]any{"t": "ask_closed", "sid": s.sid, "id": id, "code": code, "reason": reason})
		return deny(reason)
	}

	s.send(question)
	timer := time.NewTimer(askTimeout)
	defer timer.Stop()
	select {
	case ok := <-answer:
		if ok {
			return permDecision{Behavior: "allow", Input: r.Input} // выполняется ровно то, что показали
		}
		return deny("Пользователь запретил это действие. Предложи другой способ или остановись.")
	case <-timer.C:
		return expire("no_answer")
	case <-ctx.Done():
		return expire("interrupted")
	}
}

// Answer относится только к одному ожидающему запросу; поздний или повторный ответ ничего не меняет.
func (s *chatSession) Answer(id string, allow bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if ch := s.asks[id]; ch != nil {
		ch <- allow
		delete(s.asks, id)
	}
}

// servePermissions открывает сокет для MCP-сервера разрешений на время одного запуска claude.
func (s *chatSession) servePermissions(ctx context.Context) (sock string, stop func(), err error) {
	dir, err := os.MkdirTemp("", "wdc") // права 0700: другие пользователи не подключатся
	if err != nil {
		return "", nil, err
	}
	sock = filepath.Join(dir, "s")
	l, err := net.Listen("unix", sock)
	if err != nil && runtime.GOOS != "windows" { // путь к сокету ограничен примерно 100 байтами, а TMPDIR бывает длиннее
		os.RemoveAll(dir)
		if dir, err = os.MkdirTemp("/tmp", "wdc"); err != nil {
			return "", nil, err
		}
		sock = filepath.Join(dir, "s")
		l, err = net.Listen("unix", sock)
	}
	if err != nil {
		os.RemoveAll(dir)
		return "", nil, err
	}
	ctx, cancel := context.WithCancel(ctx)
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		for {
			c, err := l.Accept()
			if err != nil {
				return
			}
			wg.Add(1)
			go func() {
				defer wg.Done()
				s.servePermission(ctx, c)
			}()
		}
	}()
	return sock, func() {
		cancel()
		l.Close()
		wg.Wait()
		os.RemoveAll(dir)
	}, nil
}

func (s *chatSession) servePermission(ctx context.Context, c net.Conn) {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	defer c.Close()
	unblock := context.AfterFunc(ctx, func() { _ = c.SetDeadline(time.Now().Add(time.Second)) }) // секунда на сам отказ
	defer unblock()
	var r permRequest
	dec := json.NewDecoder(c)
	if dec.Decode(&r) != nil {
		return
	}
	go func() { // claude отменил вызов или вышел: ждать телефон незачем
		_, _ = dec.Token()
		cancel()
	}()
	_ = json.NewEncoder(c).Encode(s.ask(ctx, r))
}

// askAgent — сторона MCP-сервера: любой сбой связи с агентом означает запрет.
func askAgent(sock string, args json.RawMessage) permDecision {
	fail := deny(msg("no_agent"))
	var r permRequest
	if json.Unmarshal(args, &r) != nil {
		return fail
	}
	c, err := net.Dial("unix", sock)
	if err != nil {
		return fail
	}
	defer c.Close()
	var d permDecision
	if json.NewEncoder(c).Encode(r) != nil || json.NewDecoder(c).Decode(&d) != nil {
		return fail
	}
	return d
}

// runPermissionServer — MCP-сервер по stdio с одним инструментом approve.
func runPermissionServer(sock string, in io.Reader, out io.Writer) error {
	var mu sync.Mutex
	reply := func(id json.RawMessage, key string, v any) {
		b, _ := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": id, key: v})
		mu.Lock()
		defer mu.Unlock()
		_, _ = out.Write(append(b, '\n'))
	}
	dec := json.NewDecoder(bufio.NewReader(in))
	for {
		var m struct {
			ID     json.RawMessage `json:"id"`
			Method string          `json:"method"`
			Params struct {
				Version   string          `json:"protocolVersion"`
				Name      string          `json:"name"`
				Arguments json.RawMessage `json:"arguments"`
			} `json:"params"`
		}
		if err := dec.Decode(&m); err != nil {
			if errors.Is(err, io.EOF) {
				return nil
			}
			return err
		}
		if len(m.ID) == 0 { // уведомление
			continue
		}
		switch m.Method {
		case "initialize":
			reply(m.ID, "result", map[string]any{"protocolVersion": m.Params.Version,
				"capabilities": map[string]any{"tools": map[string]any{}},
				"serverInfo":   map[string]any{"name": permServer, "version": version}})
		case "ping":
			reply(m.ID, "result", map[string]any{})
		case "tools/list":
			reply(m.ID, "result", map[string]any{"tools": []any{map[string]any{
				"name": "approve", "description": "Asks the user on the phone to allow one tool call",
				"inputSchema": map[string]any{"type": "object", "required": []string{"tool_name", "input"},
					"properties": map[string]any{
						"tool_name":   map[string]any{"type": "string"},
						"input":       map[string]any{"type": "object"},
						"tool_use_id": map[string]any{"type": "string"},
					}}}}})
		case "tools/call":
			go func() { // вызовы могут идти одновременно
				b, _ := json.Marshal(askAgent(sock, m.Params.Arguments))
				reply(m.ID, "result", map[string]any{"content": []any{map[string]any{"type": "text", "text": string(b)}}})
			}()
		default:
			reply(m.ID, "error", map[string]any{"code": -32601, "message": "method not found"})
		}
	}
}
