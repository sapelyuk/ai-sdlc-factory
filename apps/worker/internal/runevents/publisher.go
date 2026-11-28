package runevents

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"github.com/nats-io/nats.go"
)

// Publisher publishes one accepted transition.
type Publisher interface {
	PublishStageTransition(ctx context.Context, event RunEvent, idempotencyKey string) (PublishResult, error)
}

// PublishResult reports the JetStream ack. Duplicate is true when the
// idempotency key was already stored inside DedupWindow: Sequence then points
// at the original message and nothing new was stored.
type PublishResult struct {
	Stream    string
	Sequence  uint64
	Duplicate bool
}

// jetStream is the part of nats.JetStreamContext the publisher uses. It is an
// interface so the retry/duplicate handling is unit-testable without a broker.
type jetStream interface {
	Publish(subject string, data []byte, opts ...nats.PubOpt) (*nats.PubAck, error)
	StreamInfo(stream string, opts ...nats.JSOpt) (*nats.StreamInfo, error)
	AddStream(cfg *nats.StreamConfig, opts ...nats.JSOpt) (*nats.StreamInfo, error)
}

// JetStreamPublisher publishes run events to a JetStream stream.
type JetStreamPublisher struct {
	conn   *nats.Conn
	js     jetStream
	stream string
}

var _ Publisher = (*JetStreamPublisher)(nil)

// Connect dials NATS, obtains a JetStream context and creates the run-events
// stream if it is missing. Stream creation is idempotent: an existing stream
// is reused, and a concurrent create that loses the race is accepted after a
// StreamInfo re-check.
func Connect(url string) (*JetStreamPublisher, error) {
	if strings.TrimSpace(url) == "" {
		return nil, errors.New("runevents: NATS URL is required")
	}
	conn, err := nats.Connect(url, nats.Name("ai-sdlc-factory-worker"))
	if err != nil {
		return nil, fmt.Errorf("runevents: connect to %q: %w", url, err)
	}
	js, err := conn.JetStream()
	if err != nil {
		conn.Close()
		return nil, fmt.Errorf("runevents: JetStream context: %w", err)
	}
	publisher := &JetStreamPublisher{conn: conn, js: js, stream: StreamName}
	if err := publisher.EnsureStream(); err != nil {
		conn.Close()
		return nil, err
	}
	return publisher, nil
}

// EnsureStream creates the stream when it does not exist yet.
func (p *JetStreamPublisher) EnsureStream() error {
	if _, err := p.js.StreamInfo(p.stream); err == nil {
		return nil
	} else if !errors.Is(err, nats.ErrStreamNotFound) {
		return fmt.Errorf("runevents: inspect stream %s: %w", p.stream, err)
	}

	_, err := p.js.AddStream(&nats.StreamConfig{
		Name:       p.stream,
		Subjects:   []string{StreamSubjects},
		Storage:    nats.FileStorage,
		Retention:  nats.LimitsPolicy,
		Discard:    nats.DiscardOld,
		Duplicates: DedupWindow,
	})
	if err == nil {
		return nil
	}
	// Another worker replica may have created the stream between StreamInfo
	// and AddStream. A stream that now exists with the expected name is fine.
	if _, infoErr := p.js.StreamInfo(p.stream); infoErr == nil {
		return nil
	}
	return fmt.Errorf("runevents: create stream %s: %w", p.stream, err)
}

// PublishStageTransition publishes one event and waits for the JetStream ack.
//
// The idempotency key is sent as Nats-Msg-Id: a retry inside DedupWindow is
// acknowledged with the original sequence and is not stored twice. Outside
// the window delivery is at-least-once, so consumers must deduplicate by the
// same key. The publisher does not implement its own retry loop: the Temporal
// activity policy owns retries.
func (p *JetStreamPublisher) PublishStageTransition(ctx context.Context, event RunEvent, idempotencyKey string) (PublishResult, error) {
	if err := event.Validate(); err != nil {
		return PublishResult{}, err
	}
	if strings.TrimSpace(idempotencyKey) == "" {
		return PublishResult{}, errors.New("runevents: idempotency key is required")
	}
	subject, err := Subject(event.Payload.RunID)
	if err != nil {
		return PublishResult{}, err
	}
	data, err := json.Marshal(event)
	if err != nil {
		return PublishResult{}, fmt.Errorf("runevents: encode event: %w", err)
	}
	ack, err := p.js.Publish(subject, data, nats.MsgId(idempotencyKey), nats.Context(ctx))
	if err != nil {
		return PublishResult{}, fmt.Errorf("runevents: publish to %s: %w", subject, err)
	}
	if ack == nil {
		return PublishResult{}, fmt.Errorf("runevents: publish to %s returned no ack", subject)
	}
	return PublishResult{Stream: ack.Stream, Sequence: ack.Sequence, Duplicate: ack.Duplicate}, nil
}

// Close drains and closes the NATS connection.
func (p *JetStreamPublisher) Close() {
	if p.conn != nil {
		_ = p.conn.Drain()
		p.conn.Close()
	}
}

// NopPublisher discards events. It is used when the worker runs without a
// broker (tests, local development of unrelated features).
type NopPublisher struct{}

var _ Publisher = NopPublisher{}

// PublishStageTransition implements Publisher.
func (NopPublisher) PublishStageTransition(context.Context, RunEvent, string) (PublishResult, error) {
	return PublishResult{}, nil
}
