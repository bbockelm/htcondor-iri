package main

import (
	"errors"
	"flag"
	"fmt"
	"io"
)

// runResource is the resource command group.
func runResource(args []string, stdout, stderr io.Writer) int {
	if len(args) == 0 || args[0] != "rename" {
		fmt.Fprint(stderr, resourceRenameUsage)
		return 2
	}
	if err := resourceRename(args[1:], stdout, stderr); err != nil {
		if errors.Is(err, flag.ErrHelp) || errors.Is(err, errUsage) {
			return 2
		}
		fmt.Fprintf(stderr, "htcondor-iri resource rename: %v\n", err)
		return 1
	}
	return 0
}
