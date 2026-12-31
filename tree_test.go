package main

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/coder/websocket"
)

// longRun: тестовый бинарник в роли claude и его команд. claude запускает команду в отдельном сеансе, та - вложенную и через
// секунду выходит, поэтому вложенная остаётся без родителя. Каждый дописывает свой номер в файл.
func longRun(role, file string) {
	if len(os.Args) == 2 && os.Args[1] == "--version" {
		fmt.Println("2.1")
		return
	}
	if len(os.Args) > 1 && os.Args[1] == "auth" {
		os.Exit(1)
	}
	f, err := os.OpenFile(file, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600)
	if err != nil {
		os.Exit(3)
	}
	fmt.Fprintln(f, os.Getpid())
	f.Close()
	child := func(role string, detached bool) {
		cmd := exec.Command(os.Args[0])
		cmd.Env = append(os.Environ(), "LONG_RUN="+role)
		if detached {
			detach(cmd)
		}
		if cmd.Start() != nil {
			os.Exit(4)
		}
	}
	switch role {
	case "owner": // агент, которого завершат аварийно
		claudeBin = os.Args[0]
		os.Setenv("LONG_RUN", "claude")
		newChatSession("s", filepath.Dir(file), "default", "", func(map[string]any) {}).Input("долго")
	case "claude", "claude-exits":
		child("command", true)
		if role == "claude-exits" {
			time.Sleep(1500 * time.Millisecond)
			fmt.Println(`{"type":"result","session_id":"x"}`)
			return
		}
	case "command":
		child("nested", false)
		time.Sleep(time.Second)
		return
	}
	time.Sleep(5 * time.Minute)
}

func filePids(file string) (r []int) {
	b, _ := os.ReadFile(file)
	for _, f := range strings.Fields(string(b)) {
		n, _ := strconv.Atoi(f)
		r = append(r, n)
	}
	return r
}

func useLongRun(t *testing.T, role string) string {
	t.Helper()
	file := filepath.Join(t.TempDir(), "pids")
	t.Setenv("LONG_RUN", role)
	t.Setenv("LONG_FILE", file)
	old := claudeBin
	claudeBin = os.Args[0]
	t.Cleanup(func() {
		claudeBin = old
		for _, p := range filePids(file) {
			if pidAlive(p) {
				if pr, err := os.FindProcess(p); err == nil {
					_ = pr.Kill()
				}
			}
		}
	})
	return file
}

