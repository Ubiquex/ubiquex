package cli

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/ubiquex/ubiquex/core/resolver"
	"github.com/ubiquex/ubiquex/provider"
)

// One of ubx's own providers knows types that it doesn't offer, and why: the API
// has no way to delete such a thing, or another type does the same. That is said
// behind ubx's own error, in a plan, a scan and the schema tool.

// ownSourcePrefix is before the name of one of ubx's own providers where the
// source of a provider is asked for (stateReaderAdapter).
const ownSourcePrefix = "ubiquex/dynamic/"

// maxProviderReason is how much of a provider's reason is shown, in characters.
const maxProviderReason = 300

// providerSays is reason, which the provider called name gave, as a sentence. The
// words are not ubx's, so they are in quotes, on one line, and not endless.
func providerSays(name, reason string) string {
	if reason = oneLine(reason, maxProviderReason); reason == "" {
		return ""
	}
	return fmt.Sprintf("The provider %s says: %q", name, reason)
}

// withReasons is err, and if that is about a type that no provider of the stack
// has, also what the providers say about it.
func withReasons(ctx context.Context, err error, providers []resolver.DeclaredProvider) error {
	typeName := ""
	if unknown := new(resolver.UnknownTypeError); errors.As(err, &unknown) {
		typeName = unknown.Type
	} else if not := new(resolver.NotLoadedError); errors.As(err, &not) && not.Owner == "" {
		typeName = not.Type
	} else {
		return err
	}
	for _, p := range providers {
		if p.WhyNotOffered == nil {
			continue
		}
		if why := p.WhyNotOffered(ctx, typeName); why != "" {
			err = fmt.Errorf("%w. %s", err, why)
		}
	}
	return err
}

// askWhyNotOffered starts one of ubx's own providers and asks it why it doesn't
// offer the type typeName. schemas is what it does offer.
//
// A start can take half a minute, so it isn't started for a type that can't be
// its own: every type of a provider begins with the same word. What it said is
// kept with its schema.
func askWhyNotOffered(ctx context.Context, name string, params map[string]any, secrets *stackSecrets, kept *schemaCache, schemas *provider.Schemas, typeName string) string {
	word, _, _ := strings.Cut(typeName, "_")
	begins := false
	for offered := range schemas.Resources {
		if begins = strings.HasPrefix(offered, word+"_"); begins {
			break
		}
	}
	if !begins {
		return ""
	}
	snapshot, err := acquirePinnedSnapshot(ctx, name, params)
	if err != nil {
		return ""
	}
	said, err := kept.reason(ctx, snapshot.schemaKey, snapshot.makeDigest, typeName, func(ctx context.Context) (string, error) {
		pinned, err := snapshot.withBinary(ctx)
		if err != nil {
			return "", err
		}
		client, err := pinned.launch(ctx, secrets)
		if err != nil {
			return "", err
		}
		defer client.Close()
		answer := client.Provider.ValidateResource(ctx, typeName)
		if answer != nil && !errors.As(answer, new(*provider.DiagnosticError)) {
			return "", answer // it wasn't asked, or died of it
		}
		return provider.WhyNotOffered(answer, typeName), nil
	})
	if err != nil {
		return ""
	}
	return providerSays(name, said)
}
