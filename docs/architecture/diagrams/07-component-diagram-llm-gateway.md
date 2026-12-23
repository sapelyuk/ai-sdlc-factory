# 07 — Component Diagram: LLM Gateway (C4 Level 3)

**ai-sdlc-factory — Component Diagram: LLM Gateway (C4 Level 3)**

Source: `C4-3-llm-gateway-components.drawio` (`apps/gateway-llm/internal/{transport,routing,catalog,providers,repository,domain}`; repository code, SYSTEM_DESIGN.md, ADR.md), verified against code (#217). Router is the hub. Dashed border = stub / planned (not implemented yet; none in this diagram); dashed arrows = health read path.

```mermaid
flowchart TB
    subgraph llm["LLM Gateway (apps/gateway-llm)"]
        h["Chat handler<br/>[Component: Go net/http]<br/>POST /v1/llm/chat: validate profile and messages, tenant headers, X-Idempotency-Key; 409 on pending"]
        idem["Idempotency cache<br/>[Component: sdk-go, Redis]<br/>Claim 60 s; Complete 24 h; hit/miss → X-Idempotency-Cache"]
        r["Router<br/>[Component: Go (internal/routing)]<br/>Chat(profile): ordered entries, fallback, error classification, attempts"]
        cat["Profile catalog<br/>[Component: Go + DB]<br/>llm_model_profiles (enabled, pinned): profile → (provider, model_id, priority, price)"]
        cost["Cost calculator<br/>[Component: Go]<br/>tokens × price per Mtok; final vs total cost"]
        cd["Cooldown + health<br/>[Component: Go]<br/>Per (provider, model): cooldown 60 s → 4 h with jitter; health reset on success"]
        au["Call audit<br/>[Component: Go]<br/>llm_call events with run / task / agent attribution"]
        rp["Repository<br/>[Component: Go, pgx]<br/>llm_logical_calls (final_* / total_*), llm_attempts, model_health"]
        an["Anthropic adapter<br/>[Component: Go]<br/>Messages API; sends tools, parses text blocks"]
        oa["OpenAI adapter<br/>[Component: Go]<br/>OpenAI Chat Completions + compatible (Google, DeepSeek, Groq)"]
        ol["Ollama adapter<br/>[Component: Go]<br/>Local / private models (local-private)"]
    end

    b2["Worker / agent runtime<br/>[Container]<br/>caller"]
    b3[("Redis<br/>[Cache]")]
    b4["LLM Providers<br/>[External]<br/>Anthropic, OpenAI-compatible (OpenAI, Google, DeepSeek, Groq), Ollama"]
    b5[("PostgreSQL<br/>[Database]")]

    b2 -->|"POST /v1/llm/chat"| h
    h -->|"claim"| idem
    idem --> b3
    h -->|"Chat(profile)"| r
    r -->|"entries"| cat
    r --> cost
    r -->|"skip cooling"| cd
    r --> au
    r --> an
    r --> oa
    r --> ol
    r -->|"record"| rp
    cd -.->|"health"| rp
    an -->|"HTTPS"| b4
    oa -->|"HTTPS"| b4
    ol -->|"HTTP"| b4
    rp -->|"SQL"| b5
```

Reading the diagram: the chat handler validates the request, claims the optional idempotency key, and delegates to the routing hub. The router loads ordered profile entries from the catalog, skips cooling models, tries adapters in priority order, computes final and total cost, records attempts and health, and writes one `llm_call` audit event per finished logical call.
