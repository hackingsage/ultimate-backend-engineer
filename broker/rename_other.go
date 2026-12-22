//go:build !windows

package main

import "os"

// rename replaces to with from. The name is safe once the folder is synced: see SyncDir.
func rename(from, to string) error { return os.Rename(from, to) }
