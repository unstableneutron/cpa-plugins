package main

import (
	"maps"
	"strings"
	"testing"
)

func TestParseConfigSolUltrafastIDs(t *testing.T) {
	t.Parallel()
	const observe = "enabled: true\nobserve: true\nmanagement_url: http://127.0.0.1:8317\n"
	const active = observe + "active: true\nscheduler_exclusive: true\n"
	for _, tc := range []struct {
		name    string
		yaml    string
		want    map[string]bool
		wantErr bool
	}{
		{name: "omitted", yaml: active},
		{name: "exact strings", yaml: active + "sol_ultrafast_ids: [Pro, '123', !!str true]\n", want: map[string]bool{"Pro": true, "123": true, "true": true}},
		{name: "disabled", yaml: "enabled: false\nsol_ultrafast_ids: [pro]\n"},
		{name: "disabled with malformed allowlist", yaml: "enabled: false\nsol_ultrafast_ids: null\n", wantErr: true},
		{name: "inactive", yaml: observe + "sol_ultrafast_ids: [pro]\n", wantErr: true},
		{name: "blank", yaml: active + "sol_ultrafast_ids:\n", wantErr: true},
		{name: "null", yaml: active + "sol_ultrafast_ids: null\n", wantErr: true},
		{name: "empty list", yaml: active + "sol_ultrafast_ids: []\n", wantErr: true},
		{name: "scalar", yaml: active + "sol_ultrafast_ids: fixture-private-id\n", wantErr: true},
		{name: "mapping", yaml: active + "sol_ultrafast_ids: {fixture-private-id: true}\n", wantErr: true},
		{name: "null item", yaml: active + "sol_ultrafast_ids: [fixture-private-id, null]\n", wantErr: true},
		{name: "numeric item", yaml: active + "sol_ultrafast_ids: [123]\n", wantErr: true},
		{name: "boolean item", yaml: active + "sol_ultrafast_ids: [true]\n", wantErr: true},
		{name: "empty item", yaml: active + "sol_ultrafast_ids: ['']\n", wantErr: true},
		{name: "padded item", yaml: active + "sol_ultrafast_ids: [' fixture-private-id ']\n", wantErr: true},
		{name: "duplicate", yaml: active + "sol_ultrafast_ids: [fixture-private-id, 'fixture-private-id']\n", wantErr: true},
		{name: "sequence alias", yaml: active + "fixture: &ids [fixture-private-id]\nsol_ultrafast_ids: *ids\n", wantErr: true},
		{name: "item alias", yaml: active + "fixture: &id fixture-private-id\nsol_ultrafast_ids: [*id]\n", wantErr: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg, err := parseConfig([]byte(tc.yaml))
			if tc.wantErr {
				if err == nil || strings.Contains(err.Error(), "fixture-private-id") {
					t.Fatalf("expected a redacted configuration error, got %v", err)
				}
				return
			}
			if err != nil || (cfg.SolUltrafastIDs == nil) != (tc.want == nil) || !maps.Equal(cfg.SolUltrafastIDs, tc.want) {
				t.Fatalf("allowlist = %v, error = %v; want %v", cfg.SolUltrafastIDs, err, tc.want)
			}
		})
	}
}
