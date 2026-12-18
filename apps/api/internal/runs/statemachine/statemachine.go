// Package statemachine loads the authoritative SDLC transition table from
// packages/contracts/state-machine/sdlc_transitions.json (ADR-027 point 2).
//
// The API validates a requested transition against this table before signaling
// the workflow. The table is data, not code: the 15 transitions are never
// duplicated as Go constants, so the contract stays the single source of truth.
// The package is a trimmed reader of the worker's statemachine package; the API
// module cannot import the worker module.
package statemachine

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
)

// contractRelPath is the canonical location of the transition table relative to
// the repository root (and the container working directory).
const contractRelPath = "packages/contracts/state-machine/sdlc_transitions.json"

// Transition is one row of the contract transition table.
type Transition struct {
	ID        string `json:"id"`
	From      string `json:"from"`
	To        string `json:"to"`
	Initiator string `json:"initiator"`
	Gate      string `json:"gate"`
}

// Initiators of a transition (contract field "initiator").
const (
	InitiatorRunWorkflow      = "run_workflow"
	InitiatorHumanApproval    = "human_approval"
	InitiatorExternalEvidence = "external_evidence"
	InitiatorScheduled        = "scheduled"
)

// Worker classifications of a state (contract field "worker").
const (
	WorkerAgent     = "agent"
	WorkerHuman     = "human"
	WorkerExternal  = "external"
	WorkerScheduled = "scheduled"
)

// State is one SDLC status with its display label and worker classification.
type State struct {
	ID     string `json:"id"`
	Label  string `json:"label"`
	Worker string `json:"worker"`
}

// Contract is the parsed transition table plus its (from, to) lookup index.
type Contract struct {
	Version     string       `json:"version"`
	States      []State      `json:"states"`
	Transitions []Transition `json:"transitions"`

	byPair map[string]Transition
}

// ErrInvalidContract reports a malformed or incomplete transition table.
var ErrInvalidContract = fmt.Errorf("statemachine: invalid contract")

type wireContract struct {
	Version string `json:"version"`
	States  []struct {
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
	} `json:"transitions"`
}

// Parse decodes and validates the contract JSON.
func Parse(data []byte) (*Contract, error) {
	var wire wireContract
	if err := json.Unmarshal(data, &wire); err != nil {
		return nil, fmt.Errorf("statemachine: parse contract: %w", err)
	}
	c := &Contract{Version: wire.Version}
	for _, s := range wire.States {
		c.States = append(c.States, State{ID: s.ID, Label: s.Label, Worker: s.Worker})
	}
	for _, t := range wire.Transitions {
		gate := ""
		if t.Gate != nil {
			gate = *t.Gate
		}
		c.Transitions = append(c.Transitions, Transition{
			ID: t.ID, From: t.From, To: t.To, Initiator: t.Initiator, Gate: gate,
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
	data, err := os.ReadFile(filepath.Clean(path))
	if err != nil {
		return nil, fmt.Errorf("statemachine: read contract %s: %w", path, err)
	}
	return Parse(data)
}

// LocateContract resolves the transition table path. SDLC_CONTRACT_PATH wins;
// otherwise the canonical repository-relative path is searched from the working
// directory upwards, so it resolves both in the container (/app) and under
// `go test` from a package directory.
func LocateContract() (string, error) {
	if configured := strings.TrimSpace(os.Getenv("SDLC_CONTRACT_PATH")); configured != "" {
		return configured, nil
	}
	dir, err := os.Getwd()
	if err != nil {
		return "", fmt.Errorf("statemachine: working directory: %w", err)
	}
	for {
		candidate := filepath.Join(dir, filepath.FromSlash(contractRelPath))
		if _, err := os.Stat(candidate); err == nil {
			return candidate, nil
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			return "", fmt.Errorf("statemachine: could not locate %s; set SDLC_CONTRACT_PATH", contractRelPath)
		}
		dir = parent
	}
}

// Validate checks the invariants the API relies on and rebuilds the index.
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
	byPair := make(map[string]Transition, len(c.Transitions))
	for _, t := range c.Transitions {
		if strings.TrimSpace(t.ID) == "" {
			return fmt.Errorf("statemachine: transition with an empty id: %w", ErrInvalidContract)
		}
		if !known[t.From] {
			return fmt.Errorf("statemachine: %s: unknown from state %q: %w", t.ID, t.From, ErrInvalidContract)
		}
		if !known[t.To] {
			return fmt.Errorf("statemachine: %s: unknown to state %q: %w", t.ID, t.To, ErrInvalidContract)
		}
		if !validInitiator(t.Initiator) {
			return fmt.Errorf("statemachine: %s: unknown initiator %q: %w", t.ID, t.Initiator, ErrInvalidContract)
		}
		key := pairKey(t.From, t.To)
		if _, ok := byPair[key]; ok {
			return fmt.Errorf("statemachine: duplicate transition %s -> %s: %w", t.From, t.To, ErrInvalidContract)
		}
		byPair[key] = t
	}
	c.byPair = byPair
	return nil
}

// Find returns the documented transition from -> to, or false when the pair is
// not part of the contract. This is the legality guard of the API.
func (c *Contract) Find(from, to string) (Transition, bool) {
	if c == nil || c.byPair == nil {
		return Transition{}, false
	}
	t, ok := c.byPair[pairKey(from, to)]
	return t, ok
}

// IsAPIForwardable reports whether the transition may be requested through the
// transitions REST endpoint. The channel rule keys off the transition initiator
// (ADR-028 point 4): a scheduled transition is owned by the run workflow's timer
// and is rejected by the API before any signal is sent. Only the scheduled
// initiator is rejected; every other initiator stays API-forwardable.
func IsAPIForwardable(t Transition) bool {
	return t.Initiator != InitiatorScheduled
}

// HasState reports whether id is one of the contract states.
func (c *Contract) HasState(id string) bool {
	if c == nil {
		return false
	}
	for _, s := range c.States {
		if s.ID == id {
			return true
		}
	}
	return false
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

// IsAgentState reports whether the workflow spawns an agent child in id.
func (c *Contract) IsAgentState(id string) bool {
	return c.Worker(id) == WorkerAgent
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
