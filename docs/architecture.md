# Architecture

Ephemera turns a pull request into a running, isolated, expiring copy of an application. A Go control plane records what should exist, and a worker loop makes it so. Terraform is the provisioning engine behind that loop, not the product boundary.

- [System overview](#system-overview)
- [From request to running preview](#from-request-to-running-preview)
- [What each preview owns](#what-each-preview-owns)
- [Code map](#code-map)
- [Design decisions](#design-decisions)
- [Ways to run it](#ways-to-run-it)

## System overview

```mermaid
flowchart TB
    JENKINS["Jenkins pipeline"]
    UI["React dashboard"]

    subgraph CP["Go control plane"]
        API["REST API<br/>auth, CORS, metrics"]
        SVC["Lifecycle service<br/>policy, quotas, idempotency"]
        WORKER["Worker loop<br/>provision, destroy, TTL, recovery"]
    end

    REG[("Environment registry<br/>PostgreSQL or JSON file")]

    subgraph PROV["Provider"]
        SCHEMA["Schema wrapper<br/>optional"]
        TF["Terraform"]
        DEMO["Demo simulator"]
    end

    PDB[("Preview database<br/>one schema per preview")]
    AWS["AWS<br/>shared platform,<br/>one stack per preview"]

    JENKINS -->|"create, poll, delete"| API
    UI -->|"list, create, extend,<br/>retry, delete"| API
    API --> SVC
    SVC <-->|"desired state"| REG
    REG <-->|"claims, status"| WORKER
    WORKER --> SCHEMA
    SCHEMA -->|"CREATE / DROP SCHEMA"| PDB
    SCHEMA --> TF
    SCHEMA --> DEMO
    TF -->|"apply, destroy"| AWS
```

- **The API never provisions.** It validates a request, records the desired state and returns. A client can disconnect straight afterwards without losing the work.
- **The registry is the only link between the API and the worker.** They run in one process by default and can be split, because every claim is an atomic registry update.
- **One provider is active per process.** `PROVIDER` selects Terraform or the demo simulator. The schema wrapper is added around either one when `PREVIEW_DATABASE_URL` is set.

## From request to running preview

This is the path of a new commit with the Terraform provider. The demo provider reports the same stages without calling AWS.

```mermaid
sequenceDiagram
    autonumber
    participant J as Jenkins
    participant A as API and service
    participant R as Registry
    participant W as Worker
    participant P as Provider
    participant C as AWS

    J->>C: Push image to ECR
    J->>A: POST /api/v1/environments
    Note over A: Validate input and policy limits
    A->>R: Under a lock: check key and quota, pick ALB priority, insert
    A-->>J: 201 REQUESTED, or 200 with the existing environment

    W->>R: Claim (REQUESTED to PLANNING)
    W->>P: Provision
    Note over P: Create schema, terraform init,<br/>select workspace
    P->>R: PROVISIONING
    P->>C: terraform apply
    P->>R: HEALTH_CHECK
    loop Every 5 seconds until healthy or timed out
        P->>C: GET https://ID.PREVIEW_DOMAIN/healthz
    end
    P-->>W: Preview URL and resource ARNs
    W->>R: READY
    W->>R: Mark older previews of this pull request for destruction

    loop Until READY
        J->>A: GET /api/v1/environments/ID
    end
    Note over J: Smoke test, then comment<br/>the URL on the pull request
```

Destruction uses the same loop. A `DELETE`, an expired TTL or a newer commit only sets the desired state to `DESTROYED`. The worker then runs `terraform destroy`, deletes the workspace and drops the schema. [Lifecycle](lifecycle.md) covers every state, retry and recovery path.

## What each preview owns

Slow or expensive resources are shared. Each preview adds a small stack that is quick to create and destroy.

```mermaid
flowchart LR
    REVIEWER["Reviewer"]

    subgraph SHARED["Shared, applied once: terraform/platform"]
        DNS["Route 53<br/>*.preview domain"]
        ALB["ALB<br/>HTTPS listener"]
        ECR["ECR repository"]
        SECRET["Secrets Manager<br/>database password"]
        RDS[("RDS PostgreSQL")]
    end

    subgraph PREVIEW["Per preview: terraform/environment"]
        RULE["Listener rule<br/>host = ID.domain"]
        TG["Target group"]
        TASK["ECS Fargate service<br/>1 task, port 8080"]
        LOGS["CloudWatch log group<br/>7 days"]
    end

    REVIEWER --> DNS --> ALB --> RULE --> TG --> TASK
    ECR -.->|"image"| TASK
    SECRET -.->|"DB_PASSWORD"| TASK
    TASK -->|"DB_SCHEMA"| RDS
    TASK --> LOGS
```

| Scope | Resources | Managed by |
|---|---|---|
| Account, once | Versioned, encrypted S3 bucket for Terraform state | `terraform/bootstrap`, run by an operator |
| Platform, once | VPC, two public subnets, security groups, ALB, wildcard DNS, ECS cluster, ECR, RDS, IAM roles | `terraform/platform`, run by an operator |
| Per preview | Listener rule, target group, ECS service and task definition, log group | `terraform/live`, run by the worker; it wraps `terraform/environment` |
| Per preview | PostgreSQL schema | The schema wrapper in the worker, not Terraform |

Two limits to know before relying on this:

- **Schemas separate data by convention only.** Every task connects with the RDS master credentials, so one preview can read another's schema. See [Security](security.md).
- **The control plane is not deployed by this Terraform.** You choose where it runs. The RDS security group only admits preview tasks, so the control plane also needs its own network path to RDS before `PREVIEW_DATABASE_URL` can point there.

## Code map

Arrows are Go imports, taken from the source. `internal/environment` holds the shared model; every package shown imports it except the two binaries and `config`, so those arrows are left out.

```mermaid
flowchart TD
    CMDAPI["controller/cmd/api"]
    CMDWORKER["controller/cmd/worker"]
    HTTP["internal/httpapi"]
    APP["internal/app"]
    CONFIG["internal/config"]
    CPLANE["internal/controlplane"]
    POLICY["internal/policy"]
    PROVIDER["internal/provider"]
    STORE["internal/store"]

    CMDAPI --> HTTP
    CMDAPI --> APP
    CMDAPI --> CONFIG
    CMDWORKER --> APP
    CMDWORKER --> CONFIG
    HTTP --> CPLANE
    HTTP --> STORE
    APP --> CONFIG
    APP --> CPLANE
    APP --> POLICY
    APP --> PROVIDER
    APP --> STORE
    CPLANE --> POLICY
    CPLANE --> PROVIDER
    CPLANE --> STORE
```

| Path | Responsibility | Start reading at |
|---|---|---|
| `controller/cmd/api` | API binary, with the worker embedded unless `RUN_WORKER=false` | `main.go` |
| `controller/cmd/worker` | Standalone worker; requires `DATABASE_URL` | `main.go` |
| `internal/app` | Builds the store, provider and service from configuration | `Build` |
| `internal/config` | Environment variables and the optional YAML policy file | `Load`, `ValidateAPI` |
| `internal/httpapi` | Routes, bearer auth, CORS, error mapping, demo preview pages | `New` |
| `internal/controlplane` | Create, extend, retry, destroy, the worker loop and metrics | `Create`, `reconcile` |
| `internal/environment` | The environment record, its statuses and the allowed transitions | `CanTransition` |
| `internal/policy` | TTL, size and quota rules | `ValidateRequest`, `ValidateCapacity` |
| `internal/provider` | Terraform, demo simulator and schema wrapper | `Provider` |
| `internal/store` | PostgreSQL and JSON file registries behind one interface | `Store` |
| `dashboard/src` | React UI that polls the API every 5 seconds while visible | `App.tsx`, `useEnvironments.ts` |
| `jenkins/Jenkinsfile` | Reference pipeline: test, build, push, request, wait, smoke test, comment | |
| `examples/demo-service` | Sample application that the pipeline builds and previews | `main.go` |

## Design decisions

### Admission happens under one lock

Two webhooks can arrive together. PostgreSQL takes an advisory lock and the file store takes a mutex. Inside it the store checks the idempotency key, enforces the owner and repository quotas, assigns an unused ALB listener priority and inserts the record. Concurrent requests therefore cannot exceed a quota or share a priority.

### Work is claimed, then run in the background

Each pass of the worker loop expires old environments, marks abandoned operations `ORPHANED` and starts whatever is due, without waiting for it to finish. A claim is a status change under `SELECT ... FOR UPDATE`, so when several workers see the same environment only one gets it. One process runs at most `WORKER_CONCURRENCY` operations, and never two for the same environment.

### Terraform state is separate for each preview

Each environment has its own workspace in the S3 backend and its own `TF_DATA_DIR`, so destroying one cannot touch another's state. Terraform runs with an argument array, never through a shell, and environment IDs must match a strict pattern before they reach a path or a command.

### Providers are replaceable

`provider.Provider` has three methods: `Name`, `Provision` and `Destroy`. `Provision` reports its progress through a callback, which is also how a destroy request stops it between stages. A Kubernetes or Nomad provider would implement the same interface and leave the API, state machine and pipeline unchanged.

## Ways to run it

| | Local processes | Docker Compose | AWS |
|---|---|---|---|
| Registry | `data/environments.json` | PostgreSQL container | PostgreSQL through `DATABASE_URL` |
| Worker | Embedded in the API | Embedded in the API | Embedded, or standalone with `RUN_WORKER=false` on the API |
| Provider | `demo` | `demo` | `terraform` |
| Dashboard | Vite on port 5173 | nginx on port 3000 | Any static host that proxies `/api` |
| API key | Optional | Not set | Required; the API refuses to start without it |

With a standalone worker, two things work differently:

- New requests and `POST /api/v1/reconcile` wake only a worker inside the API process. A standalone worker notices them on its next `WORKER_INTERVAL` tick.
- `/metrics` counters belong to the process that serves them. A standalone worker serves no HTTP, so its provision and destroy counts are not exported. The environment gauges come from the registry and stay correct.
