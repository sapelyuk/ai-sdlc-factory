package handler

import (
	"context"
	"errors"
	"fmt"

	registrydomain "github.com/sapelyuk/ai-sdlc-factory/apps/api/internal/registry/domain"
	registryrepo "github.com/sapelyuk/ai-sdlc-factory/apps/api/internal/registry/repository"
)

// Registry resolution failures map to 422 ValidationError (ADR-028 point 3).
var (
	ErrUnknownTeam    = errors.New("unknown team_name")
	ErrUnknownProcess = errors.New("unknown process_name")
)

// Documented per-task budget defaults (SDLC_STATE_MACHINE.md §7). They are the
// API-side source when the team budget lacks a positive task-level pair.
const (
	defaultTaskMaxCostUSD = 3.0
	defaultTaskMaxSteps   = 60
)

// PostgresRegistryResolver resolves a team and a process by name from the
// registry. The request carries no version, so the highest approved version is
// chosen; when no version is approved yet the highest version overall is used.
type PostgresRegistryResolver struct {
	teams     registryrepo.TeamRepository
	processes registryrepo.ProcessRepository
}

// NewRegistryResolver creates the resolver.
func NewRegistryResolver(teams registryrepo.TeamRepository, processes registryrepo.ProcessRepository) *PostgresRegistryResolver {
	return &PostgresRegistryResolver{teams: teams, processes: processes}
}

var _ RegistryResolver = (*PostgresRegistryResolver)(nil)

// Resolve returns the pinned versions of the named team and process.
func (r *PostgresRegistryResolver) Resolve(ctx context.Context, teamName, processName string) (ResolvedVersions, error) {
	teams, err := r.teams.List(ctx, "")
	if err != nil {
		return ResolvedVersions{}, fmt.Errorf("list teams: %w", err)
	}
	team := latestTeam(teams, teamName)
	if team == nil {
		return ResolvedVersions{}, fmt.Errorf("%w: %s", ErrUnknownTeam, teamName)
	}
	processes, err := r.processes.List(ctx, "")
	if err != nil {
		return ResolvedVersions{}, fmt.Errorf("list processes: %w", err)
	}
	process := latestProcess(processes, processName)
	if process == nil {
		return ResolvedVersions{}, fmt.Errorf("%w: %s", ErrUnknownProcess, processName)
	}
	roles := make([]RoleVersion, 0, len(team.Spec.Members))
	for _, member := range team.Spec.Members {
		roles = append(roles, RoleVersion{Name: member.RoleName, Version: member.RoleVersion})
	}
	// Project the team budget onto the run input (issue #197): the task-level
	// pair becomes the per-task defaults, the run/day limits are carried for
	// PR B. Missing task limits fall back to the documented defaults.
	budget := team.Spec.Budget
	defaultMaxCost := budget.MaxCostUSD
	if defaultMaxCost <= 0 {
		defaultMaxCost = defaultTaskMaxCostUSD
	}
	defaultMaxSteps := budget.MaxSteps
	if defaultMaxSteps <= 0 {
		defaultMaxSteps = defaultTaskMaxSteps
	}
	return ResolvedVersions{
		TeamVersion:       team.VersionString(),
		ProcessVersion:    process.VersionString(),
		RoleVersions:      roles,
		MaxCostUSD:        budget.RunMaxCostUSD,
		MaxSteps:          budget.RunMaxSteps,
		DayMaxCostUSD:     budget.DayMaxCostUSD,
		DefaultMaxCostUSD: defaultMaxCost,
		DefaultMaxSteps:   defaultMaxSteps,
	}, nil
}

func latestTeam(teams []*registrydomain.Team, name string) *registrydomain.Team {
	var best *registrydomain.Team
	for _, team := range teams {
		if team == nil || team.Name != name {
			continue
		}
		best = preferTeam(best, team)
	}
	return best
}

func latestProcess(processes []*registrydomain.Process, name string) *registrydomain.Process {
	var best *registrydomain.Process
	for _, process := range processes {
		if process == nil || process.Name != name {
			continue
		}
		best = preferProcess(best, process)
	}
	return best
}

func preferTeam(best, candidate *registrydomain.Team) *registrydomain.Team {
	if best == nil {
		return candidate
	}
	bestApproved := best.Status == registrydomain.StatusApproved
	candidateApproved := candidate.Status == registrydomain.StatusApproved
	if bestApproved != candidateApproved {
		if candidateApproved {
			return candidate
		}
		return best
	}
	if candidate.Version != nil && (best.Version == nil || candidate.Version.GreaterThan(best.Version)) {
		return candidate
	}
	return best
}

func preferProcess(best, candidate *registrydomain.Process) *registrydomain.Process {
	if best == nil {
		return candidate
	}
	bestApproved := best.Status == registrydomain.StatusApproved
	candidateApproved := candidate.Status == registrydomain.StatusApproved
	if bestApproved != candidateApproved {
		if candidateApproved {
			return candidate
		}
		return best
	}
	if candidate.Version != nil && (best.Version == nil || candidate.Version.GreaterThan(best.Version)) {
		return candidate
	}
	return best
}
