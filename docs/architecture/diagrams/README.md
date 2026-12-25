# ai-sdlc-factory Architecture Diagrams

A set of architecture diagrams in **Mermaid** format (`.md` files with fenced `mermaid` code blocks).

## Contents

| File | C4 Level | Section | Description |
|---|---|---|---|
| `01-system-context.md` | Level 1 — Context | §4.1 | Platform and external systems |
| `02-container-diagram.md` | Level 2 — Containers | §4.2 | Three planes and services |
| `03-component-diagram-orchestrator.md` | Level 3 — Components | §8 | Internal structure of Orchestrator |
| `04-component-diagram-worker.md` | Level 3 — Components | §8 | Worker orchestration and agent runtime |
| `05-deployment-compose.md` | Deployment | §11.5 | Compose networks, profiles and sandbox isolation |
| `06-component-diagram-tool-gateway.md` | Level 3 — Components | §8 | Tool Gateway (MCP server) |
| `07-component-diagram-llm-gateway.md` | Level 3 — Components | §8 | LLM Gateway routing, providers and cost attribution |
| `08-component-diagram-platform-api.md` | Level 3 — Components | §8 | Platform API, registry, runs, approvals and auth |
| `09-component-diagram-sandbox-semantic.md` | Level 3 — Components | §8 | Sandbox Manager and Semantic Service |
| `10-layered-architecture.md` | Layered | §4 | Control, execution, policy & security, data and observability planes |
| `11-er-data-model.md` | Data model (ER) | §7.1 | PostgreSQL tables by domain, key relations, RLS and audit hash chain |
| `12-state-sdlc-state-machine.md` | State machine | §8 | 15 SDLC states, 15 transitions, initiators, gates and row writers |
| `13-security-architecture.md` | Security | §10 | Trust zones, defence in depth and the R0–R3 authorization decision |
| `14-orchestration-model.md` | Orchestration | §8 | RunWorkflow, SDLCWorkflow, ChainWorkflow, TaskRunWorkflow, WaitGate, activities and resilience semantics |
| `15-context-handoff-budgets.md` | Context | §8.4, §11.4 | Handoff package, validation, sanitize, routing, context assembly and budget layers |
| `16-component-diagram-semantic-knowledge.md` | Level 3 — Components | §5.3, §9 | Semantic Service core and planned knowledge base pipeline |
| `17-workflow-engineering.md` | Workflow | §16.1 | Repository development workflow: issue → branch → PR → CI → review → merge |

## Format convention (AaaC)

1. Mermaid is the **only** format for diagrams in this directory (owner decision 2026-12-11).
2. All previous `.drawio` diagrams were migrated to Mermaid in a one-time migration (#202, 2026-12-15). draw.io is **legacy**: do not add new `.drawio` files.
3. Diagrams are stored as Markdown (`.md`) so that GitHub renders them natively; the diagram source is the fenced ` ```mermaid ` block.

## How to view

### Option 1 — GitHub

Open the `.md` file — GitHub renders Mermaid blocks natively.

### Option 2 — VS Code

1. Markdown preview with Mermaid support (e.g., the `Markdown Preview Mermaid Support` extension).
2. For editing, [mermaid.live](https://mermaid.live) can be used.

## Naming

`NN-<kind>-<subject>.md`
- `NN` — sequential number (01, 02, ...)
- `kind` ∈ {`context`, `container`, `component`, `sequence`, `deployment`, `er`, `layered`, `state`, `security`, `orchestration`, `workflow`}

## Rules for working with diagrams

1. When updating architecture in `SYSTEM_DESIGN.md` — update the diagram **in the same PR**.
2. Changes to diagram `.md` files are reviewed as code.
3. If a diagram contradicts `SYSTEM_DESIGN.md` — the document takes precedence.
4. New diagrams — Mermaid only (see Format convention above). Diagram CI/DSL validation is planned in #33/#34.

## Document changes

| Version | Date | Changes |
|---|---|---|
| 1.0 | 2026-10-16 | Initial description |
| 2.0 | 2026-12-15 | Format migration: draw.io → Mermaid (#202) |
| 2.1 | 2026-12-22 | Ported C4 core diagrams: C4-1, C4-2 (absorbed), C4-3 worker, C4-4 (#217) |
| 2.2 | 2026-12-23 | Ported C4 component diagrams: Tool Gateway, LLM Gateway, Platform API, Sandbox Manager + Semantic Service (#217) |
| 2.3 | 2026-12-24 | Ported architecture diagrams: layered map, data model, SDLC state machine, security architecture (#217) |
| 2.4 | 2026-12-25 | Ported architecture diagrams: orchestration model, handoff/context/budgets, semantic + knowledge, engineering workflow (#217) |
