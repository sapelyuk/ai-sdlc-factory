package activity

import (
	"context"
	"errors"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.temporal.io/sdk/temporal"
)

// validContractJSON is the smallest contract that passes statemachine.Validate.
const validContractJSON = `{
	"version": "1.0",
	"states": [{"id": "idea", "worker": "agent"}, {"id": "research", "worker": "agent"}],
	"transitions": [
		{"id": "3.1", "from": "idea", "to": "research", "initiator": "run_workflow",
		 "gate": null, "condition": "captured",
		 "error": {"status": "stay_in_state", "audit": true, "escalation": "none"}}
	]
}`

// stubContractFile replaces the filesystem read for the duration of a test and
// records the path the activity resolved.
func stubContractFile(t *testing.T, data []byte, err error) *string {
	t.Helper()
	var gotPath string
	prev := LoadSDLCContractFile
	LoadSDLCContractFile = func(path string) ([]byte, error) {
		gotPath = path
		return data, err
	}
	t.Cleanup(func() { LoadSDLCContractFile = prev })
	return &gotPath
}

// The explicit request path wins over the configured default.
func TestLoadSDLCContractActivity_ExplicitPath(t *testing.T) {
	gotPath := stubContractFile(t, []byte(validContractJSON), nil)

	a := NewLoadSDLCContractActivity("default/contract.json")
	out, err := a.Execute(context.Background(), LoadSDLCContractInput{Path: "explicit/contract.json"})
	require.NoError(t, err)
	assert.Equal(t, "explicit/contract.json", *gotPath)
	assert.Equal(t, "1.0", out.Version)
	assert.Equal(t, validContractJSON, string(out.ContractJSON))
}

// An empty request path falls back to the configured default.
func TestLoadSDLCContractActivity_DefaultPath(t *testing.T) {
	gotPath := stubContractFile(t, []byte(validContractJSON), nil)

	a := NewLoadSDLCContractActivity("default/contract.json")
	_, err := a.Execute(context.Background(), LoadSDLCContractInput{})
	require.NoError(t, err)
	assert.Equal(t, "default/contract.json", *gotPath)
}

// With no request path and no configured default the conventional location is
// used.
func TestLoadSDLCContractActivity_ConventionalPath(t *testing.T) {
	gotPath := stubContractFile(t, []byte(validContractJSON), nil)

	a := NewLoadSDLCContractActivity("")
	_, err := a.Execute(context.Background(), LoadSDLCContractInput{})
	require.NoError(t, err)
	assert.Equal(t, "packages/contracts/state-machine/sdlc_transitions.json", *gotPath)
}

// A read failure is non-retryable: no retry can make a missing file appear.
func TestLoadSDLCContractActivity_ReadError(t *testing.T) {
	stubContractFile(t, nil, errors.New("boom"))

	a := NewLoadSDLCContractActivity("contract.json")
	_, err := a.Execute(context.Background(), LoadSDLCContractInput{})
	require.Error(t, err)
	var appErr *temporal.ApplicationError
	require.True(t, errors.As(err, &appErr))
	assert.Equal(t, "InvalidContract", appErr.Type())
	assert.True(t, appErr.NonRetryable(), "read failure must be non-retryable")
}

// An invalid contract is non-retryable and reports the parse error.
func TestLoadSDLCContractActivity_InvalidContract(t *testing.T) {
	stubContractFile(t, []byte(`{"version": "1.0", "states": [], "transitions": []}`), nil)

	a := NewLoadSDLCContractActivity("contract.json")
	_, err := a.Execute(context.Background(), LoadSDLCContractInput{})
	require.Error(t, err)
	var appErr *temporal.ApplicationError
	require.True(t, errors.As(err, &appErr))
	assert.Equal(t, "InvalidContract", appErr.Type())
	assert.True(t, appErr.NonRetryable())
}
