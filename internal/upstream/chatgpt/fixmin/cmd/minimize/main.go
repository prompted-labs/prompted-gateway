// Command minimize turns a directory of captured .sse streams into committable
// fixtures: for each name.sse in -in it writes -out/<mapped>.sse, where -map
// lists "source-stem=committed-name" pairs. It prints, for each, the stems and
// the sha256 of source and result (hashes only, never a value), and refuses to
// write a result that fails the fixture scan. It reads and writes only the paths
// it is given, and makes no network call.
package main

import (
	"crypto/sha256"
	"flag"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/prompted-labs/prompted-gateway/internal/upstream/chatgpt/fixmin"
)

func main() {
	in := flag.String("in", "", "directory holding the captured .sse files")
	out := flag.String("out", "", "directory to write the minimized fixtures to")
	mapping := flag.String("map", "", "comma-separated source-stem=committed-name pairs")
	flag.Parse()
	if *in == "" || *out == "" || *mapping == "" {
		fmt.Fprintln(os.Stderr, "usage: minimize -in DIR -out DIR -map stem=name,...")
		os.Exit(2)
	}
	for _, pair := range strings.Split(*mapping, ",") {
		stem, name, ok := strings.Cut(pair, "=")
		if !ok || stem == "" || name == "" || strings.ContainsAny(stem+name, `/\`) {
			fmt.Fprintln(os.Stderr, "bad -map pair")
			os.Exit(2)
		}
		src, err := os.ReadFile(filepath.Join(*in, stem+".sse"))
		if err != nil {
			fmt.Fprintf(os.Stderr, "%s: cannot read\n", stem)
			os.Exit(1)
		}
		min, err := fixmin.Minimize(src)
		if err != nil {
			fmt.Fprintln(os.Stderr, stem+": "+err.Error())
			os.Exit(1)
		}
		if v := fixmin.Scan(min); len(v) > 0 {
			fmt.Fprintf(os.Stderr, "%s: result fails the fixture scan (%d findings)\n", stem, len(v))
			for _, f := range v {
				fmt.Fprintln(os.Stderr, "  "+f.String()) // where and why; never the value
			}
			os.Exit(1)
		}
		if err := os.WriteFile(filepath.Join(*out, name+".sse"), min, 0o644); err != nil {
			fmt.Fprintf(os.Stderr, "%s: cannot write\n", name)
			os.Exit(1)
		}
		fmt.Printf("%s %x -> %s %x\n", stem, sha256.Sum256(src), name, sha256.Sum256(min))
	}
}
