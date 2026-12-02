package activity

import (
	"context"
	"os"

	"github.com/sapelyuk/ai-sdlc-factory/apps/worker/internal/statemachine"
	"go.temporal.io/sdk/temporal"
)

// LoadSDLCContractInput requests the SDLC transition table from the
// authoritative JSON file (issue #169, Stage 3).
type LoadSDLCContractInput struct {
	// Path is the filesystem path to the JSON file. When empty the activity
	// uses the default path from the worker config.
	Path string `json:"path,omitempty"`
}

// LoadSDLCContractOutput returns the parsed contract data. The contract is
// returned as raw JSON so the workflow can parse and validate it
// deterministically (issue #169, Stage 3).
type LoadSDLCContractOutput struct {
	// ContractJSON is the raw bytes of the parsed contract file.
	ContractJSON []byte `json:"contract_json"`
	// Version is the contract version string.
	Version string `json:"version"`
}

// LoadSDLCContractActivity reads and parses the SDLC transition table.
type LoadSDLCContractActivity struct {
	// defaultPath is used when the request does not carry an explicit path.
	// It is injected from the worker config so the runtime image layout and
	// the activity agree on where the contract lives.
	defaultPath string
}

// NewLoadSDLCContractActivity creates the activity. defaultPath may be empty,
// in which case the conventional packages/contracts location is used.
func NewLoadSDLCContractActivity(defaultPath string) *LoadSDLCContractActivity {
	return &LoadSDLCContractActivity{defaultPath: defaultPath}
}

// Execute loads the contract from the configured path and returns it as raw
// JSON. This keeps the filesystem access in the activity layer while the
// workflow receives pure data.
func (a *LoadSDLCContractActivity) Execute(ctx context.Context, input LoadSDLCContractInput) (LoadSDLCContractOutput, error) {
	path := input.Path
	if path == "" {
		path = a.defaultPath
	}
	if path == "" {
		path = "packages/contracts/state-machine/sdlc_transitions.json"
	}
	data, err := LoadSDLCContractFile(path)
	if err != nil {
		return LoadSDLCContractOutput{}, temporal.NewNonRetryableApplicationError(
			err.Error(), "InvalidContract", err)
	}
	c, err := statemachine.Parse(data)
	if err != nil {
		return LoadSDLCContractOutput{}, temporal.NewNonRetryableApplicationError(
			err.Error(), "InvalidContract", err)
	}
	return LoadSDLCContractOutput{
		ContractJSON: data,
		Version:      c.Version,
	}, nil
}

// LoadSDLCContractFile reads the raw JSON bytes of the contract file.
// It is a var so tests can substitute the filesystem access.
var LoadSDLCContractFile = func(path string) ([]byte, error) {
	return os.ReadFile(path)
}
