package main

import (
	"context"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"time"
)

// claudeDirs — куда ставят Claude Code: при автозапуске (launchd, systemd) этих папок в PATH нет.
func claudeDirs() []string {
	home, _ := os.UserHomeDir()
	if runtime.GOOS == "windows" || home == "" {
		return nil
	}
	return []string{
		filepath.Join(home, ".local", "bin"),
		filepath.Join(home, ".claude", "local"),
		"/opt/homebrew/bin",
		"/usr/local/bin",
		filepath.Join(home, ".npm-global", "bin"),
		filepath.Join(home, ".bun", "bin"),
		filepath.Join(home, ".volta", "bin"),
	}
}

// findClaude: PATH, затем путь, запомненный при входе, затем обычные папки установки. Пусто — не найден.
func findClaude(saved string, dirs []string) string {
	if p, err := exec.LookPath("claude"); err == nil {
		if abs, err := filepath.Abs(p); err == nil {
			return abs
		}
		return p
	}
	candidates := []string{}
	if filepath.IsAbs(saved) {
		candidates = append(candidates, saved)
	}
	for _, d := range dirs {
		candidates = append(candidates, filepath.Join(d, "claude"))
	}
	for _, c := range candidates {
		if p, err := exec.LookPath(c); err == nil {
			return p
		}
	}
	return ""
}

// useClaude задает claudeBin и добавляет его папку в PATH: claude из npm запускается через node рядом с ним.
func useClaude(bin string) {
	claudeBin = bin
	dir := filepath.Dir(bin)
	if !filepath.IsAbs(dir) {
		return
	}
	path := os.Getenv("PATH")
	for _, d := range filepath.SplitList(path) {
		if d == dir {
			return
		}
	}
	if path != "" {
		path += string(os.PathListSeparator)
	}
	_ = os.Setenv("PATH", path+dir)
}

func claudeOutput(args ...string) ([]byte, error) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, claudeBin, args...)
	cmd.WaitDelay = time.Second
	hideWindow(cmd)
	return cmd.Output()
}

// claudeInfo: версия CLI и подтвержденный вход. Вход спрашиваем у самого Claude Code: на macOS учетные данные
// лежат в связке ключей. Если версия старая и ответить не может — смотрим файл учетных данных.
func claudeInfo() (string, bool) {
	out, err := claudeOutput("--version")
	if err != nil {
		return "", false
	}
	v := strings.TrimSpace(string(out))
	if logged, known := claudeAuth(); known {
		return v, logged
	}
	if os.Getenv("ANTHROPIC_API_KEY") != "" {
		return v, true
	}
	home, _ := os.UserHomeDir()
	_, err = os.Stat(filepath.Join(home, ".claude", ".credentials.json"))
	return v, err == nil
}

// claudeAuth читает `claude auth status`. Сначала справка: старый claude принял бы «auth status» за вопрос.
func claudeAuth() (logged, known bool) {
	help, err := claudeOutput("auth", "status", "--help")
	if err != nil || !strings.Contains(string(help), "claude auth status") {
		return false, false
	}
	out, _ := claudeOutput("auth", "status") // без входа код завершения 1, ответ все равно в stdout
	var st struct {
		LoggedIn *bool `json:"loggedIn"`
	}
	if json.Unmarshal(out, &st) != nil || st.LoggedIn == nil {
		return false, false
	}
	return *st.LoggedIn, true
}
