package statemachine

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/sapelyuk/ai-sdlc-factory/apps/worker/internal/runs"
)

// contractPath is the machine-readable transition table of Stage 1. The tests
// in this package read the real contract instead of a fixture copy: a table
// built from a copy would keep passing after the contract changed, which is
// exactly the drift Stage 1 removed.
const contractPath = "../../../../packages/contracts/state-machine/sdlc_transitions.json"

func loadContract(t *testing.T) *Contract {
	t.Helper()
	data, err := os.ReadFile(contractPath)
	require.NoError(t, err, "read %s", contractPath)
	contract, err := Parse(data)
	require.NoError(t, err)
	return contract
}

// TestContractMatchesRunStates pins the contract states to the Go run states.
func TestContractMatchesRunStates(t *testing.T) {
	contract := loadContract(t)

	require.Len(t, contract.Transitions, 15, "the contract must carry the 15 documented transitions")
	require.Len(t, contract.States, 15)

	fromContract := make([]string, 0, len(contract.States))
	for _, s := range contract.States {
		fromContract = append(fromContract, s.ID)
	}
	fromGo := make([]string, 0, len(runs.RunStatuses()))
	for _, s := range runs.RunStatuses() {
		fromGo = append(fromGo, string(s))
	}
	assert.Equal(t, fromGo, fromContract,
		"contract states must match runs.RunStatuses (packages/contracts/state-machine/sdlc_transitions.json)")

	for _, s := range contract.States {
		// Labels are display names ("Idea", "Monitoring"), not state ids.
		assert.NotEmpty(t, s.Label, "state %q has no label", s.ID)
		assert.NotEqual(t, s.ID, s.Label, "state %q label must be a display name", s.ID)
		assert.Equal(t, s.Label, contract.Label(s.ID))
		assert.Equal(t, runs.RunStatus(s.ID).Valid(), contract.HasState(s.ID))
		assert.True(t, validWorker(s.Worker), "state %q has invalid worker %q", s.ID, s.Worker)
		assert.Equal(t, s.Worker, contract.Worker(s.ID))
		assert.Equal(t, s.Worker == WorkerAgent, contract.IsAgentState(s.ID))
	}
}

// TestTransitionsTable drives every contract transition and pins the fields the
// run workflow branches on: the initiator decides how the transition is
// triggered, the gate is the empty string when the contract declares null.
func TestTransitionsTable(t *testing.T) {
	contract := loadContract(t)

	for _, tr := range contract.Transitions {
		t.Run(tr.ID+"_"+tr.From+"_to_"+tr.To, func(t *testing.T) {
			found, ok := contract.Find(tr.From, tr.To)
			require.True(t, ok, "the documented pair must be legal")
			assert.Equal(t, tr.ID, found.ID)
			assert.Equal(t, tr.Gate, found.Gate)
			assert.Equal(t, tr.Initiator, found.Initiator)
			assert.Equal(t, ErrorStatusStayInState, found.Error.Status)
			assert.True(t, found.Error.Audit)

			// Every state has exactly one outgoing transition, so the automatic
			// lookup resolves to the same row.
			next, ok := contract.Next(tr.From)
			require.True(t, ok)
			assert.Equal(t, tr.ID, next.ID)

			// The stage order is the position in the contract state list.
			assert.Positive(t, contract.Order(tr.From))
			assert.Positive(t, contract.Order(tr.To))
		})
	}
}

// TestGateNullReadsAsEmptyString pins the normalisation the Stage 2 fixtures
// rely on: audit.details.gate == "" and Payload.Gate == "" for a gate-less
// transition (3.1 idea -> research).
func TestGateNullReadsAsEmptyString(t *testing.T) {
	contract := loadContract(t)

	noGate := 0
	for _, tr := range contract.Transitions {
		if tr.Gate == "" {
			noGate++
		}
	}
	assert.Equal(t, 6, noGate, "the contract declares 6 gate-less transitions")

	tr, ok := contract.Find(string(runs.RunStatusIdea), string(runs.RunStatusResearch))
	require.True(t, ok)
	assert.Empty(t, tr.Gate, "transition 3.1 declares gate null, which must read as the empty string")
	assert.Equal(t, InitiatorRunWorkflow, tr.Initiator)
	assert.Equal(t, EscalationMaxStepsOrCost, tr.Error.Escalation)
}

// TestFindRejectsUndocumentedPairs is the guard the run workflow relies on: a
// pair that is not in the contract is never legal, even between two valid
// states.
func TestFindRejectsUndocumentedPairs(t *testing.T) {
	contract := loadContract(t)

	undocumented := [][2]string{
		{"idea", "requirements"},
		{"idea", "monitoring"},
		{"architecture_review", "design"},
		{"architecture_review", "qa"},
		{"monitoring", "idea"},
		{"qa", "code_review"},
		{"release", "monitoring"},
	}
	for _, pair := range undocumented {
		_, ok := contract.Find(pair[0], pair[1])
		assert.Falsef(t, ok, "%s -> %s must not be legal", pair[0], pair[1])
	}

	_, ok := contract.Next("not_a_state")
	assert.False(t, ok, "an unknown state has no outgoing transition")
	assert.Zero(t, contract.Order("not_a_state"))
	assert.Empty(t, contract.Label("not_a_state"))
	assert.Empty(t, contract.Worker("not_a_state"))
	assert.False(t, contract.IsAgentState("not_a_state"))
}

