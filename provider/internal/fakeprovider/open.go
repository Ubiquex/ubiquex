package main

import (
	"context"
	"errors"
	"io/fs"
	"os"
	"path/filepath"

	"github.com/ubiquex/ubiquex/provider/tfplugin6"
)

// openServerV6 (UBI-410) has one resource, a fake_open, with an open attribute
// in the elements of a list, a set, a map and a nested block. It keeps the bytes
// that it is sent and gives them back, and never looks at them: the library that
// the other servers here read them with has no list of elements that differ.
type openServerV6 struct {
	tfplugin6.UnimplementedProviderServer
}

func openBlock() *tfplugin6.Schema_Block {
	part := func() []*tfplugin6.Schema_Attribute {
		return []*tfplugin6.Schema_Attribute{attr("name", `"string"`, false), attr("open", `"dynamic"`, false)}
	}
	return &tfplugin6.Schema_Block{
		Attributes: []*tfplugin6.Schema_Attribute{
			{Name: "name", Type: []byte(`"string"`), Required: true},
			nestedAttr("in_list", tfplugin6.Schema_Object_LIST, part()...),
			nestedAttr("in_set", tfplugin6.Schema_Object_SET, part()...),
			nestedAttr("in_map", tfplugin6.Schema_Object_MAP, part()...),
			attr("any", `["map","dynamic"]`, false),
		},
		BlockTypes: []*tfplugin6.Schema_NestedBlock{{TypeName: "in_block", Nesting: tfplugin6.Schema_NestedBlock_LIST, Block: &tfplugin6.Schema_Block{Attributes: part()}}},
	}
}

func openPath() string { return filepath.Join(os.Getenv("FAKEPROVIDER_STATE_DIR"), "open.msgpack") }

func (openServerV6) GetProviderSchema(context.Context, *tfplugin6.GetProviderSchema_Request) (*tfplugin6.GetProviderSchema_Response, error) {
	return &tfplugin6.GetProviderSchema_Response{
		Provider:        &tfplugin6.Schema{Block: &tfplugin6.Schema_Block{}},
		ResourceSchemas: map[string]*tfplugin6.Schema{"fake_open": {Version: 1, Block: openBlock()}},
	}, nil
}

func (openServerV6) ConfigureProvider(context.Context, *tfplugin6.ConfigureProvider_Request) (*tfplugin6.ConfigureProvider_Response, error) {
	return &tfplugin6.ConfigureProvider_Response{}, nil
}

func (openServerV6) ReadResource(context.Context, *tfplugin6.ReadResource_Request) (*tfplugin6.ReadResource_Response, error) {
	held, err := os.ReadFile(openPath())
	if errors.Is(err, fs.ErrNotExist) {
		return &tfplugin6.ReadResource_Response{}, nil
	}
	return &tfplugin6.ReadResource_Response{NewState: &tfplugin6.DynamicValue{Msgpack: held}}, err
}

func (openServerV6) PlanResourceChange(_ context.Context, req *tfplugin6.PlanResourceChange_Request) (*tfplugin6.PlanResourceChange_Response, error) {
	return &tfplugin6.PlanResourceChange_Response{PlannedState: req.ProposedNewState}, nil
}

func (openServerV6) ApplyResourceChange(_ context.Context, req *tfplugin6.ApplyResourceChange_Request) (*tfplugin6.ApplyResourceChange_Response, error) {
	return &tfplugin6.ApplyResourceChange_Response{NewState: req.PlannedState}, os.WriteFile(openPath(), req.PlannedState.GetMsgpack(), 0o600)
}
