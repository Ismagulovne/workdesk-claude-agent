package main

import (
	"os"
	"os/exec"
	"regexp"
	"time"
)

var appleLangRe = regexp.MustCompile(`[A-Za-z]{2,3}(?:[-_][A-Za-z0-9]+)*`)

// systemLang на Mac: язык интерфейса (AppleLanguages), LANG терминала часто en_US даже при русской системе.
func systemLang() string {
	if v := os.Getenv("WORKDESK_LANG"); v != "" {
		return v
	}
	cmd := exec.Command("/usr/bin/defaults", "read", "-g", "AppleLanguages")
	done := make(chan []byte, 1)
	go func() { out, _ := cmd.Output(); done <- out }()
	select {
	case out := <-done:
		if m := appleLangRe.Find(out); m != nil {
			return string(m)
		}
	case <-time.After(2 * time.Second):
		if cmd.Process != nil {
			_ = cmd.Process.Kill()
		}
	}
	return envLang()
}
