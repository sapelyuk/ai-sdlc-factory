// Package runevents publishes run lifecycle events to NATS JetStream.
//
// It is the first Go publisher in the repository and the producer side of the
// run_events.proto contract. The message body is the JSON form of RunEvent:
//
//	{"run_id":"...","event_type":"RUN_EVENT_TYPE_STAGE_TRANSITION",
//	 "payload":{...StageTransitionPayload...},"timestamp":"..."}
//
// StageTransitionPayload is serialized as the JSON object carried in
// RunEvent.payload, exactly as packages/contracts/events/run_events.proto
// documents. Delivery is at-least-once: the publisher waits for the JetStream
// ack and returns an error on failure, so the Temporal activity retry policy
// decides when to try again. Retries are deduplicated by the idempotency key
// <run_id>:<transition sequence>, sent as the Nats-Msg-Id header; consumers
// must still treat processing as idempotent (at-least-once contract).
package runevents

import (
	"errors"
	"fmt"
	"time"

	"github.com/google/uuid"

	"github.com/sapelyuk/ai-sdlc-factory/apps/worker/internal/runs"
	sdkaudit "github.com/sapelyuk/ai-sdlc-factory/packages/sdk-go/audit"
)

// RunEventTypeStageTransition is RUN_EVENT_TYPE_STAGE_TRANSITION = 4 of
// packages/contracts/events/run_events.proto. The JSON form uses the enum
// name, matching the proto JSON mapping.
const RunEventTypeStageTransition = "RUN_EVENT_TYPE_STAGE_TRANSITION"

const (
	// SubjectPrefix and SubjectSuffix build the per-run subject
	// "ai-sdlc-factory.runs.<run_id>.events". The run ID is validated as a
	// UUID, so it cannot introduce subject separators or wildcards.
	SubjectPrefix = "ai-sdlc-factory.runs."
	SubjectSuffix = ".events"
	// StreamName is the JetStream stream created idempotently by the
	// publisher at startup.
	StreamName = "AI_SDLC_FACTORY_RUN_EVENTS"
	// StreamSubjects is the wildcard that captures every per-run subject.
	StreamSubjects = "ai-sdlc-factory.runs.*.events"
	// DedupWindow is the JetStream duplicate-detection window. A retried
	// activity inside the window is acknowledged with the original sequence
	// and is not stored twice.
	DedupWindow = 2 * time.Minute
)

// StageTransitionPayload mirrors fields 1-7 of StageTransitionPayload in
// packages/contracts/events/run_events.proto.
type StageTransitionPayload struct {
	RunID      string `json:"run_id"`
	StageRunID string `json:"stage_run_id"`
	From       string `json:"from"`
	To         string `json:"to"`
	Actor      string `json:"actor"`
	Gate       string `json:"gate"`
	Reason     string `json:"reason"`
}

// RunEvent is the envelope of run_events.proto: RunEvent{run_id, event_type,
// payload, timestamp}. The typed payload is carried in Payload.
type RunEvent struct {
	RunID     string                 `json:"run_id"`
	EventType string                 `json:"event_type"`
	Payload   StageTransitionPayload `json:"payload"`
	Timestamp time.Time              `json:"timestamp"`
}

// Validate reports a payload that cannot be published. Run and stage IDs are
// UUIDs, the statuses are SDLC states and the actor follows the audit actor
// contract, so a malformed event fails before it reaches JetStream.
func (p StageTransitionPayload) Validate() error {
	if _, err := uuid.Parse(p.RunID); err != nil {
		return fmt.Errorf("runevents: run_id %q is not a UUID: %w", p.RunID, err)
	}
	if p.StageRunID != "" {
		if _, err := uuid.Parse(p.StageRunID); err != nil {
			return fmt.Errorf("runevents: stage_run_id %q is not a UUID: %w", p.StageRunID, err)
		}
	}
	if !runs.RunStatus(p.From).Valid() {
		return fmt.Errorf("runevents: from %q is not an SDLC status", p.From)
	}
	if !runs.RunStatus(p.To).Valid() {
		return fmt.Errorf("runevents: to %q is not an SDLC status", p.To)
	}
	if err := sdkaudit.ValidateActor(p.Actor); err != nil {
		return fmt.Errorf("runevents: actor: %w", err)
	}
	return nil
}

// Validate reports an envelope that does not match the proto contract.
func (e RunEvent) Validate() error {
	if e.EventType != RunEventTypeStageTransition {
		return fmt.Errorf("runevents: unsupported event type %q", e.EventType)
	}
	if e.RunID != e.Payload.RunID {
		return errors.New("runevents: envelope run_id does not match the payload run_id")
	}
	if e.Timestamp.IsZero() {
		return errors.New("runevents: timestamp is required")
	}
	return e.Payload.Validate()
}

// Subject returns the per-run JetStream subject.
func Subject(runID string) (string, error) {
	if _, err := uuid.Parse(runID); err != nil {
		return "", fmt.Errorf("runevents: run_id %q is not a UUID: %w", runID, err)
	}
	return SubjectPrefix + runID + SubjectSuffix, nil
}

// TransitionIDKey is the idempotency key of one transition: the run ID plus
// the transition sequence. The sequence is the one-based ordinal of the
// transition in the run lifecycle and is owned by the workflow (Stage 3): it
// starts at 0 and is incremented before each record is written, so the first
// transition carries 1. It is what distinguishes two identical from/to pairs
// across feedback cycles.
func TransitionIDKey(runID string, sequence int64) string {
	return fmt.Sprintf("%s:%d", runID, sequence)
}
