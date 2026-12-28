package core

import (
	"errors"
	"fmt"
	"net/url"
	"strings"
)

// A ledger's address, as .ubx/config's [ledger] table and a $cross name
// it, is a directory or a store URI. A store URI can have credentials in
// it. They are needed, if at all, to open the ledger, and nowhere else: a
// proposal records a ledger address for good, and an error or a tool
// result shows it to an agent (UBI-340). So what is recorded or shown is
// always WithoutCredentials or LedgerName of what is opened.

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

// The errors here never quote the address: one that does not parse is one
// whose credentials cannot be told from the rest.
var (
	errStoreURI         = errors.New("the ledger store address is not a valid store URI")
	errStoreURIEndpoint = errors.New("the ledger store address has an endpoint that is not a URL with a host")
)

// WithoutCredentials is storeURI without anything that could be a
// credential, for recording it, or showing it to someone who may not have
// them (UBI-336). It names the same ledger, and opens it too: the drivers
// take credentials from the environment and ignore a user and password in
// the address.
//
// The one exception is an s3 endpoint with a user and password in it,
// used with anonymous=true. The client does send those, so the address
// without them is refused by whatever asks for them.
//
// A query parameter not in keptParams is dropped, whatever it is. No
// driver opens an address that has one it does not know, so that loses
// nothing that works today.
func WithoutCredentials(storeURI string) (string, error) {
	safe, _, err := SplitCredentials(storeURI)
	return safe, err
}

// SplitCredentials is WithoutCredentials, and what it left out: each value
// decoded, and as it was written in the address.
func SplitCredentials(storeURI string) (safe string, removed []string, err error) {
	u, err := url.Parse(storeURI)
	if err != nil || u.Scheme == "" || u.Opaque != "" {
		return "", nil, errStoreURI
	}
	// "s3://user:12/34@bucket", a password with a slash in it, parses as
	// the host "user" and port 12.
	if u.User == nil && u.Port() != "" && strings.Contains(u.Path, "@") {
		return "", nil, errStoreURI
	}
	drop := func(values ...string) {
		for _, v := range values {
			if v != "" {
				removed = append(removed, v)
			}
		}
	}
	dropLogin := func(u *url.URL, written string) {
		if u.User == nil {
			return
		}
		password, _ := u.User.Password()
		drop(u.User.Username(), password)
		_, authority, _ := strings.Cut(written, "//")
		if end := strings.IndexAny(authority, "/?#"); end >= 0 {
			authority = authority[:end]
		}
		user, password, _ := strings.Cut(authority[:strings.LastIndex(authority, "@")], ":")
		drop(user, password)
		u.User = nil
	}

	dropLogin(u, storeURI)
	drop(u.Fragment)
	u.Fragment, u.RawFragment = "", ""
	q := u.Query()
	for name, values := range q {
		if !keptParams[name] {
			drop(values...)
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
				return "", nil, errStoreURIEndpoint
			}
			dropLogin(endpoint, v)
			drop(endpoint.RawQuery, endpoint.Fragment)
			for _, values := range endpoint.Query() {
				drop(values...)
			}
			endpoint.RawQuery, endpoint.Fragment, endpoint.RawFragment = "", "", ""
			values[i] = endpoint.String()
			if bare {
				values[i] = strings.TrimPrefix(values[i], "//")
			}
		}
	}
	u.RawQuery = q.Encode()
	return u.String(), removed, nil
}

// LedgerName is what to call the ledger at ref, a directory or a store
// URI, in a message.
func LedgerName(ref string) string {
	if !looksLikeStoreURI(ref) {
		return ref
	}
	return StoreName(ref)
}

// StoreName is LedgerName for an address known to be a store's, as
// [ledger] store is: one that is not a URI is not taken for a directory.
func StoreName(storeURI string) string {
	safe, err := WithoutCredentials(storeURI)
	if err != nil {
		return "(a store address that is not valid)"
	}
	return safe
}

// RecordedLedgerAddress is the ledger address ref as a proposal records
// it: a directory as it is, a store URI without credentials.
func RecordedLedgerAddress(ref string) (string, error) {
	if !looksLikeStoreURI(ref) {
		return ref, nil
	}
	return WithoutCredentials(ref)
}

// WithStack appends stack as a further path segment onto baseStoreURI,
// matching ubiquex-knowledge/records/retired/architecture.md's own addressing rule (`<base store>/
// <stack>/`, derived, never separately configured). baseStoreURI is
// whatever a stack's own `.ubx/config` `[ledger]` `store` key names. Its
// query, if it has one, stays after the path.
func WithStack(baseStoreURI, stack string) (string, error) {
	u, err := url.Parse(baseStoreURI)
	if err != nil || u.Scheme == "" || u.Opaque != "" {
		return "", errStoreURI
	}
	prefix := strings.TrimSuffix(strings.TrimPrefix(u.Path, "/"), "/")
	if prefix != "" {
		prefix += "/"
	}
	u.Path = "/" + prefix + strings.TrimSuffix(strings.TrimPrefix(stack, "/"), "/") + "/"
	return u.String(), nil
}

// StackAddress is the address of stack's ledger under base, which may be a
// store URI or, in [ledger.external], a directory.
func StackAddress(base, stack string) (string, error) {
	if !looksLikeStoreURI(base) {
		return strings.TrimSuffix(base, "/") + "/" + stack + "/", nil
	}
	return WithStack(base, stack)
}

// StackAddress is the address l's own configuration gives for stack's
// ledger: under its [ledger.external] entry if there is one, and under l's
// base store if not. It is "" if there is neither. It is for opening that
// ledger, so it has whatever credentials are configured.
func (l *Ledger) StackAddress(stack string) (string, error) {
	if base, ok := l.externalStacks[stack]; ok && base != "" {
		return StackAddress(base, stack)
	} else if ok {
		return "", nil
	}
	if l.baseStore == "" {
		return "", nil
	}
	return WithStack(l.baseStore, stack)
}

// ErrCredentialsInProposal refuses a proposal that would record
// credentials.
var ErrCredentialsInProposal = errors.New("the proposal has credentials in a ledger address, and accepting it would put them in the ledger for good. Plan the change again: a new plan leaves them out")

// CheckNoCredentials refuses p if a ledger address it would record has
// credentials in it. A plan made before UBI-340 can. A proposal that is
// already in the ledger is never checked: it stays as it is.
func (p *Proposal) CheckNoCredentials() error {
	check := func(where, ref string) error {
		if !looksLikeStoreURI(ref) {
			return nil
		}
		if _, removed, err := SplitCredentials(ref); err != nil || len(removed) > 0 {
			return fmt.Errorf("%s: %w", where, ErrCredentialsInProposal)
		}
		return nil
	}
	for _, in := range p.Resolution.Inputs {
		if err := check(in.Kind+" of "+in.Resource, in.LedgerDir); err != nil {
			return err
		}
		for _, dir := range in.CheckedLedgerDirs {
			if err := check(in.Kind+" of "+in.Resource, dir); err != nil {
				return err
			}
		}
	}
	if p.Settings != nil {
		for _, dir := range p.Settings.After.KnownDependents {
			if err := check("known_dependents", dir); err != nil {
				return err
			}
		}
	}
	for _, s := range p.Intent.Sources {
		if err := check("intent source "+s.Kind, s.Base); err != nil {
			return err
		}
	}
	return nil
}
