//go:build windows

package main

import (
	"os"
	"syscall"
)

// systemLang на Windows: язык интерфейса пользователя (основной язык LANGID: 0x19 русский, 0x3F казахский).
func systemLang() string {
	if v := os.Getenv("WORKDESK_LANG"); v != "" {
		return v
	}
	r, _, _ := syscall.NewLazyDLL("kernel32.dll").NewProc("GetUserDefaultUILanguage").Call()
	switch r & 0x3ff {
	case 0x19:
		return "ru"
	case 0x3f:
		return "kk"
	}
	return "en"
}
