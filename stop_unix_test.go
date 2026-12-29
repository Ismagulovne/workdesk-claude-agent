//go:build !windows

package main

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/coder/websocket"
)

// longClaude: claude, который запустил команду и ждет ее; номера процессов пишет в pids.
// Команда держит stdout, а один потомок еще и не реагирует на SIGTERM.
func longClaude(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	pids := filepath.Join(dir, "pids")
	old := claudeBin
	t.Cleanup(func() {
		claudeBin = old
		for _, p := range readPids(pids) {
			_ = syscall.Kill(p, syscall.SIGKILL)
		}
	})
	claudeBin = script(t, dir, `[ "$1" = --version ] && { echo 2.1; exit; }
[ "$1" = auth ] && exit 1
sleep 300 & a=$!
sh -c 'trap "" TERM HUP; while :; do sleep 1; done' & b=$!
echo $$ $a $b >> `+pids+`
wait
`)
	return pids
}

func readPids(file string) (r []int) {
	b, _ := os.ReadFile(file)
	for _, f := range strings.Fields(string(b)) {
		n, _ := strconv.Atoi(f)
		r = append(r, n)
	}
	return r
}

func waitPids(t *testing.T, file string, n int) []int {
	t.Helper()
	for i := 0; i < 500; i++ {
		if p := readPids(file); len(p) >= n {
			return p
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatal("claude не запустился")
	return nil
}

func alive(pids []int) (r []int) {
	for _, p := range pids {
		out, _ := exec.Command("ps", "-o", "stat=", "-p", strconv.Itoa(p)).Output()
		if s := strings.TrimSpace(string(out)); s != "" && !strings.HasPrefix(s, "Z") {
			r = append(r, p)
		}
	}
	return r
}

func TestCloseStopsWholeTree(t *testing.T) {
	for _, mode := range []string{"chat", "term"} {
		t.Run(mode, func(t *testing.T) {
			file := longClaude(t)
			c := &collector{ch: make(chan map[string]any, 100)}
			var s session
			if mode == "chat" {
				cs := newChatSession("s", t.TempDir(), "default", "", c.send)
				cs.Input("долго")
				s = cs
			} else {
				ts, err := startTerm("s", t.TempDir(), 80, 24, c.send)
				if err != nil {
					t.Fatal(err)
				}
				s = ts
			}
			pids := waitPids(t, file, 3)
			start := time.Now()
			s.Close()
			if left := alive(pids); len(left) > 0 {
				t.Fatalf("после Close живы процессы %v из %v", left, pids)
			}
			if d := time.Since(start); d > 10*time.Second {
				t.Fatalf("Close занял %s", d)
			}
		})
	}
}

func TestInterruptReportsAndContinues(t *testing.T) {
	file := longClaude(t)
	c := &collector{ch: make(chan map[string]any, 100)}
	s := newChatSession("s", t.TempDir(), "default", "", c.send)
	defer s.Close()
	s.Input("долго")
	pids := waitPids(t, file, 3)
	s.Interrupt()
	if ev := c.next(t, "event")["event"].(map[string]any); ev["subtype"] != "interrupted" {
		t.Fatalf("событие: %v", ev)
	}
	if left := alive(pids); len(left) > 0 {
		t.Fatalf("после прерывания живы %v", left)
	}
	s.Input("еще") // сеанс не завис
	waitPids(t, file, 6)
}

func TestClosedSessionStartsNothing(t *testing.T) {
	file := longClaude(t)
	s := newChatSession("s", t.TempDir(), "default", "", func(map[string]any) {})
	s.Close()
	s.Input("привет")
	s.mu.Lock()
	running := s.running
	s.mu.Unlock()
	if running || len(readPids(file)) > 0 {
		t.Fatal("закрытый сеанс запустил claude")
	}
}

// relay открывает агенту чат и терминал, затем вызывает then.
func relay(t *testing.T, file string, then func(*websocket.Conn)) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		c, err := websocket.Accept(w, r, nil)
		if err != nil {
			return
		}
		defer c.CloseNow()
		for _, m := range []map[string]any{
			{"t": "open", "sid": "c", "mode": "chat", "permission": "default"},
			{"t": "input", "sid": "c", "text": "долго"},
			{"t": "open", "sid": "t", "mode": "term", "cols": 80, "rows": 24},
		} {
			b, _ := json.Marshal(m)
			_ = c.Write(r.Context(), websocket.MessageText, b)
		}
		go func() {
			for i := 0; i < 500 && len(readPids(file)) < 6; i++ {
				time.Sleep(20 * time.Millisecond)
			}
			then(c)
		}()
		for {
			if _, _, err := c.Read(context.Background()); err != nil {
				return
			}
		}
	}))
	t.Cleanup(srv.Close)
	return srv
}

func TestReplacedAgentStopsSessions(t *testing.T) {
	file := longClaude(t)
	srv := relay(t, file, func(c *websocket.Conn) { _ = c.Close(4001, "replaced") })
	err := runForever(context.Background(), &Config{Server: srv.URL, Token: "tok", Device: "1", Cwd: t.TempDir()})
	if err != errReplaced {
		t.Fatalf("ошибка: %v", err)
	}
	if left := alive(waitPids(t, file, 6)); len(left) > 0 {
		t.Fatalf("живы %v", left)
	}
}

