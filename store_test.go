package main

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

type memStore struct {
	token string
	fail  error
}

func (m *memStore) Save(t string) error {
	if m.fail != nil {
		return m.fail
	}
	m.token = t
	return nil
}
func (m *memStore) Load() (string, error) { return m.token, m.fail }
func (m *memStore) Delete() error         { m.token = ""; return m.fail }

// useStore подменяет хранилище токена и папку настроек.
func useStore(t *testing.T, s secretStore) string {
	t.Helper()
	old := secrets
	secrets = s
	t.Cleanup(func() { secrets = old })
	dir := t.TempDir()
	t.Setenv("HOME", dir)
	t.Setenv("XDG_CONFIG_HOME", dir)
	t.Setenv("AppData", dir)
	p, err := configPath()
	if err != nil {
		t.Fatal(err)
	}
	return p
}

func TestTokenGoesToSecretStore(t *testing.T) {
	m := &memStore{}
	p := useStore(t, m)
	c := &Config{Server: "http://x", Token: "секрет-1", Username: "u", Device: "123456789"}
	if err := saveConfig(c); err != nil {
		t.Fatal(err)
	}
	b, _ := os.ReadFile(p)
	if strings.Contains(string(b), "секрет-1") || m.token != "секрет-1" {
		t.Fatalf("токен в файле: %s", b)
	}
	if c.Token != "секрет-1" {
		t.Fatal("saveConfig изменил настройки в памяти")
	}
	got, err := loadConfig()
	if err != nil || got.loadToken() != nil || got.Token != "секрет-1" || got.Username != "u" {
		t.Fatalf("после чтения: %+v %v", got, err)
	}
	got.Token = "" // logout
	if err := saveConfig(got); err != nil {
		t.Fatal(err)
	}
	if again, _ := loadConfig(); m.token != "" || again.loadToken() != nil || again.Token != "" || again.Keychain {
		t.Fatalf("после выхода: %+v, хранилище %q", again, m.token)
	}
}

func TestPlainTokenMigrates(t *testing.T) {
	m := &memStore{}
	p := useStore(t, m)
	b, _ := json.Marshal(map[string]string{"server": "http://x", "token": "старый", "username": "u", "device": "1"})
	_ = os.MkdirAll(filepath.Dir(p), 0o700)
	if err := os.WriteFile(p, b, 0o644); err != nil {
		t.Fatal(err)
	}

	m.fail = errors.New("закрыто") // хранилище недоступно: токен не теряем
	c, err := loadConfig()
	if err != nil || c.Token != "старый" {
		t.Fatalf("токен потерян: %+v %v", c, err)
	}
	if b, _ := os.ReadFile(p); !strings.Contains(string(b), "старый") {
		t.Fatal("токен стерт из файла, хотя никуда не сохранен")
	}

	m.fail = nil
	if c, err = loadConfig(); err != nil || c.Token != "старый" || m.token != "старый" {
		t.Fatalf("перенос: %+v %v", c, err)
	}
	if b, _ := os.ReadFile(p); strings.Contains(string(b), "старый") {
		t.Fatalf("токен остался в файле: %s", b)
	}
	if left, _ := filepath.Glob(filepath.Join(filepath.Dir(p), "*.tmp")); len(left) > 0 {
		t.Fatalf("временные файлы: %v", left)
	}
}

func TestTokenStaysInFileWithoutStore(t *testing.T) {
	useStore(t, nil)
	if err := saveConfig(&Config{Token: "tok"}); err != nil {
		t.Fatal(err)
	}
	if c, err := loadConfig(); err != nil || c.Token != "tok" || c.Keychain {
		t.Fatalf("%+v %v", c, err)
	}
}

// Выход очищает файл, даже если связка ключей недоступна.
func TestLogoutClearsFileOnStoreError(t *testing.T) {
	m := &memStore{fail: errors.New("закрыто")}
	p := useStore(t, m)
	_ = os.MkdirAll(filepath.Dir(p), 0o700)
	_ = os.WriteFile(p, []byte(`{"token":"старый"}`), 0o600)
	c, err := loadConfig()
	if err != nil {
		t.Fatal(err)
	}
	c.Token = ""
	if err := saveConfig(c); err == nil {
		t.Fatal("ошибка удаления скрыта")
	}
	if b, _ := os.ReadFile(p); strings.Contains(string(b), "старый") {
		t.Fatalf("токен остался в файле: %s", b)
	}
}
