# Ephemera

Ephemera gives every pull request its own running copy of an application, at its own URL, and removes it when the pull request moves on or its time runs out.

CI stays thin: it builds an image and asks the control plane for an environment. The control plane does the rest, including Terraform, health checks, retries, quotas and cleanup.

```mermaid
flowchart TB
    PR["Pull request"] --> CI["Jenkins"]
    CI -->|"1. push image"| ECR["Amazon ECR"]
    CI -->|"2. request environment"| CP["Go control plane"]
    UI["React dashboard"] --> CP
    CP <--> REG[("Registry")]
    CP -->|"3. terraform apply"| AWS["ECS service behind a shared ALB"]
    ECR -->|"image"| AWS
    AWS --> URL["https://ID.preview.example.com"]
```

See [Architecture](docs/architecture.md) for the full diagrams and a code map.

## Features

- **Idempotent requests.** A repeated webhook for the same repository, pull request and commit returns the existing environment.
- **Automatic cleanup.** Environments expire after a TTL. A newer commit on the same pull request replaces older previews once it is ready.
- **Recovery.** Failed operations retry with backoff, and work abandoned by a crashed worker is found and cleaned up.
- **Limits.** Policy covers TTL, CPU, memory, and the number of environments per owner and per repository.
- **Separate data.** Each preview can get its own PostgreSQL schema, dropped with the preview. Read the [known gap](docs/security.md#trust-boundaries) before storing sensitive data.
- **Safe local mode.** A demo provider simulates the whole lifecycle without an AWS account.
- **Operations.** React dashboard, Prometheus metrics at `/metrics` and JSON logs.

## Quick start

Both options use the demo provider, so neither needs AWS credentials. A new environment is ready in a few seconds, and its preview link opens a simulator page.

### Docker Compose

```bash
docker compose up --build
```

Open [http://localhost:3000](http://localhost:3000). Stop the stack with `docker compose down`; add `-v` only if you also want to delete the local database.

### Without Docker

You need Go 1.24 or later, and Node.js 20.19+ or 22.12+.

```bash
go run ./controller/cmd/api
```

In a second terminal:

```bash
cd dashboard
npm install
npm run dev
```

Open [http://localhost:5173](http://localhost:5173). Environments are stored in `data/environments.json`.

## API

```bash
curl -X POST http://localhost:8080/api/v1/environments \
  -H 'Content-Type: application/json' \
  -d '{
    "repository": "acme/billing-api",
    "branch": "feature/new-checkout",
    "commit_sha": "a81f2aa9b32c",
    "pull_request": 127,
    "owner": "bilal",
    "ttl": "6h"
  }'
```

| Method | Path | Purpose |
|---|---|---|
| `POST` | `/api/v1/environments` | Request a preview |
| `GET` | `/api/v1/environments` | List, filtered by `status`, `repository` or `owner` |
| `GET` | `/api/v1/environments/{id}` | Inspect state, events and resources |
| `DELETE` | `/api/v1/environments/{id}` | Schedule destruction |
| `POST` | `/api/v1/environments/{id}/extend` | Extend the TTL, up to the policy maximum |
| `POST` | `/api/v1/environments/{id}/retry` | Retry failed provisioning or cleanup |
| `POST` | `/api/v1/reconcile` | Wake the worker now |
| `GET` | `/healthz`, `/readyz`, `/metrics` | Liveness, readiness and metrics |

When `EPHEMERAL_API_KEY` is set, send it as `Authorization: Bearer <key>`. Only `/`, `/healthz`, `/readyz` and the demo preview pages work without it. The [OpenAPI document](docs/openapi.yaml) has every field and response.

## Configuration

Settings are environment variables. The ones you are most likely to change:

| Variable | Default | Meaning |
|---|---|---|
| `PROVIDER` | `demo` | `demo` or `terraform` |
| `EPHEMERAL_API_KEY` | empty | Bearer token for the API and metrics. Required with `PROVIDER=terraform` |
| `DATABASE_URL` | empty | PostgreSQL registry; a JSON file is used when empty |
| `PREVIEW_DATABASE_URL` | empty | PostgreSQL where preview schemas are created; none are created when empty |
| `PREVIEW_DOMAIN` | `preview.localhost` | Wildcard domain for preview URLs |
| `POLICY_FILE` | empty | YAML file that replaces the policy defaults below. The Docker image sets it to the bundled [policy](policies/environment-policy.yaml) |
| `DEFAULT_TTL`, `MAX_TTL` | `6h`, `24h` | Lifetime when none is requested, and the longest allowed |
| `DEFAULT_CPU`, `MAX_CPU` | `512`, `2048` | Fargate CPU units |
| `DEFAULT_MEMORY`, `MAX_MEMORY` | `1024`, `4096` | Memory in MiB |
| `DEFAULT_DATABASE_MODE` | `shared-schema` | `shared-schema` or `none` |
| `MAX_ENVIRONMENTS_PER_USER` | `3` | Active environments per owner |
| `MAX_ENVIRONMENTS_PER_REPO` | `10` | Active environments per repository |
| `RUN_WORKER` | `true` | Run the worker inside the API process |
| `WORKER_CONCURRENCY` | `4` | Operations one worker process runs at once |
| `MAX_PROVISION_ATTEMPTS` | `3` | Attempts before an environment stays `FAILED` |
| `OPERATION_TIMEOUT` | `20m` | Time limit for one provision or destroy attempt |
| `CORS_ALLOWED_ORIGINS` | empty | Comma-separated origins, needed only for a dashboard hosted on another origin |

Environment variables override the policy file. [.env.example](.env.example) lists every setting; nothing loads that file automatically, so export the values or pass them through your process manager.

## Deploying to AWS

1. Apply `terraform/bootstrap` to create the state bucket.
2. Copy `terraform/live/backend.hcl.example` to `terraform/live/backend.hcl` and set the bucket and region.
3. Apply `terraform/platform`, giving it an existing Route 53 zone and a wildcard ACM certificate.
4. Export the platform outputs as the `TF_VAR_*` values listed in [.env.example](.env.example).
5. Run the control plane somewhere with the Terraform CLI, AWS credentials and a PostgreSQL registry. The image built from `controller/Dockerfile` includes both binaries and Terraform; this repository does not deploy it for you. Allow it at least two minutes to stop, because it lets a running Terraform finish cleanly before it exits.
6. Set `PROVIDER=terraform`, `EPHEMERAL_API_KEY`, `DATABASE_URL`, `PREVIEW_DOMAIN` and `TERRAFORM_BACKEND_CONFIG=terraform/live/backend.hcl`.
7. To give previews their own schemas, set `PREVIEW_DATABASE_URL` and let the control plane reach RDS on port 5432. The platform security group admits only preview tasks by default.
8. Configure the parameters and credentials used by [jenkins/Jenkinsfile](jenkins/Jenkinsfile). It builds the demo service; point the image stage at your own Dockerfile.

The platform module favours low cost: tasks use public IPs in public subnets, which avoids a NAT gateway. For production, move them to private subnets with NAT or VPC endpoints. [Security](docs/security.md) lists the IAM roles to separate.

## Verification

```bash
go vet ./... && go test ./...
terraform fmt -check -recursive terraform
cd dashboard && npm run check && npm run build
```

`go test -race ./...` also works where a C compiler is available. The test that checks Terraform is interrupted rather than killed runs only on Linux and macOS, because Go cannot interrupt a child process on Windows.

## Documentation

| Document | Read it to |
|---|---|
| [Architecture](docs/architecture.md) | See how the parts fit together and where the code lives |
| [Lifecycle](docs/lifecycle.md) | Understand states, retries, expiry and replacement |
| [Failure modes](docs/failure-modes.md) | Find out what happens when something breaks |
| [Security](docs/security.md) | Review trust boundaries, roles and known gaps |
| [OpenAPI](docs/openapi.yaml) | Build a client |
