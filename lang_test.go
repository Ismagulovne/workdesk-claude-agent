package main

import (
	"strings"
	"testing"
)

func TestLangIndex(t *testing.T) {
	for tag, want := range map[string]int{
		"ru-KZ": 0, "ru_RU.UTF-8": 0, "kk-KZ": 1, "kk_KZ.UTF-8": 1, "kz": 1, "en-US": 2, "de": 2, "": 2,
	} {
		if got := langIndex(tag); got != want {
			t.Errorf("%q: %d, нужно %d", tag, got, want)
		}
	}
}

// У каждого сообщения три непустых перевода; в тексте нет кавычек и переводов строк (уходит в журнал и JSON).
func TestMessagesComplete(t *testing.T) {
	for key, m := range messages {
		for i, v := range m {
			if strings.TrimSpace(v) == "" || strings.ContainsAny(v, "\"\n") {
				t.Errorf("%s[%d]: %q", key, i, v)
			}
		}
	}
	if msg("нет такого") != "нет такого" {
		t.Error("неизвестный ключ")
	}
	for _, k := range []string{"no_answer", "interrupted"} {
		if msg(k) == k {
			t.Errorf("%s без текста", k)
		}
	}
}
