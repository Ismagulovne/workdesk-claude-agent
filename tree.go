package main

import "os"

// procTree - claude и всё, что он запустил: остановка сеанса завершает всех.
// Порядок: newTree, env и prepare (attr) до запуска, started сразу после. Когда claude вышел сам, left говорит, остались ли
// его фоновые команды: они работают до конца сеанса. stop завершает всех, release - когда завершать некого.
// Что именно считается потомком, зависит от системы: proc_unix.go, proc_windows.go.

// markEnv - переменная с номером запуска: на Linux по ней находится потомок, который ушёл в свой сеанс и потерял родителя.
const markEnv = "WORKDESK_CLAUDE_RUN"

func withMark(env []string, mark string) []string {
	if env == nil {
		env = os.Environ()
	}
	return append(env, markEnv+"="+mark)
}
