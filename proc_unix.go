//go:build !windows

package main

import (
	"os"
	"os/exec"
	"syscall"
	"time"
)

// ownGroup: claude запускает команды и MCP-серверы; отдельная группа позволяет завершить их вместе с ним.
func ownGroup(cmd *exec.Cmd) { cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true} }

// stopTree просит группу процесса завершиться (SIGTERM), а оставшихся через grace завершает принудительно.
// Группу проверяем до конца: сам claude может выйти раньше запущенных им команд.
func stopTree(p *os.Process, grace time.Duration) {
	if syscall.Kill(-p.Pid, syscall.SIGTERM) != nil {
		_ = p.Kill() // группы нет: хотя бы сам процесс, если он еще жив
		return
	}
	for end := time.Now().Add(grace); time.Now().Before(end); time.Sleep(20 * time.Millisecond) {
		if syscall.Kill(-p.Pid, 0) != nil {
			return
		}
	}
	_ = syscall.Kill(-p.Pid, syscall.SIGKILL)
}
