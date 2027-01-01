package core

import (
	"encoding/json"
	"strings"
	"testing"
)

// TestValueText: a marker is words at every depth, and nothing else is.
func TestValueText(t *testing.T) {
	const id, later = `{"$computed":{"from":"payments.aws_kms_key.main.arn"}}`, "<payments.aws_kms_key.main.arn, known after that is applied>"
	text := func(doc string) string { b, _ := json.Marshal(doc); return string(b) }
	for raw, want := range map[string]string{
		id:                                   later,
		`{"$join":["a:",` + id + `,"/*"]}`:   `"a:" + ` + later + ` + "/*"`,
		`{"$secret":{"name":"db_password"}}`: "<the secret db_password>",
		`{"$secret":{"name":"a b>"}}`:        `<the secret "a b>">`,
		`{"$redacted":{"sha256":"ab"}}`:      "<sensitive, not shown>",
		`{"$ephemeral":true}`:                "<a value that ubx did not keep>",
		`{"b":[1.50,` + id + `],"a":{"$in":[` + id + `]}}`:        `{"a":{"$in":[` + later + `]},"b":[1.5,` + later + `]}`,
		text(`{"Resource":[` + id + `,"x"], "Version":"2012"}`):   `<the JSON text {"Resource":[` + later + `,"x"],"Version":"2012"}>`,
		`{"policy":` + text(`{"k":{"$join":["a",`+id+`]}}`) + `}`: `{"policy":<the JSON text {"k":"a" + ` + later + `}>}`,

		// What is no marker stays as it is, and a text stays in its quotes.
		`{"b":"<&>","a":null}`: `{"a":null,"b":"<&>"}`,
		text(later):            `"` + later + `"`,
		text(`{"$ref":"#/components/schemas/Pet"}`): `"{\"$ref\":\"#/components/schemas/Pet\"}"`,
		text(`{"$secret": {"name": "x"}}`):          `"{\"$secret\": {\"name\": \"x\"}}"`,
		`{"$secret":{"name":"x"},"a":1}`:            `{"$secret":{"name":"x"},"a":1}`,
		`{"$computed":{"from":"x.y.z.w","a":1}}`:    `{"$computed":{"a":1,"from":"x.y.z.w"}}`,
	} {
		if got := RawText(json.RawMessage(raw)); got != want {
			t.Errorf("%s\n got  %s\n want %s", raw, got, want)
		}
	}
}

// TestRenderProposal_SourceOfAJoin: where a text was put together from is JSON in the
// plan, as a text.
func TestRenderProposal_SourceOfAJoin(t *testing.T) {
	source, err := SourceText(map[string]any{JoinMarkerKey: []any{"in ", map[string]any{ComputedMarkerKey: map[string]any{"from": "payments.db.a.zone"}}}})
	if err != nil {
		t.Fatal(err)
	}
	p := renderFixture()
	p.Resolution.Inputs = append(p.Resolution.Inputs, ResolutionInput{Kind: inputKindReference, Resource: "payments.db.new", From: "note", Status: source})
	page := string(mustRender(t, p))
	if !strings.Contains(page, `.status = "in " + <payments.db.a.zone>`+"\n") || strings.Contains(page, `\"$`) {
		t.Error(page)
	}
}
