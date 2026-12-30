package cli

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"os"
	"runtime"
	"runtime/debug"
	"sync"

	"github.com/ubiquex/ubiquex/provider"
)

// schemaCache is the schemas that a running `ubx mcp` has read from providers. An
// agent makes many calls in a row, and one of ubx's own providers can need half a
// minute to start.
//
// A schema is found again only under the source, the version and the digest it was
// read with. The digest is made anew for each call, from what the provider would
// be started with then. So a snapshot in a mirror that somebody replaces while the
// server runs is read again, although its version is the same.
//
// A nil *schemaCache keeps nothing. That is what a command has, which ends before
// it would ask again.
type schemaCache struct {
	mu   sync.Mutex
	kept map[schemaKey]*keptSchema
	uses int // of get, for which was used last

	reasons map[typeOf]string // see reason
}

// typeOf is a type that a provider doesn't offer.
type typeOf struct {
	schemaKey
	typeName string
}

// maxKeptReasons is how many reasons are kept, before it begins anew.
const maxKeptReasons = 500

// maxKeptSchemas is how many schemas are kept. The largest that ubx has, of AWS,
// takes 19 MB. When there are more, the one that wasn't used for the longest time
// goes.
const maxKeptSchemas = 16

type schemaKey struct {
	name    string // of one of ubx's own, which it is started with
	source  string
	version string
	digest  string
}

type keptSchema struct {
	turn chan struct{} // holds one while a call looks or reads

	schemas *provider.Schemas
	program string // what answered, see get

	used int
}

// readSchema asks a provider for its schema, and says which program answered.
type readSchema func(ctx context.Context) (schemas *provider.Schemas, program string, err error)

func newSchemaCache() *schemaCache {
	return &schemaCache{kept: map[schemaKey]*keptSchema{}, reasons: map[typeOf]string{}}
}

// get is the schema of what, or what read says if it isn't there. digest makes
// what's digest. If two calls want the same one, the second waits for the first.
//
// program is the program that the caller has started, or empty if it hasn't
// started one. The program of one of ubx's own providers can be a newer release
// than the one that a kept schema is from, and can say something else about the
// same snapshot. A caller that has it running gets what that one says, and so does
// everybody after it.
func (c *schemaCache) get(ctx context.Context, what schemaKey, digest func() (string, error), program string, read readSchema) (*provider.Schemas, error) {
	if c == nil {
		schemas, _, err := read(ctx)
		return schemas, err
	}
	var err error
	if what.digest, err = digest(); err != nil {
		return nil, err
	}
	k := c.entry(what)
	select {
	case k.turn <- struct{}{}:
	case <-ctx.Done():
		return nil, fmt.Errorf("waiting for the schema of %s@%s, which another call reads: %w", what.source, what.version, ctx.Err())
	}
	defer func() { <-k.turn }()
	if k.schemas != nil && (program == "" || program == k.program) {
		return k.schemas, nil
	}
	schemas, from, err := read(ctx)
	if err != nil {
		return nil, err
	}
	// The provider may have read a snapshot that was replaced after the digest.
	if after, err := digest(); err == nil && after == what.digest {
		k.schemas, k.program = schemas, from
		c.mu.Lock()
		// Another program can have other reasons.
		maps.DeleteFunc(c.reasons, func(t typeOf, _ string) bool { return t.schemaKey == what })
		c.mu.Unlock()
	}
	// The provider's answer can take a GB, and what is kept of it a hundredth. The
	// server may do nothing for hours now. It takes two rounds, because a buffer in
	// a sync.Pool, which is where gRPC has the answer, survives the first.
	runtime.GC()
	debug.FreeOSMemory()
	return schemas, nil
}

// reason is why the provider that what is the schema of doesn't offer typeName, or
// what ask says if nobody has asked yet. That can be "", which is kept too.
func (c *schemaCache) reason(ctx context.Context, what schemaKey, digest func() (string, error), typeName string, ask func(ctx context.Context) (string, error)) (string, error) {
	if c == nil {
		return ask(ctx)
	}
	var err error
	if what.digest, err = digest(); err != nil {
		return "", err
	}
	key := typeOf{what, typeName}
	c.mu.Lock()
	said, ok := c.reasons[key]
	c.mu.Unlock()
	if ok {
		return said, nil
	}
	if said, err = ask(ctx); err != nil {
		return "", err
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if len(c.reasons) >= maxKeptReasons {
		clear(c.reasons)
	}
	c.reasons[key] = said
	return said, nil
}

// entry is the place of what, which is empty if it is new.
func (c *schemaCache) entry(what schemaKey) *keptSchema {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.uses++
	k := c.kept[what]
	if k == nil {
		k = &keptSchema{turn: make(chan struct{}, 1)}
		c.kept[what] = k
	}
	k.used = c.uses
	if len(c.kept) > maxKeptSchemas {
		oldest := what
		for key, other := range c.kept {
			if other.used < c.kept[oldest].used {
				oldest = key
			}
		}
		delete(c.kept, oldest)
	}
	return k
}

// ofRegistry is get for the provider source from a registry, whose program is at
// path. The program is all that its schema can come from, so it is the digest.
func (c *schemaCache) ofRegistry(ctx context.Context, source, version, path string, read func(ctx context.Context) (*provider.Schemas, error)) (*provider.Schemas, error) {
	return c.get(ctx, schemaKey{source: source, version: version}, func() (string, error) { return fileMark(path) }, "", func(ctx context.Context) (*provider.Schemas, string, error) {
		schemas, err := read(ctx)
		return schemas, "", err
	})
}

// fileMark tells one program file from another, or from itself once somebody has
// put something else there. A provider's program can have several hundred MB, so
// it isn't read.
func fileMark(path string) (string, error) {
	info, err := os.Stat(path)
	if err != nil {
		return "", err
	}
	return fmt.Sprintf("%s %d %d", path, info.Size(), info.ModTime().UnixNano()), nil
}

// askedOnce is a provider that runs and is asked for its schema once. Whoever
// reads or changes a resource through it needs the schema first, for each
// resource. It is also asked once about a type that it doesn't offer, which takes
// it seconds.
type askedOnce struct {
	provider.Provider
	read func(ctx context.Context) (*provider.Schemas, error)

	mu    sync.Mutex
	said  *provider.Schemas
	about map[string]error // what ValidateResource says, by type
}

func (p *askedOnce) ValidateResource(ctx context.Context, typeName string) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	if said, ok := p.about[typeName]; ok {
		return said
	}
	said := p.Provider.ValidateResource(ctx, typeName)
	if said == nil || errors.As(said, new(*provider.DiagnosticError)) { // it was asked
		if p.about == nil {
			p.about = map[string]error{}
		}
		p.about[typeName] = said
	}
	return said
}

func (p *askedOnce) Schema(ctx context.Context) (*provider.Schemas, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.said == nil {
		schemas, err := p.read(ctx)
		if err != nil {
			return nil, err
		}
		p.said = schemas
	}
	return p.said, nil
}
