package main

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"testing"

	"github.com/coder/websocket"
)

// После отзыва токена и замены другим экземпляром код 0: launchd с KeepAlive/SuccessfulExit=false не поднимет агент.
func TestFinalStopExitsWithZero(t *testing.T) {
	closeWith := func(code websocket.StatusCode) http.HandlerFunc {
		return func(w http.ResponseWriter, r *http.Request) {
			if c, err := websocket.Accept(w, r, nil); err == nil {
				_ = c.Close(code, "")
			}
		}
	}
	for name, h := range map[string]http.HandlerFunc{
		"токен отклонен":   func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusUnauthorized) },
		"токен отозван":    closeWith(4401),
		"другой экземпляр": closeWith(4001),
	} {
		t.Run(name, func(t *testing.T) {
			srv := httptest.NewServer(h)
			defer srv.Close()
			cmd := agentCmd(t, srv.URL)
			out, err := cmd.CombinedOutput()
			if err != nil {
				t.Fatalf("%v\n%s", err, out)
			}
		})
	}
}

// agentCmd — настоящий main агента с настройками во временной папке.
func agentCmd(t *testing.T, server string) *exec.Cmd {
	t.Helper()
	home := t.TempDir()
	cfg, _ := json.Marshal(Config{Server: server, Token: "tok", Device: "1", Cwd: home})
	for _, d := range []string{filepath.Join(home, "Library", "Application Support"), filepath.Join(home, ".config"), home} {
		_ = os.MkdirAll(filepath.Join(d, "WorkDesk"), 0o700)
		_ = os.WriteFile(filepath.Join(d, "WorkDesk", "claude-agent.json"), cfg, 0o600)
	}
	cmd := exec.CommandContext(context.Background(), os.Args[0], "run")
	cmd.Env = append(os.Environ(), "RUN_MAIN=1", "HOME="+home, "XDG_CONFIG_HOME=", "AppData="+home, "PATH=/usr/bin:/bin")
	return cmd
}
