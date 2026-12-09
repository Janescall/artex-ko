package server

import (
	"testing"

	"github.com/Autumn-27/artex/agent"
	"github.com/Autumn-27/artex/db"
)

type nopUsageRecorder struct{}

func (nopUsageRecorder) InsertToolUsage(*db.ToolUsage) error { return nil }

// The harness only sees the outermost wrapper (meteredTool around the DB-override
// decorator), so both must forward set_goals' RawInput opt-out.
func TestMeteredToolForwardsRawInput(t *testing.T) {
	ts := agent.NewToolSet(nil, "")
	seen := 0
	for _, core := range ts.AllDomainTools() {
		wrapped := meterTool(agent.DecorateTool(core, "", nil), nopUsageRecorder{}, core.Name(), "goals", agent.RunInfo{})
		r, ok := wrapped.(interface{ AcceptsRawInput() bool })
		want := core.Name() == "set_goals" || core.Name() == "set_constraints"
		if want {
			seen++
		}
		if got := ok && r.AcceptsRawInput(); got != want {
			t.Errorf("%s: AcceptsRawInput=%v want %v", core.Name(), got, want)
		}
	}
	if seen != 2 {
		t.Fatalf("set_goals/set_constraints not in AllDomainTools (seen=%d)", seen)
	}
}
