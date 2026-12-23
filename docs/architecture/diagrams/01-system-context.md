# 01 — System Context (C4 Level 1)

**ai-sdlc-factory — System Context (C4 Level 1)**

Source: `C4-1-system-context.drawio`, verified against current code (#217). Dashed border = stub / planned.

```mermaid
flowchart LR
    admin["Platform Admin / Owner<br/>[Person]<br/>Defines roles, teams, processes; approves R3 actions and quality gates"]
    operator["Operator<br/>[Person]<br/>Starts runs, monitors stages, handles escalations"]
    viewer["Viewer / Stakeholder<br/>[Person]<br/>Reads runs, registry, approvals, stage and task state"]
    platform["ai-sdlc-factory<br/>[Software System]<br/>Agent teams (roles, models, tools) execute Idea → Research → Requirements → Design → Architecture → Plan → Dev → Review → QA → Build → Release → Deploy → Monitoring; gates, budgets, audit and policies keep humans in control"]
    llm["LLM Providers<br/>[External System]<br/>Anthropic, OpenAI-compatible (OpenAI, Google, DeepSeek, Groq), Ollama (local / private)"]
    git["Git hosting + CI/CD<br/>[External System]<br/>Repositories, branches, pull requests; CI results act as gate evidence (ci_green, sbom_signed)"]
    tracker["Issue tracker / PM<br/>[External System]<br/>Tasks and backlog via MCP upstream (planned)"]
    design["Design tools<br/>[External System]<br/>Figma and similar via MCP upstream (planned)"]
    deploy["Deploy targets + monitoring<br/>[External System]<br/>Environments and health signals (deploy_healthy gate evidence; monitoring feedback planned)"]
    idp["Corporate IdP (SSO)<br/>[External System]<br/>v1 uses local users + JWT; OIDC/SSO is a planned extension"]
    obs["Observability backends<br/>[External System]<br/>Jaeger always; Langfuse, Prometheus, Grafana in local-full (observability) profile"]

    admin -->|"Manages registry, approves gates (HTTPS, JWT)"| platform
    operator -->|"Creates runs, monitors (HTTPS, JWT)"| platform
    viewer -->|"Views runs, registry, approvals (HTTPS, JWT)"| platform
    platform -->|"Chat completions (HTTPS, pinned model versions)"| llm
    platform -->|"PRs, branches via MCP tools; CI evidence in"| git
    platform -.->|"Tasks via MCP"| tracker
    platform -.->|"Design artifacts via MCP"| design
    deploy -->|"deploy_healthy evidence (monitoring feedback planned)"| platform
    platform -.->|"Federated login (planned)"| idp
    platform -->|"OTLP traces (API server today), /metrics"| obs

    classDef planned stroke-dasharray: 5 5
    class tracker,design,idp planned
```