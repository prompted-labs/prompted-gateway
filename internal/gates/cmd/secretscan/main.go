// Command secretscan is the credential-leak gate behind `make secret-scan`
// (the secret-scan column of the credential coverage matrix). It walks the
// secret-scan scope of the repository, applies the secret-scan patterns with match-level
// exclusion, and exits 1 on any hit.
//
// With -diff it instead reads a unified diff on standard input and checks the
// added lines of every file, which scans staged changes before they are committed:
//
//	git diff --cached -U0 -- <paths> | go run ./internal/gates/cmd/secretscan -diff
//
// With -print-ere it prints the line-level extended regular expression the
// Makefile's SECRET_PATTERN holds (a superset rendering for `grep -E`; a test
// keeps the two equal).
//
// A hit is reported by file, line, pattern and a masked prefix; the matched
// text is never printed whole.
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
	diff := flag.Bool("diff", false, "check the added lines of a unified diff read on standard input")
	printERE := flag.Bool("print-ere", false, "print the line-level ERE rendering of the secret-scan patterns")
	flag.Parse()
	if *printERE {
		fmt.Println(gates.SecretPatternERE())
		return 0
	}

	var hits []gates.SecretScanHit
	var err error
	if *diff {
		hits, err = gates.ScanAddedLines(os.Stdin)
	} else {
		var root string
		root, err = gates.FindRoot(".")
		if err == nil {
			fmt.Println("secret-scan: scanning for real leaked-credential shapes (credential coverage matrix, secret-scan column)...")
			hits, err = gates.RunSecretScan(root)
		}
	}
	if err != nil {
		fmt.Fprintln(os.Stderr, "secret-scan:", err)
		return 2
	}
	if len(hits) > 0 {
		for _, h := range hits {
			fmt.Println(h)
		}
		fmt.Println("secret-scan FAILED: possible real credential leak (see hits above)")
		return 1
	}
	fmt.Println("secret-scan PASSED: zero real-credential hits")
	return 0
}
