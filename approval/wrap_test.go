package approval

import (
	"os"
	"regexp"
	"strings"
	"testing"
)

// TestPage_LongLinesWrap: a line longer than the window is not cut off at
// its edge, where what it says could be missed (UBI-349). How it looks was
// checked in a browser; this holds the rules that do it.
func TestPage_LongLinesWrap(t *testing.T) {
	src, err := os.ReadFile("loopback.go")
	if err != nil {
		t.Fatal(err)
	}
	rule := regexp.MustCompile(`(?m)^  pre \{.*\}$`).FindString(string(src))
	if !strings.Contains(rule, "white-space: pre-wrap;") || !strings.Contains(rule, "overflow-wrap: anywhere;") {
		t.Errorf("the page's pre rule does not wrap: %q", rule)
	}
}
