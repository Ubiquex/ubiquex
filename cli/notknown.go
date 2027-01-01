package cli

import (
	"fmt"
	"io"
	"strings"

	"github.com/ubiquex/ubiquex/core"
)

// noteNotKnown says which attributes of addr were not compared with the
// ledger, because the provider returns no value for them (UBI-355). It is said
// of a clean resource too.
func noteNotKnown(out io.Writer, addr core.Address, paths []string) {
	if len(paths) > 0 {
		fmt.Fprintf(out, "not known: %s: %s -- the provider returns no value there, so nothing says whether it changed\n", addr, strings.Join(paths, ", "))
	}
}

// noteServerSet names the attributes of addr that have another value than the
// ledger has and that only the provider can set (UBI-426).
func noteServerSet(out io.Writer, addr core.Address, paths []string) {
	if len(paths) > 0 {
		_, _ = fmt.Fprintf(out, "set by the provider: %s: %s -- no drift, because nobody else can set these\n", addr, strings.Join(paths, ", "))
	}
}
