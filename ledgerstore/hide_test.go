package ledgerstore

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	neturl "net/url"
	"strings"
	"testing"
	"time"

	"gocloud.dev/blob/memblob"
	"gocloud.dev/gcerrors"
)

// TestOpen_ErrorsHaveNoCredentials: the drivers quote the address in what
// they return, both on opening it and on every request after that
// (UBI-340).
func TestOpen_ErrorsHaveNoCredentials(t *testing.T) {
	t.Setenv("AWS_ACCESS_KEY_ID", "from-env")
	t.Setenv("AWS_SECRET_ACCESS_KEY", "from-env")
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, _, err := w.(http.Hijacker).Hijack()
		if err == nil {
			conn.Close()
		}
	}))
	defer srv.Close()
	login := neturl.UserPassword("store/admin", `hunter"2 @x`)
	endpoint := neturl.QueryEscape("http://" + login.String() + "@" + strings.TrimPrefix(srv.URL, "http://"))

	for _, c := range []struct{ name, uri, says string }{
		{"a parameter the driver does not know", "s3://" + login.String() + "@acme/x?region=eu-west-1&session_token=t0psecret%2f1", `unknown query parameter "session_token"`},
		{"no driver", "nope://" + login.String() + "@acme/x?session_token=t0psecret%2f1", `no driver registered for "nope"`},
		{"not a URL", "s3://store%2Fadmin:hunter%zz@acme?session_token=t0psecret", "not a valid store URI"},
		{"a request that fails", "s3://" + login.String() + "@acme/x?region=eu-west-1&use_path_style=true&endpoint=" + endpoint, "GetObject"},
	} {
		s, closeStore, err := Open(context.Background(), c.uri)
		if err == nil {
			_, err = s.Head(context.Background())
			closeStore()
		}
		if err == nil || !strings.Contains(err.Error(), c.says) {
			t.Errorf("%s: %v, want it to say %q", c.name, err, c.says)
			continue
		}
		for _, secret := range []string{"admin", "hunter", "t0psecret"} {
			if strings.Contains(err.Error(), secret) {
				t.Errorf("%s: the error has %q in it: %v", c.name, secret, err)
			}
		}
	}
}

// Every method hands on what hide makes of a driver's error.
func TestStore_EveryErrorIsHidden(t *testing.T) {
	bucket := memblob.OpenBucket(nil)
	bucket.Close()
	s := &Store{bucket: &safeBucket{bucket, func(err error) error {
		if err == nil {
			return nil
		}
		return errors.New("HIDDEN")
	}}}
	ctx := context.Background()
	id := strings.Repeat("a", 64)
	for name, call := range map[string]func() error{
		"Exists":                func() error { _, err := s.Exists(ctx); return err },
		"ReadProposal":          func() error { _, err := s.ReadProposal(ctx, id); return err },
		"WriteProposalIfAbsent": func() error { return s.WriteProposalIfAbsent(ctx, id, nil) },
		"ReadRendered":          func() error { _, err := s.ReadRendered(ctx, id); return err },
		"WriteRenderedIfAbsent": func() error { return s.WriteRenderedIfAbsent(ctx, id, nil) },
		"Head":                  func() error { _, err := s.Head(ctx); return err },
		"AdvanceHead":           func() error { return s.AdvanceHead(ctx, "", id) },
		"ReadApply":             func() error { _, err := s.ReadApply(ctx, id, 1); return err },
		"WriteApply":            func() error { return s.WriteApply(ctx, id, 1, nil) },
		"ListApplyAttempts":     func() error { _, err := s.ListApplyAttempts(ctx, id); return err },
		"ListAllApplyAttempts":  func() error { _, err := s.ListAllApplyAttempts(ctx); return err },
		"Lock":                  func() error { _, err := s.Lock(ctx, time.Second); return err },
		"ReadSalt":              func() error { _, _, err := s.ReadSalt(ctx); return err },
		"WriteSaltIfAbsent":     func() error { return s.WriteSaltIfAbsent(ctx, nil) },
		"ReadSensitivePlaces":   func() error { _, _, err := s.ReadSensitivePlaces(ctx); return err },
		"WriteSensitivePlaces":  func() error { return s.WriteSensitivePlaces(ctx, nil) },
		"ListProposals":         func() error { _, err := s.ListProposals(ctx); return err },
		"OrphanedProposals":     func() error { _, err := s.OrphanedProposals(ctx); return err },
		"DeleteProposal":        func() error { return s.DeleteProposal(ctx, id) },
	} {
		if err := call(); err == nil || !strings.Contains(err.Error(), "HIDDEN") {
			t.Errorf("%s: %v", name, err)
		}
	}
}

// What a Store does depends on the code of a driver's error, so that has
// to survive.
func TestHideCredentials_KeepsTheError(t *testing.T) {
	hide, err := hideCredentials("s3://store:hunter2@acme")
	if err != nil {
		t.Fatal(err)
	}
	bucket := memblob.OpenBucket(nil)
	defer bucket.Close()
	_, readErr := bucket.ReadAll(context.Background(), "hunter2")
	got := hide(readErr)
	if strings.Contains(got.Error(), "hunter2") || gcerrors.Code(got) != gcerrors.NotFound || !errors.Is(got, readErr) {
		t.Errorf("%v, code %v", got, gcerrors.Code(got))
	}
	if other := errors.New("something else"); hide(other) != other || hide(nil) != nil {
		t.Error("an error without credentials is changed")
	}
}
