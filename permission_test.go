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
	sent := 0
	s := newChatSession("s", ".", "", "", func(map[string]any) { sent++ })
	req := permRequest{Tool: "Bash", Input: json.RawMessage(`{"command":"x"}`), ID: "a"}
	if d := s.ask(context.Background(), req); d.Behavior != "deny" || sent != 1 {
		t.Fatalf("без ответа: %+v", d)
	}
	s.Answer("a", true) // опоздал
	if d := s.ask(context.Background(), req); d.Behavior != "deny" {
		t.Fatalf("поздний ответ открыл следующее действие: %+v", d)
	}

	askTimeout = time.Minute
	ctx, cancel := context.WithCancel(context.Background())
	time.AfterFunc(100*time.Millisecond, cancel)
	if d := s.ask(ctx, req); d.Behavior != "deny" {
		t.Fatalf("после прерывания: %+v", d)
	}

	sent = 0
	big := permRequest{Tool: "Write", Input: json.RawMessage(`{"content":"` + strings.Repeat("x", maxAsk) + `"}`), ID: "b"}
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
