//go:build darwin

package main

import (
	"fmt"
	"time"

	"golang.org/x/sys/unix"
)

// scanEvery: окружение чужого процесса macOS не показывает, поэтому потомков замечаем по ходу работы.
const scanEvery = 200 * time.Millisecond

const statZombie = 5 // SZOMB, sys/proc.h

func listProcs() (r []proc, err error) {
	all, err := unix.SysctlKinfoProcSlice("kern.proc.uid", unix.Getuid())
	if err != nil {
		return nil, err
	}
	for _, k := range all {
		if k.Proc.P_stat == statZombie {
			continue
		}
		pid := int(k.Proc.P_pid)
		sid, err := unix.Getsid(pid)
		if err != nil {
			continue
		}
		r = append(r, proc{pid: pid, ppid: int(k.Eproc.Ppid), pgid: int(k.Eproc.Pgid), sid: sid,
			start: fmt.Sprint(k.Proc.P_starttime.Sec, ".", k.Proc.P_starttime.Usec)})
	}
	return r, nil
}

func hasMark(int, string) bool { return false }