// The JSON round trip is what crosses the Temporal boundary: the activity
// result is decoded in the workflow, which must be able to rebuild the indexes.
func TestContractSurvivesJSONRoundTrip(t *testing.T) {
	contract := loadContract(t)

	encoded, err := json.Marshal(contract)
	require.NoError(t, err)
	var decoded Contract
	require.NoError(t, json.Unmarshal(encoded, &decoded))

	tr, ok := decoded.Find(string(runs.RunStatusIdea), string(runs.RunStatusResearch))
	require.True(t, ok, "lookups must work after a JSON round trip")
	assert.Equal(t, "3.1", tr.ID)
	assert.Equal(t, WorkerAgent, decoded.Worker("idea"))
	assert.NoError(t, decoded.Validate())
}

func TestValidateRejectsMalformedContracts(t *testing.T) {
	minimal := func(mutate func(*Contract)) *Contract {
		c := &Contract{
			Version: "1.0",
			States: []State{
				{ID: "idea", Label: "Idea", Worker: WorkerAgent},
				{ID: "research", Label: "Research", Worker: WorkerAgent},
			},
			Transitions: []Transition{{
				ID: "3.1", From: "idea", To: "research",
				Initiator: InitiatorRunWorkflow, Condition: "captured",
				Error: TransitionError{Status: ErrorStatusStayInState, Audit: true, Escalation: EscalationNone},
			}},
		}
		mutate(c)
		return c
	}

	cases := []struct {
		name     string
		contract *Contract
	}{
		{"no version", minimal(func(c *Contract) { c.Version = "" })},
		{"no state", minimal(func(c *Contract) { c.States = nil })},
		{"no transition", minimal(func(c *Contract) { c.Transitions = nil })},
		{"empty state id", minimal(func(c *Contract) { c.States[0].ID = " " })},
		{"missing worker", minimal(func(c *Contract) { c.States[0].Worker = "" })},
		{"unknown worker", minimal(func(c *Contract) { c.States[0].Worker = "robot" })},
		{"duplicate state", minimal(func(c *Contract) {
			c.States = append(c.States, State{ID: "idea", Worker: WorkerAgent})
		})},
		{"empty transition id", minimal(func(c *Contract) { c.Transitions[0].ID = "" })},
		{"duplicate transition id", minimal(func(c *Contract) {
			c.Transitions = append(c.Transitions, c.Transitions[0])
		})},
		{"unknown from", minimal(func(c *Contract) { c.Transitions[0].From = "done" })},
		{"unknown to", minimal(func(c *Contract) { c.Transitions[0].To = "done" })},
		{"unknown initiator", minimal(func(c *Contract) { c.Transitions[0].Initiator = "whenever" })},
		{"missing condition", minimal(func(c *Contract) { c.Transitions[0].Condition = "" })},
		{"wrong error status", minimal(func(c *Contract) { c.Transitions[0].Error.Status = "go_back" })},
		{"audit disabled", minimal(func(c *Contract) { c.Transitions[0].Error.Audit = false })},
		{"unknown escalation", minimal(func(c *Contract) { c.Transitions[0].Error.Escalation = "yell" })},
		{"two outgoing transitions", minimal(func(c *Contract) {
			c.States = append(c.States, State{ID: "design", Label: "Design", Worker: WorkerAgent})
			c.Transitions = append(c.Transitions, Transition{
				ID: "3.1b", From: "idea", To: "design", Initiator: InitiatorRunWorkflow,
				Condition: "other", Error: TransitionError{Status: ErrorStatusStayInState, Audit: true},
			})
		})},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			assert.ErrorIs(t, tc.contract.Validate(), ErrInvalidContract)
		})
	}

	var nilContract *Contract
	assert.ErrorIs(t, nilContract.Validate(), ErrInvalidContract)
	_, ok := nilContract.Next("idea")
	assert.False(t, ok)
	_, ok = nilContract.Find("idea", "research")
	assert.False(t, ok)
	assert.Empty(t, nilContract.Worker("idea"))
	assert.False(t, nilContract.IsAgentState("idea"))
}

func TestParseRejectsMalformedJSON(t *testing.T) {
	_, err := Parse([]byte("{not json"))
	require.Error(t, err)
	assert.Contains(t, err.Error(), "parse contract")
}

func TestLoadFile(t *testing.T) {
	contract, err := LoadFile(contractPath)
	require.NoError(t, err)
	assert.Len(t, contract.Transitions, 15)

	_, err = LoadFile(filepath.Join("testdata", "does-not-exist.json"))
	require.Error(t, err)
	assert.Contains(t, err.Error(), "read contract")

	_, err = LoadFile("   ")
	require.ErrorIs(t, err, ErrInvalidContract)
}

// TestParseNormalisesGateKeepsDocumentedNull pins the wire behaviour of the
// gate key: an explicit null and an absent key both read as "".
func TestParseNormalisesGateKeepsDocumentedNull(t *testing.T) {
	raw := `{
	  "version": "1.0",
	  "states": [
	    {"id": "idea", "label": "Idea", "worker": "agent"},
	    {"id": "research", "label": "Research", "worker": "agent"}
	  ],
	  "transitions": [
	    {"id": "3.1", "from": "idea", "to": "research", "initiator": "run_workflow",
	     "condition": "c", "error": {"status": "stay_in_state", "audit": true, "escalation": "none"}},
	    {"id": "3.2", "from": "research", "to": "idea", "initiator": "run_workflow", "gate": null,
	     "condition": "c", "error": {"status": "stay_in_state", "audit": true, "escalation": "none"}}
	  ]
	}`
	contract, err := Parse([]byte(raw))
	require.NoError(t, err)
	require.Len(t, contract.Transitions, 2)
	for _, tr := range contract.Transitions {
		assert.Empty(t, tr.Gate)
	}

	withGate := strings.Replace(raw, `"gate": null,`, `"gate": "semantic_valid",`, 1)
	contract, err = Parse([]byte(withGate))
	require.NoError(t, err)
	assert.Equal(t, "semantic_valid", contract.Transitions[1].Gate)
}
