package core

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"strings"
)

// A ledger's address, as --ledger, a $cross and a known dependent name it, is a
// directory or a store URI. A store URI can have credentials in it. They are
// needed, if at all, to open the ledger, and nowhere else: a proposal records a
// ledger address for good, and an error or a tool result shows it to an agent
// (UBI-340). So what is recorded or shown is always WithoutCredentials or
// LedgerName of what is opened.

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

// StoreName is LedgerName for an address known to be a store's: one that is not
// a URI is not taken for a directory.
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

// WithStack is the address of stack's ledger under base, an address that has the
// ledgers of several stacks. A query stays after the path.
func WithStack(base, stack string) (string, error) {
	u, err := url.Parse(base)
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

// splitStack undoes WithStack. It is false for an address without a path, which
// has nothing beside it.
func splitStack(address string) (base, stack string, ok bool) {
	u, err := url.Parse(address)
	if err != nil || u.Scheme == "" || u.Opaque != "" {
		return "", "", false
	}
	path := strings.Trim(u.Path, "/")
	if path == "" {
		return "", "", false
	}
	at := strings.LastIndex(path, "/") + 1
	stack = path[at:]
	u.Path = "/" + path[:at]
	return u.String(), stack, true
}

// StackAddress is the address of stack's ledger beside l, for opening it: it has
// the login that l's has. It is "" if l is in a directory, or in a store and
// nothing says that others are beside it.
func (l *Ledger) StackAddress(stack string) (string, error) {
	base, _, ok := splitStack(l.address)
	if !ok {
		return "", nil
	}
	return WithStack(base, stack)
}

// WithLogin is ref with the login of l's own address, if ref has none and is
// beside l or is l. What a proposal records has none (RecordedLedgerAddress),
// and a store may need it.
func (l *Ledger) WithLogin(ref string) string {
	if !looksLikeStoreURI(ref) {
		return ref
	}
	base, _, ok := splitStack(l.address)
	refBase, stack, refOK := splitStack(ref)
	if !ok || !refOK {
		return ref
	}
	own, _, err := SplitCredentials(base)
	theirs, has, refErr := SplitCredentials(refBase)
	if err != nil || refErr != nil || len(has) > 0 || own != theirs {
		return ref
	}
	with, err := WithStack(base, stack)
	if err != nil {
		return ref
	}
	return with
}

// ErrCredentialsInProposal refuses a proposal that would record
// credentials.
var ErrCredentialsInProposal = errors.New("the proposal has credentials in a ledger address, and accepting it would put them in the ledger for good. Plan the change again without them")

// CheckNoCredentials refuses p if a ledger address it would record has
// credentials in it. A proposal that a person or an agent wrote can. One that is
// in the ledger is not checked again.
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
		for _, dir := range append([]string{in.LedgerDir}, in.CheckedLedgerDirs...) {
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
	sources := func(of string, sources []IntentSource) error {
		for _, s := range sources {
			if err := check("the source "+s.Kind+of, s.Base); err != nil {
				return err
			}
		}
		return nil
	}
	if err := sources("", p.Intent.Sources); err != nil {
		return err
	}
	for _, raw := range p.Delta.Creates {
		var c createEntry
		if err := json.Unmarshal(raw, &c); err != nil {
			return fmt.Errorf("decode create: %w", err)
		}
		if err := sources(" of "+Address{Stack: c.Stack, Type: c.Type, Name: c.Name}.String(), c.Sources); err != nil {
			return err
		}
	}
	for _, m := range p.Delta.Modifies {
		if err := sources(" of "+m.Target.String(), m.Sources); err != nil {
			return err
		}
	}
	for _, d := range p.Delta.Destroys {
		if err := sources(" of "+d.Address.String(), d.Sources); err != nil {
			return err
		}
	}
	return nil
}
