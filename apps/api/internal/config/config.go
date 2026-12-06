// Package config loads configuration from environment variables.
package config

import (
	"fmt"
	"os"
	"strconv"
	"time"
)

// Config holds all application configuration.
type Config struct {
	DatabaseURL       string
	Port              int
	LogLevel          string
	JWTSecret         string
	JWTDuration       time.Duration
	AllowLegacyAuth   bool
	DeploymentProfile string

	// TemporalHost is the Temporal server gRPC address the API dials to start
	// RunWorkflow and signal transition requests (ADR-028 point 1).
	TemporalHost string
	// TemporalTaskQueue is the task queue RunWorkflow is started on. It must
	// match the queue the worker polls (issue #163).
	TemporalTaskQueue string
}

// Load reads configuration from environment variables.
func Load() (*Config, error) {
	dbURL := os.Getenv("DATABASE_URL")
	if dbURL == "" {
		dbURL = "postgres://postgres:postgres@localhost:5432/ai_sdlc_factory?sslmode=disable"
	}

	port := 8080
	if p := os.Getenv("PORT"); p != "" {
		var err error
		port, err = strconv.Atoi(p)
		if err != nil {
			return nil, fmt.Errorf("PORT: %w", err)
		}
	}

	logLevel := os.Getenv("LOG_LEVEL")
	if logLevel == "" {
		logLevel = "info"
	}

	jwtSecret := os.Getenv("JWT_SECRET")

	jwtDuration := 24 * time.Hour
	if jd := os.Getenv("JWT_DURATION"); jd != "" {
		d, err := time.ParseDuration(jd)
		if err != nil {
			return nil, fmt.Errorf("JWT_DURATION: %w", err)
		}
		jwtDuration = d
	}

	deploymentProfile := os.Getenv("DEPLOYMENT_PROFILE")
	if deploymentProfile == "" {
		deploymentProfile = "prod"
	}
	allowLegacy := os.Getenv("ALLOW_LEGACY_AUTH") == "true"
	if allowLegacy && deploymentProfile != "local-dev" {
		return nil, fmt.Errorf("ALLOW_LEGACY_AUTH is only permitted in the local-dev deployment profile")
	}

	temporalHost := os.Getenv("TEMPORAL_HOST")
	if temporalHost == "" {
		temporalHost = "temporal:7233"
	}
	temporalTaskQueue := os.Getenv("AI_TEMPORAL_TASK_QUEUE")
	if temporalTaskQueue == "" {
		temporalTaskQueue = "ai-sdlc-factory"
	}

	return &Config{
		DatabaseURL:       dbURL,
		Port:              port,
		LogLevel:          logLevel,
		JWTSecret:         jwtSecret,
		JWTDuration:       jwtDuration,
		AllowLegacyAuth:   allowLegacy,
		DeploymentProfile: deploymentProfile,
		TemporalHost:      temporalHost,
		TemporalTaskQueue: temporalTaskQueue,
	}, nil
}

// ValidateAPIAuth verifies configuration required only by the HTTP API.
func (c *Config) ValidateAPIAuth() error {
	if c.JWTSecret == "" {
		return fmt.Errorf("JWT_SECRET must be set")
	}
	return nil
}
