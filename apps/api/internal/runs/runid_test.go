package runs

import (
	"testing"

	"github.com/google/uuid"
)

// TestRunIDGoldenVectors pins the replica of apps/worker/internal/runs.RunID to
// fixed vectors. The expected values were produced by the worker formula
// (uuid.NewSHA1(uuid.NameSpaceOID, "ai-sdlc-factory/run\x00<ws>\x00<key>")).
// If this test fails, the API would start RunWorkflow with a UUID that does not
// match the row the worker persists, which is the R0 phantom-write defect.
func TestRunIDGoldenVectors(t *testing.T) {
	vectors := []struct {
		workspace uuid.UUID
		key       string
		want      string
	}{
		{
			workspace: uuid.MustParse("11111111-1111-1111-1111-111111111111"),
			key:       "cmd-1",
			want:      "a6378ddf-2966-59a9-89fc-ab6827d67574",
		},
		{
			workspace: uuid.MustParse("22222222-2222-2222-2222-222222222222"),
			key:       "run:alpha",
			want:      "d3770c9f-e8ba-59a7-a6bf-e1dd67bcdd9e",
		},
		{
			workspace: uuid.MustParse("33333333-3333-3333-3333-333333333333"),
			key:       "idem-key-3",
			want:      "792a217c-b6f4-55bc-962c-eb5511fbfe79",
		},
	}
	for _, v := range vectors {
		got := RunID(v.workspace, v.key)
		if got.String() != v.want {
			t.Errorf("RunID(%s, %q) = %s, want %s", v.workspace, v.key, got, v.want)
		}
	}
}

// TestRunIDIsDeterministic guards the idempotency contract: the same key maps
// to the same UUID and different keys/workspaces do not collide.
func TestRunIDIsDeterministic(t *testing.T) {
	ws := uuid.MustParse("11111111-1111-1111-1111-111111111111")
	first := RunID(ws, "command-1")
	if first != RunID(ws, "command-1") {
		t.Fatal("RunID must be deterministic for the same workspace and key")
	}
	if first == RunID(ws, "command-2") {
		t.Fatal("different idempotency keys must derive different run IDs")
	}
	if first == RunID(uuid.MustParse("44444444-4444-4444-4444-444444444444"), "command-1") {
		t.Fatal("different workspaces must derive different run IDs")
	}
	if first.Version() != 5 {
		t.Fatalf("RunID version = %d, want 5", first.Version())
	}
}
