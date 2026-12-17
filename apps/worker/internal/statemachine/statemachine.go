// Package statemachine loads the authoritative SDLC transition table from the
// machine-readable contract packages/contracts/state-machine/sdlc_transitions.json
// (issue #169, Stage 3).
//
// The table is data, not code: the run workflow evaluates the legality of a
// transition from the parsed contract, so the transition table is never
// duplicated as Go constants (Stage 1 contract is the single source of
// truth, ADR-027 point 1). A drift between the contract and the Go run states
// is caught by the contract test in this package and in internal/runs.
//
// A Contract is a plain value: the worker loads it in an activity (the file
// system is not reachable from deterministic workflow code) and the workflow
// rebuilds the lookup indexes with Validate, which is a pure function of the
// data and therefore replay-safe.
package statemachine

import (
	"encoding/json"
	"fmt"
	"os"
	"strings"
)

// Initiators of a transition (contract field "initiator").
const (
	// InitiatorRunWorkflow marks a transition the run workflow advances by
	// itself once the stage produced its result.
	InitiatorRunWorkflow = "run_workflow"
	// InitiatorHumanApproval marks a transition that needs a decision recorded
	// in the approval queue.
	InitiatorHumanApproval = "human_approval"
	// InitiatorExternalEvidence marks a transition driven by a fact produced
	// outside the platform (a CI result, a deploy healthcheck).
	InitiatorExternalEvidence = "external_evidence"
	// InitiatorScheduled marks a time-based trigger.
	InitiatorScheduled = "scheduled"
)

// Worker classifications of a state (contract field "worker").
const (
	// WorkerAgent marks a state where RunWorkflow spawns an agent child.
	WorkerAgent = "agent"
	// WorkerHuman marks a state that waits for a human approval decision.
	WorkerHuman = "human"
	// WorkerExternal marks a state that waits for external evidence.
	WorkerExternal = "external"
	// WorkerScheduled marks a state that waits for a time-based trigger.
	WorkerScheduled = "scheduled"
)

// Error escalations of a rejected transition (contract field "error.escalation").
const (
	EscalationNone           = "none"
	EscalationMaxRounds      = "max_rounds"
	EscalationMaxStepsOrCost = "max_steps_or_cost"
)

// ErrorStatusStayInState is the only error status the contract allows: a
// rejected transition never moves the run (SDLC_STATE_MACHINE.md section 3).
const ErrorStatusStayInState = "stay_in_state"

// TransitionError is the "error" object of one contract transition.
type TransitionError struct {
	// Status is always "stay_in_state" (validated).
	Status string `json:"status"`
	// Audit is always true: every rejected attempt is written to audit_log.
	Audit bool `json:"audit"`
	// Escalation is none, max_rounds or max_steps_or_cost.
	Escalation string `json:"escalation"`
}

// Transition is one row of the contract transition table.
type Transition struct {
	// ID is the contract row identifier (e.g. "3.1").
	ID string `json:"id"`
	// From and To are SDLC statuses (runs.status values).
	From string `json:"from"`
	To   string `json:"to"`
	// Initiator is one of the Initiator* constants.
	Initiator string `json:"initiator"`
	// Gate is the gate that allows the transition. The contract writes an
	// absent gate as JSON null; the loader normalises it to the empty string,
	// which is also the value persisted for a gate-less transition.
	Gate string `json:"gate"`
	// Condition documents what must hold for the transition.
	Condition string `json:"condition"`
	// Error is the semantics of a rejected attempt.
	Error TransitionError `json:"error"`
}

// State is one SDLC status with its display label and worker classification.
type State struct {
	ID     string `json:"id"`
	Label  string `json:"label"`
	Worker string `json:"worker"`
}

// Contract is the parsed transition table plus its lookup indexes.
type Contract struct {
	Version     string       `json:"version"`
	Description string       `json:"description,omitempty"`
	States      []State      `json:"states"`
	Transitions []Transition `json:"transitions"`

	// byFrom indexes the single outgoing transition of a state, byPair indexes
	// a (from, to) pair. They are rebuilt by Validate and are not serialized.
	byFrom map[string]Transition
	byPair map[string]Transition
}

