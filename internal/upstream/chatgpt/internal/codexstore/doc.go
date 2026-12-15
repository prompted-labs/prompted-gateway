// Package codexstore is the gateway's reader of the Codex CLI login store. It
// is read-only: it never writes to the store.
//
// What it does:
//
//   - resolves the store location (the CODEX_HOME directory, else the
//     "$HOME/.codex" directory) with one rule shared by ValidateEnv and Open, so
//     the startup check and the reader cannot disagree;
//   - opens auth.json read-only and checks the opened descriptor: regular file,
//     owned by the current user, no group or other permission bits, at most 1 MiB;
//   - decodes exactly three fields and presence-checks a fourth, refuses API-key
//     mode, and keeps the access token and account id only in the redacting
//     Secret type;
//   - runs the re-read machine: early expiry with a 60 s skew, a proactive
//     re-read in the last 5 minutes, one re-read per 30 s floor shared by every
//     caller, one retry after an upstream 401 and never a second;
//   - authorizes each outbound attempt: the authorizer pins scheme, host and
//     path, refuses a Host override or a pre-set credential header, and only then
//     sets the two credential headers.
//
// What it never does: write, rename, chmod, lock or create anything in the
// store directory; run a subprocess; read a keyring; refresh a token; contact
// any host; export the token or the account id as a string or a byte slice. A
// source gate in internal/gates keeps each of those true of the source text.
//
// The package is standard library plus internal/observability (the log
// vocabulary).
package codexstore
