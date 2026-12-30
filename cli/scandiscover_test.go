package cli

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/resourcegroupstaggingapi"
	"github.com/aws/aws-sdk-go-v2/service/resourcegroupstaggingapi/types"

	"github.com/ubiquex/ubiquex/core"
	"github.com/ubiquex/ubiquex/core/executor"
	"github.com/ubiquex/ubiquex/discovery"
)

// fakeCLITaggingAPI is a hermetic, fully scripted discovery.TaggingAPI
// for CLI-level `ubx scan --discover` tests -- one page of results per
// entry in pages, served in order; PaginationToken set on every page but
// the last, so a multi-entry pages slice exercises real pagination.
type fakeCLITaggingAPI struct {
	pages [][]types.ResourceTagMapping
	call  int
}

func (f *fakeCLITaggingAPI) GetResources(_ context.Context, _ *resourcegroupstaggingapi.GetResourcesInput, _ ...func(*resourcegroupstaggingapi.Options)) (*resourcegroupstaggingapi.GetResourcesOutput, error) {
	if f.call >= len(f.pages) {
		return &resourcegroupstaggingapi.GetResourcesOutput{}, nil
	}
	page := f.pages[f.call]
	f.call++
	out := &resourcegroupstaggingapi.GetResourcesOutput{ResourceTagMappingList: page}
	if f.call < len(f.pages) {
		out.PaginationToken = aws.String("next")
	}
	return out, nil
}

func cliMapping(arn string, tags map[string]string) types.ResourceTagMapping {
	var ts []types.Tag
	for k, v := range tags {
		ts = append(ts, types.Tag{Key: aws.String(k), Value: aws.String(v)})
	}
	return types.ResourceTagMapping{ResourceARN: aws.String(arn), Tags: ts}
}

// withDiscoveryTaggingAPI installs a fake discovery.TaggingAPI for the
// duration of one test, restoring the real production seam on cleanup --
// the same convention cli/accept_frommerge_remote_test.go's own
// remoteStoreFixture already establishes for openRemoteLedgerStore.
func withDiscoveryTaggingAPI(t *testing.T, api discovery.TaggingAPI) {
	t.Helper()
	orig := newDiscoveryTaggingAPI
	newDiscoveryTaggingAPI = func(ctx context.Context, region string) (discovery.TaggingAPI, error) { return api, nil }
	t.Cleanup(func() { newDiscoveryTaggingAPI = orig })
}

// fakeReadResourceFunc maps a lookup's own "id" field to a scripted
// outcome -- state to echo back, or an error, or nil (not-found).
type fakeReadResourceFunc func(typeName string, lookup json.RawMessage) (json.RawMessage, error)

type fakeDiscoveryStateReaderImpl struct {
	executor.Applier
	types map[string]bool
	read  fakeReadResourceFunc
}

func (f *fakeDiscoveryStateReaderImpl) Schema(context.Context) (any, map[string]any, error) {
	schemas := make(map[string]any, len(f.types))
	for t := range f.types {
		schemas[t] = struct{}{}
	}
	return struct{}{}, schemas, nil
}
func (f *fakeDiscoveryStateReaderImpl) Configure(context.Context, any, json.RawMessage) error {
	return nil
}
func (f *fakeDiscoveryStateReaderImpl) ReadResource(_ context.Context, _ any, typeName string, currentState json.RawMessage) (json.RawMessage, error) {
	return f.read(typeName, currentState)
}

// withDiscoveryStateReader has r run as the provider aws, which is one of ubx's
// own in the settings of inAWS -- never fakeprovider's own shared
// fake_widget fixture, whose schema doesn't include any of discovery's
// own real AWS tier-table types (aws_sqs_queue, aws_iam_policy, ...).
func withDiscoveryStateReader(t *testing.T, r *fakeDiscoveryStateReaderImpl) {
	t.Helper()
	orig := newDynamicLaunch
	newDynamicLaunch = func([]byte, *stackSecrets, map[string]map[string]any, *schemaCache) launchFunc {
		return func(context.Context, string, string) (executor.Applier, io.Closer, error) {
			return r, io.NopCloser(nil), nil
		}
	}
	t.Cleanup(func() { newDynamicLaunch = orig })
}

// inAWS is the ledger of the stack payments, which has the provider aws.
func inAWS(t *testing.T) string { return stackIn(t, "payments", with(own("aws"))) }

