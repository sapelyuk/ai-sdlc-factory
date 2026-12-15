// Package config loads Agent Runtime worker configuration from environment variables.
package config

import (
	"fmt"
	"os"
	"strconv"
	"strings"
)

// Config holds all worker configuration.
type Config struct {
	// TemporalHost is the Temporal server gRPC address.
	TemporalHost string

	// TaskQueue is the Temporal task queue the worker polls.
	TaskQueue string

	// DatabaseURL connects to PostgreSQL for the audit log (issue #14).
	DatabaseURL string

	// NATSURL is the NATS client URL of the JetStream event bus (issue #169).
	// An empty value disables run event publishing (the worker uses a no-op
	// publisher); a non-empty value that cannot be reached is logged and also
	// falls back to the no-op publisher so the worker still starts.
	NATSURL string

	// LLMGatewayURL is the base URL of the LLM Gateway service.
	LLMGatewayURL string

	// ToolGatewayURL is the base URL of the Tool Gateway service.
	ToolGatewayURL string

	// SemanticURL is the base URL of the Semantic Service.
	SemanticURL string

	// KnowledgeURL is the base URL of the Knowledge Service.
	KnowledgeURL string

	// DefaultMaxCostUSD is the per-task budget cost limit.
	DefaultMaxCostUSD float64

	// DefaultMaxSteps is the per-task budget steps limit.
	DefaultMaxSteps int

	// SDLCContractPath is the filesystem path to the SDLC transition table
	// JSON file. An empty value falls back to the default location in the
	// packages/contracts directory (issue #169, Stage 3).
	SDLCContractPath string
}

// Default budget limits are the task-level pair of the circuit breakers in
// SDLC_STATE_MACHINE.md §7 (max_steps / max_cost_usd per TaskRun):
// max_cost_usd = 3, max_steps = 60.
const (
	defaultMaxSteps   = 60
	defaultMaxCostUSD = 3.0
)

// Load reads configuration from environment variables.
func Load() (*Config, error) {
	maxSteps, err := envInt("DEFAULT_MAX_STEPS", defaultMaxSteps)
	if err != nil {
		return nil, err
	}

	maxCost, err := envFloat("DEFAULT_MAX_COST_USD", defaultMaxCostUSD)
	if err != nil {
		return nil, err
	}

	return &Config{
		TemporalHost:      env("TEMPORAL_HOST", "temporal:7233"),
		TaskQueue:         env("AI_TEMPORAL_TASK_QUEUE", "ai-sdlc-factory"),
		DatabaseURL:       env("DATABASE_URL", "postgres://postgres:postgres@localhost:5432/ai_sdlc_factory?sslmode=disable"),
		NATSURL:           env("AI_NATS_URL", "nats://localhost:4222"),
		LLMGatewayURL:     env("LLM_GATEWAY_URL", "http://gateway-llm:8040"),
		ToolGatewayURL:    env("TOOL_GATEWAY_URL", "http://tool-gateway:8030"),
		SemanticURL:       env("SEMANTIC_URL", "http://semantic:8010"),
		KnowledgeURL:      env("KNOWLEDGE_URL", "http://knowledge:8020"),
		DefaultMaxCostUSD: maxCost,
		DefaultMaxSteps:   maxSteps,
		SDLCContractPath:  env("SDLC_CONTRACT_PATH", ""),
	}, nil
}

func env(key, fallback string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	return fallback
}

func envInt(key string, fallback int) (int, error) {
	raw := os.Getenv(key)
	if raw == "" {
		return fallback, nil
	}
	v, err := strconv.Atoi(raw)
	if err != nil {
		return 0, fmt.Errorf("%s: %w", key, err)
	}
	return v, nil
}

func envFloat(key string, fallback float64) (float64, error) {
	raw := os.Getenv(key)
	if raw == "" {
		return fallback, nil
	}
	v, err := strconv.ParseFloat(raw, 64)
	if err != nil {
		return 0, fmt.Errorf("%s: %w", key, err)
	}
	return v, nil
}

// defaultContractPath is the fallback path to the SDLC transition table.
// The worker Dockerfile copies the contract to
// /app/packages/contracts/state-machine/sdlc_transitions.json and the runtime
// working directory is /app, so this relative path resolves inside the image.
// Outside Docker it resolves from the repository working directory
// (issue #169, Stage 3).
const defaultContractPath = "packages/contracts/state-machine/sdlc_transitions.json"

// ContractPath returns the path to the SDLC transition table JSON. If
// SDLCContractPath is set, that value wins; otherwise it falls back to
// defaultContractPath (issue #169, Stage 3).
func (c *Config) ContractPath() string {
	if strings.TrimSpace(c.SDLCContractPath) != "" {
		return c.SDLCContractPath
	}
	return defaultContractPath
}
