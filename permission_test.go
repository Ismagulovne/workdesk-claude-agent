package main

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"strings"
	"testing"
	"time"
)

// askLikeClaude запускает сервер разрешений из --mcp-config и спрашивает его так же, как Claude Code.
func askLikeClaude(config, tool string, files []string) string {
	var cfg struct {
		McpServers map[string]struct {
			Command string
			Args    []string
		}
	}
	if err := json.Unmarshal([]byte(config), &cfg); err != nil {
		return err.Error()
	}
	name := strings.Split(tool, "__")
	srv := cfg.McpServers[name[1]]
	cmd := exec.Command(srv.Command, srv.Args...)
	in, _ := cmd.StdinPipe()
	out, _ := cmd.StdoutPipe()
	if err := cmd.Start(); err != nil {
		return err.Error()
	}
	defer cmd.Wait()
	defer in.Close()
	fmt.Fprintln(in, `{"jsonrpc":"2.0","id":100,"method":"initialize","params":{"protocolVersion":"2025-06-18"}}`)
	fmt.Fprintln(in, `{"jsonrpc":"2.0","method":"notifications/initialized"}`)
	fmt.Fprintln(in, `{"jsonrpc":"2.0","id":101,"method":"tools/list"}`)
	for i, f := range files {
		fmt.Fprintf(in, `{"jsonrpc":"2.0","id":%d,"method":"tools/call","params":{"name":%q,"arguments":{"tool_name":"Bash","input":{"command":"rm %s"},"tool_use_id":"tu%d"}}}`+"\n", i, name[2], f, i)
	}
	res, left := "", len(files)+2
	for sc := bufio.NewScanner(out); left > 0 && sc.Scan(); left-- {
		var m struct {
			ID     int
			Result struct{ Content []struct{ Text string } }
		}
		if err := json.Unmarshal(sc.Bytes(), &m); err != nil {
			return err.Error()
		}
		if m.ID < 100 {
			res += m.Result.Content[0].Text + ";"
		}
	}
	return res
}

func TestSafePermission(t *testing.T) {
	for in, want := range map[string]string{
		"default": "default", "acceptEdits": "acceptEdits", "plan": "plan",
		"bypassPermissions": "default", "dontAsk": "default", "auto": "default", "": "default",
		"Plan": "default", "plan ": "default", "--dangerously-skip-permissions": "default",
	} {
		if got := safePermission(in); got != want {
			t.Errorf("%q -> %q", in, got)
		}
		args := newChatSession("s", ".", in, "", nil).args("a", "s")
		for i, a := range args {
			if a == "--permission-mode" && args[i+1] != want {
				t.Errorf("%q: аргументы %v", in, args)
			}
		}
	}
}

func TestSafeResume(t *testing.T) {
	const id = "21a810d3-d894-486d-8290-1b14dc3b3ceb"
	if safeResume(id) != id {
		t.Error("обычный session_id отброшен")
	}
	for _, bad := range []string{"--dangerously-skip-permissions", "-c", "a b", "../x", "x\n", strings.Repeat("a", 200)} {
		if strings.Contains(strings.Join(newChatSession("s", ".", "", bad, nil).args("a", "s"), "\x00"), "--resume") {
			t.Errorf("%q попал в аргументы claude", bad)
		}
	}
}

func TestAskDeniesWithoutAnswer(t *testing.T) {
	old := askTimeout
	t.Cleanup(func() { askTimeout = old })
	askTimeout = 200 * time.Millisecond
	sent, lastID, closed := 0, "", 0
	var codes []string
	s := newChatSession("s", ".", "", "", nil)
	s.send = func(m map[string]any) {
		if m["t"] == "ask_closed" {
			closed++
			code, _ := m["code"].(string)
			if m["reason"] != msg(code) {
				t.Errorf("ask_closed: код %q, текст %q", code, m["reason"])
			}
			codes = append(codes, code)
			return
		}
		sent++
		// во время второго вопроса приходит опоздавший ответ на первый; claude при этом повторил tool_use_id
		if lastID != "" {
			go s.Answer(lastID, true)
		}
		lastID = m["id"].(string)
	}
	req := permRequest{Tool: "Bash", Input: json.RawMessage(`{"command":"x"}`), ID: "a"}
	if d := s.ask(context.Background(), req); d.Behavior != "deny" || sent != 1 || closed != 1 {
		t.Fatalf("без ответа: %+v", d)
	}
	if d := s.ask(context.Background(), req); d.Behavior != "deny" {
		t.Fatalf("поздний ответ открыл следующее действие: %+v", d)
	}

	askTimeout = time.Minute
	ctx, cancel := context.WithCancel(context.Background())
	time.AfterFunc(100*time.Millisecond, cancel)
	if d := s.ask(ctx, req); d.Behavior != "deny" {
		t.Fatalf("после прерывания: %+v", d)
	}
	if strings.Join(codes, ",") != "no_answer,no_answer,interrupted" {
		t.Fatalf("коды причин для телефона: %v", codes)
	}

	sent = 0
	big := permRequest{Tool: "Write", Input: json.RawMessage(`{"content":"` + strings.Repeat("<", maxMessage/5) + `"}`), ID: "b"}
	if d := s.ask(context.Background(), big); d.Behavior != "deny" || sent != 0 {
		t.Fatalf("слишком большое действие: %s, отправлено %d", d.Behavior, sent)
	}
	if len(s.asks) != 0 {
		t.Fatalf("остались запросы: %v", s.asks)
	}
}

