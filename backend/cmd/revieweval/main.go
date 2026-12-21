//go:build revieweval

// revieweval is the standalone, zero-Yearning-config 1:1 batch checkpoint evaluation CLI.
// It supports two subcommands:
//   - record: capture an immutable revieweval-bundle-v1 snapshot from live PG18 + target DBs
//   - run:    execute a corpus offline (from --bundle) or against live target DBs (--live-db) without PG18
package main

import (
	"fmt"
	"os"
)

func main() {
	if len(os.Args) < 2 {
		usage()
		os.Exit(2)
	}
	var err error
	switch os.Args[1] {
	case "record":
		err = cmdRecord(os.Args[2:])
	case "run":
		err = cmdRun(os.Args[2:])
	case "-h", "--help", "help":
		usage()
		return
	default:
		fmt.Fprintf(os.Stderr, "unknown subcommand %q\n\n", os.Args[1])
		usage()
		os.Exit(2)
	}
	if err != nil {
		fmt.Fprintf(os.Stderr, "revieweval %s failed: %v\n", os.Args[1], err)
		os.Exit(1)
	}
}

func usage() {
	fmt.Fprintln(os.Stderr, "usage: revieweval <record|run> [flags]")
	fmt.Fprintln(os.Stderr, "  record  --corpus <path> [--workdir <dir>] [--out <path>] [--analyze]")
	fmt.Fprintln(os.Stderr, "  run     --bundle <path> --corpus <path> --base-url <url> --model <name> [options]")
}
