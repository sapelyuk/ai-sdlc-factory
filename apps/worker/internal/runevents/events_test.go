package runevents

import (
	"encoding/json"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func validPayload() StageTransitionPayload {
	return StageTransitionPayload{
		RunID:      uuid.New().String(),
		StageRunID: uuid.New().String(),
		From:       "idea",
		To:         "research",
		Actor:      "agent:" + uuid.New().String(),
		Gate:       "",
		Reason:     "run started",
	}
}

func validEvent() RunEvent {
	payload := validPayload()
	return RunEvent{
		RunID:     payload.RunID,
		EventType: RunEventTypeStageTransition,
		Payload:   payload,
		Timestamp: time.Date(2026, 11, 28, 10, 0, 0, 0, time.UTC),
	}
}

// TestStageTransitionPayloadJSONFields pins the JSON form to fields 1-7 of
// packages/contracts/events/run_events.proto. A renamed or extra field breaks
// the consumer contract, so the key set is asserted exactly.
func TestStageTransitionPayloadJSONFields(t *testing.T) {
	raw, err := json.Marshal(validPayload())
	require.NoError(t, err)

	var fields map[string]json.RawMessage
	require.NoError(t, json.Unmarshal(raw, &fields))

	expected := []string{"run_id", "stage_run_id", "from", "to", "actor", "gate", "reason"}
	require.Len(t, fields, len(expected), "payload must carry exactly the 7 proto fields")
	for _, name := range expected {
		assert.Contains(t, fields, name)
	}
}

func TestRunEventJSONShape(t *testing.T) {
	event := validEvent()
	raw, err := json.Marshal(event)
	require.NoError(t, err)

	var envelope map[string]json.RawMessage
	require.NoError(t, json.Unmarshal(raw, &envelope))
	for _, name := range []string{"run_id", "event_type", "payload", "timestamp"} {
		assert.Contains(t, envelope, name, "RunEvent envelope must carry %q", name)
	}

	var eventType string
	require.NoError(t, json.Unmarshal(envelope["event_type"], &eventType))
	assert.Equal(t, "RUN_EVENT_TYPE_STAGE_TRANSITION", eventType)

	var payload map[string]json.RawMessage
	require.NoError(t, json.Unmarshal(envelope["payload"], &payload))
	assert.Len(t, payload, 7, "the payload must be the StageTransitionPayload JSON form")

	var decoded RunEvent
	require.NoError(t, json.Unmarshal(raw, &decoded))
	assert.Equal(t, event.Payload, decoded.Payload)
}

func TestStageTransitionPayloadValidate(t *testing.T) {
	valid := validPayload()
	require.NoError(t, valid.Validate())

	withoutStage := validPayload()
	withoutStage.StageRunID = ""
	assert.NoError(t, withoutStage.Validate(), "stage_run_id is optional until a stage run exists")

	tests := []struct {
		name   string
		mutate func(*StageTransitionPayload)
	}{
		{name: "run id", mutate: func(p *StageTransitionPayload) { p.RunID = "not-a-uuid" }},
		{name: "stage run id", mutate: func(p *StageTransitionPayload) { p.StageRunID = "not-a-uuid" }},
		{name: "from", mutate: func(p *StageTransitionPayload) { p.From = "done" }},
		{name: "to", mutate: func(p *StageTransitionPayload) { p.To = "" }},
		{name: "actor prefix", mutate: func(p *StageTransitionPayload) { p.Actor = "bot:1" }},
		{name: "actor suffix", mutate: func(p *StageTransitionPayload) { p.Actor = "agent:not-a-uuid" }},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			payload := validPayload()
			test.mutate(&payload)
			assert.Error(t, payload.Validate())
		})
	}
}

func TestRunEventValidate(t *testing.T) {
	require.NoError(t, validEvent().Validate())

	wrongType := validEvent()
	wrongType.EventType = "RUN_EVENT_TYPE_RUN_STARTED"
	assert.Error(t, wrongType.Validate())

	mismatch := validEvent()
	mismatch.RunID = uuid.New().String()
	assert.Error(t, mismatch.Validate())

	noTimestamp := validEvent()
	noTimestamp.Timestamp = time.Time{}
	assert.Error(t, noTimestamp.Validate())

	badPayload := validEvent()
	badPayload.Payload.From = "done"
	assert.Error(t, badPayload.Validate())
}

func TestSubject(t *testing.T) {
	runID := uuid.New().String()
	subject, err := Subject(runID)
	require.NoError(t, err)
	assert.Equal(t, "ai-sdlc-factory.runs."+runID+".events", subject)

	_, err = Subject("bad.subject")
	assert.Error(t, err, "a non-UUID run id must not reach a NATS subject")
}

func TestTransitionIDKey(t *testing.T) {
	runID := uuid.New().String()
	assert.Equal(t, runID+":0", TransitionIDKey(runID, 0))
	assert.Equal(t, runID+":12", TransitionIDKey(runID, 12))
}
