// Command contentscan is the content-scan gate (`make content-scan`). It applies
// the content value patterns and the credential-bearing key layer to files at
// every extension and exits 1 on any hit.
//
// With path arguments it scans exactly those files and directories (repository-
// relative, or absolute under the root). With none it scans every tracked or
// trackable file in the default scope: docs/, testdata/ at any depth,
// .env.example and aliases.example.json.
//
// A hit is reported by file, line, pattern and a masked prefix; the matched
// text is never printed whole. There is no allowance list: a placeholder value
// or the synthetic marker is excluded at match level by the pattern table, and
// nothing else is.
//
// Exit codes: 0 clean, 1 a hit, 2 an error.
package main

import (
	"flag"
	"fmt"
	"os"

	"github.com/prompted-labs/prompted-gateway/internal/gates"
)

func main() {
	os.Exit(run())
}

func run() int {
	flag.Parse()
	root, err := gates.FindRoot(".")
	if err != nil {
		fmt.Fprintln(os.Stderr, "content-scan:", err)
		return 2
	}
	fmt.Println("content-scan: scanning for credential shapes and credential-bearing keys...")
	hits, err := gates.RunContentScan(root, flag.Args())
	if err != nil {
		fmt.Fprintln(os.Stderr, "content-scan:", err)
		return 2
	}
	if len(hits) > 0 {
		for _, h := range hits {
			fmt.Println(h)
		}
		fmt.Println("content-scan FAILED: possible credential in documentation, fixtures or example config (see hits above)")
		return 1
	}
	fmt.Println("content-scan PASSED: zero hits")
	return 0
}
