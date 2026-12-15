// Package harness is the live-evidence harness: the one writer of archived
// evidence for the live test runs and the one place a real credential is
// handled in process, so that no record the repository keeps can carry one.
//
// What it does:
//
//   - holds the live token and account id in process only. They are obtained
//     through codexstore (LoadCredentials), which exports no accessor, by letting
//     the store's own authorizer stamp a request that is never sent. Nothing here
//     prints, logs, formats or archives them: the Harness renders as its type name
//     under every fmt verb, and every error names a kind of leak, never a value.
//   - writes every archive to <thing>/<YYYY-MM-DD>/<HHMMSSZ>_<slug>.<ext> (UTC)
//     under the archive directory the live runner writes to (test-output),
//     never overwriting an existing file (Archive).
//   - before writing, redacts credential shapes, seals, encrypted_content values, the
//     run-time home directory (replaced by a tilde) and the account name (Redact).
//   - after writing, reads the file back and scans it for the verbatim in-memory
//     token, account id and any encrypted_content value seen this run, for a
//     surviving home directory or account name, and (through the injected Scan
//     function) for the content-scan column of the credential coverage matrix.
//     On any hit it removes the file it just wrote and fails with a *LeakError.
//   - has a check mode (Check) that applies the same cleaning and scans to files
//     archived by other means, such as Claude Code transcripts.
//   - computes the store's sha256, mtime and size in process (AttestStore), and
//     archives evidence records that state how the run was authorized, with
//     request counts and no payload (ArchiveEvidence).
//   - starts a process itself and archives its stderr through the same writer
//     (StartProcess, Process.ArchiveStderr); the harness never archives the
//     stderr of a process it did not start.
//
// Build tag and opt-in. This package is built by default so that its offline
// checks (over a synthetic store) run in `make check`. Everything that touches
// the real store or is meant for a live run sits in _test.go files under the
// `live` build tag and is skipped unless the live opt-in variable is set to 1;
// the opt-in is read only there.
//
// The content-scan engine is not imported here: it lives in internal/gates,
// which is tooling and which no shipped package may import. The caller injects
// it as Config.Scan, and New refuses a nil one, so a harness cannot exist
// without the scan. The pattern set in this package's redactor is a second
// rendering of the same credential shapes (as the log redactor is a third); a
// test here iterates the credential coverage matrix and requires the redactor's
// output to pass the real content scan. The matrix is in internal/gates
// (coverage.go); its rows are numbered C-1 to C-13, one per credential shape.
package harness
