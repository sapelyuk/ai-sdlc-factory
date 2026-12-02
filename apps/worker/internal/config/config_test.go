package config

import (
	"testing"

	"github.com/stretchr/testify/require"
)

// TestLoad_DefaultBudgetMatchesRoleLimits guards the defaults against drifting
// from Role.limits in SYSTEM_DESIGN.md §7.2 (backend-developer: $3 / 60 steps).
func TestLoad_DefaultBudgetMatchesRoleLimits(t *testing.T) {
	t.Setenv("DEFAULT_MAX_STEPS", "")
	t.Setenv("DEFAULT_MAX_COST_USD", "")

	cfg, err := Load()
	require.NoError(t, err)
	require.Equal(t, 60, cfg.DefaultMaxSteps)
	require.InDelta(t, 3.0, cfg.DefaultMaxCostUSD, 1e-9)
}

func TestLoad_EnvOverridesBudget(t *testing.T) {
	t.Setenv("DEFAULT_MAX_STEPS", "12")
	t.Setenv("DEFAULT_MAX_COST_USD", "1.5")

	cfg, err := Load()
	require.NoError(t, err)
	require.Equal(t, 12, cfg.DefaultMaxSteps)
	require.InDelta(t, 1.5, cfg.DefaultMaxCostUSD, 1e-9)
}

func TestLoad_InvalidBudgetEnvReturnsError(t *testing.T) {
	t.Setenv("DEFAULT_MAX_STEPS", "not-a-number")

	_, err := Load()
	require.Error(t, err)
}

// TestLoad_NATSURL guards the run-events broker address (issue #169): the
// default matches the port published by deploy/compose/docker-compose.yml and
// the override is what the compose worker sets.
func TestLoad_NATSURL(t *testing.T) {
	t.Setenv("AI_NATS_URL", "")
	cfg, err := Load()
	require.NoError(t, err)
	require.Equal(t, "nats://localhost:4222", cfg.NATSURL)

	t.Setenv("AI_NATS_URL", "nats://nats:4222")
	cfg, err = Load()
	require.NoError(t, err)
	require.Equal(t, "nats://nats:4222", cfg.NATSURL)
}

// TestContractPath guards the SDLC transition table path (issue #169, Stage 3):
// the override wins, and an empty value falls back to the conventional
// location that the worker image ships.
func TestContractPath(t *testing.T) {
	require.Equal(t, defaultContractPath, (&Config{}).ContractPath())
	require.Equal(t, defaultContractPath, (&Config{SDLCContractPath: "   "}).ContractPath())
	require.Equal(t, "/custom/contract.json", (&Config{SDLCContractPath: "/custom/contract.json"}).ContractPath())
}

// TestLoad_SDLCContractPathEnv verifies the environment override is read.
func TestLoad_SDLCContractPathEnv(t *testing.T) {
	t.Setenv("SDLC_CONTRACT_PATH", "/etc/sdlc/transitions.json")
	cfg, err := Load()
	require.NoError(t, err)
	require.Equal(t, "/etc/sdlc/transitions.json", cfg.ContractPath())
}