func TestSignalsStopAgentAndClaude(t *testing.T) {
	for _, sig := range []syscall.Signal{syscall.SIGTERM, syscall.SIGHUP, syscall.SIGINT} {
		t.Run(sig.String(), func(t *testing.T) {
			file := longClaude(t)
			srv := relay(t, file, func(*websocket.Conn) {})
			home := t.TempDir()
			for _, d := range []string{filepath.Join(home, "Library", "Application Support"), filepath.Join(home, ".config")} {
				_ = os.MkdirAll(filepath.Join(d, "WorkDesk"), 0o700)
				b, _ := json.Marshal(Config{Server: srv.URL, Token: "tok", Device: "1", Cwd: home})
				_ = os.WriteFile(filepath.Join(d, "WorkDesk", "claude-agent.json"), b, 0o600)
			}
			var out strings.Builder
			cmd := exec.Command(os.Args[0], "run", "-claude", claudeBin)
			cmd.Env = append(os.Environ(), "RUN_MAIN=1", "HOME="+home, "XDG_CONFIG_HOME=")
			cmd.Stderr = &out
			if err := cmd.Start(); err != nil {
				t.Fatal(err)
			}
			pids := waitPids(t, file, 6)
			_ = cmd.Process.Signal(sig)
			err := cmd.Wait()
			if left := alive(pids); len(left) > 0 {
				t.Fatalf("после %s живы %v", sig, left)
			}
			if err != nil {
				t.Fatalf("код завершения: %v\n%s", err, out.String())
			}
		})
	}
}

// Терминальная программа не читает ввод: агент все равно должен принимать команды и завершаться.
func TestFullTerminalInputDoesNotBlock(t *testing.T) {
	dir := t.TempDir()
	old := claudeBin
	t.Cleanup(func() { claudeBin = old })
	claudeBin = script(t, dir, "stty raw -echo; echo готов; exec sleep 300\n")
	c := &collector{ch: make(chan map[string]any, 100)}
	s, err := startTerm("s", dir, 80, 24, c.send)
	if err != nil {
		t.Fatal(err)
	}
	c.next(t, "out")
	pid := s.cmd.Process.Pid
	done := make(chan struct{})
	go func() {
		defer close(done)
		chunk := base64.StdEncoding.EncodeToString([]byte(strings.Repeat("x", 4096)))
		for i := 0; i < 1000; i++ {
			s.In(chunk)
		}
		s.Close()
	}()
	select {
	case <-done:
	case <-time.After(10 * time.Second):
		_ = syscall.Kill(pid, syscall.SIGKILL)
		t.Fatal("ввод в терминал заблокировал агент")
	}
	if left := alive([]int{pid}); len(left) > 0 {
		t.Fatalf("жив %v", left)
	}
}

func runChat(t *testing.T, body, text string) (*collector, *chatSession) {
	t.Helper()
	old := claudeBin
	claudeBin = script(t, t.TempDir(), body)
	c := &collector{ch: make(chan map[string]any, 100)}
	s := newChatSession("s", t.TempDir(), "default", "", c.send)
	t.Cleanup(func() { s.Close(); claudeBin = old })
	s.Input(text)
	return c, s
}

// Строка больше предела пропускается, а разговор идет дальше.
func TestHugeLineIsSkipped(t *testing.T) {
	c, _ := runChat(t, `head -c 9000000 /dev/zero | tr '\0' x
echo
echo '{"type":"result","session_id":"после"}'
`, "привет")
	if ev := c.next(t, "event")["event"].(map[string]any); ev["session_id"] != "после" {
		t.Fatalf("событие: %v", ev)
	}
}

// Фоновая команда унаследовала stdout: сеанс не должен ждать ее завершения.
func TestBackgroundChildDoesNotHoldChat(t *testing.T) {
	c, s := runChat(t, `sleep 25 &
echo '{"type":"result","session_id":"x"}'
`, "раз")
	c.next(t, "event")
	s.Input("два")
	start := time.Now()
	c.next(t, "event")
	if d := time.Since(start); d > 10*time.Second {
		t.Fatalf("второе сообщение ждало %s", d)
	}
}

// Сообщение «--version» — текст, а не параметр claude.
func TestTextIsNotAnOption(t *testing.T) {
	c, _ := runChat(t, `case "$*" in *--version*) echo '{"type":"result","session_id":"параметр"}'; exit;; esac
printf '{"type":"result","session_id":"%s"}\n' "$(cat)"
`, "--version")
	if ev := c.next(t, "event")["event"].(map[string]any); ev["session_id"] != "--version" {
		t.Fatalf("событие: %v", ev)
	}
}

// Связь подвисла дольше stopGrace, а claude уже вышел: последний ответ не теряется.
func TestSlowSendKeepsLastEvents(t *testing.T) {
	old := claudeBin
	t.Cleanup(func() { claudeBin = old })
	claudeBin = script(t, t.TempDir(), `echo '{"type":"system","session_id":"x"}'
sleep 0.3
echo '{"type":"result","session_id":"x"}'
`)
	c := &collector{ch: make(chan map[string]any, 100)}
	var first sync.Once
	s := newChatSession("s", t.TempDir(), "default", "", func(m map[string]any) {
		first.Do(func() { time.Sleep(stopGrace + 2*time.Second) })
		c.send(m)
	})
	defer s.Close()
	s.Input("привет")
	c.next(t, "event")
	if ev := c.next(t, "event")["event"].(map[string]any); ev["type"] != "result" {
		t.Fatalf("событие: %v", ev)
	}
}

// claude вышел, а его фоновая команда держит вывод: остановка в этот момент завершает и ее.
func TestCloseStopsChildAfterClaudeExit(t *testing.T) {
	pids := filepath.Join(t.TempDir(), "pids")
	c, s := runChat(t, "sleep 300 2>/dev/null & echo $! > "+pids+"\n"+`echo '{"type":"result","session_id":"x"}'
`, "раз")
	c.next(t, "event")
	time.Sleep(500 * time.Millisecond)
	s.Close()
	if left := alive(readPids(pids)); len(left) > 0 {
		_ = syscall.Kill(left[0], syscall.SIGKILL)
		t.Fatalf("живы %v", left)
	}
}
