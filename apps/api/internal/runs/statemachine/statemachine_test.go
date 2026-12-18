package statemachine

import (
	"encoding/json"
	"errors"
	"testing"
)

// loadContract loads the canonical contract used by the API in production.
func loadContract(t *testing.T) *Contract {
	t.Helper()
	path, err := LocateContract()
	if err != nil {
		t.Fatalf("LocateContract: %v", err)
	}
	c, err := LoadFile(path)
	if err != nil {
		t.Fatalf("LoadFile(%s): %v", path, err)
	}
	return c
}

// TestContractParityWithJSON is the contract test of the API validator: every
// documented transition of sdlc_transitions.json is accepted and the table has
// the 15 states and 15 transitions of ADR-027 point 2. A drift between the
// handler guard and the JSON fails this test.
func TestContractParityWithJSON(t *testing.T) {
	c := loadContract(t)
	if len(c.States) != 15 {
		t.Fatalf("contract has %d states, want 15", len(c.States))
	}
	if len(c.Transitions) != 15 {
		t.Fatalf("contract has %d transitions, want 15", len(c.Transitions))
	}
	for _, tr := range c.Transitions {
		got, ok := c.Find(tr.From, tr.To)
		if !ok {
			t.Errorf("Find(%q, %q) = false, want the documented transition %s", tr.From, tr.To, tr.ID)
			continue
		}
		if got.ID != tr.ID {
			t.Errorf("Find(%q, %q).ID = %q, want %q", tr.From, tr.To, got.ID, tr.ID)
		}
	}
}

// TestIllegalPairsRejected guards the other half of the guard: undocumented
// pairs must never be reported as legal.
func TestIllegalPairsRejected(t *testing.T) {
	c := loadContract(t)
	illegal := [][2]string{
		{"idea", "qa"},
		{"research", "design"},
		{"monitoring", "idea"},
		{"requirements", "requirements"},
		{"", "idea"},
		{"idea", ""},
	}
	for _, pair := range illegal {
		if _, ok := c.Find(pair[0], pair[1]); ok {
			t.Errorf("Find(%q, %q) = true, want false", pair[0], pair[1])
		}
	}
}

func TestHasState(t *testing.T) {
	c := loadContract(t)
	for _, s := range c.States {
		if !c.HasState(s.ID) {
			t.Errorf("HasState(%q) = false, want true", s.ID)
		}
	}
	if c.HasState("done") {
		t.Error("HasState(done) = true, want false")
	}
	var nilContract *Contract
	if nilContract.HasState("idea") {
		t.Error("nil contract must not report a state")
	}
	if _, ok := nilContract.Find("idea", "research"); ok {
		t.Error("nil contract must not report a transition")
	}
}

func TestParseRejectsMalformedContract(t *testing.T) {
	if _, err := Parse([]byte("{")); err == nil {
		t.Fatal("Parse() error = nil, want a parse error")
	}
	cases := map[string]string{
		"missing version":     `{"states":[{"id":"idea","label":"Idea","worker":"agent"}],"transitions":[{"id":"3.1","from":"idea","to":"idea","initiator":"run_workflow"}]}`,
		"no states":           `{"version":"1.0","states":[],"transitions":[{"id":"3.1","from":"idea","to":"idea","initiator":"run_workflow"}]}`,
		"no transitions":      `{"version":"1.0","states":[{"id":"idea","label":"Idea","worker":"agent"}],"transitions":[]}`,
		"unknown from":        `{"version":"1.0","states":[{"id":"idea","label":"Idea","worker":"agent"}],"transitions":[{"id":"3.1","from":"nope","to":"idea","initiator":"run_workflow"}]}`,
		"unknown to":          `{"version":"1.0","states":[{"id":"idea","label":"Idea","worker":"agent"}],"transitions":[{"id":"3.1","from":"idea","to":"nope","initiator":"run_workflow"}]}`,
		"duplicate pair":      `{"version":"1.0","states":[{"id":"idea","label":"Idea","worker":"agent"},{"id":"research","label":"Research","worker":"agent"}],"transitions":[{"id":"3.1","from":"idea","to":"research","initiator":"run_workflow"},{"id":"3.1b","from":"idea","to":"research","initiator":"run_workflow"}]}`,
		"duplicate state":     `{"version":"1.0","states":[{"id":"idea","label":"Idea","worker":"agent"},{"id":"idea","label":"Idea2","worker":"agent"}],"transitions":[{"id":"3.1","from":"idea","to":"idea","initiator":"run_workflow"}]}`,
		"empty transition id": `{"version":"1.0","states":[{"id":"idea","label":"Idea","worker":"agent"}],"transitions":[{"id":"","from":"idea","to":"idea","initiator":"run_workflow"}]}`,
		"missing worker":      `{"version":"1.0","states":[{"id":"idea","label":"Idea"}],"transitions":[{"id":"3.1","from":"idea","to":"idea","initiator":"run_workflow"}]}`,
		"empty worker":        `{"version":"1.0","states":[{"id":"idea","label":"Idea","worker":""}],"transitions":[{"id":"3.1","from":"idea","to":"idea","initiator":"run_workflow"}]}`,
		"unknown worker":      `{"version":"1.0","states":[{"id":"idea","label":"Idea","worker":"robot"}],"transitions":[{"id":"3.1","from":"idea","to":"idea","initiator":"run_workflow"}]}`,
		"missing initiator":   `{"version":"1.0","states":[{"id":"idea","label":"Idea","worker":"agent"}],"transitions":[{"id":"3.1","from":"idea","to":"idea"}]}`,
		"empty initiator":     `{"version":"1.0","states":[{"id":"idea","label":"Idea","worker":"agent"}],"transitions":[{"id":"3.1","from":"idea","to":"idea","initiator":""}]}`,
		"unknown initiator":   `{"version":"1.0","states":[{"id":"idea","label":"Idea","worker":"agent"}],"transitions":[{"id":"3.1","from":"idea","to":"idea","initiator":"timer"}]}`,
	}
	for name, payload := range cases {
		t.Run(name, func(t *testing.T) {
			if _, err := Parse([]byte(payload)); !errors.Is(err, ErrInvalidContract) {
				t.Fatalf("Parse() error = %v, want ErrInvalidContract", err)
			}
		})
	}
}