// wireContract is the JSON shape of the contract file. Gate is a pointer so an
// explicit null is distinguishable from an absent key while both normalise to
// the empty string.
type wireContract struct {
	Version     string `json:"version"`
	Description string `json:"description"`
	States      []struct {
		ID     string `json:"id"`
		Label  string `json:"label"`
		Worker string `json:"worker"`
	} `json:"states"`
	Transitions []struct {
		ID        string  `json:"id"`
		From      string  `json:"from"`
		To        string  `json:"to"`
		Initiator string  `json:"initiator"`
		Gate      *string `json:"gate"`
		Condition string  `json:"condition"`
		Error     struct {
			Status     string `json:"status"`
			Audit      bool   `json:"audit"`
			Escalation string `json:"escalation"`
		} `json:"error"`
	} `json:"transitions"`
}

// Parse decodes and validates the contract JSON.
func Parse(data []byte) (*Contract, error) {
	var wire wireContract
	if err := json.Unmarshal(data, &wire); err != nil {
		return nil, fmt.Errorf("statemachine: parse contract: %w", err)
	}
	c := &Contract{Version: wire.Version, Description: wire.Description}
	for _, s := range wire.States {
		c.States = append(c.States, State{ID: s.ID, Label: s.Label, Worker: s.Worker})
	}
	for _, t := range wire.Transitions {
		gate := ""
		if t.Gate != nil {
			gate = *t.Gate
		}
		c.Transitions = append(c.Transitions, Transition{
			ID:        t.ID,
			From:      t.From,
			To:        t.To,
			Initiator: t.Initiator,
			Gate:      gate,
			Condition: t.Condition,
			Error: TransitionError{
				Status:     t.Error.Status,
				Audit:      t.Error.Audit,
				Escalation: t.Error.Escalation,
			},
		})
	}
	if err := c.Validate(); err != nil {
		return nil, err
	}
	return c, nil
}

// LoadFile reads and parses the contract from path.
func LoadFile(path string) (*Contract, error) {
	if strings.TrimSpace(path) == "" {
		return nil, fmt.Errorf("statemachine: contract path is required: %w", ErrInvalidContract)
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("statemachine: read contract %s: %w", path, err)
	}
	return Parse(data)
}

// Validate checks the invariants the run workflow relies on and rebuilds the
// lookup indexes. It is safe to call after a JSON round trip, which drops the
// unexported indexes.
func (c *Contract) Validate() error {
	if c == nil {
		return fmt.Errorf("statemachine: contract is nil: %w", ErrInvalidContract)
	}
	if strings.TrimSpace(c.Version) == "" {
		return fmt.Errorf("statemachine: contract version is required: %w", ErrInvalidContract)
	}
	if len(c.States) == 0 {
		return fmt.Errorf("statemachine: contract declares no state: %w", ErrInvalidContract)
	}
	if len(c.Transitions) == 0 {
		return fmt.Errorf("statemachine: contract declares no transition: %w", ErrInvalidContract)
	}

	known := make(map[string]bool, len(c.States))
	for _, s := range c.States {
		if strings.TrimSpace(s.ID) == "" {
			return fmt.Errorf("statemachine: state with an empty id: %w", ErrInvalidContract)
		}
		if known[s.ID] {
			return fmt.Errorf("statemachine: duplicate state %q: %w", s.ID, ErrInvalidContract)
		}
		if !validWorker(s.Worker) {
			return fmt.Errorf("statemachine: state %q: unknown worker %q: %w",
				s.ID, s.Worker, ErrInvalidContract)
		}
		known[s.ID] = true
	}

	byFrom := make(map[string]Transition, len(c.Transitions))
	byPair := make(map[string]Transition, len(c.Transitions))
	seenIDs := make(map[string]bool, len(c.Transitions))
	for _, t := range c.Transitions {
		if strings.TrimSpace(t.ID) == "" {
			return fmt.Errorf("statemachine: transition with an empty id: %w", ErrInvalidContract)
		}
		if seenIDs[t.ID] {
			return fmt.Errorf("statemachine: duplicate transition id %q: %w", t.ID, ErrInvalidContract)
		}
		seenIDs[t.ID] = true
		if !known[t.From] {
			return fmt.Errorf("statemachine: %s: unknown from state %q: %w", t.ID, t.From, ErrInvalidContract)
		}
		if !known[t.To] {
			return fmt.Errorf("statemachine: %s: unknown to state %q: %w", t.ID, t.To, ErrInvalidContract)
		}
		if !validInitiator(t.Initiator) {
			return fmt.Errorf("statemachine: %s: unknown initiator %q: %w", t.ID, t.Initiator, ErrInvalidContract)
		}
		if strings.TrimSpace(t.Condition) == "" {
			return fmt.Errorf("statemachine: %s: condition is required: %w", t.ID, ErrInvalidContract)
		}
		if t.Error.Status != ErrorStatusStayInState {
			return fmt.Errorf("statemachine: %s: error.status must be %q, got %q: %w",
				t.ID, ErrorStatusStayInState, t.Error.Status, ErrInvalidContract)
		}
		if !t.Error.Audit {
			return fmt.Errorf("statemachine: %s: error.audit must be true: %w", t.ID, ErrInvalidContract)
		}
		if !validEscalation(t.Error.Escalation) {
			return fmt.Errorf("statemachine: %s: unknown escalation %q: %w",
				t.ID, t.Error.Escalation, ErrInvalidContract)
		}
		// The run workflow resolves the automatic next state by its current
		// state, so a state must not offer two outgoing transitions.
		if previous, ok := byFrom[t.From]; ok {
			return fmt.Errorf("statemachine: state %q has two outgoing transitions (%s and %s): %w",
				t.From, previous.ID, t.ID, ErrInvalidContract)
		}
		byFrom[t.From] = t
		key := pairKey(t.From, t.To)
		if _, ok := byPair[key]; ok {
			return fmt.Errorf("statemachine: duplicate transition %s -> %s: %w", t.From, t.To, ErrInvalidContract)
		}
		byPair[key] = t
	}

	c.byFrom = byFrom
	c.byPair = byPair
	return nil
}

