package main

import "os"

// onlyWeWereTold: never on Windows. Ctrl+C and a closed window reach every program in the window, and there's no polite signal that
// we could pass on: Python programs end from it without cleaning up.
func onlyWeWereTold(os.Signal) bool { return false }

func exitCode(s *os.ProcessState) int { return s.ExitCode() }
