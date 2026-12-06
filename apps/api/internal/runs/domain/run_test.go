package domain

import "testing"

func TestRunOutcomeValid(t *testing.T) {
	valid := []RunOutcome{OutcomeRunning, OutcomeSucceeded, OutcomeFailed, OutcomeCancelled}
	for _, o := range valid {
		if !o.Valid() {
			t.Errorf("%q.Valid() = false, want true", o)
		}
	}
	if RunOutcome("done").Valid() {
		t.Error(`"done".Valid() = true, want false`)
	}
}
