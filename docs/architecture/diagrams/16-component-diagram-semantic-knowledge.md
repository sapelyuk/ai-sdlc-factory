# 16 — Semantic Layer and Knowledge Base

**ai-sdlc-factory — Semantic Service (implemented) and knowledge base pipeline (planned)**

Source: `A07-semantic-and-knowledge.drawio`, verified against `apps/semantic/*`, `apps/knowledge/cmd/main.go`, `apps/worker/internal/{client,context}/*`, `migrations/postgres/0003–0005` and `ADR-003`, `ADR-014` (#217). Solid = implemented, dashed = planned / stub.

```mermaid
flowchart TB
    subgraph b2["Semantic Service (implemented, :8010)"]
        b3["Ontology (packages/ontology/slp)<br/>SLP: platform ontology (public contract, ADR-011)<br/>SLPr: product domain · AM: architecture model<br/>versioned like a public API"]
        b4["Seed loader<br/>cmd/seed-slp loads SLP v0 classes from slp-core.yaml (idempotent)<br/>checks apiVersion / kind only — no JSON Schema validation"]
        b5["sem_nodes (JSONB + GIN)<br/>version INT (default 1; PATCH does not bump) · status draft / active / deprecated / deleted (active immutable)<br/>no valid_from / valid_to — temporal columns live on sem_edges<br/>JSON Schema validation on POST create only"]
        b6["sem_edges<br/>typed relations (depends_on, implements, …)<br/>valid_from / valid_to (temporal) · props plain JSON (no schema)<br/>FK src_id / dst_id → sem_nodes ON DELETE CASCADE · hard DELETE"]
        b7["sem_embeddings (pgvector)<br/>table + HNSW index exist (migration 0005)<br/>not read or written by Go code"]
        b8["Subgraph query<br/>recursive CTE in NodeRepository.List (both directions, skips expired edges)<br/>depth default 1, cap 5 (worker requests 1 → 2)<br/>returns plain JSON nodes (no JSON-LD); p95 target not enforced"]
        b9["Why a graph in PostgreSQL (ADR-003)<br/>versioning + temporality + ACID + one engine to operate; JSONB + GIN for flexible node shapes; pgvector for similarity; recursive CTEs for traversal. A dedicated graph DB read replica is deferred to v2 (ADR-003b) until load proves it is needed.<br/>Result for agents: structure ('what depends on what, which decision applies') instead of raw text → fewer hallucinations in architecture tasks."]
    end

    subgraph b10["Knowledge base pipeline (planned; Knowledge Service stub :8000 default, worker config :8020 + Indexer stub)"]
        k0["Connectors<br/>Git, docs, tickets, URLs"]:::planned
        k1["Normalize<br/>text extraction, metadata"]:::planned
        k2["Chunk<br/>structure-aware chunks"]:::planned
        k3["Embed + index<br/>pgvector (kb_embeddings) + tsvector (FTS)<br/>planned — no FTS column in the schema yet"]:::planned
        k4["Hybrid search<br/>BM25 + vector with RRF, ACL filter"]:::planned
        k5["kb_published gate<br/>agent_review before publish"]:::planned
        b16["Drift detection (Semantic Indexer, planned)<br/>compare code / diagrams / ADRs with the graph; flag conformance gaps (gate conformance_ok, semantic_valid)"]:::planned
        b17["Silo (S3) + PostgreSQL<br/>raw documents in Silo; chunks and embeddings in PostgreSQL (kb_sources, kb_documents, kb_embeddings)<br/>no FTS column yet; no Go code reads these tables yet"]
        b18["Consumption by agents<br/>Worker context builder calls Semantic (implemented) and Knowledge search (client exists; degrades gracefully while the service is a stub)"]
    end

    k0 -.-> k1
    k1 -.-> k2
    k2 -.-> k3
    k3 -.-> k4
    k4 -.-> k5

    classDef planned stroke-dasharray: 5 5
```

Reading the diagram: the Semantic Service is a PostgreSQL property graph (`sem_nodes`, `sem_edges`, `sem_embeddings`) with row-level security and a recursive-CTE subgraph query in `NodeRepository.List` (both directions, unexpired edges, depth default 1 and capped at 5). Node creates are validated against `sem-node.schema.json`; updates do not bump `version`, and `active` nodes are immutable. Edges carry `valid_from` / `valid_to`; deletes are hard deletes with `ON DELETE CASCADE` from nodes. `sem_embeddings` (pgvector, HNSW) exists in the schema but is not used by Go code. The knowledge pipeline is planned: `kb_sources`, `kb_documents` and `kb_embeddings` tables exist, the knowledge service is a health-only stub listening on `:8000` by default while the worker is configured with `KNOWLEDGE_URL=http://knowledge:8020`; the worker context builder degrades to an `unavailable` marker while the service is a stub.
