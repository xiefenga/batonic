// Command batonic is the entry point for the local orchestration engine.
package main

import (
	"io"
	"os"

	"github.com/xiefenga/batonic/internal/cli"
	"github.com/xiefenga/batonic/internal/platform/github"
)

var version = "dev"

func run(args []string, out, errOut io.Writer) int {
	if err := cli.Execute(args, version, out, errOut); err != nil {
		return 2
	}
	return 0
}

func main() {
	if handled, code := github.RunHelper(); handled {
		os.Exit(code)
	}
	os.Exit(run(os.Args[1:], os.Stdout, os.Stderr))
}
