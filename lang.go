package main

import (
	"os"
	"strings"
	"sync"
)

// Сообщения агента, которые видит человек (терминал, лента чата на телефоне), - на языке системы: ru, kk, иначе en.
// Тексты утверждены владельцем 30.12.2026. Телефону к причине закрытия вопроса добавляется код (askClosedCode),
// чтобы приложение показало её на своём языке; текст остаётся для прежних версий приложения.
var messages = map[string][3]string{ // ru, kk, en
	"no_answer": {"Нет ответа с телефона. Действие не выполнено.",
		"Телефоннан жауап жоқ. Әрекет орындалмады.",
		"No answer from the phone. The action was not performed."},
	// Отказы для Claude, видны и человеку в ленте чата (q-wd-frazy2, пункты 1-2)
	"denied": {"Пользователь запретил это действие. Предложи другой способ или остановись.",
		"Пайдаланушы бұл әрекетке тыйым салды. Басқа жол ұсын немесе тоқта.",
		"The user denied this action. Suggest another way or stop."},
	"too_large": {"Действие слишком большое, чтобы показать его на телефоне целиком. Раздели его на части.",
		"Әрекет телефонда толық көрсету үшін тым үлкен. Оны бөліктерге бөл.",
		"The action is too large to show on the phone in full. Split it into parts."},
	"interrupted":    {"Сеанс прерван", "Сеанс үзілді", "Session interrupted"},
	"session_closed": {"Сеанс закрыт", "Сеанс жабылды", "Session closed"},
	"unclear":        {"Непонятный запрос разрешения", "Рұқсат сұрауы түсініксіз", "Unclear permission request"},
	"no_agent": {"Нет связи с агентом WorkDesk. Действие не выполнено.",
		"WorkDesk агентімен байланыс жоқ. Әрекет орындалмады.",
		"No connection to the WorkDesk agent. The action was not performed."},
	"keychain":         {"связка ключей", "кілттер бумасы", "keychain"},
	"keychain_locked": {"связка ключей: токен не сохранен; если она закрыта, выполните security unlock-keychain и повторите вход",
		"кілттер бумасы: токен сақталмады; ол құлыпталса, security unlock-keychain орындап, қайта кіріңіз",
		"keychain: token not saved; if it is locked, run security unlock-keychain and sign in again"},
	"keychain_long":    {"связка ключей: слишком длинный токен", "кілттер бумасы: токен тым ұзын", "keychain: token too long"},
	"token_left":       {"токен остался в файле настроек", "токен баптаулар файлында қалды", "token left in the settings file"},
}

var (
	langOnce sync.Once
	langIdx  int
)

// msg - текст на языке системы. Неизвестный ключ возвращается как есть.
func msg(key string) string {
	m, ok := messages[key]
	if !ok {
		return key
	}
	langOnce.Do(func() { langIdx = langIndex(systemLang()) })
	return m[langIdx]
}

func langIndex(tag string) int {
	tag = strings.ToLower(strings.TrimSpace(tag))
	switch {
	case strings.HasPrefix(tag, "ru"):
		return 0
	case strings.HasPrefix(tag, "kk"), strings.HasPrefix(tag, "kz"):
		return 1
	}
	return 2
}

// envLang: WORKDESK_LANG (для проверки), затем переменные локали; C и POSIX - не язык.
func envLang() string {
	for _, k := range []string{"WORKDESK_LANG", "LC_ALL", "LC_MESSAGES", "LANG"} {
		if v := os.Getenv(k); v != "" && v != "C" && v != "POSIX" && !strings.HasPrefix(v, "C.") {
			return v
		}
	}
	return ""
}
