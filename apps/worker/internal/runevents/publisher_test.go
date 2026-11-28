package runevents

import (
	"context"
	"encoding/json"
	"errors"
	"testing"

	"github.com/nats-io/nats.go"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type infoResult struct {
	info *nats.StreamInfo
	err  error
}

type fakeJetStream struct {
	infoResults []infoResult
	infoIndex   int
	addCfg      *nats.StreamConfig
	addErr      error

	publishedSubject string
	publishedData    []byte
	publishedOpts    int
	publishErr       error
	ack              *nats.PubAck
}

func (f *fakeJetStream) StreamInfo(string, ...nats.JSOpt) (*nats.StreamInfo, error) {
	if f.infoIndex >= len(f.infoResults) {
		return nil, errors.New("no stream info configured")
	}
	result := f.infoResults[f.infoIndex]
	f.infoIndex++
	return result.info, result.err
}

func (f *fakeJetStream) AddStream(cfg *nats.StreamConfig, _ ...nats.JSOpt) (*nats.StreamInfo, error) {
	f.addCfg = cfg
	if f.addErr != nil {
		return nil, f.addErr
	}
	return &nats.StreamInfo{Config: *cfg}, nil
}

func (f *fakeJetStream) Publish(subject string, data []byte, opts ...nats.PubOpt) (*nats.PubAck, error) {
	f.publishedSubject = subject
	f.publishedData = data
	f.publishedOpts = len(opts)
	return f.ack, f.publishErr
}

func TestPublishStageTransition(t *testing.T) {
	event := validEvent()
	ack := &nats.PubAck{Stream: StreamName, Sequence: 7}
	js := &fakeJetStream{ack: ack}
	publisher := &JetStreamPublisher{js: js, stream: StreamName}

	result, err := publisher.PublishStageTransition(context.Background(), event, TransitionIDKey(event.RunID, 3))
	require.NoError(t, err)
	assert.Equal(t, StreamName, result.Stream)
	assert.Equal(t, uint64(7), result.Sequence)
	assert.False(t, result.Duplicate)

	assert.Equal(t, "ai-sdlc-factory.runs."+event.RunID+".events", js.publishedSubject)
	assert.Equal(t, 2, js.publishedOpts, "publish must carry MsgId and the context")

	var decoded RunEvent
	require.NoError(t, json.Unmarshal(js.publishedData, &decoded))
	assert.Equal(t, event.Payload, decoded.Payload)
}

func TestPublishStageTransition_ReportsDuplicate(t *testing.T) {
	js := &fakeJetStream{ack: &nats.PubAck{Stream: StreamName, Sequence: 1, Duplicate: true}}
	publisher := &JetStreamPublisher{js: js, stream: StreamName}

	result, err := publisher.PublishStageTransition(context.Background(), validEvent(), "key")
	require.NoError(t, err)
	assert.True(t, result.Duplicate, "a duplicate publish must be visible to the caller")
	assert.Equal(t, uint64(1), result.Sequence)
}

func TestPublishStageTransition_RejectsInvalidInput(t *testing.T) {
	js := &fakeJetStream{ack: &nats.PubAck{}}
	publisher := &JetStreamPublisher{js: js, stream: StreamName}

	_, err := publisher.PublishStageTransition(context.Background(), RunEvent{}, "key")
	require.Error(t, err)
	assert.Empty(t, js.publishedSubject, "an invalid event must not reach JetStream")

	_, err = publisher.PublishStageTransition(context.Background(), validEvent(), "  ")
	require.Error(t, err)
	assert.Empty(t, js.publishedSubject, "a missing idempotency key must not reach JetStream")
}

func TestPublishStageTransition_PublishError(t *testing.T) {
	sentinel := errors.New("nats: timeout")
	js := &fakeJetStream{publishErr: sentinel}
	publisher := &JetStreamPublisher{js: js, stream: StreamName}

	_, err := publisher.PublishStageTransition(context.Background(), validEvent(), "key")
	assert.ErrorIs(t, err, sentinel)
}

func TestPublishStageTransition_NoAck(t *testing.T) {
	publisher := &JetStreamPublisher{js: &fakeJetStream{}, stream: StreamName}
	_, err := publisher.PublishStageTransition(context.Background(), validEvent(), "key")
	require.Error(t, err)
	assert.Contains(t, err.Error(), "no ack")
}

func TestEnsureStream_Existing(t *testing.T) {
	js := &fakeJetStream{infoResults: []infoResult{{info: &nats.StreamInfo{}}}}
	publisher := &JetStreamPublisher{js: js, stream: StreamName}

	require.NoError(t, publisher.EnsureStream())
	assert.Nil(t, js.addCfg, "an existing stream must not be recreated")
}

func TestEnsureStream_CreatesMissingStream(t *testing.T) {
	js := &fakeJetStream{infoResults: []infoResult{{err: nats.ErrStreamNotFound}}}
	publisher := &JetStreamPublisher{js: js, stream: StreamName}

	require.NoError(t, publisher.EnsureStream())
	require.NotNil(t, js.addCfg)
	assert.Equal(t, StreamName, js.addCfg.Name)
	assert.Equal(t, []string{StreamSubjects}, js.addCfg.Subjects)
	assert.Equal(t, nats.FileStorage, js.addCfg.Storage)
	assert.Equal(t, DedupWindow, js.addCfg.Duplicates)
}

func TestEnsureStream_AcceptsConcurrentCreate(t *testing.T) {
	js := &fakeJetStream{
		infoResults: []infoResult{
			{err: nats.ErrStreamNotFound},
			{info: &nats.StreamInfo{}}, // the other replica created it
		},
		addErr: nats.ErrStreamNameAlreadyInUse,
	}
	publisher := &JetStreamPublisher{js: js, stream: StreamName}

	require.NoError(t, publisher.EnsureStream(), "losing the create race is not an error")
}

func TestEnsureStream_InfoError(t *testing.T) {
	js := &fakeJetStream{infoResults: []infoResult{{err: errors.New("nats: no responders")}}}
	publisher := &JetStreamPublisher{js: js, stream: StreamName}

	err := publisher.EnsureStream()
	require.Error(t, err)
	assert.Contains(t, err.Error(), "inspect stream")
}

func TestEnsureStream_AddError(t *testing.T) {
	js := &fakeJetStream{
		infoResults: []infoResult{
			{err: nats.ErrStreamNotFound},
			{err: nats.ErrStreamNotFound},
		},
		addErr: errors.New("insufficient storage"),
	}
	publisher := &JetStreamPublisher{js: js, stream: StreamName}

	err := publisher.EnsureStream()
	require.Error(t, err)
	assert.Contains(t, err.Error(), "create stream")
}

func TestConnect_RequiresURL(t *testing.T) {
	_, err := Connect("  ")
	require.Error(t, err)
}

func TestNopPublisher(t *testing.T) {
	result, err := NopPublisher{}.PublishStageTransition(context.Background(), validEvent(), "key")
	require.NoError(t, err)
	assert.Equal(t, PublishResult{}, result)
}

func TestClose_NilConnection(t *testing.T) {
	publisher := &JetStreamPublisher{}
	assert.NotPanics(t, publisher.Close)
}
