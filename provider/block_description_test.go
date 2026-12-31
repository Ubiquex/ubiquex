package provider

import (
	"testing"

	"github.com/ubiquex/ubiquex/provider/tfplugin5"
	"github.com/ubiquex/ubiquex/provider/tfplugin6"
)

// TestBlock_Description: what a provider says about a type is read, in both
// protocols. The search of the schema tool looks at it.
func TestBlock_Description(t *testing.T) {
	const says = "A virtual network."
	b, err := newReader().block(&tfplugin6.Schema_Block{Description: says})
	if err != nil || b.Description != says {
		t.Errorf("%q, %v", b.Description, err)
	}
	if b := blockFromV5(&tfplugin5.Schema_Block{Description: says}); b.Description != says {
		t.Errorf("%q", b.Description)
	}
}
