package cli

import (
	"testing"
	"time"

	"github.com/scclabs/nodeferry/internal/wire"
)

func TestActionsTextAtShowsElapsedForRunning(t *testing.T) {
	now := time.Unix(1700000125, 0)
	states := []*wire.ActionState{
		{
			Action:        wire.Action_FACTS,
			State:         "succeeded",
			UpdatedAtUnix: now.Add(-100 * time.Second).Unix(),
		},
		{
			Action:        wire.Action_PREP,
			State:         "running",
			UpdatedAtUnix: now.Add(-125 * time.Second).Unix(),
		},
		{
			Action:        wire.Action_CUTOVER,
			State:         "running",
			UpdatedAtUnix: 0,
		},
	}
	got := actionsTextAt(states, now)
	want := "facts=succeeded prep=running (2m) cutover=running"
	if got != want {
		t.Fatalf("actionsTextAt = %q, want %q", got, want)
	}
}
