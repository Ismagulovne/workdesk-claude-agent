// workdesk-claude — агент WorkDesk+Claude: дает телефону доступ к Claude Code на этом компьютере
// через сервер WorkDesk. Протокол: console/docs/CLAUDE_RELAY.md в репозитории WorkDesk.
package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"log"
	"net/http"
	"net/url"
	"os"
	"os/signal"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/coder/websocket"
)

var version = "0.2.0"

func usage() {
	fmt.Fprint(os.Stderr, `WorkDesk+Claude агент `+version+`

  workdesk-claude login [-server URL] [-device ID]   привязать компьютер к учетной записи WorkDesk
  workdesk-claude run [-cwd ПАПКА] [-workdesk ПУТЬ|off]  подключиться и ждать команд с телефона
  workdesk-claude status                             показать настройки и наличие Claude Code
  workdesk-claude logout                             отвязать компьютер

Claude Code должен быть установлен на этом компьютере, вход в него — вашим аккаунтом Claude (claude, затем /login).
`)
}

func main() {
	log.SetFlags(log.LstdFlags)
	if len(os.Args) < 2 {
		usage()
		os.Exit(2)
	}
	if os.Args[1] == permServerCmd && len(os.Args) == 3 { // запускает claude, см. permission.go
		if err := runPermissionServer(os.Args[2], os.Stdin, os.Stdout); err != nil {
			log.Fatal(err)
		}
		return
	}
	cfg, err := loadConfig()
	if err != nil && os.Args[1] == "logout" { // испорченный файл не должен мешать стереть токен
		log.Printf("настройки: %v", err)
		cfg, err = &Config{Server: defaultServer, Keychain: secrets != nil}, nil
	}
	if err != nil {
		log.Fatalf("настройки: %v", err)
	}
	fs := flag.NewFlagSet(os.Args[1], flag.ExitOnError)
	server := fs.String("server", "", "адрес сервера WorkDesk")
	device := fs.String("device", "", "ID WorkDesk этого компьютера")
	cwd := fs.String("cwd", "", "папка по умолчанию для Claude Code")
	claude := fs.String("claude", "", "путь к claude, если его нет в PATH")
	wd := fs.String("workdesk", "", "доступ Claude к другим устройствам через WorkDesk --mcp: auto — найти установленный WorkDesk, или путь к нему; по умолчанию выключено")
	_ = fs.Parse(os.Args[2:])
	if *claude != "" {
		if p, err := filepath.Abs(*claude); err == nil && strings.ContainsAny(*claude, `/\`) {
			*claude = p // claude запускается в папке сеанса: относительный путь там не найдется
		}
		useClaude(*claude)
	} else if p := findClaude(cfg.Claude, claudeDirs()); p != "" {
		useClaude(p)
	}
	switch *wd {
	case "", "off":
	default:
		bin := *wd
		if bin == "auto" {
			bin = detectWorkdesk()
		}
		if bin == "" {
			log.Print("WorkDesk не найден: доступ Claude к другим устройствам выключен")
		} else if err := probeMcp(bin, 15*time.Second); err != nil {
			log.Printf("WorkDesk %s не поддерживает --mcp (%v): обновите клиент WorkDesk; доступ к другим устройствам выключен", bin, err)
		} else {
			workdeskBin = bin
		}
	}

	switch os.Args[1] {
	case "login":
		if err := cmdLogin(cfg, *server, *device); err != nil {
			log.Fatalf("вход не выполнен: %v", err)
		}
	case "logout":
		if err := cmdLogout(cfg); err != nil {
			log.Fatal(err)
		}
		fmt.Println("Компьютер отвязан.")
	case "status":
		v, logged := claudeInfo()
		fmt.Printf("Сервер: %s\nУчетная запись: %s\nID WorkDesk: %s\nClaude Code: %s (вход: %v)\nWorkDesk для Claude (--mcp): %s\n",
			cfg.Server, orDash(cfg.Username), orDash(cfg.Device), orDash(v), logged, orDash(workdeskBin))
	case "run":
		if err := cfg.loadToken(); err != nil {
			log.Fatal(err)
		}
		if cfg.Token == "" {
			log.Fatal("сначала выполните: workdesk-claude login")
		}
		if *cwd != "" {
			cfg.Cwd = *cwd
		}
		if cfg.Cwd == "" {
			cfg.Cwd, _ = os.UserHomeDir()
		}
		cfg.watch = true
		// SIGTERM присылают launchd и systemd, SIGHUP — закрытие окна терминала
		sigs := []os.Signal{os.Interrupt, syscall.SIGTERM}
		if !signal.Ignored(syscall.SIGHUP) { // запуск через nohup
			sigs = append(sigs, syscall.SIGHUP)
		}
		ctx, stop := signal.NotifyContext(context.Background(), sigs...)
		defer stop()
		if err := runForever(ctx, cfg); err != nil {
			// Код 0: перезапуск ничего не исправит, и автозапуск (KeepAlive, SuccessfulExit=false) не поднимет агент снова.
			log.Print(err)
		}
	default:
		usage()
		os.Exit(2)
	}
}

func orDash(s string) string {
	if s == "" {
		return "—"
	}
	return s
}

func wsURL(cfg *Config) (string, error) {
	u, err := url.Parse(strings.TrimRight(cfg.Server, "/") + "/api/claude/ws")
	if err != nil {
		return "", err
	}
	switch u.Scheme {
	case "https":
		u.Scheme = "wss"
	case "http":
		u.Scheme = "ws"
	}
	q := u.Query()
	q.Set("role", "agent")
	q.Set("device", cfg.Device)
	u.RawQuery = q.Encode()
	return u.String(), nil
}

var (
	errUnauthorized = errors.New("сервер отклонил токен: выполните workdesk-claude login заново")
	errLoggedOut    = errors.New("Компьютер отвязан.")
	errReplaced     = errors.New("этот компьютер подключился к серверу из другого окна агента; это окно завершает работу")
)

// runForever переподключается, пока его не остановят (nil) или пока сервер не откажет окончательно (ошибка).
func runForever(ctx context.Context, cfg *Config) error {
	backoff := time.Second
	for ctx.Err() == nil {
		start := time.Now()
		err := runWatched(ctx, cfg)
		if cfg.watch && ctx.Err() == nil && (cfg.changed() || errors.Is(err, errUnauthorized)) {
			fresh := newLogin(ctx, cfg, errors.Is(err, errUnauthorized))
			if fresh != nil && fresh.Token == "" {
				return errLoggedOut
			}
			if fresh != nil { // за это время вошли заново
				cfg = fresh
				continue
			}
		}
		if errors.Is(err, errUnauthorized) || errors.Is(err, errReplaced) {
			return err
		}
		if ctx.Err() != nil {
			return nil
		}
		if time.Since(start) > time.Minute {
			backoff = time.Second
		}
		log.Printf("соединение потеряно (%v), повтор через %s", err, backoff)
		select {
		case <-ctx.Done():
			return nil
		case <-time.After(backoff):
		}
		if backoff < time.Minute {
			backoff *= 2
		}
	}
	return nil
}

// loginWait - сколько ждать новый вход после отказа: при повторном login сервер отзывает прежний токен раньше,
// чем новый попадает в настройки.
const loginWait = 15 * time.Second

// newLogin возвращает настройки, если в них другой вход или выход (пустой Token), иначе nil. С wait ждет их появления.
func newLogin(ctx context.Context, cfg *Config, wait bool) *Config {
	deadline := time.Now().Add(loginWait)
	for {
		if fresh, err := cfg.reload(); err == nil && (fresh.Token == "" || fresh.Token != cfg.Token || cfg.changed()) {
			return fresh
		}
		if !wait || time.Now().After(deadline) {
			return nil
		}
		select {
		case <-ctx.Done():
			return nil
		case <-time.After(watchEvery):
		}
	}
}

// watchEvery - как часто работающий агент проверяет, не отвязали ли компьютер.
const watchEvery = time.Second

// runWatched - одно подключение; обрывается, если в настройках выход или другой вход.
func runWatched(ctx context.Context, cfg *Config) error {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	if cfg.watch {
		go func() {
			tick := time.NewTicker(watchEvery)
			defer tick.Stop()
			for {
				select {
				case <-ctx.Done():
					return
				case <-tick.C:
					if cfg.changed() {
						cancel()
						return
					}
				}
			}
		}()
	}
	return runOnce(ctx, cfg)
}

type session interface{ Close() }

func runOnce(ctx context.Context, cfg *Config) error {
	u, err := wsURL(cfg)
	if err != nil {
		return err
	}
	c, resp, err := websocket.Dial(ctx, u, &websocket.DialOptions{
		HTTPHeader: http.Header{"Authorization": {"Bearer " + cfg.Token}},
	})
	if err != nil {
		if resp != nil && resp.StatusCode == http.StatusUnauthorized {
			return errUnauthorized
		}
		return err
	}
	defer c.CloseNow()
	c.SetReadLimit(1 << 20)

	var wmu sync.Mutex
	send := func(m map[string]any) {
		b := fitMessage(m)
		wmu.Lock()
		defer wmu.Unlock()
		wctx, cancel := context.WithTimeout(ctx, 30*time.Second)
		defer cancel()
		_ = c.Write(wctx, websocket.MessageText, b)
	}

	host, _ := os.Hostname()
	v, logged := claudeInfo()
	send(map[string]any{"t": "hello", "hostname": host, "os": runtime.GOOS + "/" + runtime.GOARCH,
		"agent_version": version, "claude_version": v, "claude_logged_in": logged, "cwd": cfg.Cwd})
	log.Printf("подключен к %s как %s (ID %s), Claude Code: %s, WorkDesk --mcp: %s", cfg.Server, cfg.Username, cfg.Device, orDash(v), orDash(workdeskBin))

	// Close ждет завершения claude, поэтому идет в стороне от чтения; выходим, только когда закрыты все сеансы.
	sessions := map[string]session{}
	var closing sync.WaitGroup
	closeSession := func(s session) {
		closing.Add(1)
		go func() {
			defer closing.Done()
			s.Close()
		}()
	}
	defer func() {
		for _, s := range sessions {
			closeSession(s)
		}
		closing.Wait()
	}()

	for {
		_, data, err := c.Read(ctx)
		if err != nil {
			switch websocket.CloseStatus(err) {
			case 4001:
				return errReplaced
			case 4401:
				return errUnauthorized
			}
			return err
		}
		var m struct {
			T          string `json:"t"`
			Sid        string `json:"sid"`
			Mode       string `json:"mode"`
			Cwd        string `json:"cwd"`
			Resume     string `json:"resume"`
			Permission string `json:"permission"`
			Cols, Rows int
			Text       string `json:"text"`
			Data       string `json:"data"`
			ID         string `json:"id"`
			Allow      bool   `json:"allow"`
		}
		if json.Unmarshal(data, &m) != nil || m.Sid == "" {
			continue
		}
		dir := m.Cwd
		if dir == "" {
			dir = cfg.Cwd
		}
		switch m.T {
		case "open":
			if old := sessions[m.Sid]; old != nil {
				old.Close() // сервер выдает новые sid, это на всякий случай
				delete(sessions, m.Sid)
			}
			if m.Mode == "term" {
				t, err := startTerm(m.Sid, dir, m.Cols, m.Rows, send)
				if err != nil {
					send(map[string]any{"t": "exit", "sid": m.Sid, "code": -1, "error": "не удалось запустить терминал: " + err.Error()})
					continue
				}
				sessions[m.Sid] = t
			} else {
				sessions[m.Sid] = newChatSession(m.Sid, dir, m.Permission, m.Resume, send)
			}
			send(map[string]any{"t": "opened", "sid": m.Sid, "mode": m.Mode})
			log.Printf("сеанс %s открыт (%s, %s)", m.Sid, m.Mode, dir)
		case "input":
			if s, ok := sessions[m.Sid].(*chatSession); ok {
				s.Input(m.Text)
			}
		case "answer":
			if s, ok := sessions[m.Sid].(*chatSession); ok {
				s.Answer(m.ID, m.Allow)
			}
		case "interrupt":
			if s, ok := sessions[m.Sid].(*chatSession); ok {
				s.Interrupt()
			}
		case "in":
			if s, ok := sessions[m.Sid].(*termSession); ok {
				s.In(m.Data)
			}
		case "resize":
			if s, ok := sessions[m.Sid].(*termSession); ok {
				s.Resize(m.Cols, m.Rows)
			}
		case "close":
			if s := sessions[m.Sid]; s != nil {
				closeSession(s)
				delete(sessions, m.Sid)
				log.Printf("сеанс %s закрыт", m.Sid)
			}
		}
	}
}
