// Command batonic is the entry point for the local orchestration engine.
package main

import (
	"fmt"
	"io"
	"os"

	"github.com/xiefenga/batonic/internal/cli"
)

var version = "dev"

func run(args []string, out, errOut io.Writer) int {
	if err := cli.Execute(args, version, out, errOut); err != nil {
		fmt.Fprintln(errOut, err)
		return 2
	}
	return 0
}

func main() {
	os.Exit(run(os.Args[1:], os.Stdout, os.Stderr))
}