func TestAskAgentDeniesWithoutConnection(t *testing.T) {
	if d := askAgent(t.TempDir()+"/нет", json.RawMessage(`{"tool_name":"Bash","input":{}}`)); d.Behavior != "deny" {
		t.Fatalf("%+v", d)
	}
}

// claude вышел, не дождавшись ответа: запрос снимается, сеанс не ждет телефон.
func TestAskCancelledWhenClaudeLeaves(t *testing.T) {
	sent := make(chan struct{}, 1)
	s := newChatSession("s", ".", "", "", func(map[string]any) { sent <- struct{}{} })
	sock, stop, err := s.servePermissions(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command(os.Args[0], permServerCmd, sock)
	in, _ := cmd.StdinPipe()
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	fmt.Fprintln(in, `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"approve","arguments":{"tool_name":"Bash","input":{},"tool_use_id":"a"}}}`)
	<-sent
	_ = cmd.Process.Kill()
	_ = cmd.Wait()
	for i := 0; ; i++ {
		s.mu.Lock()
		n := len(s.asks)
		s.mu.Unlock()
		if n == 0 {
			break
		}
		if i > 100 {
			t.Fatal("запрос не снят")
		}
		time.Sleep(20 * time.Millisecond)
	}
	stop()
	if _, err := os.Stat(sock); err == nil {
		t.Fatal("сокет остался")
	}
}

// Остановка во время вопроса: запрет, телефон узнает, что вопрос закрыт, сокет не остается.
func TestStopWhileAsking(t *testing.T) {
	useFakeClaude(t)
	for name, stop := range map[string]func(*chatSession){"прерывание": (*chatSession).Interrupt, "закрытие": (*chatSession).Close} {
		t.Run(name, func(t *testing.T) {
			tmp := t.TempDir() // длиннее, чем допускает путь к сокету
			t.Setenv("TMPDIR", tmp+"/"+strings.Repeat("д", 60))
			_ = os.MkdirAll(os.Getenv("TMPDIR"), 0o700)
			c := &collector{ch: make(chan map[string]any, 100)}
			s := newChatSession("s", t.TempDir(), "", "", c.send)
			s.Input("удали a")
			id := c.next(t, "ask")["id"]
			start := time.Now()
			stop(s)
			if got := c.next(t, "ask_closed"); got["id"] != id {
				t.Fatalf("закрыт другой вопрос: %v", got)
			}
			s.Close()
			if d := time.Since(start); d > 5*time.Second {
				t.Fatalf("остановка заняла %s", d)
			}
			if len(s.asks) != 0 {
				t.Fatal("вопрос остался")
			}
		})
	}
}

func TestFitMessage(t *testing.T) {
	big := strings.Repeat("x", 2<<20)
	for _, typ := range []string{"user", "result"} {
		b := fitMessage(map[string]any{"t": "event", "sid": "s", "event": map[string]any{"type": typ, "result": big}})
		var m struct {
			T, Sid string
			Event  struct {
				Type, Result string
				IsError      bool `json:"is_error"`
			}
		}
		if err := json.Unmarshal(b, &m); err != nil || len(b) > maxMessage || m.T != "event" || m.Sid != "s" || m.Event.Type != typ {
			t.Fatalf("%s: %d байт, %v", typ, len(b), err)
		}
		if typ == "result" && (!m.Event.IsError || m.Event.Result == "") {
			t.Fatal("пользователь не узнает, что ответ не показан")
		}
	}
	small := map[string]any{"t": "event", "sid": "s"}
	if want, _ := json.Marshal(small); string(fitMessage(small)) != string(want) {
		t.Fatal("обычное сообщение изменено")
	}
}

func TestProjectSettingsAreIgnored(t *testing.T) {
	if a := strings.Join(newChatSession("s", ".", "", "", nil).args("a", "s"), " "); !strings.Contains(a, "--setting-sources user") {
		t.Fatalf("аргументы: %s", a)
	}
}
