package main

import (
	"os"
	"syscall"
	"time"
	"unsafe"
)

var moveFileEx = syscall.NewLazyDLL("kernel32.dll").NewProc("MoveFileExW")

// rename replaces to with from, and returns only once the move is on the disk. Windows has no way to sync a folder, and
// os.Rename doesn't wait: after a power cut, the old file could be back.
//
// Windows also refuses while somebody has one of the two open. Virus scanners like to look at new files, so we try for a second.
func rename(from, to string) error {
	const replaceExisting, writeThrough = 0x1, 0x8
	f, err := syscall.UTF16PtrFromString(from)
	if err != nil {
		return err
	}
	t, err := syscall.UTF16PtrFromString(to)
	if err != nil {
		return err
	}
	for end := time.Now().Add(time.Second); ; time.Sleep(20 * time.Millisecond) {
		ok, _, err := moveFileEx.Call(uintptr(unsafe.Pointer(f)), uintptr(unsafe.Pointer(t)), replaceExisting|writeThrough)
		if ok != 0 {
			return nil
		}
		if !inUse(err) || time.Now().After(end) {
			return &os.LinkError{Op: "rename", Old: from, New: to, Err: err}
		}
	}
}