func TestParseAcceptsNullGate(t *testing.T) {
	payload := `{"version":"1.0","states":[{"id":"idea","label":"Idea","worker":"agent"},{"id":"research","label":"Research","worker":"agent"}],"transitions":[{"id":"3.1","from":"idea","to":"research","initiator":"run_workflow","gate":null}]}`
	c, err := Parse([]byte(payload))
	if err != nil {
		t.Fatalf("Parse: %v", err)
	}
	tr, ok := c.Find("idea", "research")
	if !ok {
		t.Fatal("Find(idea, research) = false, want true")
	}
	if tr.Gate != "" {
		t.Errorf("gate = %q, want empty string for JSON null", tr.Gate)
	}
	if got := c.Worker("idea"); got != WorkerAgent {
		t.Errorf("Worker(idea) = %q, want %q", got, WorkerAgent)
	}
	if !c.IsAgentState("research") {
		t.Error("IsAgentState(research) = false, want true")
	}
}

func TestWorkerAccessors(t *testing.T) {
	c := loadContract(t)
	for id, want := range map[string]string{
		"build": WorkerExternal, "requirements_review": WorkerHuman, "monitoring": WorkerScheduled,
	} {
		if got := c.Worker(id); got != want {
			t.Errorf("Worker(%s) = %q, want %q", id, got, want)
		}
	}
	if c.IsAgentState("build") || c.Worker("done") != "" || c.IsAgentState("done") {
		t.Error("non-agent and unknown states must not be agent states")
	}
	var nilContract *Contract
	if nilContract.Worker("idea") != "" || nilContract.IsAgentState("idea") {
		t.Error("nil contract must report no worker")
	}
}

// TestIsAPIForwardable pins the channel rule: the predicate keys off the
// transition initiator, and only the scheduled transition (3.14) is not
// API-forwardable.
func TestIsAPIForwardable(t *testing.T) {
	c := loadContract(t)
	forwardable, timerOwned := 0, 0
	for _, tr := range c.Transitions {
		if IsAPIForwardable(tr) {
			forwardable++
			if tr.Initiator == InitiatorScheduled {
				t.Errorf("transition %s has scheduled initiator but is API-forwardable", tr.ID)
			}
			continue
		}
		timerOwned++
		if tr.ID != "3.14" || tr.Initiator != InitiatorScheduled {
			t.Errorf("transition %s (%s -> %s, initiator %q) must be API-forwardable",
				tr.ID, tr.From, tr.To, tr.Initiator)
		}
	}
	if forwardable != 14 || timerOwned != 1 {
		t.Errorf("API-forwardable = %d, timer-owned = %d, want 14 and 1", forwardable, timerOwned)
	}
	if IsAPIForwardable(Transition{Initiator: InitiatorScheduled}) {
		t.Error("a scheduled transition must not be API-forwardable")
	}
	for _, initiator := range []string{
		InitiatorRunWorkflow, InitiatorHumanApproval, InitiatorExternalEvidence,
	} {
		if !IsAPIForwardable(Transition{Initiator: initiator}) {
			t.Errorf("initiator %q must stay API-forwardable", initiator)
		}
	}
}

func TestLoadFileErrors(t *testing.T) {
	if _, err := LoadFile(""); !errors.Is(err, ErrInvalidContract) {
		t.Errorf("LoadFile(\"\") error = %v, want ErrInvalidContract", err)
	}
	if _, err := LoadFile("does-not-exist.json"); err == nil {
		t.Error("LoadFile(missing) error = nil, want error")
	}
}

func TestLocateContractEnvOverride(t *testing.T) {
	t.Setenv("SDLC_CONTRACT_PATH", "/custom/contract.json")
	got, err := LocateContract()
	if err != nil {
		t.Fatalf("LocateContract: %v", err)
	}
	if got != "/custom/contract.json" {
		t.Errorf("LocateContract() = %q, want the SDLC_CONTRACT_PATH value", got)
	}
}

// TestContractJSONHas15States is a redundant explicit guard against a contract
// edit that drops a state without changing the transition count.
func TestContractJSONHas15States(t *testing.T) {
	c := loadContract(t)
	raw, err := json.Marshal(c.States)
	if err != nil {
		t.Fatal(err)
	}
	var states []State
	if err := json.Unmarshal(raw, &states); err != nil {
		t.Fatal(err)
	}
	if len(states) != 15 {
		t.Fatalf("states = %d, want 15", len(states))
	}
}
