package handler

import (
	"context"
	"errors"
	"testing"

	"github.com/Masterminds/semver/v3"

	registrydomain "github.com/sapelyuk/ai-sdlc-factory/apps/api/internal/registry/domain"
	registryrepo "github.com/sapelyuk/ai-sdlc-factory/apps/api/internal/registry/repository"
)

type fakeTeamRepo struct {
	registryrepo.TeamRepository
	teams []*registrydomain.Team
	err   error
}

func (f *fakeTeamRepo) List(context.Context, string) ([]*registrydomain.Team, error) {
	return f.teams, f.err
}

type fakeProcessRepo struct {
	registryrepo.ProcessRepository
	processes []*registrydomain.Process
	err       error
}

func (f *fakeProcessRepo) List(context.Context, string) ([]*registrydomain.Process, error) {
	return f.processes, f.err
}

func newTeam(name, version string, status registrydomain.Status) *registrydomain.Team {
	return &registrydomain.Team{
		Name:    name,
		Version: semver.MustParse(version),
		Status:  status,
		Spec: registrydomain.TeamSpec{Members: []registrydomain.TeamMemberSpec{
			{RoleName: "backend-developer", RoleVersion: "1.2.0"},
		}},
	}
}

func newProcess(name, version string, status registrydomain.Status) *registrydomain.Process {
	return &registrydomain.Process{Name: name, Version: semver.MustParse(version), Status: status}
}

func TestResolver_PrefersHighestApproved(t *testing.T) {
	teams := &fakeTeamRepo{teams: []*registrydomain.Team{
		newTeam("core", "1.0.0", registrydomain.StatusApproved),
		newTeam("core", "1.1.0", registrydomain.StatusApproved),
		newTeam("core", "2.0.0", registrydomain.StatusDraft),
		newTeam("other", "9.9.9", registrydomain.StatusApproved),
	}}
	processes := &fakeProcessRepo{processes: []*registrydomain.Process{
		newProcess("sdlc", "1.0.0", registrydomain.StatusApproved),
		newProcess("sdlc", "1.3.0", registrydomain.StatusApproved),
	}}
	resolver := NewRegistryResolver(teams, processes)

	got, err := resolver.Resolve(context.Background(), "core", "sdlc")
	if err != nil {
		t.Fatalf("Resolve: %v", err)
	}
	if got.TeamVersion != "1.1.0" {
		t.Errorf("TeamVersion = %q, want the highest approved 1.1.0", got.TeamVersion)
	}
	if got.ProcessVersion != "1.3.0" {
		t.Errorf("ProcessVersion = %q, want 1.3.0", got.ProcessVersion)
	}
	if len(got.RoleVersions) != 1 || got.RoleVersions[0].Name != "backend-developer" {
		t.Errorf("RoleVersions = %#v", got.RoleVersions)
	}
}

func TestResolver_FallsBackToHighestUnapproved(t *testing.T) {
	teams := &fakeTeamRepo{teams: []*registrydomain.Team{
		newTeam("core", "1.0.0", registrydomain.StatusDraft),
		newTeam("core", "1.2.0", registrydomain.StatusDraft),
	}}
	processes := &fakeProcessRepo{processes: []*registrydomain.Process{
		newProcess("sdlc", "1.0.0", registrydomain.StatusDeprecated),
	}}
	resolver := NewRegistryResolver(teams, processes)

	got, err := resolver.Resolve(context.Background(), "core", "sdlc")
	if err != nil {
		t.Fatalf("Resolve: %v", err)
	}
	if got.TeamVersion != "1.2.0" {
		t.Errorf("TeamVersion = %q, want 1.2.0", got.TeamVersion)
	}
}

func TestResolver_ProjectsTeamBudgetAndDefaults(t *testing.T) {
	team := newTeam("core", "1.0.0", registrydomain.StatusApproved)
	team.Spec.Budget = registrydomain.BudgetSpec{
		MaxCostUSD: 5, MaxSteps: 100, RunMaxCostUSD: 50, RunMaxSteps: 500, DayMaxCostUSD: 200,
	}
	processes := &fakeProcessRepo{processes: []*registrydomain.Process{
		newProcess("sdlc", "1.0.0", registrydomain.StatusApproved),
	}}
	resolver := NewRegistryResolver(&fakeTeamRepo{teams: []*registrydomain.Team{team}}, processes)

	got, err := resolver.Resolve(context.Background(), "core", "sdlc")
	if err != nil {
		t.Fatalf("Resolve: %v", err)
	}
	if got.MaxCostUSD != 50 || got.MaxSteps != 500 || got.DayMaxCostUSD != 200 {
		t.Errorf("run/day budget = (%v, %d, %v), want (50, 500, 200)",
			got.MaxCostUSD, got.MaxSteps, got.DayMaxCostUSD)
	}
	if got.DefaultMaxCostUSD != 5 || got.DefaultMaxSteps != 100 {
		t.Errorf("task budget = (%v, %d), want (5, 100)", got.DefaultMaxCostUSD, got.DefaultMaxSteps)
	}

	// A team without a task-level pair falls back to the documented defaults.
	team.Spec.Budget = registrydomain.BudgetSpec{}
	got, err = resolver.Resolve(context.Background(), "core", "sdlc")
	if err != nil {
		t.Fatalf("Resolve: %v", err)
	}
	if got.DefaultMaxCostUSD != defaultTaskMaxCostUSD || got.DefaultMaxSteps != defaultTaskMaxSteps {
		t.Errorf("task budget defaults = (%v, %d), want (%v, %d)",
			got.DefaultMaxCostUSD, got.DefaultMaxSteps, defaultTaskMaxCostUSD, defaultTaskMaxSteps)
	}
}

func TestResolver_UnknownTeam(t *testing.T) {
	resolver := NewRegistryResolver(&fakeTeamRepo{}, &fakeProcessRepo{})
	_, err := resolver.Resolve(context.Background(), "missing", "sdlc")
	if !errors.Is(err, ErrUnknownTeam) {
		t.Errorf("error = %v, want ErrUnknownTeam", err)
	}
}

func TestResolver_UnknownProcess(t *testing.T) {
	teams := &fakeTeamRepo{teams: []*registrydomain.Team{newTeam("core", "1.0.0", registrydomain.StatusApproved)}}
	resolver := NewRegistryResolver(teams, &fakeProcessRepo{})
	_, err := resolver.Resolve(context.Background(), "core", "missing")
	if !errors.Is(err, ErrUnknownProcess) {
		t.Errorf("error = %v, want ErrUnknownProcess", err)
	}
}

func TestResolver_ListErrors(t *testing.T) {
	resolver := NewRegistryResolver(&fakeTeamRepo{err: errors.New("db")}, &fakeProcessRepo{})
	if _, err := resolver.Resolve(context.Background(), "core", "sdlc"); err == nil {
		t.Fatal("Resolve() error = nil, want team list error")
	}

	teams := &fakeTeamRepo{teams: []*registrydomain.Team{newTeam("core", "1.0.0", registrydomain.StatusApproved)}}
	resolver = NewRegistryResolver(teams, &fakeProcessRepo{err: errors.New("db")})
	if _, err := resolver.Resolve(context.Background(), "core", "sdlc"); err == nil {
		t.Fatal("Resolve() error = nil, want process list error")
	}
}
