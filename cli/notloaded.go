package cli

import (
	"fmt"
	"io"
	"strings"

	"github.com/ubiquex/ubiquex/core/resolver"
)

// A provider of a stack that can't be loaded doesn't stop the others (UBI-423). What
// that means for a plan is in core/resolver/notloaded.go. Here is how it is said.

// maxNotLoaded is how much is shown of why a provider was not loaded, in bytes.
const maxNotLoaded = 600

// notLoadedJSON is a provider of the stack that couldn't be loaded.
type notLoadedJSON struct {
	Source  string `json:"source"`
	Version string `json:"version,omitempty"`
	Reason  string `json:"reason"`
}

// splitLoaded is the providers that were loaded, and the others.
func splitLoaded(all []stackSchema) (loaded []stackSchema, not []notLoadedJSON) {
	for _, l := range all {
		if l.notLoaded == nil {
			loaded = append(loaded, l)
			continue
		}
		not = append(not, notLoadedJSON{Source: l.Source, Version: l.Version, Reason: shortText(l.notLoaded.Error(), maxNotLoaded)})
	}
	return loaded, not
}

// notLoadedList names each of not with its reason, for a sentence.
func notLoadedList(not []notLoadedJSON) string {
	each := make([]string, len(not))
	for i, n := range not {
		each[i] = fmt.Sprintf("%s (%s)", n.Source, n.Reason)
	}
	return shortText(strings.Join(each, ", "), 2*maxNotLoaded)
}

// notLoadedNext is what the plan tool says of the providers that the plan went
// without.
func notLoadedNext(loaded []stackSchema) string {
	_, not := splitLoaded(loaded)
	if len(not) == 0 {
		return ""
	}
	return "Not every provider of the stack could be loaded, and this plan uses none of those: " + notLoadedList(not) + ". Tell the human. "
}

// sayNotLoaded is notLoadedNext for a command.
func sayNotLoaded(w io.Writer, providers []resolver.DeclaredProvider) {
	for _, p := range providers {
		if p.NotLoaded != nil {
			_, _ = fmt.Fprintf(w, "note: the provider %s could not be loaded, and this plan doesn't use it: %v\n", p.Source, p.NotLoaded)
		}
	}
}