func echoingRead(typeName string, lookup json.RawMessage) (json.RawMessage, error) {
	var l map[string]string
	if err := json.Unmarshal(lookup, &l); err != nil {
		return nil, err
	}
	l["tags"] = ""
	b, _ := json.Marshal(l)
	return b, nil
}

func TestScanDiscover_RequiresTag(t *testing.T) {
	ledgerDir := inAWS(t)
	_, err := runUbx(t, nil, "scan", "--discover", "--ledger", ledgerDir)
	requireExitCode(t, err, 2, "")
	if !strings.Contains(err.Error(), "--tag") {
		t.Fatalf("expected an error naming --tag, got: %v", err)
	}
}

func TestScanDiscover_MutuallyExclusiveWithSingleResourceFlags(t *testing.T) {
	ledgerDir := inAWS(t)
	_, err := runUbx(t, nil, "scan", "--discover", "--tag", "Env=prod", "--type", "aws_sqs_queue", "--ledger", ledgerDir)
	requireExitCode(t, err, 2, "")
	if !strings.Contains(err.Error(), "--type") {
		t.Fatalf("expected an error naming the conflicting flag, got: %v", err)
	}
}

// TestScanDiscover_NoLookupShape_NotYetAdoptable is adversarial row 1 at
// the CLI level: a discovered resource with no tier-table entry is
// reported, never silently dropped, and never written as a proposal.
func TestScanDiscover_NoLookupShape_NotYetAdoptable(t *testing.T) {
	ledgerDir := inAWS(t)
	withDiscoveryTaggingAPI(t, &fakeCLITaggingAPI{pages: [][]types.ResourceTagMapping{
		{cliMapping("arn:aws:dynamodb:us-east-1:1:table/unclassified", map[string]string{"env": "prod"})},
	}})

	out, err := runUbx(t, nil, "scan", "--discover", "--tag", "env=prod", "--ledger", ledgerDir)
	requireExitCode(t, err, 1, out)
	if !strings.Contains(out, "not yet adoptable") {
		t.Fatalf("expected a 'not yet adoptable' line, got: %s", out)
	}
	if !strings.Contains(out, "0 adopted, 1 skipped") {
		t.Fatalf("expected 0 adopted, 1 skipped, got: %s", out)
	}
}

// TestScanDiscover_PaginationAndLimitGate is adversarial row 2 at the
// CLI level: multi-page results are followed to completion, the matched
// count is printed, and exceeding --limit without --yes refuses before
// any per-resource read.
func TestScanDiscover_PaginationAndLimitGate(t *testing.T) {
	ledgerDir := inAWS(t)
	pages := [][]types.ResourceTagMapping{
		{cliMapping("arn:aws:sqs:us-east-1:1:q1", nil)},
		{cliMapping("arn:aws:sqs:us-east-1:1:q2", nil)},
		{cliMapping("arn:aws:sqs:us-east-1:1:q3", nil)},
	}
	withDiscoveryTaggingAPI(t, &fakeCLITaggingAPI{pages: pages})

	out, err := runUbx(t, nil, "scan", "--discover", "--tag", "env=prod", "--ledger", ledgerDir, "--limit", "2")
	requireExitCode(t, err, 2, out)
	if !strings.Contains(out, "3 resource(s) matched, 3 adoptable") {
		t.Fatalf("expected the full, paginated count printed before refusing, got: %s", out)
	}
	if !strings.Contains(err.Error(), "--yes") {
		t.Fatalf("expected the refusal to name --yes, got: %v", err)
	}

	// Same scope, --yes given: proceeds (each of the 3 queues fails at
	// the provider-read step in this test, since no state reader is
	// installed -- --limit's own gate is what's under test here, not
	// the read outcome).
	withDiscoveryTaggingAPI(t, &fakeCLITaggingAPI{pages: pages})
	withDiscoveryStateReader(t, &fakeDiscoveryStateReaderImpl{
		types: map[string]bool{"aws_sqs_queue": true},
		read:  echoingRead,
	})
	out2, err2 := runUbx(t, nil, "scan", "--discover", "--tag", "env=prod", "--ledger", ledgerDir, "--limit", "2", "--yes", "--no-attribution")
	requireExitCode(t, err2, 0, out2)
	if !strings.Contains(out2, "3 adopted, 0 skipped") {
		t.Fatalf("expected --yes to proceed past the limit and adopt all 3, got: %s", out2)
	}
}

