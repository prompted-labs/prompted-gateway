//go:build !unix

package codexstore

import "os"

// fileOwner has no answer off Unix, so the owner check fails closed (the store
// is refused as not owned by the current user).
func fileOwner(os.FileInfo) (int, bool) { return 0, false }
