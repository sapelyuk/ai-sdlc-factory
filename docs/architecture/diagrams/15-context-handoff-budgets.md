# 15 — Agent Context, Handoff Package and Budget Layers

**ai-sdlc-factory — handoff contract, context assembly and budget / runaway protection**

Source: `A06-handoff-context-budgets.drawio`, verified against `packages/contracts/schemas/handoff.schema.json`, `apps/worker/internal/{handoff,agent,context,workflow}/*` and `SYSTEM_DESIGN.md` §8.4, §11.4 (#217). Dashed border = stub / planned.

```mermaid
flowchart TB
    subgraph handoff["Handoff package (contract between agents)"]
        b3["goal<br/>what the receiver must achieve (required)"]
        b4["context_refs[ ]<br/>URIs of artifacts, ≥ 1 (no copies of text)"]
        b5["acceptance_criteria[ ]<br/>Given / When / Then, ≥ 1"]
        b6["constraints[ ]<br/>non-functional and policy limits"]
        b7["decisions_made[ ]<br/>ADR ids the receiver must not violate"]
        b8["open_questions[ ]<br/>unresolved points to escalate"]
        b9["expected_output_schema<br/>JSON Schema of the result (required)"]
        b10["metadata (runtime header, not in the wire schema)<br/>source_agent_id · suggested_next_agent_id · chain_step · reviewed_by"]
        b11["Validation<br/>output: JSON Schema (handoff.schema.json, metadata stripped)<br/>incoming: completeness + URI schemes (sem | kb | git | artifact)<br/>incomplete → return-to-sender with diagnostics, no LLM call"]
        b12["Sanitize (write-capable receivers)<br/>phase 1: read-only extraction under &lt;untrusted_data&gt; framing keeps goal, context_refs, acceptance_criteria, decisions_made; free text (constraints, open questions) is dropped; any tool call or invalid output aborts the task (injection suspected)"]
        b13["Routing<br/>ChainWorkflow asks the router (team spec: sequential or orchestrated) for the next receiver, reviewers for review edges<br/>edge gate when Gate != nil (agent_review: reviewer ≠ author, ≤ 3 rounds)<br/>max hops (5) and the chain budget abort runaway chains<br/>every decision is audited (handoff_routed, handoff_sanitized, handoff_rejected)"]
    end

    subgraph context["Agent context assembly (first step of a task)"]
        b15["System prompt<br/>role prompt + tool list<br/>+ incoming handoff (trusted or framed)"]
        b16["Semantic subgraph<br/>GET /v1/nodes with root and depth 1 → 2 (dedup)<br/>plain JSON nodes (no JSON-LD, no edges)"]
        b17["Knowledge hits<br/>top-5 search results<br/>(degrades to 'unavailable')"]:::planned
        b18["Context builder<br/>assembles and size-limits the prompt (30,000 bytes; overflow replaced by a truncation marker)<br/>a missing service never fails the task — the section is replaced by an 'unavailable' marker; no LLM call"]
        b19["ReAct loop<br/>LLM → tool calls (role allow-list + Tool Gateway) → results → … → final answer parsed into the next HandoffPackage"]
    end

    subgraph budgets["Budget and runaway protection (no LLM involved)"]
        b21["Step / task<br/>BudgetGuard: max_steps, max_cost_usd (TaskRun override or config defaults 60 steps / 3.0 USD); warn at 80% once; hard stop<br/>snapshot travels in StepInput; TaskRunWorkflow aggregates StepResult.Usage and audits budget_warning / budget_exceeded"]
        b22["Loop detector<br/>SHA-256(tool + compacted args), window of the 3 most recent calls<br/>repeat of any recent call → non-retryable ToolLoopDetected"]
        b23["Run<br/>RunWorkflow aggregates all TaskRuns and rework children (run_max_cost_usd, run_max_steps); ChainWorkflow keeps a chain-level accumulator<br/>abort and audit (chain_aborted, budget_exceeded)"]
        b24["Day<br/>BudgetDailyCheck activity sums llm_logical_calls.total_cost_usd for the workspace UTC day<br/>RunWorkflow checks before every child, ChainWorkflow once per chain; 80% warns once; 0 disables"]
        b25["Month / kill switch<br/>Month budget: planned (M3, #137), not implemented<br/>Kill switch: implemented (ADR-028 §5) — CancelWorkflow, fail-closed run_killed audit, expire approvals; RunWorkflow records cancelled + cleanup"]:::planned
    end

    classDef planned stroke-dasharray: 5 5
```

Reading the diagram: the handoff package is the contract between agents — required `goal`, `context_refs`, `acceptance_criteria` and `expected_output_schema`, optional `constraints`, `decisions_made` and `open_questions` (`handoff.schema.json`, `additionalProperties: false`). `metadata` is a runtime routing header stamped by the worker (`HandoffMetadata`), not part of the wire schema. Write-capable receivers sanitize the incoming package in a read-only phase framed as `<untrusted_data>` before the normal ReAct loop. Context assembly never calls the LLM: the context builder fetches the semantic subgraph (depth 1, then depth 2 without duplicates) and knowledge hits (top 5), renders them in priority order under a 30,000-byte budget, and replaces a failed section with an `unavailable` marker. Budgets are enforced without LLM involvement: `BudgetGuard` (step/task), run/chain accumulators and the daily check; month budgets are planned, the kill switch is implemented (ADR-028 §5).
