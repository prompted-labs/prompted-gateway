// Package livetracer is the live entry point of the ChatGPT route tracer. It is
// the only code in the repository that can send a request to the ChatGPT
// upstream, and it exists only as test code.
//
// This file holds the package clause and this comment, nothing else. Every other
// file of the directory is a _test.go file that starts with the build constraint
// "live", so at the default tag the directory has no test binary at all and
// nothing here can run. A check in internal/gates (RunLiveRunnerGate) keeps that
// shape.
//
// One invocation sends: the tag, the opt-in variable set to exactly 1, the exact
// anchored run name of the live test, and an explicit count of 1 (main_test.go).
// Anything else, including the tag with no opt-in, behaves like every other test
// binary that can reach the ChatGPT transport: HOME and the store location are
// pinned to a temporary tree and name resolution is refused and counted.
//
// The runner stays on the production transport and authorizer: it sets no
// header, builds no request and holds no HTTP client. It adds only walls around
// them: a request ceiling in a counting wrapper, a DNS-layer wrapper that lets
// exactly the pinned host be asked for, stop rules, a whole-run deadline, a
// closed list of terminal lines and a checked fixture directory.
package livetracer
