//go:build unix

package fp

import (
	"io/fs"
	"os"
	"syscall"
)

// ownedByCurrentUser reports whether the directory belongs to the running user.
func ownedByCurrentUser(info fs.FileInfo) bool {
	st, ok := info.Sys().(*syscall.Stat_t)
	return ok && int(st.Uid) == os.Getuid()
}
