package main

import (
	"context"
	"encoding/hex"
	"errors"
	"fmt"
	"os/exec"
	"strings"
	"time"
)

func init() { secrets = &keychain{bin: "/usr/bin/security", service: "kz.workdesk.claude-agent"} }

// keychain хранит токен отдельной записью в «Связке ключей» через системную программу security (сборка без CGO).
// Обращается только к своей записи: service + account.
type keychain struct{ bin, service string }

const (
	keychainAccount  = "agent"
	keychainNotFound = 44   // errSecItemNotFound
	keychainMaxToken = 1800 // строка команды security -i — до 4096 символов, а токен идет в hex
)

func (k *keychain) run(stdin string, args ...string) (string, error) {
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	cmd := exec.CommandContext(ctx, k.bin, args...)
	if stdin != "" {
		cmd.Stdin = strings.NewReader(stdin)
	}
	out, err := cmd.Output()
	return strings.TrimSpace(string(out)), err
}

// Save передает токен через stdin (`security -i`): в аргументах его увидел бы любой процесс в списке ps.
func (k *keychain) Save(token string) error {
	if len(token) > keychainMaxToken {
		return errors.New("связка ключей: слишком длинный токен")
	}
	_, err := k.run(fmt.Sprintf("add-generic-password -U -s %s -a %s -l \"WorkDesk+Claude\" -X %s\n",
		k.service, keychainAccount, hex.EncodeToString([]byte(token))), "-i")
	if err != nil {
		return fmt.Errorf("связка ключей: %w", err)
	}
	// security -i не сообщает об ошибке команды кодом завершения, поэтому сверяем запись
	if got, err := k.Load(); err != nil || got != token {
		return errors.New("связка ключей: токен не сохранен; если она закрыта, выполните security unlock-keychain и повторите вход")
	}
	return nil
}

func (k *keychain) Load() (string, error) {
	out, err := k.run("", "find-generic-password", "-s", k.service, "-a", keychainAccount, "-w")
	if err != nil {
		return "", fmt.Errorf("связка ключей: %w", err)
	}
	return out, nil
}

func (k *keychain) Delete() error {
	_, err := k.run("", "delete-generic-password", "-s", k.service, "-a", keychainAccount)
	var ee *exec.ExitError
	if errors.As(err, &ee) && ee.ExitCode() == keychainNotFound {
		return nil
	}
	if err != nil {
		return fmt.Errorf("связка ключей: %w", err)
	}
	return nil
}
