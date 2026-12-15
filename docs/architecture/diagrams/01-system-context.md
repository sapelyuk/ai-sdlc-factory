# 01 — System Context (C4 Level 1)

**ai-sdlc-factory — System Context (C4 Level 1)**

v1.2 | 16.10.2026 | ADR-001…ADR-020

Migrated from `01-system-context.drawio` to Mermaid (#202); diagram content unchanged.

```mermaid
flowchart LR
    owner["Owner / Operator<br/>[Person]<br/>Assembles teams, sets autonomy and approve"]
    reviewers["Human reviewers<br/>[Person, optional]<br/>Confirm R3 actions, review the architecture"]
    platform["ai-sdlc-factory<br/>[Software System]<br/>Platform for building and orchestrating product teams of AI agents"]
    kbsrc["Knowledge sources<br/>[External System]<br/>Confluence, Notion, files, web pages, API docs"]
    res["Research sources<br/>[External System]<br/>Web search, competitors, reviews, interviews"]
    llm["LLM providers<br/>[External System]<br/>OpenAI, Anthropic, Google, Ollama / vLLM (local)"]
    vcs["Git hosting<br/>[External System]<br/>GitHub, GitLab, Gitea"]
    ci["CI/CD and cloud<br/>[External System]<br/>GitHub Actions, GitLab CI, Argo CD, Kubernetes"]
    trackers["Issue trackers<br/>[External System]<br/>Linear, Jira, GitHub Issues, built-in Kanban"]
    design["Design tools<br/>[External System]<br/>Figma, HTML/SVG prototypes"]

    owner -->|"Uses the UI, confirms R3"| platform
    reviewers -->|"Approve, review"| platform
    kbsrc -->|"Knowledge ingest"| platform
    platform -->|"HTTPS / API"| llm
    platform -->|"Git clone / PR"| vcs
    platform -->|"CI/CD / deploy"| ci
    platform -->|"Backlog sync"| trackers
    platform -->|"Figma API"| design
    platform -->|"Research data"| res

    classDef person fill:#d5e8d4,stroke:#82b366,color:#333333
    classDef system fill:#dae8fc,stroke:#6c8ebf,color:#333333
    classDef external fill:#e1d5e7,stroke:#9673a6,color:#333333
    class owner,reviewers person
    class platform system
    class kbsrc,res,llm,vcs,ci,trackers,design external
```