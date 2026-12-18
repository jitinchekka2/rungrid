package ui

import (
	"context"
	"encoding/json"
	"fmt"
	"testing"

	"rungrid/internal/ledger"
	"rungrid/internal/scenario"
	"rungrid/internal/simclock"
)

// The page calls .map/.length on every list in the snapshot, so a list must
// always be [] and never null (a Go nil slice marshals to null).
func nulls(path string, v any, out *[]string) {
	switch x := v.(type) {
	case nil:
		*out = append(*out, path)
	case map[string]any:
		for k, e := range x {
			nulls(path+"."+k, e, out)
		}
	case []any:
		for i, e := range x {
			nulls(fmt.Sprintf("%s[%d]", path, i), e, out)
		}
	}
}

func TestSnapshotJSONHasNoNulls(t *testing.T) {
	spec := scenario.Spec{Seed: 42, Scale: 1}
	spec.Defaults()
	w := scenario.Build(context.Background(), spec, [2]*ledger.Writer{})
	c := NewController(w, 300, spec.Until)
	for _, tc := range []struct {
		name string
		at   int
	}{
		{"start of day", 0},
		{"08:30", 8*3600 + 1800},
		{"11:00", 11 * 3600},
		{"15:00", 15 * 3600},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c.FastForward(simclock.Time(tc.at))
			c.publish()
			var m any
			if err := json.Unmarshal(*c.snap.Load(), &m); err != nil {
				t.Fatal(err)
			}
			var got []string
			nulls("snapshot", m, &got)
			for _, p := range got {
				t.Errorf("%s is null; the page expects a list", p)
			}
		})
	}
}
