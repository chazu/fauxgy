// Command fauxgy is a stand-in for the Antigravity CLI (agy). It accepts the
// agy command line that axo uses and prints agy's stream-json events, but it
// sends the work to the DeepSeek API.
package main

import (
	"os"

	"github.com/chazu/fauxgy/internal/cli"
)

func main() {
	os.Exit(cli.Run(os.Args[1:], os.Environ(), os.Stdout, os.Stderr))
}
