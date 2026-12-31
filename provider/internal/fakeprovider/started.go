package main

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"

	"github.com/ubiquex/ubiquex/provider/tfplugin6"
)

// As one of ubx's own programs this gets few variables (UBI-402), so a test says in
// the snapshot what it does: fakeprovider.json there has variables for it to set
// for itself, as if it had been started with them.
//
// FAKEPROVIDER_ENVIRONMENT, a file, gets a line for each start: the variables that
// this was started with, as a JSON list. It is written before any is set.
func readSnapshot() {
	started := os.Environ()
	if snapshot := os.Getenv("UBX_SNAPSHOT_PATH"); snapshot != "" {
		raw, err := os.ReadFile(filepath.Join(snapshot, "fakeprovider.json"))
		var set map[string]string
		if err == nil {
			err = json.Unmarshal(raw, &set)
		} else if os.IsNotExist(err) {
			err = nil
		}
		if err != nil {
			fail(err)
		}
		for name, value := range set {
			_ = os.Setenv(name, value)
		}
	}
	if file := os.Getenv("FAKEPROVIDER_ENVIRONMENT"); file != "" {
		line, err := json.Marshal(started)
		if err != nil {
			fail(err)
		}
		f, err := os.OpenFile(file, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o600)
		if err != nil {
			fail(err)
		}
		if _, err := fmt.Fprintln(f, string(line)); err != nil {
			fail(err)
		}
		_ = f.Close()
	}
}

func fail(err error) {
	fmt.Fprintln(os.Stderr, "fakeprovider:", err)
	os.Exit(2)
}

// ownSettings are the settings in FAKEPROVIDER_SETTINGS, a JSON list, for vault-v6.
func ownSettings() []*tfplugin6.Schema_Attribute {
	raw := os.Getenv("FAKEPROVIDER_SETTINGS")
	if raw == "" {
		return nil
	}
	var each []struct {
		Name, Description   string
		Type                json.RawMessage
		Required, Sensitive bool
	}
	if err := json.Unmarshal([]byte(raw), &each); err != nil {
		fail(err)
	}
	var out []*tfplugin6.Schema_Attribute
	for _, a := range each {
		out = append(out, &tfplugin6.Schema_Attribute{Name: a.Name, Type: a.Type, Description: a.Description, Required: a.Required, Optional: !a.Required, Sensitive: a.Sensitive})
	}
	return out
}
