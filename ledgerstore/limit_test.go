package ledgerstore

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"gocloud.dev/blob"
	"gocloud.dev/blob/driver"
	"gocloud.dev/gcerrors"
)

// silentStore takes every request and answers none.
type silentStore struct{ driver.Bucket }

func (silentStore) ListPaged(ctx context.Context, _ *driver.ListOptions) (*driver.ListPage, error) {
	<-ctx.Done()
	return nil, ctx.Err()
}

func (silentStore) NewRangeReader(ctx context.Context, _ string, _, _ int64, _ *driver.ReaderOptions) (driver.Reader, error) {
	<-ctx.Done()
	return nil, ctx.Err()
}

func (silentStore) NewTypedWriter(ctx context.Context, _, _ string, _ *driver.WriterOptions) (driver.Writer, error) {
	<-ctx.Done()
	return nil, ctx.Err()
}

func (silentStore) Delete(ctx context.Context, _ string) error {
	<-ctx.Done()
	return ctx.Err()
}

func (silentStore) ErrorCode(error) gcerrors.ErrorCode { return gcerrors.Unknown }
func (silentStore) Close() error                       { return nil }

// TestStore_ARequestEnds although the store never answers (UBI-368). The ledger
// calls it with a context that never ends, and an apply holds its lock.
func TestStore_ARequestEnds(t *testing.T) {
	if requestLimit != 2*time.Minute {
		t.Errorf("a request has %s", requestLimit)
	}
	defer func(d time.Duration) { requestLimit = d }(requestLimit)
	requestLimit = 20 * time.Millisecond
	bucket := blob.NewBucket(silentStore{})
	defer bucket.Close()
	s, ctx := New(bucket), context.Background()
	for what, request := range map[string]func() error{
		"read":   func() error { _, err := s.ReadApply(ctx, "p", 1); return err },
		"write":  func() error { return s.WriteApply(ctx, "p", 1, []byte("{}")) },
		"list":   func() error { _, err := s.ListApplyAttempts(ctx, "p"); return err },
		"delete": func() error { return s.DeleteProposal(ctx, "p") },
	} {
		ended := make(chan error, 1)
		go func() { ended <- request() }()
		select {
		case err := <-ended:
			if !errors.Is(err, context.DeadlineExceeded) || !strings.Contains(err.Error(), "the ledger store did not answer within 20ms") {
				t.Errorf("%s: %v", what, err)
			}
		case <-time.After(10 * time.Second):
			t.Fatalf("%s: it does not end", what)
		}
	}
}
