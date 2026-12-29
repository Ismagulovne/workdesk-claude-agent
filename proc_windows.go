//go:build windows

package main

import (
	"os"
	"os/exec"
	"time"
)

func ownGroup(*exec.Cmd) {}

func stopTree(p *os.Process, _ time.Duration) { _ = p.Kill() }
