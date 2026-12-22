# 05 — Deployment View: Docker Compose (C4 Deployment)

**ai-sdlc-factory — Deployment view: Docker Compose networks, profiles and sandbox isolation**

Source: `C4-4-deployment.drawio`, verified against `deploy/compose/*` and code (#217). Ports as in the compose file; production target is Kubernetes + Helm (planned). Dashed border = stub / planned / optional profile.

```mermaid
flowchart TB
    subgraph host["Docker host — Compose project"]
        subgraph def["Network: default (bridge)"]
            web["web :3000<br/>nginx + React SPA"]
            api["api :8000<br/>Platform API"]
            worker["worker<br/>Temporal worker"]
            temporal["temporal :7233<br/>auto-setup 1.26 (Postgres)"]
            semantic["semantic :8010<br/>property graph"]
            sidx["semantic-indexer<br/>planned (stub)"]
            knowledge["knowledge<br/>planned (stub; :8000 default, worker :8020)"]
            diagram["diagram<br/>planned (stub)"]
            llmgw["gateway-llm :8040<br/>LLM Gateway"]
            toolgw["tool-gateway :8030<br/>MCP Tool Gateway"]
            opa["opa :8181<br/>opa 0.70 policy engine"]
            vault["vault :8200<br/>vault 1.18 secrets"]
            postgres[("postgres :5432<br/>PostgreSQL 18 + pgvector")]
            redis[("redis :6379<br/>redis 7-alpine, 127.0.0.1")]
            nats["nats :4222<br/>nats 2.10 JetStream"]
            silo["silo :9000<br/>S3 + silo-init"]
            otel["otel-collector<br/>OTLP :4317"]
            jaeger["jaeger :16686<br/>traces UI"]
            langfuse["langfuse (+worker)<br/>local-full: own ClickHouse, Postgres, Redis"]
            prometheus["prometheus<br/>local-full override"]
            grafana["grafana<br/>local-full override"]
            depends["depends_on (healthcheck-gated)<br/>worker → temporal, postgres, nats, gateway-llm, tool-gateway, semantic, knowledge<br/>api → postgres, otel-collector<br/>tool-gateway → postgres, vault, opa, sandbox-manager<br/>sandbox-manager → docker-socket-proxy, postgres, sandbox-base-image<br/>knowledge → postgres, silo, silo-init"]
        end

        subgraph sctl["Network: sandbox-control"]
            sbxm["sandbox-manager :8060<br/>attached to default + sandbox-control<br/>only service allowed near the Docker API"]
            dsp["docker-socket-proxy<br/>CONTAINERS, POST, EXEC, VERSION allowed<br/>IMAGES / VOLUMES / NETWORKS / BUILD / SYSTEM = 0"]
            sock["Host /var/run/docker.sock<br/>mounted read-only into the proxy only"]
            ws["Workspace volume<br/>bind mount of per-task workspace paths"]
        end

        subgraph snet["Network: sandbox-net (internal, no direct internet)"]
            sbx["Sandbox containers<br/>gVisor runsc (runc in local-dev) · user 1000:1000 · read-only rootfs<br/>512 MB · 0.5 CPU · pids limit · no secrets"]
            egress["egress-proxy :3128<br/>Squid · attached to default + sandbox-net<br/>allowlist of hosts, access log"]
        end

        profiles["Deployment profiles<br/>local-dev: core services + OTel Collector + Jaeger, memory limits sized for 16 GB RAM; sandbox runtime defaults to runc (runsc elsewhere).<br/>local-full: local-dev + Langfuse (with ClickHouse, Postgres, Redis), Prometheus, Grafana.<br/>prod (planned): Kubernetes + Helm, HA Temporal / Postgres / Redis, gVisor mandatory, SSO.<br/>Local models: Ollama is reached through the LLM Gateway provider adapter (model profile local-private); it is not part of the compose files."]
    end

    internet["Internet (allowlisted hosts)<br/>git hosts, package registries"]

    sbxm -->|"Docker API subset"| dsp
    dsp -->|"ro mount"| sock
    sbxm -.->|"mount path"| ws
    dsp -.->|"create / exec"| sbx
    sbx -->|"HTTP(S) via proxy"| egress
    egress -->|"allowlist only"| internet
    toolgw -.->|"sandbox.exec"| sbxm

    classDef planned stroke-dasharray: 5 5
    class sidx,knowledge,diagram,langfuse,prometheus,grafana planned
```

Profiles are compose override files on top of `docker-compose.yml`.
