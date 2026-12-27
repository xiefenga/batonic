// Command batonic is the entry point for the local orchestration engine.
package main

import (
	"fmt"
	"io"
	"os"
)

var version = "dev"

const help = `Batonic — local-first orchestration for coding agents

Usage:
  batonic help       Show this message
  batonic version    Print the build version

Early development. Workflow execution is not available yet.
`

func run(args []string, out, errOut io.Writer) int {
	if len(args) == 0 {
		fmt.Fprint(out, help)
		return 0
	}
	if len(args) == 1 {
		switch args[0] {
		case "help", "-h", "--help":
			fmt.Fprint(out, help)
			return 0
		case "version", "--version":
			fmt.Fprintln(out, "batonic", version)
			return 0
		}
	}
	fmt.Fprintln(errOut, "Invalid arguments. Run 'batonic help' for usage.")
	return 2
}

func main() {
	os.Exit(run(os.Args[1:], os.Stdout, os.Stderr))
}
