// Package gates holds the repository's mechanical gates: the file-population
// walker, the self-match helpers every gate pattern is built with, the
// credential coverage matrix with its secret and content scans, the .dockerignore
// lint, the source gates for the ChatGPT route, the CI wiring gate, and the
// documentation gates that tie the README, docs and .env.example to the code.
//
// Each gate file opens with a comment that says what it checks and what it can
// and cannot see; this table says where to look first:
//
//	walk, selfmatch                      population walker, Join and Bracket, Fold
//	dockerignore, envkeys                .dockerignore lint, environment keys read by the code
//	docpublish_gates, docsync_gates      doc publish-flag gate, README and docs against the code
//	coverage, scan_patterns              the credential coverage matrix and the shared line patterns
//	secretscan, contentscan              `make secret-scan` and `make content-scan`
//	genuine_gates, oracle                reasoning-spelling and construction gates, the genuine-thinking oracle
//	credential_gates, codexstore_gates   credential source gates, the login-store read-only gate
//	shipped_sources_gate                 the shipped source set and the login-store import allowlist
//	shipped_closure_gate, ciwiring_gate  import closure of cmd/gateway, CI step and action-pin wiring
//	chatgptwire_gates, exposure_gates    ChatGPT wiring and replay-off gates, exposure source gates
//	transport_*, tracer_*                the ChatGPT transport rules and tracer rules
//	livetracer_*, nonet_gates            the live-runner gates, the no-name-resolution gate for test binaries
//	logging_gates                        the logging source gate
//
// cmd/ holds the two command mains (contentscan, secretscan); each has an
// exit-code test that runs the built command.
//
// The package is standard library only and is test and tooling code: nothing
// under cmd/gateway imports it.
//
// Self-match rule: no gate pattern or absence assertion may spell a watched
// token whole in source text, because the gate files are themselves part of the
// scanned population and no allowlist entry is ever granted for them. Build
// every watched token with Join, Bracket or Fold from this package.
package gates
