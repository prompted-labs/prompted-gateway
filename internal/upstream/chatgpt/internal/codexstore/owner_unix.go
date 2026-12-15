//go:build unix

package codexstore

import (
	"os"
	"syscall"
)

// fileOwner returns the owning uid of an opened file's info.
func fileOwner(fi os.FileInfo) (int, bool) {
	st, ok := fi.Sys().(*syscall.Stat_t)
	if !ok {
		return 0, false
	}
	return int(st.Uid), true
}
