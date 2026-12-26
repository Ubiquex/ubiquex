package ledgerstore

import (
	"context"
	"net/http"
	"net/http/httptest"
	neturl "net/url"
	"path/filepath"
	"strings"
	"testing"

	_ "gocloud.dev/blob/memblob"
)

// TestWithStack_AppendsAsPathSegment confirms ubiquex-knowledge/records/retired/architecture.md's own
// addressing rule (<base store>/<stack>/, derived, never separately
// configured) at the string level, independent of any real bucket.
func TestWithStack_AppendsAsPathSegment(t *testing.T) {
	cases := []struct{ base, stack, want string }{
		{"s3://acme-ledger", "payments", "s3://acme-ledger/payments/"},
		{"s3://acme-ledger/acme/prod", "payments", "s3://acme-ledger/acme/prod/payments/"},
		{"s3://acme-ledger/acme/prod/", "payments", "s3://acme-ledger/acme/prod/payments/"},
	}
	for _, tc := range cases {
		got, err := WithStack(tc.base, tc.stack)
		if err != nil {
			t.Fatalf("WithStack(%q, %q): %v", tc.base, tc.stack, err)
		}
		if got != tc.want {
			t.Errorf("WithStack(%q, %q) = %q, want %q", tc.base, tc.stack, got, tc.want)
		}
	}
}

// TestTransformStoreURI_PathStyleBecomesQueryParam confirms the real
// translation this package's own Open performs, as a pure string
// transform -- checked directly against gocloud.dev/blob's source before
// relying on it: no driver's URLOpener understands a path segment as a
// prefix; only the generic ?prefix= query parameter does. (Not testable
// by round-tripping through two real Open calls: gocloud.dev/blob's own
// memblob URL opener hands back a fresh, unshared bucket per call
// regardless of host name, so nothing would actually prove the prefix
// landed correctly that way.)
func TestTransformStoreURI_PathStyleBecomesQueryParam(t *testing.T) {
	cases := []struct{ in, want string }{
		{"s3://acme-ledger/acme/prod/payments/", "s3://acme-ledger?prefix=acme%2Fprod%2Fpayments%2F"},
		{"s3://acme-ledger", "s3://acme-ledger"},
		{"s3://acme-ledger?region=us-east-1", "s3://acme-ledger?region=us-east-1"},
		{"s3://acme-ledger/payments/?region=us-east-1", "s3://acme-ledger?prefix=payments%2F&region=us-east-1"},
	}
	for _, tc := range cases {
		got, err := transformStoreURI(tc.in)
		if err != nil {
			t.Fatalf("transformStoreURI(%q): %v", tc.in, err)
		}
		// Query parameter order isn't guaranteed by url.Values.Encode, so
		// parse both sides back rather than comparing raw strings for the
		// multi-param case.
		if !sameURL(t, got, tc.want) {
			t.Errorf("transformStoreURI(%q) = %q, want %q", tc.in, got, tc.want)
		}
	}
}

func sameURL(t *testing.T, a, b string) bool {
	t.Helper()
	ua, errA := neturl.Parse(a)
	ub, errB := neturl.Parse(b)
	if errA != nil || errB != nil {
		return a == b
	}
	return ua.Scheme == ub.Scheme && ua.Host == ub.Host && ua.Path == ub.Path && ua.Query().Encode() == ub.Query().Encode()
}

// TestOpen_RealBucket confirms Open itself (not just the URL transform)
// produces a usable Store against a real, if in-memory, bucket.
func TestOpen_RealBucket(t *testing.T) {
	ctx := context.Background()
	store, closeFn, err := Open(ctx, "mem://acme-ledger/acme/prod/payments/")
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer closeFn()

	if err := store.WriteSaltIfAbsent(ctx, []byte("0123456789012345678901234567890a")); err != nil {
		t.Fatalf("WriteSaltIfAbsent: %v", err)
	}
	b, found, err := store.ReadSalt(ctx)
	if err != nil || !found {
		t.Fatalf("ReadSalt: found=%v err=%v", found, err)
	}
	if string(b) != "0123456789012345678901234567890a" {
		t.Fatalf("got %q, want the written salt back", b)
	}

	if _, found, err := store.ReadSensitivePlaces(ctx); err != nil || found {
		t.Fatalf("ReadSensitivePlaces of a new store: found=%v err=%v", found, err)
	}
	for _, places := range []string{`{"types":{}}`, `{"types":{"a":["b"]}}`} {
		if err := store.WriteSensitivePlaces(ctx, []byte(places)); err != nil {
			t.Fatalf("WriteSensitivePlaces: %v", err)
		}
		if b, found, err := store.ReadSensitivePlaces(ctx); err != nil || !found || string(b) != places {
			t.Fatalf("ReadSensitivePlaces: %q, found=%v err=%v; want %q", b, found, err, places)
		}
	}
}

