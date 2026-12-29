package main

import (
	"os"
	"path/filepath"
	"runtime"
	"testing"
)

func TestClientDeviceID(t *testing.T) {
	t.Setenv("FAKE_WORKDESK", "getid")
	old := workdeskIDClient
	workdeskIDClient = os.Args[0]
	t.Cleanup(func() { workdeskIDClient = old })
	t.Setenv("HOME", t.TempDir()) // в файле настроек ID нет: клиент хранит его зашифрованным
	t.Setenv("APPDATA", t.TempDir())
	t.Setenv("SystemRoot", t.TempDir())
	if id := detectDeviceID(); id != "123456789" {
		t.Fatalf("ID от клиента: %q", id)
	}
	if id := clientDeviceID(filepath.Join(t.TempDir(), "нет")); id != "" {
		t.Fatalf("ID от несуществующего клиента: %q", id)
	}
}

func script(t *testing.T, dir, body string) string {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("нужен sh")
	}
	p := filepath.Join(dir, "claude")
	if err := os.WriteFile(p, []byte("#!/bin/sh\n"+body), 0o755); err != nil {
		t.Fatal(err)
	}
	return p
}

func TestFindClaude(t *testing.T) {
	inPath, saved, usual := t.TempDir(), t.TempDir(), t.TempDir()
	pathBin, savedBin, usualBin := script(t, inPath, ""), script(t, saved, ""), script(t, usual, "")

	t.Setenv("PATH", "/usr/bin:/bin") // как у launchd
	if p := findClaude("", []string{t.TempDir()}); p != "" {
		t.Fatalf("найден несуществующий claude: %q", p)
	}
	if p := findClaude("", []string{t.TempDir(), usual}); p != usualBin {
		t.Fatalf("обычная папка: %q", p)
	}
	if p := findClaude(savedBin, []string{usual}); p != savedBin {
		t.Fatalf("запомненный путь: %q", p)
	}
	if p := findClaude(filepath.Join(saved, "удален"), []string{usual}); p != usualBin {
		t.Fatalf("устаревший запомненный путь: %q", p)
	}
	if p := findClaude("claude", nil); p != "" {
		t.Fatalf("относительный путь из настроек: %q", p)
	}

	old := claudeBin
	t.Cleanup(func() { claudeBin = old })
	useClaude(usualBin)
	useClaude(usualBin)
	if got := os.Getenv("PATH"); got != "/usr/bin:/bin:"+usual {
		t.Fatalf("PATH: %q", got)
	}
	t.Setenv("PATH", inPath)
	if p := findClaude(savedBin, []string{usual}); p != pathBin {
		t.Fatalf("PATH должен быть первым: %q", p)
	}
}

func TestClaudeInfoLogin(t *testing.T) {
	old := claudeBin
	t.Cleanup(func() { claudeBin = old })
	t.Setenv("ANTHROPIC_API_KEY", "")
	t.Setenv("HOME", t.TempDir())
	dir := t.TempDir()
	cases := []struct {
		name, body string
		want       bool
	}{
		{"вошел", `case "$*" in --version) echo 2.1;; *--help) echo "Usage: claude auth status";; *) echo '{"loggedIn": true}';; esac`, true},
		{"не вошел", `case "$*" in --version) echo 2.1;; *--help) echo "Usage: claude auth status";; *) echo '{"loggedIn": false}'; exit 1;; esac`, false},
		{"непонятный ответ", `case "$*" in --version) echo 2.1;; *--help) echo "Usage: claude auth status";; *) echo привет;; esac`, false},
		// старый claude: «auth status» ушло бы вопросом модели, поэтому после справки его не запускаем
		{"старая версия", `case "$*" in --version) echo 1.0;; *--help) echo "Usage: claude [options] [prompt]";; *) echo x > ` + filepath.Join(dir, "asked") + `;; esac`, false},
	}
	for _, c := range cases {
		claudeBin = script(t, dir, c.body)
		if v, logged := claudeInfo(); v == "" || logged != c.want {
			t.Errorf("%s: версия %q, вход %v", c.name, v, logged)
		}
	}
	if _, err := os.Stat(filepath.Join(dir, "asked")); err == nil {
		t.Error("старому claude задан вопрос «auth status»")
	}
}
