package main

import (
	"bufio"
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"time"

	"golang.org/x/term"
)

type loginResponse struct {
	Type        string `json:"type"`
	AccessToken string `json:"access_token"`
	Error       string `json:"error"`
}

// login получает токен WorkDesk тем же запросом, что и клиент WorkDesk (POST /api/login).
// uuid отличается от uuid клиента, чтобы вход агента не завершал сеанс клиента на этом ПК.
func login(server, username, password, device string) (string, error) {
	host, _ := os.Hostname()
	body, _ := json.Marshal(map[string]any{
		"username": username, "password": password, "id": device, "uuid": "claude-agent-" + device,
		"autoLogin": true, "type": "account",
		"deviceInfo": map[string]string{"os": runtime.GOOS, "type": "claude-agent", "name": host},
	})
	client := &http.Client{Timeout: 30 * time.Second}
	resp, err := client.Post(strings.TrimRight(server, "/")+"/api/login", "application/json", bytes.NewReader(body))
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	var r loginResponse
	_ = json.Unmarshal(raw, &r)
	if resp.StatusCode != http.StatusOK {
		if r.Error != "" {
			return "", errors.New(r.Error)
		}
		return "", fmt.Errorf("сервер ответил %d", resp.StatusCode)
	}
	if r.Type != "access_token" || r.AccessToken == "" {
		return "", errors.New("нужна двухэтапная проверка: войдите через консоль, вход по коду агент пока не поддерживает")
	}
	return r.AccessToken, nil
}

// cmdLogout отзывает токен на сервере и стирает его на компьютере. Работающий агент замечает это сам (Config.changed).
// Локально стираем, даже если сервер не ответил или файл настроек испорчен.
func cmdLogout(cfg *Config) error {
	if err := cfg.loadToken(); err != nil {
		log.Print(err)
	}
	if cfg.Token != "" {
		if err := revoke(cfg); err != nil {
			log.Printf("%s: %v", cfg.Server, err)
		}
	}
	cfg.Token = ""
	if err := saveConfig(cfg); err != nil {
		return err
	}
	p, err := configPath()
	if err != nil {
		return err
	}
	tmp, _ := filepath.Glob(filepath.Join(filepath.Dir(p), "claude-agent-*.tmp")) // остаются после сбоя при записи
	for _, f := range tmp {
		if err := os.Remove(f); err != nil {
			return err
		}
	}
	return nil
}

func revoke(cfg *Config) error {
	req, err := http.NewRequest(http.MethodPost, strings.TrimRight(cfg.Server, "/")+"/api/logout", strings.NewReader("{}"))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+cfg.Token)
	resp, err := (&http.Client{Timeout: 10 * time.Second}).Do(req)
	if err != nil {
		return err
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("сервер ответил %d", resp.StatusCode)
	}
	return nil
}

func prompt(in *bufio.Reader, label string) string {
	fmt.Print(label)
	s, _ := in.ReadString('\n')
	return strings.TrimSpace(s)
}

func cmdLogin(cfg *Config, server, device string) error {
	if server != "" {
		cfg.Server = server
	}
	if device == "" {
		device = detectDeviceID()
	}
	in := bufio.NewReader(os.Stdin)
	if device == "" {
		device = prompt(in, "ID WorkDesk этого компьютера (окно программы WorkDesk): ")
	}
	if device == "" {
		return errors.New("не указан ID WorkDesk")
	}
	user := prompt(in, "Логин WorkDesk: ")
	fmt.Print("Пароль: ")
	pw, err := term.ReadPassword(int(os.Stdin.Fd()))
	fmt.Println()
	if err != nil {
		return err
	}
	token, err := login(cfg.Server, user, string(pw), device)
	if err != nil {
		return err
	}
	cfg.Token, cfg.Username, cfg.Device = token, user, device
	if filepath.IsAbs(claudeBin) {
		cfg.Claude = claudeBin
	}
	if err := saveConfig(cfg); err != nil {
		return err
	}
	fmt.Printf("Готово: компьютер %s привязан к учетной записи %s.\n", device, user)
	return nil
}
