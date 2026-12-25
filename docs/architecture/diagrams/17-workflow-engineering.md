# 17 — Engineering Workflow

**ai-sdlc-factory — how the repository itself is developed: issue → branch → PR → CI → review (AI-PDLC dogfooding)**

Source: `A08-engineering-workflow.drawio`, verified against `AGENTS.md`, `CONTRIBUTING.md`, `.github/workflows/ci.yml`, `docs/architecture/diagrams/README.md` and `ADR-024` (#217). Rules that apply to humans and AI coding agents alike.

```mermaid
flowchart LR
    w0["Issue<br/>one task = one issue;<br/>acceptance criteria"]
    w1["Branch<br/>feature branch;<br/>never commit to main;<br/>type/issue-number-short-name"]
    w2["Implement<br/>tests first / with code;<br/>contracts first (OpenAPI, schemas);<br/>new code coverage ≥ 80%"]
    w3["Pull request<br/>linked issue; DRAFT immediately after first commit;<br/>≤ 400 lines of diff where possible;<br/>ADR for architecture changes"]
    w4["CI<br/>lint · tests (race, coverage gate ≥ 80% per package) · build · frontend · migrations · English-only · sandbox + kill integration"]
    w5["Review<br/>independent review;<br/>owner approval for R3 areas"]
    w6["Merge<br/>protected main (required check ci);<br/>squash merge; branch deleted after merge"]

    w0 --> w1
    w1 --> w2
    w2 --> w3
    w3 --> w4
    w4 --> w5
    w5 --> w6

    subgraph guard["Guard rails (from AGENTS.md / CI)"]
        t9["• Never weaken or delete tests, coverage thresholds, CI workflows, CODEOWNERS or OPA policies — these changes are R3 (owner approval).<br/>• Fix root causes: ADR-024 example — instead of relaxing a migration test, a real partial index was added.<br/>• Contracts are the source of truth: OpenAPI 3.1, JSON Schema, proto, MCP schemas, sdlc_transitions.json; contract tests fail when docs and machine-readable tables drift.<br/>• All repository content is English (language policy checked in CI).<br/>• Secrets never in the repo; .env.example only; sandbox containers have no secrets.<br/>• Every architectural decision is an ADR (MADR): context, options, decision, consequences."]
    end

    subgraph repo["Repository map (monorepo)"]
        t11["apps/ — api · worker · gateway-llm · tool-gateway · sandbox-manager · semantic (Go) · web (TypeScript) · knowledge, diagram, semantic-indexer (stubs)<br/>packages/ — contracts (openapi, proto, schemas, mcp-schemas, state-machine, events) · policy (rego) · ontology (slp) · sdk-go (audit, idempotency)<br/>catalog/roles/ — 9 role definitions (teams and processes live in the registry API/DB)<br/>migrations/postgres/ — 0001–0020 (up / down)<br/>deploy/compose/ — Docker Compose profiles, OTel / Prometheus / Postgres / Temporal configs; deploy/sandboxes/squid.conf; OPA policies in packages/policy<br/>docs/architecture/ — SYSTEM_DESIGN, ADR-001…028 + ADR-003b, SDLC_STATE_MACHINE, MCP_TOOLS, Mermaid diagrams<br/>Test footprint: ~23k LOC of production Go, ~135 test files under apps/ and packages/ (unit + integration)"]
    end
```

Reading the diagram: every change follows `issue → branch → PR → main`; `main` is protected (PR required, required check `ci`, resolved discussions, no force-push, no branch deletion) and merges are squash merges (`CONTRIBUTING.md`). PRs are opened as drafts immediately after the first commit and stay at ≤ 400 lines of diff where possible — a convention, not a CI gate. New code coverage is ≥ 80% per non-`cmd` Go package, enforced by the `Coverage gate (>=80% per package)` step in `.github/workflows/ci.yml`; weakening tests, coverage thresholds, CI workflows, CODEOWNERS or OPA policies is R3 and requires owner approval (`AGENTS.md`). CI runs lint, tests (with `-race` and the coverage gate), build, frontend lint/test/build, the English-only (Cyrillic) check, sandbox integration, kill-switch integration and migration tests; there is no OPA/policy job and no diff-size job in CI. Guard rails and the repository map follow the current tree: `catalog/` holds the nine role definitions (teams and processes are registry tables), migrations run 0001–0020, Squid lives in `deploy/sandboxes/squid.conf`, OPA policies in `packages/policy`, and architecture diagrams are Mermaid only.
