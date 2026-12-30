//go:build !darwin && !windows

package main

func systemLang() string { return envLang() }
