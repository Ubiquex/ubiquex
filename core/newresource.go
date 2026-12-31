package core

import (
	"fmt"
	"strings"
)

// A change that a resource can't have without being made anew (ADR 0024). The
// provider says so when it is asked for a plan of the change.

// inputKindNotAsked has in From the provider that was not asked about the change of
// the resource. Nothing that the provider or its start said is in it.
const inputKindNotAsked = "provider_not_asked"

// NeedsNewResource says that addr can't be changed at paths, and what to do.
func NeedsNewResource(addr Address, paths []string) string {
	return fmt.Sprintf("%s can't be changed at %s: the provider can only set that when it creates the resource. "+
		"To have it all the same, plan the destroy of the resource, and after that is applied, plan the create. Those are two approvals, and what is in the resource is lost",
		addr, strings.Join(paths, ", "))
}

// NotAsked is the statement that the provider called source was not asked whether
// the change of the resource at addr can be made.
func NotAsked(addr Address, source string) ResolutionInput {
	return ResolutionInput{Kind: inputKindNotAsked, Resource: addr.String(), From: source}
}

// WasNotAsked reports whether in is a NotAsked. The provider is in.From.
func (in ResolutionInput) WasNotAsked() bool { return in.Kind == inputKindNotAsked }

// WhyNotAsked is what a person reads about a provider that was not asked.
const WhyNotAsked = "could not be asked whether this can be changed without a new resource. The apply asks before it sends anything, and refuses the change if it can't"

func renderNotAsked(r *renderBuf, doc map[string]interface{}, at string) {
	for _, source := range inputsFrom(doc, inputKindNotAsked)[at] {
		r.line("    The provider " + renderHeaderValue(source) + " " + WhyNotAsked + ".")
	}
}
