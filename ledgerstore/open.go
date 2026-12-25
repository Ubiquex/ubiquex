package ledgerstore

import (
	"context"
	"errors"
	"fmt"
	"net/url"
	"strings"

	"gocloud.dev/blob"

	// s3blob driver registration only -- the Store/conformance code above
	// is itself already generic over any *blob.Bucket, s3/gs/azblob
	// alike. Kept unconditional (real, measured cost: 10 lines in
	// go.mod, 40 in go.sum, UBI-32 Arc B session 1) -- gs (gcsblob) and
	// azblob (azureblob) are real, meaningfully heavier (UBI-56: +25.6MB/
	// +27% binary size even after this binary's own pre-existing GCP/
	// Azure SDK usage is accounted for) and live behind the "cloudblob"
	// build tag instead (drivers_cloudblob.go) rather than always paying
	// that cost for every install -- see STATE.md's own UBI-56 entry for
	// the real numbers behind this split.
	_ "gocloud.dev/blob/s3blob"

	"github.com/ubiquex/ubiquex/core"
)

// Open opens the blob bucket storeURI names and returns a Store backed by
// it, plus a close function the caller must call when done with the
// Ledger it's used to construct.
//
// storeURI's own path component is ubx's own path-style prefix
// convention (ubiquex-knowledge/records/retired/architecture.md's own sketch, `s3://bucket/acme/prod/`)
// -- confirmed directly against gocloud.dev/blob's source before relying
// on it: no driver's URLOpener interprets a URL path segment as a bucket
// prefix at all; the portable mechanism is a `?prefix=` query parameter,
// applied uniformly by blob.OpenBucket itself regardless of scheme. Open
// is the translation layer: storeURI's path becomes `?prefix=<path>`
// before the bucket is ever opened, so `ubx`'s own config keeps the
// nicer, doc-matching syntax without every cloud's own driver needing to
// understand it.
//
// No error from here, or from the Store later, has storeURI's credentials
// in it (hideCredentials).
func Open(ctx context.Context, storeURI string) (*Store, func() error, error) {
	hide, err := hideCredentials(storeURI)
	if err != nil {
		return nil, nil, fmt.Errorf("ledgerstore: %w", err)
	}
	bucket, err := openBucket(ctx, storeURI)
	if err != nil {
		return nil, nil, hide(err)
	}
	return &Store{bucket: &safeBucket{bucket, hide}}, func() error { return hide(bucket.Close()) }, nil
}

// errParse does not quote the address, as url.Parse's own error does.
var errParse = errors.New("ledgerstore: the store URI does not parse")

func openBucket(ctx context.Context, storeURI string) (*blob.Bucket, error) {
	transformed, err := transformStoreURI(storeURI)
	if err != nil {
		return nil, err
	}
	bucket, err := blob.OpenBucket(ctx, transformed)
	if err != nil {
		return nil, cloudblobHint(transformed, err)
	}
	return bucket, nil
}

// cloudblobHint adds the missing-build-tag explanation to blob.OpenBucket's
// own real "no driver registered" error for gs:// or azblob:// specifically
// -- a real, foreseeable rough edge of the "cloudblob" build tag split
// (UBI-56): the underlying error is accurate but doesn't say why, or what
// to do about it, for anyone who built `ubx` themselves without `-tags
// cloudblob`. Deliberately narrow, matched against gocloud.dev/blob's own
// real error text (`no driver registered for %q`, blob.go's own
// OpenBucket) rather than blanket-wrapping every gs/azblob error: a
// cloudblob-tagged binary hitting a REAL failure against a real bucket
// (bad credentials, network, a genuinely missing bucket) must never have
// this irrelevant, actively misleading hint appended, since the driver in
// that case is registered just fine.
func cloudblobHint(storeURI string, err error) error {
	if !strings.Contains(err.Error(), "no driver registered for") {
		return err
	}
	scheme, _, ok := strings.Cut(storeURI, "://")
	if !ok {
		return err
	}
	switch scheme {
	case "gs", "azblob":
		return fmt.Errorf("%w (this ubx binary wasn't built with gs:// / azblob:// support -- rebuild with `go build -tags cloudblob ./cmd/ubx`)", err)
	default:
		return err
	}
}

// transformStoreURI is openBucket's own path-style-to-query-param
// translation, pulled out as a pure string transform so it's directly
// testable without opening any real bucket (gocloud.dev/blob's own
// memblob URL opener creates a fresh, unshared bucket per call regardless
// of host name, so round-tripping through two separate Open calls can't
// itself prove this translation -- testing the string transform directly
// can).
func transformStoreURI(storeURI string) (string, error) {
	u, err := url.Parse(storeURI)
	if err != nil {
		return "", errParse
	}
	prefix := strings.TrimPrefix(u.Path, "/")

	opened := *u
	opened.Path = ""
	opened.RawPath = ""
	// Encoded again even if there is no prefix to add, so that a driver's
	// error has a credential only in the encodings hideCredentials knows.
	q := opened.Query()
	if prefix != "" {
		if existing := q.Get("prefix"); existing != "" {
			// A caller-supplied ?prefix= combines under the path-style
			// one, path-style outermost -- so WithStack's own appended
			// stack segment (itself expressed via the path, see below)
			// always lands innermost, matching <base store>/<stack>/.
			prefix = joinPrefix(prefix, existing)
		}
		q.Set("prefix", ensureTrailingSlash(prefix))
	}
	opened.RawQuery = q.Encode()
	return opened.String(), nil
}

// CanonicalAddress is storeURI in the form two addresses of the same
// ledger agree on: the bucket URL Open actually opens (path-style prefix
// translated to ?prefix=), with the scheme lower-cased and the query in
// sorted order. `ubx mcp` compares a $cross target with a served stack's
// own address this way, so only what is opened counts, not how it was
// spelled.
func CanonicalAddress(storeURI string) (string, error) {
	transformed, err := transformStoreURI(storeURI)
	if err != nil {
		return "", err
	}
	u, err := url.Parse(transformed)
	if err != nil {
		return "", errParse
	}
	u.Scheme = strings.ToLower(u.Scheme)
	u.Host = strings.ToLower(u.Host)
	u.RawQuery = u.Query().Encode()
	return u.String(), nil
}

// WithStack is core.WithStack: the address of stack's ledger under a base
// store.
func WithStack(baseStoreURI, stack string) (string, error) {
	return core.WithStack(baseStoreURI, stack)
}

// WithoutCredentials is core.WithoutCredentials: storeURI without anything
// that could be a credential.
func WithoutCredentials(storeURI string) (string, error) {
	return core.WithoutCredentials(storeURI)
}

func joinPrefix(a, b string) string {
	a = strings.TrimSuffix(a, "/")
	b = strings.TrimPrefix(strings.TrimSuffix(b, "/"), "/")
	switch {
	case a == "":
		return ensureTrailingSlash(b)
	case b == "":
		return ensureTrailingSlash(a)
	default:
		return ensureTrailingSlash(a + "/" + b)
	}
}

func ensureTrailingSlash(s string) string {
	if s == "" || strings.HasSuffix(s, "/") {
		return s
	}
	return s + "/"
}
