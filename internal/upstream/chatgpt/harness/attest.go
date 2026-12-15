package harness

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"time"
)

// StoreAttestation is the store file's state as the live evidence records it:
// a sha256 of the bytes, the modification time and the size. It is an
// attestation, valid only with a record that the Codex CLI was not run during
// the window.
type StoreAttestation struct {
	SHA256 string    `json:"sha256"`
	MTime  time.Time `json:"mtime_utc"`
	Size   int64     `json:"size"`
}

// AttestStore reads the file at path (the location codexstore reports) read-only
// and returns its sha256, mtime (UTC) and size. The bytes are hashed in process
// as they stream and are kept nowhere. An error names no content.
func AttestStore(path string) (StoreAttestation, error) {
	f, err := os.Open(path)
	if err != nil {
		return StoreAttestation{}, errors.New("harness: the store file could not be opened for attestation")
	}
	defer f.Close()
	fi, err := f.Stat()
	if err != nil {
		return StoreAttestation{}, errors.New("harness: the store file could not be examined for attestation")
	}
	if !fi.Mode().IsRegular() {
		return StoreAttestation{}, errors.New("harness: the store location is not a regular file")
	}
	hash := sha256.New()
	n, err := io.Copy(hash, f)
	if err != nil {
		return StoreAttestation{}, errors.New("harness: the store file could not be read for attestation")
	}
	if n != fi.Size() {
		return StoreAttestation{}, fmt.Errorf("harness: the store file changed while it was being read (%d of %d bytes)", n, fi.Size())
	}
	return StoreAttestation{SHA256: hex.EncodeToString(hash.Sum(nil)), MTime: fi.ModTime().UTC(), Size: fi.Size()}, nil
}
