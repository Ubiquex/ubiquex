package ledgerstore

import (
	"context"
	"fmt"
	"net/url"
	"sort"
	"strconv"
	"strings"
	"time"

	"gocloud.dev/blob"

	"github.com/ubiquex/ubiquex/core"
)

// The storage drivers write the address they were given into their errors,
// credentials and all, when the bucket is opened and on every request
// after that. Every one of those errors goes through hide (UBI-340).

// hidden is err with other words for it. errors.Is and errors.As see err.
type hidden struct {
	text string
	err  error
}

func (h *hidden) Error() string { return h.text }
func (h *hidden) Unwrap() error { return h.err }

// hideCredentials returns a func that takes storeURI's credentials out of
// an error's text, in every encoding a URL inside a URL can give them.
func hideCredentials(storeURI string) (hide func(error) error, err error) {
	_, credentials, err := core.SplitCredentials(storeURI)
	if err != nil {
		return nil, err
	}
	replace := map[string]string{}
	encoded := func(s, with string) {
		quoted := strconv.Quote(s)
		for _, form := range []string{s, url.User(s).String(), url.PathEscape(s), url.QueryEscape(s), quoted[1 : len(quoted)-1]} {
			replace[form] = with
			replace[url.QueryEscape(form)] = with
		}
	}
	for _, c := range credentials {
		encoded(c, "[removed]")
	}
	if u, err := url.Parse(storeURI); err == nil && u.User != nil {
		replace[u.User.String()+"@"] = ""
	}
	delete(replace, "")
	if len(replace) == 0 {
		return func(err error) error { return err }, nil
	}
	forms := make([]string, 0, len(replace))
	for form := range replace {
		forms = append(forms, form)
	}
	// The replacer takes the first that matches, so the longest goes first.
	sort.Slice(forms, func(i, j int) bool {
		if len(forms[i]) != len(forms[j]) {
			return len(forms[i]) > len(forms[j])
		}
		return forms[i] < forms[j]
	})
	var pairs []string
	for _, form := range forms {
		pairs = append(pairs, form, replace[form])
	}
	replacer := strings.NewReplacer(pairs...)
	return func(err error) error {
		if err == nil {
			return nil
		}
		text := replacer.Replace(err.Error())
		if text == err.Error() {
			return err
		}
		return &hidden{text, err}
	}, nil
}

// requestLimit is for one request to the store, with the retries of its SDK.
// The objects are small. A store that takes the connection and never answers
// would otherwise hang the command, and an apply with its lock (UBI-368).
var requestLimit = 2 * time.Minute

func limited[T any](ctx context.Context, hide func(error) error, request func(context.Context) (T, error)) (T, error) {
	ctx, cancel := context.WithTimeoutCause(ctx, requestLimit, fmt.Errorf("the ledger store did not answer within %s", requestLimit))
	defer cancel()
	out, err := request(ctx)
	if err != nil && ctx.Err() != nil {
		err = fmt.Errorf("%w: %w", context.Cause(ctx), err)
	}
	return out, hide(err)
}

// safeBucket is the part of a *blob.Bucket a Store uses, with every error
// hidden and every request limited. The bucket is not embedded, so that a
// method which is not here cannot be called past it.
type safeBucket struct {
	bucket *blob.Bucket
	hide   func(error) error
}

func (b *safeBucket) ReadAll(ctx context.Context, key string) ([]byte, error) {
	return limited(ctx, b.hide, func(ctx context.Context) ([]byte, error) { return b.bucket.ReadAll(ctx, key) })
}

func (b *safeBucket) WriteAll(ctx context.Context, key string, data []byte, opts *blob.WriterOptions) error {
	_, err := limited(ctx, b.hide, func(ctx context.Context) (struct{}, error) {
		return struct{}{}, b.bucket.WriteAll(ctx, key, data, opts)
	})
	return err
}

func (b *safeBucket) Delete(ctx context.Context, key string) error {
	_, err := limited(ctx, b.hide, func(ctx context.Context) (struct{}, error) { return struct{}{}, b.bucket.Delete(ctx, key) })
	return err
}

func (b *safeBucket) List(opts *blob.ListOptions) *safeIterator {
	return &safeIterator{b.bucket.List(opts), b.hide}
}

type safeIterator struct {
	iter *blob.ListIterator
	hide func(error) error
}

func (i *safeIterator) Next(ctx context.Context) (*blob.ListObject, error) {
	return limited(ctx, i.hide, i.iter.Next)
}
