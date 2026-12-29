package main

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// fakeSecurity записывает аргументы и понимает команды, которыми пользуется агент.
func fakeSecurity(t *testing.T, save string) (*keychain, string) {
	dir := t.TempDir()
	sh := fmt.Sprintf(`#!/bin/bash
cd %q
echo "$@" >> args
case "$1" in
-i) read -r line; echo "$line" > stdin; %s;;
find-generic-password) [ -f item ] || exit 44; cat item; echo;;
delete-generic-password) [ -f item ] || exit 44; rm item;;
esac
`, dir, save)
	bin := filepath.Join(dir, "security")
	if err := os.WriteFile(bin, []byte(sh), 0o755); err != nil {
		t.Fatal(err)
	}
	return &keychain{bin: bin, service: "test.service"}, dir
}

func TestKeychainHidesToken(t *testing.T) {
	k, dir := fakeSecurity(t, `printf %s "${line##* }" | xxd -r -p > item`)
	const tok = `a"b $c\d.e`
	if err := k.Save(tok); err != nil {
		t.Fatal(err)
	}
	args, _ := os.ReadFile(filepath.Join(dir, "args"))
	if strings.Contains(string(args), "a\"b") || strings.Contains(string(args), "612262") {
		t.Fatalf("токен виден в аргументах: %s", args)
	}
	if in, _ := os.ReadFile(filepath.Join(dir, "stdin")); !strings.Contains(string(in), "-s test.service -a agent") {
		t.Fatalf("команда: %s", in)
	}
	if err := k.Delete(); err != nil {
		t.Fatal(err)
	}
	if err := k.Delete(); err != nil {
		t.Fatalf("повторное удаление: %v", err)
	}
	if _, err := k.Load(); err == nil {
		t.Fatal("удаленная запись прочитана")
	}
}

// security -i завершается успешно, даже если команда внутри не выполнилась.
func TestKeychainSaveIsVerified(t *testing.T) {
	k, _ := fakeSecurity(t, "true")
	if err := k.Save("tok"); err == nil {
		t.Fatal("несохраненный токен принят за сохраненный")
	}
}

// Настоящая связка ключей: только по явной просьбе, с отдельной тестовой записью.
func TestKeychainLive(t *testing.T) {
	if os.Getenv("WDC_KEYCHAIN_TEST") != "1" {
		t.Skip("WDC_KEYCHAIN_TEST=1 — проверка на настоящей связке ключей")
	}
	k := &keychain{bin: "/usr/bin/security", service: fmt.Sprintf("kz.workdesk.claude-agent.test-%d", os.Getpid())}
	defer k.Delete()
	for _, tok := range []string{"eyJ0b2tlbiI6MX0.a-b_c", "tok.2/+=\"$'", strings.Repeat("x9", keychainMaxToken/2)} {
		if err := k.Save(tok); err != nil {
			t.Fatalf("длина %d: %v", len(tok), err)
		}
	}
	if err := k.Save(strings.Repeat("x", keychainMaxToken+1)); err == nil {
		t.Fatal("слишком длинный токен принят")
	}
	if err := k.Delete(); err != nil {
		t.Fatal(err)
	}
	if _, err := k.Load(); err == nil {
		t.Fatal("запись осталась")
	}
}

func TestMacConfigPaths(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	oldClient := workdeskIDClient
	workdeskIDClient = ""
	t.Cleanup(func() { workdeskIDClient = oldClient })
	put := func(app, body string) {
		d := filepath.Join(home, "Library", "Preferences", app)
		_ = os.MkdirAll(d, 0o700)
		if err := os.WriteFile(filepath.Join(d, "WorkDesk.toml"), []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	if id := detectDeviceID(); id != "" {
		t.Fatalf("ID без клиента: %q", id)
	}
	put("com.carriez.WorkDesk", "id = '111111111'\n")
	if id := detectDeviceID(); id != "111111111" {
		t.Fatalf("старая папка: %q", id)
	}
	put("kz.workdesk.WorkDesk", "id = '222222222'\n")
	if id := detectDeviceID(); id != "222222222" {
		t.Fatalf("новая папка должна быть первой: %q", id)
	}

	// 1.5.4 хранит ID зашифрованным; прежний ID в старой папке не должен победить ответ клиента
	put("kz.workdesk.WorkDesk", "enc_id = 'xxx'\n")
	t.Setenv("FAKE_WORKDESK", "getid")
	workdeskIDClient = os.Args[0]
	if id := detectDeviceID(); id != "123456789" {
		t.Fatalf("взят устаревший ID: %q", id)
	}
}