// waitTree ждёт, пока запустятся все трое, а команда-посредник выйдет.
func waitTree(t *testing.T, file string) []int {
	t.Helper()
	for i := 0; i < 1000; i++ {
		if p := filePids(file); len(p) >= 3 && !pidAlive(p[1]) {
			return p
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatalf("запустились не все: %v", filePids(file))
	return nil
}

func wantDead(t *testing.T, pids []int, wait time.Duration) {
	t.Helper()
	var left []int
	for end := time.Now().Add(wait); ; time.Sleep(20 * time.Millisecond) {
		left = left[:0]
		for _, p := range pids {
			if pidAlive(p) {
				left = append(left, p)
			}
		}
		if len(left) == 0 {
			return
		}
		if time.Now().After(end) {
			t.Fatalf("работают %v из %v", left, pids)
		}
	}
}

func TestStopEndsDetachedCommands(t *testing.T) {
	bins := map[string]string{"exe": os.Args[0]}
	if runtime.GOOS == "windows" { // так claude ставит npm
		bins["cmd"] = filepath.Join(t.TempDir(), "claude.cmd")
		if err := os.WriteFile(bins["cmd"], []byte("@\""+os.Args[0]+"\" %1\r\n"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	for kind, bin := range bins {
		for _, mode := range []string{"chat close", "chat interrupt", "term close"} {
			t.Run(kind+" "+mode, func(t *testing.T) {
				file := useLongRun(t, "claude")
				claudeBin = bin
				c := &collector{ch: make(chan map[string]any, 1000)}
				if mode == "term close" {
					s, err := startTerm("s", t.TempDir(), 80, 24, c.send)
					if err != nil {
						t.Fatal(err)
					}
					pids := waitTree(t, file)
					s.Close()
					wantDead(t, pids, time.Second)
					return
				}
				s := newChatSession("s", t.TempDir(), "default", "", c.send)
				s.Input("долго")
				pids := waitTree(t, file)
				if mode == "chat close" {
					s.Close()
				} else {
					defer s.Close()
					s.Interrupt()
					if ev := c.next(t, "event")["event"].(map[string]any); ev["subtype"] != "interrupted" {
						t.Fatalf("событие: %v", ev)
					}
				}
				wantDead(t, pids, time.Second)
			})
		}
	}
}

// claude ответил и вышел, а его фоновая команда работает: она живёт до «Стоп» или конца сеанса, не дольше.
func TestLeftCommandEndsWithSession(t *testing.T) {
	for _, how := range []string{"close", "interrupt"} {
		t.Run(how, func(t *testing.T) {
			file := useLongRun(t, "claude-exits")
			c := &collector{ch: make(chan map[string]any, 100)}
			s := newChatSession("s", t.TempDir(), "default", "", c.send)
			defer s.Close()
			s.Input("раз")
			pids := waitTree(t, file)
			c.next(t, "event")
			for i := 0; i < 500; i++ {
				s.mu.Lock()
				done := !s.running
				s.mu.Unlock()
				if done {
					break
				}
				time.Sleep(20 * time.Millisecond)
			}
			if !pidAlive(pids[2]) {
				t.Fatal("фоновая команда завершена раньше конца сеанса")
			}
			if how == "close" {
				s.Close()
			} else {
				s.Interrupt()
			}
			wantDead(t, pids, 6*time.Second)
		})
	}
}

// «Стоп» сразу после сообщения не теряется.
func TestInterruptRightAfterInput(t *testing.T) {
	useFakeClaude(t)
	c := &collector{ch: make(chan map[string]any, 100)}
	s := newChatSession("s", t.TempDir(), "default", "", c.send)
	defer s.Close()
	for i := 0; i < 5; i++ {
		s.Input("привет")
		s.Interrupt()
		for {
			ev := c.next(t, "event")["event"].(map[string]any)
			if ev["type"] == "result" {
				t.Fatal("ответ не остановлен")
			}
			if ev["subtype"] == "interrupted" {
				break
			}
		}
	}
}

func TestAskSettings(t *testing.T) {
	for _, mode := range []string{"default", "acceptEdits", "plan"} {
		args := newChatSession("s", ".", mode, "", nil).args("a", "s")
		got := ""
		for i, a := range args[:len(args)-1] {
			if a == "--settings" {
				got = args[i+1]
			}
		}
		var st struct {
			Permissions struct {
				Ask             []string
				DisableAutoMode string
			}
			UseAutoModeDuringPlan *bool
		}
		if err := json.Unmarshal([]byte(got), &st); err != nil {
			t.Fatalf("%s: %v", mode, err)
		}
		if st.Permissions.DisableAutoMode != "disable" || st.UseAutoModeDuringPlan == nil || *st.UseAutoModeDuringPlan {
			t.Errorf("%s: %s", mode, got)
		}
		for _, want := range []string{"Bash(rm:*)", "Bash(rmdir:*)", "Bash(git:*)"} {
			if !strings.Contains(strings.Join(st.Permissions.Ask, " "), want) {
				t.Errorf("%s: нет %s", mode, want)
			}
		}
	}
}

func TestGitEnv(t *testing.T) {
	get := func(env []string, key string) (v string) {
		for _, kv := range env {
			if strings.HasPrefix(kv, key+"=") {
				v = kv[len(key)+1:]
			}
		}
		return v
	}
	for in, n := range map[string]int{"": 0, "2": 2, "x": 0, "-1": 0} {
		env := gitEnv([]string{"A=1", "GIT_CONFIG_COUNT=" + in})
		i := strconv.Itoa(n)
		if get(env, "A") != "1" || get(env, "GIT_CONFIG_COUNT") != strconv.Itoa(n+1) ||
			get(env, "GIT_CONFIG_KEY_"+i) != "core.fsmonitor" || get(env, "GIT_CONFIG_VALUE_"+i) != "false" {
			t.Errorf("%q: %v", in, env)
		}
	}
}

// logoutServer: релей и /api/logout; после выхода токен не принимается.
func logoutServer(t *testing.T) (srv *httptest.Server, connected chan string, revoked func() []string) {
	t.Helper()
	var mu sync.Mutex
	var tokens []string
	connected = make(chan string, 10)
	srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		token := strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")
		if r.URL.Path == "/api/logout" {
			mu.Lock()
			tokens = append(tokens, token)
			mu.Unlock()
			fmt.Fprint(w, "{}")
			return
		}
		c, err := websocket.Accept(w, r, nil)
		if err != nil {
			return
		}
		defer c.CloseNow()
		connected <- token
		for {
			if _, _, err := c.Read(r.Context()); err != nil {
				return
			}
		}
	}))
	t.Cleanup(srv.Close)
	return srv, connected, func() []string { mu.Lock(); defer mu.Unlock(); return append([]string{}, tokens...) }
}

func waitToken(t *testing.T, ch chan string, want string) {
	t.Helper()
	select {
	case got := <-ch:
		if got != want {
			t.Fatalf("подключился с %q", got)
		}
	case <-time.After(20 * time.Second):
		t.Fatal("агент не подключился")
	}
}

func homeOf(cmd *exec.Cmd) (home string) {
	for _, kv := range cmd.Env {
		if strings.HasPrefix(kv, "HOME=") {
			home = kv[5:]
		}
	}
	return home
}

func TestLogoutStopsRunningAgent(t *testing.T) {
	srv, connected, revoked := logoutServer(t)
	agent := agentCmd(t, srv.URL)
	var out strings.Builder
	agent.Stderr = &out
	if err := agent.Start(); err != nil {
		t.Fatal(err)
	}
	defer agent.Process.Kill()
	waitToken(t, connected, "tok")

	home := homeOf(agent)
	tmp := filepath.Join(home, ".config", "WorkDesk", "claude-agent-1.tmp")
	switch runtime.GOOS {
	case "darwin":
		tmp = filepath.Join(home, "Library", "Application Support", "WorkDesk", "claude-agent-1.tmp")
	case "windows":
		tmp = filepath.Join(home, "WorkDesk", "claude-agent-1.tmp")
	}
	if err := os.WriteFile(tmp, []byte(`{"token":"tok"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	logout := exec.Command(os.Args[0], "logout")
	logout.Env = agent.Env
	if b, err := logout.CombinedOutput(); err != nil {
		t.Fatalf("%v\n%s", err, b)
	}
	if got := revoked(); len(got) != 1 || got[0] != "tok" {
		t.Fatalf("на сервере отозвано: %v", got)
	}
	if _, err := os.Stat(tmp); err == nil {
		t.Fatal("временный файл остался")
	}
	done := make(chan error, 1)
	go func() { done <- agent.Wait() }()
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("код завершения: %v\n%s", err, out.String())
		}
	case <-time.After(20 * time.Second):
		t.Fatal("агент продолжает работать после выхода")
	}
	if len(connected) != 0 {
		t.Fatal("агент подключился ещё раз")
	}
}

// Сервер недоступен или файл настроек испорчен: на компьютере токен всё равно стирается.
func TestLogoutAlwaysErasesToken(t *testing.T) {
	for name, body := range map[string]string{"нет сервера": "", "испорченный файл": `{"token":"tok"`} {
		t.Run(name, func(t *testing.T) {
			run := agentCmd(t, "http://127.0.0.1:1")
			cmd := exec.Command(os.Args[0], "logout")
			cmd.Env = run.Env
			var files []string
			_ = filepath.Walk(homeOf(run), func(p string, i os.FileInfo, err error) error {
				if err == nil && i.Name() == "claude-agent.json" {
					files = append(files, p)
					if body != "" {
						return os.WriteFile(p, []byte(body), 0o600)
					}
				}
				return err
			})
			if b, err := cmd.CombinedOutput(); err != nil {
				t.Fatalf("%v\n%s", err, b)
			}
			clean := 0
			for _, f := range files {
				if b, _ := os.ReadFile(f); !strings.Contains(string(b), "tok\"") {
					clean++
				}
			}
			if clean != 1 { // agentCmd кладёт файл в папки всех систем, своя - одна
				t.Fatalf("очищено файлов: %d из %d", clean, len(files))
			}
		})
	}
}

// Вошли заново, пока агент работал: он переподключается с новым входом. Сервер при входе сначала отзывает прежний
// токен (закрывает соединение и отвечает 401), новый попадает в настройки позже.
func TestNewLoginReconnects(t *testing.T) {
	for name, revokes := range map[string]bool{"прежний токен действует": false, "прежний токен отозван раньше": true} {
		t.Run(name, func(t *testing.T) {
			connected := make(chan string, 10)
			revoke := make(chan struct{})
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				token := strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")
				old := revoke
				if token != "tok" {
					old = nil
				}
				select {
				case <-old:
					w.WriteHeader(http.StatusUnauthorized)
					return
				default:
				}
				c, err := websocket.Accept(w, r, nil)
				if err != nil {
					return
				}
				defer c.CloseNow()
				connected <- token
				ctx := c.CloseRead(r.Context())
				select {
				case <-ctx.Done():
				case <-old:
					_ = c.Close(4401, "")
				}
			}))
			defer srv.Close()
			agent := agentCmd(t, srv.URL)
			if err := agent.Start(); err != nil {
				t.Fatal(err)
			}
			defer func() { _ = agent.Process.Kill(); _ = agent.Wait() }()
			waitToken(t, connected, "tok")
			if revokes {
				close(revoke)
				time.Sleep(3 * time.Second)
			}
			home := homeOf(agent)
			b, _ := json.Marshal(Config{Server: srv.URL, Token: "tok2", Device: "1", Cwd: home})
			for _, d := range []string{filepath.Join(home, "Library", "Application Support"), filepath.Join(home, ".config"), home} {
				f := filepath.Join(d, "WorkDesk", "claude-agent.json")
				if err := os.WriteFile(f+".new", b, 0o600); err != nil {
					t.Fatal(err)
				}
				if err := os.Rename(f+".new", f); err != nil {
					t.Fatal(err)
				}
			}
			waitToken(t, connected, "tok2")
		})
	}
}
