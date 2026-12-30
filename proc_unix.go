//go:build !windows

package main

import (
	"os"
	"os/exec"
	"sync"
	"syscall"
	"time"
)

// proc - процесс системы. start отличает его от другого процесса, который позже получил тот же номер.
type proc struct {
	pid, ppid, pgid, sid int
	start                string
}

// procTree: claude запускает команды в отдельных сеансах, поэтому одной группы процессов мало. Потомков ищем по родителю,
// по группе claude, по сеансу уже известных потомков и по метке в окружении (Linux).
type procTree struct {
	mark string

	mu    sync.Mutex
	root  int
	known map[int]string // pid -> start
	empty bool           // никого не осталось; номера могли достаться чужим процессам, больше не ищем
	quit  chan struct{}
	once  sync.Once
}

func newTree() *procTree { return &procTree{mark: randomID(), quit: make(chan struct{})} }

func (t *procTree) env(env []string) []string { return withMark(env, t.mark) }

func (t *procTree) attr() *syscall.SysProcAttr { return nil }

func (t *procTree) prepare(cmd *exec.Cmd) { cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true} }

func (t *procTree) started(p *os.Process) error {
	t.mu.Lock()
	t.root = p.Pid
	t.mu.Unlock()
	t.scan()
	if scanEvery > 0 {
		go func() { // метки окружения нет: потомка надо заметить, пока жив его родитель
			tick := time.NewTicker(scanEvery)
			defer tick.Stop()
			for {
				select {
				case <-t.quit:
					return
				case <-tick.C:
					t.scan()
				}
			}
		}()
	}
	return nil
}

// scan обновляет список живых потомков и возвращает их номера.
func (t *procTree) scan() []int {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.empty || t.root == 0 {
		return nil
	}
	// Процесс, запущенный во время обхода, в список мог не попасть: «никого» засчитываем с третьего раза подряд
	for i := 0; i < 3; i++ {
		if pids := t.scanOnce(); len(pids) > 0 {
			return pids
		}
	}
	t.empty = true
	return nil
}

func (t *procTree) scanOnce() []int {
	all, err := listProcs()
	if err != nil { // списка нет: останавливаем хотя бы известных
		pids := []int{}
		for pid := range t.known {
			pids = append(pids, pid)
		}
		return pids
	}
	self, mySid := os.Getpid(), 0
	for _, p := range all {
		if p.pid == self {
			mySid = p.sid
		}
	}
	own, sids := map[int]string{}, map[int]bool{}
	add := func(p proc) {
		own[p.pid] = p.start
		if p.sid > 0 && p.sid != mySid {
			sids[p.sid] = true
		}
	}
	for _, p := range all {
		if p.pid == self || p.pid <= 1 {
			continue
		}
		start, known := t.known[p.pid]
		if known && start == p.start || p.pgid == t.root || hasMark(p.pid, t.mark) {
			add(p)
		}
	}
	for more := true; more; {
		more = false
		for _, p := range all {
			if _, ok := own[p.pid]; ok || p.pid == self || p.pid <= 1 {
				continue
			}
			if _, child := own[p.ppid]; child || sids[p.sid] {
				add(p)
				more = true
			}
		}
	}
	if len(own) > 0 {
		t.known = own
	}
	pids := make([]int, 0, len(own))
	for pid := range own {
		pids = append(pids, pid)
	}
	return pids
}

func (t *procTree) left() bool { return len(t.scan()) > 0 }

// stop просит всех завершиться (SIGTERM), а оставшихся через grace завершает принудительно.
func (t *procTree) stop(grace time.Duration) {
	defer t.release()
	for _, pid := range t.scan() {
		_ = syscall.Kill(pid, syscall.SIGTERM)
	}
	for end := time.Now().Add(grace); time.Now().Before(end); time.Sleep(50 * time.Millisecond) {
		if !t.left() {
			return
		}
	}
	for i := 0; i < 40; i++ { // новые могли появиться, пока завершали прежних
		pids := t.scan()
		if len(pids) == 0 {
			return
		}
		for _, pid := range pids {
			_ = syscall.Kill(pid, syscall.SIGKILL)
		}
		time.Sleep(25 * time.Millisecond)
	}
}

func (t *procTree) release() { t.once.Do(func() { close(t.quit) }) }
