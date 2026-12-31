package core

import (
	"encoding/json"
	"testing"
)

// TestHash_OfWhatALedgerHas: what a ledger got before a provider had needs and a
// change said where it happens (UBI-402) has the hash that it had then.
func TestHash_OfWhatALedgerHas(t *testing.T) {
	for want, raw := range map[string]string{
		"2b999c86874a916b4dd98f57e76ae8f6a06c3aced14e12d8f14d1f9246a3460a": `{"schema_version":1,"stack":"payments","parent":"","kind":"settings","intent":{"summary":"say what the stack is"},"delta":{},
			"settings":{"after":{"providers":[{"kind":"terraform","source":"hashicorp/aws","version":"5.60.0","config":{"region":"eu-west-1","retries":3}},{"kind":"ubx","name":"kubernetes","source":"ubiquex/kubernetes","version":"1.4.0"}],"secrets":["db_password"]}},
			"resolution":{"resolved_at":"2026-12-28T12:00:00Z"},"cost_delta":{"monthly_usd":0},"blast_radius":{"creates":0,"modifies":0,"destroys":0},"status":"draft"}`,
		"ad5e36253bda08f78c6a61db5a33fc471e40afe340efd18ab643a418eb8dc49e": `{"schema_version":1,"stack":"payments","parent":"7f3c1a9e0b2d4c6e8f1a3b5c7d9e0f2a4b6c8d0e1f3a5b7c9d1e3f5a7b9c1d3e","kind":"change","intent":{"summary":"a bucket"},
			"delta":{"creates":[{"stack":"payments","type":"aws_s3_bucket","name":"logs","config":{"bucket":"logs"},"provider":{"source":"hashicorp/aws","version":"5.60.0"}}]},
			"resolution":{"resolved_at":"2026-12-28T12:00:00Z"},"cost_delta":{"monthly_usd":0},"blast_radius":{"creates":1,"modifies":0,"destroys":0},"status":"draft"}`,
	} {
		var p Proposal
		if err := json.Unmarshal([]byte(raw), &p); err != nil {
			t.Fatal(err)
		}
		if got, err := Hash(&p); err != nil || got != want {
			t.Errorf("%s, %v, want %s", got, err, want)
		}
	}
}