// Next returns the single outgoing transition of from.
func (c *Contract) Next(from string) (Transition, bool) {
	if err := c.ensureIndex(); err != nil {
		return Transition{}, false
	}
	t, ok := c.byFrom[from]
	return t, ok
}

// Find returns the documented transition from -> to, or false when the pair is
// not part of the contract. This is the legality guard of the run workflow:
// an undocumented pair must never be persisted.
func (c *Contract) Find(from, to string) (Transition, bool) {
	if err := c.ensureIndex(); err != nil {
		return Transition{}, false
	}
	t, ok := c.byPair[pairKey(from, to)]
	return t, ok
}

// HasState reports whether id is one of the contract states.
func (c *Contract) HasState(id string) bool {
	for _, s := range c.States {
		if s.ID == id {
			return true
		}
	}
	return false
}

// Order returns the 1-based position of a state in the contract state list,
// which is the stage_order of its StageRun. Unknown states report 0.
func (c *Contract) Order(id string) int {
	for i, s := range c.States {
		if s.ID == id {
			return i + 1
		}
	}
	return 0
}

// Label returns the display label of a state, empty when it is unknown.
func (c *Contract) Label(id string) string {
	for _, s := range c.States {
		if s.ID == id {
			return s.Label
		}
	}
	return ""
}

// Worker returns the worker classification of a state, empty when it is unknown.
func (c *Contract) Worker(id string) string {
	if c == nil {
		return ""
	}
	for _, s := range c.States {
		if s.ID == id {
			return s.Worker
		}
	}
	return ""
}

// IsAgentState reports whether RunWorkflow spawns an agent child in id.
func (c *Contract) IsAgentState(id string) bool {
	return c.Worker(id) == WorkerAgent
}

// ensureIndex rebuilds the lookup indexes after a JSON round trip.
func (c *Contract) ensureIndex() error {
	if c == nil {
		return fmt.Errorf("statemachine: contract is nil: %w", ErrInvalidContract)
	}
	if c.byFrom != nil {
		return nil
	}
	return c.Validate()
}

func pairKey(from, to string) string { return from + "\x00" + to }

func validInitiator(v string) bool {
	switch v {
	case InitiatorRunWorkflow, InitiatorHumanApproval, InitiatorExternalEvidence, InitiatorScheduled:
		return true
	}
	return false
}

func validWorker(v string) bool {
	switch v {
	case WorkerAgent, WorkerHuman, WorkerExternal, WorkerScheduled:
		return true
	}
	return false
}

func validEscalation(v string) bool {
	switch v {
	case EscalationNone, EscalationMaxRounds, EscalationMaxStepsOrCost:
		return true
	}
	return false
}