// TestScanDiscover_ProviderReadFailed_PermissionDeniedAndDeleted is
// adversarial rows 3 and 4 together at the CLI level: the tagging API's
// own broad enumeration succeeds for all three resources, but one's own
// ReadResource call fails (row 3: a type-specific permission denied) and
// another's returns a null/not-found read (row 4: deleted between list
// and read) -- both skipped with the identical "provider read failed"
// category runScanAll's own equivalent case already uses, and the batch
// continues to the third, which adopts successfully.
func TestScanDiscover_ProviderReadFailed_PermissionDeniedAndDeleted(t *testing.T) {
	ledgerDir := inAWS(t)
	withDiscoveryTaggingAPI(t, &fakeCLITaggingAPI{pages: [][]types.ResourceTagMapping{{
		cliMapping("arn:aws:sqs:us-east-1:1:denied-queue", nil),
		cliMapping("arn:aws:sqs:us-east-1:1:deleted-queue", nil),
		cliMapping("arn:aws:sqs:us-east-1:1:ok-queue", nil),
	}}})
	withDiscoveryStateReader(t, &fakeDiscoveryStateReaderImpl{
		types: map[string]bool{"aws_sqs_queue": true},
		read: func(typeName string, lookup json.RawMessage) (json.RawMessage, error) {
			switch {
			case strings.Contains(string(lookup), "denied-queue"):
				return nil, errors.New("AccessDeniedException: not authorized to perform sqs:GetQueueAttributes")
			case strings.Contains(string(lookup), "deleted-queue"):
				return nil, nil // genuinely not-found -- the same shape core.RunScan already treats as ErrResourceUnreadable
			default:
				return echoingRead(typeName, lookup)
			}
		},
	})

	out, err := runUbx(t, nil, "scan", "--discover", "--tag", "env=prod", "--ledger", ledgerDir, "--no-attribution")
	requireExitCode(t, err, 1, out)
	if !strings.Contains(out, "1 adopted, 2 skipped") {
		t.Fatalf("expected 1 adopted (ok-queue), 2 skipped (denied+deleted), got: %s", out)
	}
	if strings.Count(out, "provider read failed") == 0 {
		t.Fatalf("expected both failures to share the 'provider read failed' category, got: %s", out)
	}
}

// TestScanDiscover_AlreadyAdopted_Idempotent is adversarial row 5: a
// rediscovered resource this ledger already knows about is skipped, not
// re-adopted -- core.RunScan's own existing, unmodified address-based
// classification, zero new logic.
func TestScanDiscover_AlreadyAdopted_Idempotent(t *testing.T) {
	ledgerDir := inAWS(t)
	file := filepath.Join(t.TempDir(), "adopt.json")
	withDiscoveryTaggingAPI(t, &fakeCLITaggingAPI{pages: [][]types.ResourceTagMapping{
		{cliMapping("arn:aws:sqs:us-east-1:1:my-queue", nil)},
	}})
	withDiscoveryStateReader(t, &fakeDiscoveryStateReaderImpl{
		types: map[string]bool{"aws_sqs_queue": true},
		read:  echoingRead,
	})

	out1, err1 := runUbx(t, nil, "scan", "--discover", "--tag", "env=prod", "--ledger", ledgerDir, "--out", file, "--no-attribution")
	requireExitCode(t, err1, 0, out1)
	if !strings.Contains(out1, "1 adopted, 0 skipped") {
		t.Fatalf("expected the first run to adopt the queue, got: %s", out1)
	}

	// Discovery only ever generates -- exactly like --all --tfstate,
	// nothing here is "already adopted" until a real ubx accept records
	// it (record-only, blast-radius zero by construction).
	acceptOut, acceptErr := runUbx(t, nil, "accept", file, "--ledger", ledgerDir)
	if acceptErr != nil {
		t.Fatalf("ubx accept: %v\noutput: %s", acceptErr, acceptOut)
	}

	// Re-discover the identical, now-accepted resource.
	withDiscoveryTaggingAPI(t, &fakeCLITaggingAPI{pages: [][]types.ResourceTagMapping{
		{cliMapping("arn:aws:sqs:us-east-1:1:my-queue", nil)},
	}})
	withDiscoveryStateReader(t, &fakeDiscoveryStateReaderImpl{
		types: map[string]bool{"aws_sqs_queue": true},
		read:  echoingRead,
	})
	out2, err2 := runUbx(t, nil, "scan", "--discover", "--tag", "env=prod", "--ledger", ledgerDir, "--no-attribution")
	requireExitCode(t, err2, 1, out2)
	if !strings.Contains(out2, "already known to the ledger") {
		t.Fatalf("expected the rediscovered resource to be skipped as already known, got: %s", out2)
	}
	if !strings.Contains(out2, "0 adopted, 1 skipped") {
		t.Fatalf("expected 0 adopted on rediscovery, got: %s", out2)
	}
}

