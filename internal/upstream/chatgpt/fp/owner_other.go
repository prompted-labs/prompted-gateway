//go:build !unix

package fp

import "io/fs"

// ownedByCurrentUser: other systems have no uid in the file mode; the mode check
// of checkDir stands alone there.
func ownedByCurrentUser(fs.FileInfo) bool { return true }
