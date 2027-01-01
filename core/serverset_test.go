package core

import (
	"encoding/json"
	"slices"
	"testing"

	"github.com/ubiquex/ubiquex/internal/attrplace"
)

// everyOwned is a schema where nobody but the provider can set anything but these.
type everyOwned []string

func (s everyOwned) Place(path string) attrplace.Place {
	return attrplace.Place{Named: true, Computed: true, Owned: !slices.Contains(s, path)}
}

// TestDriftBetween (UBI-426): what only the provider sets is set aside and named,
// unless it says that this is another thing.
func TestDriftBetween(t *testing.T) {
	for name, c := range map[string]struct {
		typ            string
		before, after  string
		persons        everyOwned
		diff, set, new []string
	}{
		"an etag and a time":         {before: `{"etag":"1","updated_at":"a"}`, after: `{"etag":"2","updated_at":"b"}`, set: []string{"etag", "updated_at"}},
		"beside what a person can":   {before: `{"etag":"1","note":"a"}`, after: `{"etag":"2","note":"b"}`, persons: everyOwned{"note"}, diff: []string{"note"}, set: []string{"etag"}},
		"optional and computed":      {before: `{"id":"1"}`, after: `{"id":"2"}`, persons: everyOwned{"id"}, diff: []string{"id"}},
		"nested, in a list":          {before: `{"l":[{"at":1},{"at":2}]}`, after: `{"l":[{"at":1},{"at":3}]}`, persons: everyOwned{"l", "l.0", "l.1"}, set: []string{"l"}},
		"one more in a list":         {before: `{"l":[{"at":1}]}`, after: `{"l":[{"at":1},{"at":2,"note":"b"}]}`, persons: everyOwned{"l", "l.0", "l.1", "l.1.note"}, diff: []string{"l"}},
		"Kubernetes' uid":            {before: `{"metadata":{"uid":"1","resourceVersion":"1"}}`, after: `{"metadata":{"uid":"2","resourceVersion":"9"}}`, persons: everyOwned{"metadata"}, diff: []string{"metadata.resourceVersion", "metadata.uid"}, new: []string{"metadata.uid"}},
		"its time alone":             {before: `{"metadata":{"creation_timestamp":"2027-01-01T00:00:00Z"}}`, after: `{"metadata":{"creation_timestamp":"2027-01-02T00:00:00Z"}}`, persons: everyOwned{"metadata"}, diff: []string{"metadata.creation_timestamp"}, new: []string{"metadata.creation_timestamp"}},
		"Terraform's list of one":    {before: `{"metadata":[{"uid":"1"}]}`, after: `{"metadata":[{"uid":"2"}]}`, persons: everyOwned{"metadata", "metadata.0"}, diff: []string{"metadata"}, new: []string{"metadata.0.uid"}},
		"one moment, in two ways":    {before: `{"created_at":"2027-01-01T00:00:00Z"}`, after: `{"created_at":"2027-01-01T01:00:00.000+01:00"}`, set: []string{"created_at"}},
		"Azure's systemData":         {before: `{"systemData":{"createdAt":"a"}}`, after: `{"systemData":{"createdAt":"b"}}`, diff: []string{"systemData.createdAt"}, new: []string{"systemData.createdAt"}},
		"an arn":                     {before: `{"arn":"a:1"}`, after: `{"arn":"a:2"}`, diff: []string{"arn"}, new: []string{"arn"}},
		"the ID by its type":         {typ: "aws_ec2_security_group", before: `{"group_id":"1","vpc_id":"1"}`, after: `{"group_id":"2","vpc_id":"1"}`, diff: []string{"group_id"}, new: []string{"group_id"}},
		"the ID of something else":   {typ: "aws_ec2_security_group", before: `{"latest_version_id":"1"}`, after: `{"latest_version_id":"2"}`, set: []string{"latest_version_id"}},
		"the ID of what is in it":    {before: `{"conditions":[{"id":"1"}],"last_run":{"id":"1","created_at":"a"}}`, after: `{"conditions":[{"id":"2"}],"last_run":{"id":"2","created_at":"b"}}`, set: []string{"conditions", "last_run.created_at", "last_run.id"}},
		"gone from the answer":       {before: `{"etag":"1","uid":"1"}`, after: `{"etag":null}`},
		"an ID that wasn't recorded": {before: `{"uid":null}`, after: `{"uid":"2"}`},
	} {
		t.Run(name, func(t *testing.T) {
			before, after, err := DiffAttributes(json.RawMessage(c.before), json.RawMessage(c.after))
			if err != nil {
				t.Fatal(err)
			}
			d := DriftBetween(c.typ, before, after, c.persons)
			if got := sortedPaths(d.Before, d.After); !slices.Equal(got, c.diff) || !slices.Equal(d.ServerSet, c.set) || !slices.Equal(d.Another, c.new) {
				t.Errorf("it differs in %q, only the provider sets %q, and another one says %q", got, d.ServerSet, d.Another)
			}
		})
	}
}
