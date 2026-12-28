package build

import (
	"testing"
	"time"
)

func TestWorkersComponentIgnoresWorkersThatAreGone(t *testing.T) {
	now := time.Now()
	gone := WorkerHealth{WorkerID: "old-pod-1", Status: WorkerStateReady, LastSeenAt: now.Add(-time.Hour)}
	ready := WorkerHealth{WorkerID: "pod-1", Status: WorkerStateReady, Reporting: true, LastSeenAt: now}
	down := WorkerHealth{WorkerID: "pod-2", Status: WorkerStateUnavailable, Detail: "refused", Reporting: true, LastSeenAt: now}
	starting := WorkerHealth{WorkerID: "pod-3", Status: WorkerStateStarting, Reporting: true, LastSeenAt: now}
	for name, test := range map[string]struct {
		workers                []WorkerHealth
		state, summary, detail string
	}{
		"none":        {nil, ComponentOffline, "No build worker is running, so builds wait in the queue.", ""},
		"only gone":   {[]WorkerHealth{gone}, ComponentOffline, "No build worker is running, so builds wait in the queue.", ""},
		"ready":       {[]WorkerHealth{gone, ready}, ComponentOnline, "1 of 1 ready to take builds", ""},
		"partly down": {[]WorkerHealth{ready, down}, ComponentOnline, "1 of 2 ready to take builds", "refused"},
		"down":        {[]WorkerHealth{down}, ComponentOffline, "0 of 1 ready to take builds", "refused"},
		"starting":    {[]WorkerHealth{starting}, ComponentUnknown, "0 of 1 ready to take builds", ""},
	} {
		got := WorkersComponent(test.workers)
		if got.State != test.state || got.Summary != test.summary || got.Detail != test.detail {
			t.Errorf("%s: %+v", name, got)
		}
	}
}
