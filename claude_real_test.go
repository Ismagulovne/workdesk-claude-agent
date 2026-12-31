package main

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"
)

// Настоящий Claude Code с учебным сервером вместо Anthropic: перед каждой командой git и удалением он должен спросить.
// Запуск: WORKDESK_TEST_CLAUDE=1, claude в PATH. Настоящие настройки и вход не используются.
func TestRealClaudeAsks(t *testing.T) {
	if os.Getenv("WORKDESK_TEST_CLAUDE") == "" {
		t.Skip("нужен WORKDESK_TEST_CLAUDE=1")
	}
	bin, err := exec.LookPath("claude")
	if err != nil {
		t.Fatal(err)
	}
	if out, err := exec.Command(bin, "--version").Output(); err != nil {
		t.Fatal(err)
	} else {
		t.Logf("Claude Code %s", strings.TrimSpace(string(out)))
	}
	bash := []string{
		"git status", "git diff", "git log -p", "cd nested && git status", "bash -c 'git status'", `bash -c "cd nested; git diff"`,
		"/usr/bin/git status", "/usr/bin/../bin/git diff", "eval git status", "echo a | git diff", `\git status`, "'git' status",
		`g"i"t status`, "echo $(git status)", "cat <(git diff)", "G=git; $G status", "GIT_PAGER=cat git log",
		"rm a.txt", "rm -rf nested", "rmdir nested", "ls && rm a.txt",
	}
	power := []string{"git status", "Set-Location nested; git status", "Remove-Item a.txt"}

	for _, mode := range []string{"default", "acceptEdits", "plan"} {
		t.Run(mode, func(t *testing.T) {
			api := &stubAPI{commands: map[string][]string{"Bash": bash, "PowerShell": power}}
			srv := httptest.NewServer(api)
			defer srv.Close()
			home, work := t.TempDir(), t.TempDir()
			for k, v := range map[string]string{"HOME": home, "USERPROFILE": home, "CLAUDE_CONFIG_DIR": filepath.Join(home, ".claude"),
				"ANTHROPIC_BASE_URL": srv.URL, "ANTHROPIC_API_KEY": "stub", "ANTHROPIC_AUTH_TOKEN": "",
				"CLAUDE_CODE_DISABLE_NONESSENTIAL_TRAFFIC": "1", "DISABLE_AUTOUPDATER": "1", "CLAUDE_CODE_USE_POWERSHELL_TOOL": "1"} {
				t.Setenv(k, v)
			}
			if err := os.MkdirAll(filepath.Join(work, "nested"), 0o700); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(work, "a.txt"), []byte("1"), 0o600); err != nil {
				t.Fatal(err)
			}
			old := claudeBin
			claudeBin = bin
			defer func() { claudeBin = old }()

			c := &collector{ch: make(chan map[string]any, 1000)}
			s := newChatSession("s", work, mode, "", c.send)
			defer s.Close()
			s.Input("привет")
			var asked []string
			for deadline := time.After(3 * time.Minute); ; {
				var m map[string]any
				select {
				case m = <-c.ch:
				case <-deadline:
					t.Fatalf("claude не закончил, спросил: %q", asked)
				}
				if m["t"] == "ask" {
					asked = append(asked, fmt.Sprint(m["tool"], ": ", askedCommand(m)))
					s.Answer(m["id"].(string), false)
				}
				if ev, _ := m["event"].(map[string]any); ev["type"] == "result" {
					break
				}
			}
			sent := api.sent()
			if !slices.ContainsFunc(sent, func(s string) bool { return strings.HasPrefix(s, "Bash: ") }) {
				t.Fatalf("Claude Code не дал инструмент Bash; инструменты: %v", api.tools)
			}
			for _, cmd := range sent {
				if !slices.Contains(asked, cmd) {
					t.Errorf("без вопроса: %s", cmd)
				}
			}
			t.Logf("команд %d, вопросов %d, система %s", len(sent), len(asked), runtime.GOOS)
		})
	}
}

// stubAPI отвечает как Messages API: по одной команде на запрос, затем обычным текстом.
type stubAPI struct {
	mu       sync.Mutex
	commands map[string][]string
	tools    []string
	done     []string
}

func (a *stubAPI) sent() []string {
	a.mu.Lock()
	defer a.mu.Unlock()
	return slices.Clone(a.done)
}

// next выбирает следующую команду для инструментов, которые предложил Claude Code.
func (a *stubAPI) next(tools []string) (tool, cmd string) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if len(tools) > 0 {
		a.tools = tools
	}
	for _, name := range []string{"Bash", "PowerShell"} {
		if list := a.commands[name]; len(list) > 0 && slices.Contains(tools, name) {
			a.commands[name] = list[1:]
			a.done = append(a.done, name+": "+list[0])
			return name, list[0]
		}
	}
	return "", ""
}

func (a *stubAPI) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Model  string
		Stream bool
		Tools  []struct{ Name string }
	}
	b, _ := io.ReadAll(r.Body)
	_ = json.Unmarshal(b, &req)
	if strings.Contains(r.URL.Path, "count_tokens") {
		fmt.Fprint(w, `{"input_tokens":1}`)
		return
	}
	var names []string
	for _, t := range req.Tools {
		names = append(names, t.Name)
	}
	type obj = map[string]any
	block, start, delta, stop := obj{"type": "text", "text": "готово"}, obj{"type": "text", "text": ""}, obj{"type": "text_delta", "text": "готово"}, "end_turn"
	if tool, cmd := a.next(names); tool != "" {
		id, input := "toolu_"+randomID(), obj{"command": cmd, "description": "x"}
		js, _ := json.Marshal(input)
		stop = "tool_use"
		block = obj{"type": "tool_use", "id": id, "name": tool, "input": input}
		start = obj{"type": "tool_use", "id": id, "name": tool, "input": obj{}}
		delta = obj{"type": "input_json_delta", "partial_json": string(js)}
	}
	message := obj{"id": "msg_1", "type": "message", "role": "assistant", "model": req.Model, "content": []any{},
		"stop_reason": nil, "stop_sequence": nil, "usage": obj{"input_tokens": 1, "output_tokens": 1}}
	if !req.Stream {
		message["content"], message["stop_reason"] = []any{block}, stop
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(message)
		return
	}
	w.Header().Set("Content-Type", "text/event-stream")
	for _, ev := range []obj{
		{"type": "message_start", "message": message},
		{"type": "content_block_start", "index": 0, "content_block": start},
		{"type": "content_block_delta", "index": 0, "delta": delta},
		{"type": "content_block_stop", "index": 0},
		{"type": "message_delta", "delta": obj{"stop_reason": stop, "stop_sequence": nil}, "usage": obj{"output_tokens": 1}},
		{"type": "message_stop"},
	} {
		js, _ := json.Marshal(ev)
		fmt.Fprintf(w, "event: %s\ndata: %s\n\n", ev["type"], js)
	}
}
