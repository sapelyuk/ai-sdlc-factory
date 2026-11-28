package audit

import (
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
)

// TestValidateActor pins the actor contract shared by the audit log and the
// run event payload (StageTransitionPayload.actor).
func TestValidateActor(t *testing.T) {
	valid := []string{
		"agent:" + uuid.New().String(),
		"human:" + uuid.New().String(),
		"system:worker",
		"system:agent-runtime",
		"service:api",
		"service:svc.v1_x-y",
	}
	for _, actor := range valid {
		assert.NoError(t, ValidateActor(actor), "actor %q must be accepted", actor)
	}

	invalid := []string{
		"",
		"agent",
		"agent:",
		"agent:not-a-uuid",
		"human:123",
		"system:",
		"system:bad name",
		"system:-leading-separator",
		"bot:x",
		"service:" + strings.Repeat("a", 129),
	}
	for _, actor := range invalid {
		assert.ErrorIs(t, ValidateActor(actor), ErrInvalidActor, "actor %q must be rejected", actor)
	}
}

// TestActionRunStatusChanged pins the wire value: dashboards and policy
// queries filter on the literal string (ADR-027 point 4).
func TestActionRunStatusChanged(t *testing.T) {
	assert.Equal(t, "run_status_changed", ActionRunStatusChanged)
}