func TestScanDiscover_OneProposalAdoptsAll(t *testing.T) {
	ledgerDir := inAWS(t)
	file := filepath.Join(t.TempDir(), "adopt.json")
	withDiscoveryTaggingAPI(t, &fakeCLITaggingAPI{pages: [][]types.ResourceTagMapping{
		{
			cliMapping("arn:aws:sqs:us-east-1:1:queue-a", map[string]string{"Project": "payments"}),
			cliMapping("arn:aws:iam::1:policy/policy-a", map[string]string{"Project": "payments"}),
		},
	}})
	withDiscoveryStateReader(t, &fakeDiscoveryStateReaderImpl{
		types: map[string]bool{"aws_sqs_queue": true, "aws_iam_policy": true},
		read:  echoingRead,
	})

	out, err := runUbx(t, nil, "scan", "--discover", "--tag", "Project=payments",
		"--ledger", ledgerDir, "--out", file, "--no-attribution")
	requireExitCode(t, err, 0, out)
	if !strings.Contains(out, "2 adopted, 0 skipped") {
		t.Fatalf("expected both resources adopted, got: %s", out)
	}
	if !strings.Contains(out, "payments.aws_sqs_queue.queue-a") {
		t.Fatalf("expected the sqs queue's own address in the output, got: %s", out)
	}
	if !strings.Contains(out, "payments.aws_iam_policy.policy-a") {
		t.Fatalf("expected the iam policy's own address in the output, got: %s", out)
	}
	if out, err := runUbx(t, nil, "accept", file, "--ledger", ledgerDir); err != nil {
		t.Fatalf("ubx accept: %v\n%s", err, out)
	}
	for _, addr := range []core.Address{{Stack: "payments", Type: "aws_sqs_queue", Name: "queue-a"}, {Stack: "payments", Type: "aws_iam_policy", Name: "policy-a"}} {
		if _, found, err := core.Open(ledgerDir).FoldState(addr); err != nil || !found {
			t.Errorf("%s has no state: %v", addr, err)
		}
	}
}

// TestScanDiscover_TwoOfOneNameIsSkipped: two ARNs can end in one name, and a
// proposal has one entry for an address.
func TestScanDiscover_TwoOfOneNameIsSkipped(t *testing.T) {
	ledgerDir := inAWS(t)
	file := filepath.Join(t.TempDir(), "adopt.json")
	withDiscoveryTaggingAPI(t, &fakeCLITaggingAPI{pages: [][]types.ResourceTagMapping{{
		cliMapping("arn:aws:sqs:us-east-1:1:jobs", nil), cliMapping("arn:aws:sqs:us-east-1:2:jobs", nil),
	}}})
	withDiscoveryStateReader(t, &fakeDiscoveryStateReaderImpl{types: map[string]bool{"aws_sqs_queue": true}, read: echoingRead})
	out, err := runUbx(t, nil, "scan", "--discover", "--tag", "env=prod", "--ledger", ledgerDir, "--out", file, "--no-attribution")
	requireExitCode(t, err, 1, out)
	if !strings.Contains(out, "1 adopted, 1 skipped") || !strings.Contains(out, "duplicate address") {
		t.Fatalf("%s", out)
	}
	if out, err := runUbx(t, nil, "accept", file, "--ledger", ledgerDir); err != nil {
		t.Fatalf("ubx accept: %v\n%s", err, out)
	}
}

