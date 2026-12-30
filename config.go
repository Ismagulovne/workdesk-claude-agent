package main

import (
	"context"
	"encoding/json"
	"errors"
	"log"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"time"
)

const defaultServer = "https://workdesk.kz"

type Config struct {
	Server   string `json:"server"`
	Token    string `json:"token,omitempty"`
	Keychain bool   `json:"token_in_keychain,omitempty"` // токен в связке ключей, а не в этом файле
	Username string `json:"username"`
	Device   string `json:"device"`
	Cwd      string `json:"cwd"`
	watch    bool   // следить за файлом настроек: выход и новый вход действуют и на работающий агент
	Claude   string `json:"claude,omitempty"` // где был claude при входе: для автозапуска без PATH
}

func configPath() (string, error) {
	dir, err := os.UserConfigDir()
	if err != nil {
		return "", err
	}
	return filepath.Join(dir, "WorkDesk", "claude-agent.json"), nil
}

func readConfig() (*Config, error) {
	p, err := configPath()
	if err != nil {
		return nil, err
	}
	b, err := os.ReadFile(p)
	if errors.Is(err, os.ErrNotExist) {
		return &Config{Server: defaultServer}, nil
	}
	if err != nil {
		return nil, err
	}
	c := &Config{}
	if err := json.Unmarshal(b, c); err != nil {
		return nil, err
	}
	if c.Server == "" {
		c.Server = defaultServer
	}
	return c, nil
}

// changed: в файле настроек уже другой вход или его нет. Файл не прочитался - считаем, что всё по-прежнему.
func (c *Config) changed() bool {
	f, err := readConfig()
	if err != nil || !c.watch {
		return false
	}
	return f.Server != c.Server || f.Username != c.Username || f.Device != c.Device || f.Keychain != c.Keychain ||
		!c.Keychain && f.Token != c.Token
}

// reload возвращает текущий вход из настроек; пустой Token - компьютер отвязан.
func (c *Config) reload() (*Config, error) {
	f, err := readConfig()
	if err != nil {
		return nil, err
	}
	if err := f.loadToken(); err != nil {
		return nil, err
	}
	f.Cwd, f.watch = c.Cwd, c.watch
	return f, nil
}

func loadConfig() (*Config, error) {
	c, err := readConfig()
	if err != nil {
		return nil, err
	}
	if secrets != nil && c.Token != "" { // файл прежней версии: переносим токен из открытого вида
		if err := saveConfig(c); err != nil {
			log.Printf("%s: %v", msg("token_left"), err)
		}
	}
	return c, nil
}

// loadToken достает токен из связки ключей, если он там.
func (c *Config) loadToken() error {
	if c.Token != "" || !c.Keychain || secrets == nil {
		return nil
	}
	t, err := secrets.Load()
	if err != nil {
		return err
	}
	c.Token = t
	return nil
}

// saveConfig пишет файл только для владельца. Токен — в системное хранилище, если оно есть, иначе в этот же файл.
func saveConfig(c *Config) (err error) {
	p, err := configPath()
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(p), 0o700); err != nil {
		return err
	}
	f := *c
	if secrets != nil {
		if c.Token == "" {
			// файл очищаем, даже если запись не удалилась: в нем мог остаться токен прежней версии
			defer func() {
				if derr := secrets.Delete(); err == nil {
					err = derr
				}
			}()
		} else if err := secrets.Save(c.Token); err != nil {
			return err
		}
		f.Token, f.Keychain = "", c.Token != ""
	}
	b, _ := json.MarshalIndent(f, "", "  ")
	// через временный файл: сбой на полпути не портит настройки, а права 0600 не зависят от старого файла
	tmp, err := os.CreateTemp(filepath.Dir(p), "claude-agent-*.tmp")
	if err != nil {
		return err
	}
	defer os.Remove(tmp.Name())
	_, err = tmp.Write(b)
	if cerr := tmp.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		return err
	}
	if err := os.Rename(tmp.Name(), p); err != nil {
		return err
	}
	c.Keychain = f.Keychain
	return nil
}

var idLine = regexp.MustCompile(`(?m)^\s*id\s*=\s*['"]?([0-9]{6,12})['"]?\s*$`)

// workdeskConfigFiles — где клиент WorkDesk (форк RustDesk, APP_NAME=WorkDesk) хранит свой ID.
func workdeskConfigFiles() []string {
	home, _ := os.UserHomeDir()
	switch runtime.GOOS {
	case "windows":
		files := []string{}
		if a := os.Getenv("APPDATA"); a != "" {
			files = append(files, filepath.Join(a, "WorkDesk", "config", "WorkDesk.toml"))
		}
		sys := os.Getenv("SystemRoot")
		if sys == "" {
			sys = `C:\Windows`
		}
		return append(files,
			filepath.Join(sys, `ServiceProfiles\LocalService\AppData\Roaming\WorkDesk\config\WorkDesk.toml`),
			filepath.Join(sys, `System32\config\systemprofile\AppData\Roaming\WorkDesk\config\WorkDesk.toml`))
	case "darwin":
		files := []string{}
		for _, h := range []string{home, "/var/root"} {
			for _, app := range []string{"kz.workdesk.WorkDesk", "com.carriez.WorkDesk"} { // с 1.5.4 и раньше
				files = append(files, filepath.Join(h, "Library", "Preferences", app, "WorkDesk.toml"))
			}
		}
		return files
	default:
		return []string{
			filepath.Join(home, ".config", "WorkDesk", "WorkDesk.toml"),
			"/root/.config/WorkDesk/WorkDesk.toml",
		}
	}
}

// detectDeviceID читает ID WorkDesk этого компьютера; пусто, если клиент не установлен.
func detectDeviceID() string {
	// сначала сам клиент: с 1.5.4 в файле только enc_id, а в старой папке мог остаться прежний ID
	if id := clientDeviceID(workdeskIDClient); id != "" {
		return id
	}
	for _, f := range workdeskConfigFiles() {
		b, err := os.ReadFile(f)
		if err != nil {
			continue
		}
		if m := idLine.FindSubmatch(b); m != nil {
			return string(m[1])
		}
	}
	return ""
}

// workdeskIDClient — клиент, у которого можно спросить ID: в файле он теперь зашифрован (enc_id).
// Только macOS: на других системах не проверяли. RustDesk.app не спрашиваем: у обычного RustDesk свой ID.
var workdeskIDClient = map[string]string{"darwin": "/Applications/WorkDesk.app/Contents/MacOS/WorkDesk"}[runtime.GOOS]

var idOnly = regexp.MustCompile(`(?m)^\s*([0-9]{6,12})\s*$`)

func clientDeviceID(bin string) string {
	if bin == "" {
		return ""
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, bin, "--get-id")
	cmd.WaitDelay = time.Second
	hideWindow(cmd)
	out, err := cmd.Output()
	if err != nil {
		return ""
	}
	if m := idOnly.FindSubmatch(out); m != nil {
		return string(m[1])
	}
	return ""
}
