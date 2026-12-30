//go:build windows

package main

import (
	"os"
	"os/exec"
	"syscall"
	"testing"
	"time"

	"golang.org/x/sys/windows"
)

func detach(cmd *exec.Cmd) {
	cmd.SysProcAttr = &syscall.SysProcAttr{CreationFlags: windows.CREATE_NEW_PROCESS_GROUP | windows.DETACHED_PROCESS}
}

func pidAlive(pid int) bool {
	h, err := windows.OpenProcess(windows.SYNCHRONIZE, false, uint32(pid))
	if err != nil {
		return false
	}
	defer windows.CloseHandle(h)
	st, err := windows.WaitForSingleObject(h, 0)
	return err == nil && st == uint32(windows.WAIT_TIMEOUT)
}

// Агент завершили принудительно: Windows закрывает задание и завершает claude с командами.
func TestKilledAgentLeavesNothing(t *testing.T) {
	file := useLongRun(t, "owner")
	cmd := exec.Command(os.Args[0])
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 1000 && len(filePids(file)) < 4; i++ {
		time.Sleep(20 * time.Millisecond)
	}
	pids := filePids(file)
	_ = cmd.Process.Kill()
	_ = cmd.Wait()
	if len(pids) < 4 {
		t.Fatalf("запустились не все: %v", pids)
	}
	wantDead(t, pids, 5*time.Second)
}
