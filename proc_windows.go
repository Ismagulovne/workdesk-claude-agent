//go:build windows

package main

import (
	"os"
	"os/exec"
	"sync"
	"syscall"
	"time"
	"unsafe"

	"golang.org/x/sys/windows"
)

// procTree: claude запускается приостановленным, помещается в Job Object и только потом продолжает работу, поэтому все его
// потомки остаются в этом задании. Остановка завершает задание целиком; если агент сам завершился аварийно, Windows
// закрывает задание и завершает всех.
type procTree struct {
	mu  sync.Mutex
	job windows.Handle
}

var ntResumeProcess = windows.NewLazySystemDLL("ntdll.dll").NewProc("NtResumeProcess")

func newTree() *procTree { return &procTree{} }

func (t *procTree) env(env []string) []string { return env }

func (t *procTree) attr() *syscall.SysProcAttr {
	return &syscall.SysProcAttr{CreationFlags: windows.CREATE_SUSPENDED}
}

func (t *procTree) prepare(cmd *exec.Cmd) {
	if cmd.SysProcAttr == nil {
		cmd.SysProcAttr = &syscall.SysProcAttr{}
	}
	cmd.SysProcAttr.CreationFlags |= windows.CREATE_SUSPENDED
}

// started: ошибка означает, что claude не запущен (приостановленный процесс завершён).
func (t *procTree) started(p *os.Process) error {
	err := t.adopt(p)
	if err != nil {
		_ = p.Kill()
		t.stop(0)
	}
	return err
}

func (t *procTree) adopt(p *os.Process) error {
	job, err := windows.CreateJobObject(nil, nil)
	if err != nil {
		return err
	}
	t.mu.Lock()
	t.job = job
	t.mu.Unlock()
	if err := killOnClose(job); err != nil {
		return err
	}
	h, err := windows.OpenProcess(windows.PROCESS_SET_QUOTA|windows.PROCESS_TERMINATE|windows.PROCESS_SUSPEND_RESUME, false, uint32(p.Pid))
	if err != nil {
		return err
	}
	defer windows.CloseHandle(h)
	if err := windows.AssignProcessToJobObject(job, h); err != nil {
		return err
	}
	if st, _, _ := ntResumeProcess.Call(uintptr(h)); st != 0 {
		return windows.NTStatus(st)
	}
	return nil
}

func killOnClose(job windows.Handle) error {
	var info windows.JOBOBJECT_EXTENDED_LIMIT_INFORMATION
	info.BasicLimitInformation.LimitFlags = windows.JOB_OBJECT_LIMIT_KILL_ON_JOB_CLOSE
	_, err := windows.SetInformationJobObject(job, windows.JobObjectExtendedLimitInformation,
		uintptr(unsafe.Pointer(&info)), uint32(unsafe.Sizeof(info)))
	return err
}

func (t *procTree) stop(time.Duration) {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.job != 0 {
		_ = windows.TerminateJobObject(t.job, 1)
		_ = windows.CloseHandle(t.job)
		t.job = 0
	}
}

// left: остались ли в задании процессы, когда claude вышел сам.
func (t *procTree) left() bool {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.job == 0 {
		return false
	}
	var info struct { // JOBOBJECT_BASIC_ACCOUNTING_INFORMATION
		TotalUserTime, TotalKernelTime, PeriodUserTime, PeriodKernelTime int64
		PageFaults, Total, Active, Terminated                            uint32
	}
	err := windows.QueryInformationJobObject(t.job, jobBasicAccounting, uintptr(unsafe.Pointer(&info)), uint32(unsafe.Sizeof(info)), nil)
	return err != nil || info.Active > 0
}

const jobBasicAccounting = 1 // JobObjectBasicAccountingInformation

func (t *procTree) release() { t.stop(0) }
