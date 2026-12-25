//go:build !windows

package main

import (
	"os"
	"syscall"
)

// onlyWeWereTold: SIGTERM is sent to one process. Ctrl+C reaches every program in the terminal.
func onlyWeWereTold(sig os.Signal) bool { return sig == syscall.SIGTERM }

// exitCode is the program's own, or what a shell says if a signal ended it: 128 and the number of the signal.
func exitCode(s *os.ProcessState) int {
	if w, ok := s.Sys().(syscall.WaitStatus); ok && w.Signaled() {
		return 128 + int(w.Signal())
	}
	return s.ExitCode()
}