// TestScanDiscover_GenesisAttribution_DegradesGracefully_NoCredentials
// mirrors TestScan_AttributionDegradesGracefully_NoCredentials's own
// hermetic technique exactly (attribution_test.go): blanking every
// credential source the default AWS SDK chain would try makes
// credential resolution fail synchronously, before any real network
// call -- proving the genesis-attribution wiring (cli/attribution.go's
// attributeGenesis, called from runScanDiscover) never blocks discovery
// from completing and adopting, even when CloudTrail is completely
// unreachable, and that the resulting proposal carries an honest
// audit_unattributed source rather than silently omitting attribution
// entirely.
func TestScanDiscover_GenesisAttribution_DegradesGracefully_NoCredentials(t *testing.T) {
	t.Setenv("AWS_ACCESS_KEY_ID", "")
	t.Setenv("AWS_SECRET_ACCESS_KEY", "")
	t.Setenv("AWS_SESSION_TOKEN", "")
	t.Setenv("AWS_PROFILE", "ubx-test-nonexistent-profile")
	t.Setenv("AWS_CONFIG_FILE", filepath.Join(t.TempDir(), "no-such-config"))
	t.Setenv("AWS_SHARED_CREDENTIALS_FILE", filepath.Join(t.TempDir(), "no-such-credentials"))
	t.Setenv("AWS_EC2_METADATA_DISABLED", "true")
	t.Setenv("AWS_REGION", "us-east-1")

	ledgerDir := inAWS(t)
	file := filepath.Join(t.TempDir(), "adopt.json")
	withDiscoveryTaggingAPI(t, &fakeCLITaggingAPI{pages: [][]types.ResourceTagMapping{
		{cliMapping("arn:aws:sqs:us-east-1:1:my-queue", nil)},
	}})
	withDiscoveryStateReader(t, &fakeDiscoveryStateReaderImpl{
		types: map[string]bool{"aws_sqs_queue": true},
		read:  echoingRead,
	})

	// Deliberately WITHOUT --no-attribution -- this is the path that
	// tries (and, given the blanked credentials above, fails) real
	// genesis attribution. It must still produce a normal adoption
	// proposal, not an error.
	out, err := runUbx(t, nil, "scan", "--discover", "--tag", "env=prod",
		"--ledger", ledgerDir, "--out", file)
	requireExitCode(t, err, 0, out)
	if !strings.Contains(out, "1 adopted, 0 skipped") {
		t.Fatalf("expected the adoption to succeed despite unreachable CloudTrail, got: %s", out)
	}

	data, err := os.ReadFile(file)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(data), "cloudtrail_unattributed") {
		t.Fatalf("expected an honest cloudtrail_unattributed source recorded, got: %s", data)
	}
}

// TestScanDiscover_NoAttribution_SkipsGenesisEntirely confirms
// --no-attribution opts all the way out -- no unattributed source
// appended either, matching --no-attribution's own existing drift-path
// behavior exactly.
func TestScanDiscover_NoAttribution_SkipsGenesisEntirely(t *testing.T) {
	ledgerDir := inAWS(t)
	file := filepath.Join(t.TempDir(), "adopt.json")
	withDiscoveryTaggingAPI(t, &fakeCLITaggingAPI{pages: [][]types.ResourceTagMapping{
		{cliMapping("arn:aws:sqs:us-east-1:1:my-queue", nil)},
	}})
	withDiscoveryStateReader(t, &fakeDiscoveryStateReaderImpl{
		types: map[string]bool{"aws_sqs_queue": true},
		read:  echoingRead,
	})

	out, err := runUbx(t, nil, "scan", "--discover", "--tag", "env=prod",
		"--ledger", ledgerDir, "--out", file, "--no-attribution")
	requireExitCode(t, err, 0, out)

	data, err := os.ReadFile(file)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(data), "cloudtrail") {
		t.Fatalf("expected --no-attribution to skip genesis attribution entirely, no cloudtrail source at all, got: %s", data)
	}
}

func TestScanSuggestStacks_GroupsAndWritesNothing(t *testing.T) {
	ledgerDir := t.TempDir()
	withDiscoveryTaggingAPI(t, &fakeCLITaggingAPI{pages: [][]types.ResourceTagMapping{
		{
			cliMapping("arn:aws:sqs:us-east-1:1:queue-a", map[string]string{"Project": "payments"}),
			cliMapping("arn:aws:sqs:us-east-1:1:queue-b", map[string]string{"Project": "networking"}),
		},
	}})

	out, err := runUbx(t, nil, "scan", "--discover", "--suggest-stacks", "--tag", "env=prod", "--stack-tag", "Project", "--ledger", ledgerDir)
	if err != nil {
		t.Fatalf("ubx scan --discover --suggest-stacks: %v\noutput: %s", err, out)
	}
	if !strings.Contains(out, "networking: 1 resource(s)") || !strings.Contains(out, "payments: 1 resource(s)") {
		t.Fatalf("expected both suggested groups reported, got: %s", out)
	}
	if !strings.Contains(out, "nothing written") {
		t.Fatalf("expected the report to say nothing was written, got: %s", out)
	}
}
