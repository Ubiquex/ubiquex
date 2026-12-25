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
func Open(ctx context.Context, storeURI string) (*Store, func() error, error) {
	bucket, err := openBucket(ctx, storeURI)
	if err != nil {
		return nil, nil, err
	}
	return New(bucket), bucket.Close, nil
}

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
		return "", fmt.Errorf("ledgerstore: parse store URI: %w", err)
	}
	prefix := strings.TrimPrefix(u.Path, "/")

	opened := *u
	opened.Path = ""
	opened.RawPath = ""
	if prefix != "" {
		q := opened.Query()
		if existing := q.Get("prefix"); existing != "" {
			// A caller-supplied ?prefix= combines under the path-style
			// one, path-style outermost -- so WithStack's own appended
			// stack segment (itself expressed via the path, see below)
			// always lands innermost, matching <base store>/<stack>/.
			prefix = joinPrefix(prefix, existing)
		}
		q.Set("prefix", ensureTrailingSlash(prefix))
		opened.RawQuery = q.Encode()
	}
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
		return "", fmt.Errorf("ledgerstore: parse store URI: %w", err)
	}
	u.Scheme = strings.ToLower(u.Scheme)
	u.Host = strings.ToLower(u.Host)
	u.RawQuery = u.Query().Encode()
	return u.String(), nil
}

// WithStack appends stack as a further path segment onto baseStoreURI,
// matching ubiquex-knowledge/records/retired/architecture.md's own addressing rule (`<base store>/
// <stack>/`, derived, never separately configured). baseStoreURI is
// whatever a stack's own `.ubx/config` `[ledger]` `store` key names.
func WithStack(baseStoreURI, stack string) (string, error) {
	u, err := url.Parse(baseStoreURI)
	if err != nil {
		return "", fmt.Errorf("ledgerstore: parse store URI: %w", err)
	}
	u.Path = "/" + joinPrefix(strings.TrimPrefix(u.Path, "/"), stack)
	return u.String(), nil
}

// keptParams are the query parameters WithoutCredentials keeps: what the
// s3, gs and azblob drivers and blob.OpenBucket read to find a bucket and
// talk to it, none of which holds a secret. gs's private_key_path is left
// out. It points at a key, which only signs URLs, and no ledger does that.
var keptParams = map[string]bool{
	"prefix": true, "key": true,
	// s3
	"region": true, "endpoint": true, "hostname_immutable": true, "use_path_style": true, "s3ForcePathStyle": true,
	"disable_https": true, "accelerate": true, "dualstack": true, "fips": true, "rate_limiter_capacity": true,
	"request_checksum_calculation": true, "response_checksum_validation": true, "ssetype": true, "kmskeyid": true,
	"profile": true, "role": true, "anonymous": true, "awssdk": true,
	// gs
	"access_id": true, "universe_domain": true,
	// azblob
	"domain": true, "protocol": true, "cdn": true, "localemu": true, "storage_account": true,
}

// WithoutCredentials is storeURI without anything that could be a
// credential, for showing to someone who may not have them (UBI-336). It
// names the same ledger, and opens it too: the drivers take credentials
// from the environment and ignore a user and password in the address.
//
// The one exception is an s3 endpoint with a user and password in it,
// used with anonymous=true. The client does send those, so the address
// without them is refused by whatever asks for them.
//
// A query parameter not in keptParams is dropped, whatever it is. No
// driver opens an address that has one it does not know, so that loses
// nothing that works today.
func WithoutCredentials(storeURI string) (string, error) {
	u, err := url.Parse(storeURI)
	if err != nil {
		return "", errors.New("ledgerstore: the store URI does not parse")
	}
	u.User, u.Fragment, u.RawFragment = nil, "", ""
	q := u.Query()
	for name, values := range q {
		if !keptParams[name] {
			delete(q, name)
			continue
		}
		if name != "endpoint" {
			continue
		}
		for i, v := range values {
			if v == "" {
				continue
			}
			// Without a scheme, "host:9000" would parse as a scheme.
			bare := !strings.Contains(v, "://")
			if bare {
				v = "//" + v
			}
			endpoint, err := url.Parse(v)
			if err != nil || endpoint.Host == "" {
				return "", errors.New("ledgerstore: the store URI's endpoint is not a URL with a host")
			}
			endpoint.User, endpoint.RawQuery, endpoint.Fragment, endpoint.RawFragment = nil, "", "", ""
			values[i] = endpoint.String()
			if bare {
				values[i] = strings.TrimPrefix(values[i], "//")
			}
		}
	}
	u.RawQuery = q.Encode()
	return u.String(), nil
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
