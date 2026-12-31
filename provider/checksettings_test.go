package provider

import (
	"encoding/json"
	"fmt"
	"strings"
	"testing"

	"github.com/ubiquex/ubiquex/internal/decimal"
)

// TestCheckSettings at every depth, with no value in what it says. What it takes,
// Configure can send.
func TestCheckSettings(t *testing.T) {
	str, num := json.RawMessage(`"string"`), json.RawMessage(`"number"`)
	login := []Attribute{{Name: "user", Type: str, Required: true, Description: "who"}, {Name: "tries", Type: num, Optional: true}}
	block := Block{
		Attributes: []Attribute{
			{Name: "region", Type: str, Required: true, Description: "where"},
			{Name: "retries", Type: num, Optional: true},
			{Name: "hosts", Type: json.RawMessage(`["list","string"]`), Optional: true},
			{Name: "login", Nesting: NestingSingle, NestedAttributes: login, Optional: true},
			{Name: "logins", Nesting: NestingMap, NestedAttributes: login, Optional: true},
			{Name: "each", Nesting: NestingList, NestedAttributes: login, Optional: true},
		},
		NestedBlocks: []NestedBlock{{TypeName: "assume", Nesting: NestingList, Block: Block{Attributes: login}}},
	}
	for config, want := range map[string]string{
		`{"region":"a"}`: "",
		`{"region":"a","retries":3,"hosts":["b"],"login":{"user":"c"},"logins":{"d":{"user":"e","tries":1}},"each":[{"user":"f"}],"assume":{"user":"g"}}`: "",
		`{"region":"a","retries":null,"login":null,"assume":[]}`:                 "",
		`{"region":{"$secret":{"name":"s"}},"hosts":[{"$secret":{"name":"s"}}]}`: "",
		`{}`:                                 "region missing where",
		`{"region":["hunter2"]}`:             "region string where",
		`{"region":"a","retries":"hunter2"}`: "retries number",
		`{"region":"a","retries":{"$secret":{"name":"s"}}}`:         "retries number",
		`{"region":"a","hosts":"hunter2"}`:                          "hosts list of string",
		`{"region":"a","max_retries":"hunter2"}`:                    "max_retries unknown, retries",
		`{"region":"a","login":"hunter2"}`:                          "login object",
		`{"region":"a","login":{"tries":1}}`:                        "login.user missing who",
		`{"region":"a","login":{"user":"c","tries_max":"hunter2"}}`: "login.tries_max unknown, tries",
		`{"region":"a","logins":{"d":{"user":1,"tries":"x"}}}`:      "logins.d.tries number",
		`{"region":"a","logins":{"d":"hunter2"}}`:                   "logins map of objects",
		`{"region":"a","each":{"user":"f"}}`:                        "each list of objects",
		`{"region":"a","assume":[{"user":"g"},{"tries":2}]}`:        "assume.user missing who",
	} {
		var m map[string]any
		if err := decimal.Unmarshal([]byte(config), &m); err != nil {
			t.Fatal(err)
		}
		var each []string
		for _, i := range CheckSettings(block, m) {
			what := i.Wants
			switch {
			case i.Missing:
				what = "missing"
			case i.Unknown():
				what = "unknown, " + i.Closest
			}
			each = append(each, strings.TrimSpace(i.Path+" "+what+" "+i.Description))
		}
		got := strings.Join(each, "; ")
		if got != want || strings.Contains(fmt.Sprint(got), "hunter2") {
			t.Errorf("%s: %q, want %q", config, got, want)
		}
		if want == "" {
			if _, err := encodeDynamicValue(block, []byte(strings.ReplaceAll(config, `{"$secret":{"name":"s"}}`, `"x"`))); err != nil {
				t.Errorf("%s can't be sent: %v", config, err)
			}
		}
	}
}
