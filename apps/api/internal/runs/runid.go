// Package runs holds the run UUID derivation the API needs to start a run.
//
// The Platform API cannot import apps/worker/internal/runs (separate Go
// module), so the run UUID formula is replicated here exactly once. The worker
// remains the single source of truth; runid_test.go pins this replica to golden
// vectors so a drift fails the build (#163 R0).
package runs

import "github.com/google/uuid"

// RunID derives the deterministic run UUID from the workspace and the external
// idempotency key.
//
// replica of apps/worker/internal/runs.RunID; single source of truth lives in
// worker; parity test guards drift (#163 R0)
func RunID(workspaceID uuid.UUID, idempotencyKey string) uuid.UUID {
	return uuid.NewSHA1(uuid.NameSpaceOID,
		[]byte("ai-sdlc-factory/run\x00"+workspaceID.String()+"\x00"+idempotencyKey))
}