// TestOpen_UnrelatedUnregisteredScheme_NoMisleadingHint confirms the hint
// is scoped to gs/azblob specifically -- a genuine typo or unsupported
// scheme must get gocloud.dev/blob's own plain error, not an irrelevant
// "-tags cloudblob" suggestion that wouldn't actually fix anything.
func TestOpen_UnrelatedUnregisteredScheme_NoMisleadingHint(t *testing.T) {
	_, _, err := Open(context.Background(), "totallyfake://some-bucket/prefix/")
	if err == nil {
		t.Fatal("Open(totallyfake://...): expected an error, got nil")
	}
	if strings.Contains(err.Error(), "cloudblob") {
		t.Errorf("Open(totallyfake://...) error = %q, must not mention cloudblob for an unrelated scheme", err)
	}
}

func TestWithoutCredentials(t *testing.T) {
	for in, want := range map[string]string{
		"s3://acme-ledger/prod/":                                        "s3://acme-ledger/prod/",
		"s3://acme-ledger":                                              "s3://acme-ledger",
		"s3://AKIA:secret@acme-ledger/prod/#secret":                     "s3://acme-ledger/prod/",
		"s3://acme-ledger/prod/?region=eu-west-1&token=secret":          "s3://acme-ledger/prod/?region=eu-west-1",
		"s3://b/?profile=ledger&role=arn%3Aaws%3Aiam%3A%3A1%3Arole%2Fr": "s3://b/?profile=ledger&role=arn%3Aaws%3Aiam%3A%3A1%3Arole%2Fr",
		"s3://b/?endpoint=" + neturl.QueryEscape("http://u:secret@minio:9000/s3?token=secret") + "&use_path_style=true": "s3://b/?endpoint=" + neturl.QueryEscape("http://minio:9000/s3") + "&use_path_style=true",
		"s3://b/?endpoint=" + neturl.QueryEscape("u:secret@minio:9000"):                                                 "s3://b/?endpoint=" + neturl.QueryEscape("minio:9000"),
		"s3://b/?endpoint=" + neturl.QueryEscape("localhost:9000"):                                                      "s3://b/?endpoint=" + neturl.QueryEscape("localhost:9000"),
		"s3://b/?endpoint=": "s3://b/?endpoint=",
		"gs://b/p/?access_id=me%40x.iam&private_key_path=%2Fkeys%2Fk.pem": "gs://b/p/?access_id=me%40x.iam",
		"azblob://c/p/?storage_account=acme&sig=secret":                   "azblob://c/p/?storage_account=acme",
	} {
		if got, err := WithoutCredentials(in); err != nil || got != want {
			t.Errorf("WithoutCredentials(%q)\n got %q, %v\nwant %q", in, got, err, want)
		}
	}
	for _, in := range []string{"s3://b/%zz?token=secret", "s3://u:%zzsecret@b", "s3://u:1/secret@b", "s3:u:secret@b", "u:secret@b", "s3://b/?endpoint=" + neturl.QueryEscape("http://u:secret@min io")} {
		got, err := WithoutCredentials(in)
		if err == nil || strings.Contains(err.Error(), "secret") {
			t.Errorf("WithoutCredentials(%q) = %q, %v", in, got, err)
		}
	}
}

// TestWithoutCredentials_OpensTheSameLedger asks a stand-in for S3 what it
// is sent: a user and password in the address are not used, so an address
// without them sends the same requests. The exception is the one
// WithoutCredentials names.
func TestWithoutCredentials_OpensTheSameLedger(t *testing.T) {
	t.Setenv("AWS_ACCESS_KEY_ID", "from-env")
	t.Setenv("AWS_SECRET_ACCESS_KEY", "from-env")
	t.Setenv("AWS_SESSION_TOKEN", "")
	t.Setenv("AWS_PROFILE", "")
	t.Setenv("AWS_CONFIG_FILE", filepath.Join(t.TempDir(), "none"))
	t.Setenv("AWS_SHARED_CREDENTIALS_FILE", filepath.Join(t.TempDir(), "none"))
	t.Setenv("AWS_EC2_METADATA_DISABLED", "true")
	var sent string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		who, _, _ := strings.Cut(r.Header.Get("Authorization"), "/")
		sent = r.Method + " " + r.URL.String() + " " + who
		w.WriteHeader(http.StatusForbidden)
	}))
	defer srv.Close()
	host := strings.TrimPrefix(srv.URL, "http://")
	request := func(uri string) string {
		t.Helper()
		sent = ""
		s, closeStore, err := Open(context.Background(), uri)
		if err != nil {
			t.Fatal(err)
		}
		defer closeStore()
		_, _ = s.Exists(context.Background())
		return sent
	}
	for _, c := range []struct {
		uri  string
		same bool
	}{
		{"s3://AKIA:secret@acme/prod/?region=eu-west-1&use_path_style=true&endpoint=" + neturl.QueryEscape("http://"+host), true},
		{"s3://acme/prod/?region=eu-west-1&use_path_style=true&endpoint=" + neturl.QueryEscape("http://u:secret@"+host), true},
		{"s3://acme/prod/?region=eu-west-1&use_path_style=true&anonymous=true&endpoint=" + neturl.QueryEscape("http://u:secret@"+host), false},
	} {
		clean, err := WithoutCredentials(c.uri)
		if err != nil {
			t.Fatal(err)
		}
		with, without := request(c.uri), request(clean)
		if with == "" || (with == without) != c.same {
			t.Errorf("%s sends\n %q, and without credentials\n %q", c.uri, with, without)
		}
	}
}
