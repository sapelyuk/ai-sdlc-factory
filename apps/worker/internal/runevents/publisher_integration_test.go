package runevents

import (
	"context"
	"encoding/json"
	"os"
	"os/exec"
	"strings"
	"testing"
	"time"

	"github.com/nats-io/nats.go"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	testcontainersnats "github.com/testcontainers/testcontainers-go/modules/nats"
)

// natsImage matches the NATS version pinned in deploy/compose/docker-compose.yml
// so the publisher is exercised against the same build we ship.
const natsImage = "nats:2.10.29-alpine"

// TestJetStreamPublisherIntegration verifies the wire contract against a real
// broker: the stream is created idempotently, RUN_EVENT_TYPE_STAGE_TRANSITION
// is published with the StageTransitionPayload JSON, a subscriber sees every
// field, and a repeated idempotency key is deduplicated by JetStream.
func TestJetStreamPublisherIntegration(t *testing.T) {
	skipIfNoDocker(t)

	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
	t.Cleanup(cancel)

	container, err := testcontainersnats.Run(ctx, natsImage)
	require.NoError(t, err, "start NATS container")
	t.Cleanup(func() { _ = container.Terminate(ctx) })

	uri, err := container.ConnectionString(ctx)
	require.NoError(t, err)

	publisher, err := Connect(uri)
	require.NoError(t, err)
	t.Cleanup(publisher.Close)

	// A second worker replica must not fail on the already-created stream.
	second, err := Connect(uri)
	require.NoError(t, err, "stream creation must be idempotent")
	second.Close()

	nc, err := nats.Connect(uri)
	require.NoError(t, err)
	defer nc.Close()
	js, err := nc.JetStream()
	require.NoError(t, err)

	sub, err := js.SubscribeSync(StreamSubjects,
		nats.Durable("run-events-integration"), nats.AckExplicit(), nats.DeliverNew())
	require.NoError(t, err)
	defer func() { _ = sub.Unsubscribe() }()

	event := validEvent()
	key := TransitionIDKey(event.RunID, 0)

	first, err := publisher.PublishStageTransition(ctx, event, key)
	require.NoError(t, err)
	assert.False(t, first.Duplicate)
	assert.Equal(t, StreamName, first.Stream)
	assert.NotZero(t, first.Sequence)

	msg, err := sub.NextMsg(10 * time.Second)
	require.NoError(t, err, "subscriber must receive the transition event")
	require.NoError(t, msg.Ack())
	assert.Equal(t, "ai-sdlc-factory.runs."+event.RunID+".events", msg.Subject)
	assert.Equal(t, key, msg.Header.Get("Nats-Msg-Id"),
		"the idempotency key must travel with the message for consumer-side dedup")

	var received RunEvent
	require.NoError(t, json.Unmarshal(msg.Data, &received))
	assert.Equal(t, RunEventTypeStageTransition, received.EventType)
	assert.Equal(t, event.RunID, received.RunID)
	assert.Equal(t, event.Payload.RunID, received.Payload.RunID)
	assert.Equal(t, event.Payload.StageRunID, received.Payload.StageRunID)
	assert.Equal(t, event.Payload.From, received.Payload.From)
	assert.Equal(t, event.Payload.To, received.Payload.To)
	assert.Equal(t, event.Payload.Actor, received.Payload.Actor)
	assert.Equal(t, event.Payload.Gate, received.Payload.Gate)
	assert.Equal(t, event.Payload.Reason, received.Payload.Reason)
	assert.WithinDuration(t, event.Timestamp, received.Timestamp, time.Second)

	// The same idempotency key is acknowledged as a duplicate and stores
	// nothing new: a retried PublishRunEvent activity cannot duplicate.
	duplicate, err := publisher.PublishStageTransition(ctx, event, key)
	require.NoError(t, err)
	assert.True(t, duplicate.Duplicate)
	assert.Equal(t, first.Sequence, duplicate.Sequence)

	info, err := js.StreamInfo(StreamName)
	require.NoError(t, err)
	assert.Equal(t, uint64(1), info.State.Msgs, "the duplicate must not be stored")
}

func skipIfNoDocker(t *testing.T) {
	t.Helper()
	if output, err := exec.CommandContext(t.Context(), "docker", "info").CombinedOutput(); err != nil {
		if ci := os.Getenv("CI"); ci != "" && ci != "false" {
			t.Fatalf("Docker required for integration test: %s", strings.TrimSpace(string(output)))
		}
		t.Skipf("Docker unavailable; skipping: %s", strings.TrimSpace(string(output)))
	}
}
