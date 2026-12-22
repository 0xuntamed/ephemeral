# Lifecycle and reconciliation

```mermaid
stateDiagram-v2
    [*] --> REQUESTED
    REQUESTED --> PLANNING
    PLANNING --> PROVISIONING
    PROVISIONING --> HEALTH_CHECK
    HEALTH_CHECK --> READY
    READY --> DESTROYING: API / TTL / newer commit
    REQUESTED --> DESTROYING: cancelled before start
    PLANNING --> FAILED
    PROVISIONING --> FAILED
    HEALTH_CHECK --> FAILED
    FAILED --> REQUESTED: automatic or manual retry
    FAILED --> DESTROYING: cleanup
    DESTROYING --> DESTROYED
    DESTROYING --> DESTROY_FAILED
    DESTROY_FAILED --> DESTROYING: retry with backoff
    PLANNING --> ORPHANED: operation timeout
    PROVISIONING --> ORPHANED: operation timeout
    HEALTH_CHECK --> ORPHANED: operation timeout
    DESTROYING --> ORPHANED: operation timeout
    ORPHANED --> DESTROYING
    DESTROYED --> [*]
```

The diagram shows the transitions the control plane makes. The model also defines `FAILED_CLEANED`, a terminal status that is treated like `DESTROYED` but that no code currently sets.

## Desired state

- `READY`: the pull request exists and its TTL is valid.
- `DESTROYED`: cleanup was requested through the API, the TTL expired, a newer commit replaced the preview, or an operation was orphaned.

Closing a pull request does not reach the control plane by itself. Something must run the Jenkins pipeline with `PR_ACTION=destroy`, or call `DELETE`; otherwise the TTL removes the preview.

The status describes current reality; desired state describes the target. Cleanup requests therefore remain recoverable even if the webhook sender or API client disappears immediately afterward.

## Idempotency

The default key is `lower(repository):pull_request:commit_sha`. A unique database constraint guarantees one environment for a webhook identity. A replay returns HTTP 200 with `Idempotency-Replayed: true`; the first request returns HTTP 201.

Once an environment is `DESTROYED` or `FAILED_CLEANED`, its key is released on the next request: the old record's key is renamed to `<key>#released:<id>`, an event records the release, and the request provisions a fresh environment (HTTP 201). This lets a CI re-run for the same commit recover after the TTL reaper removed its preview. An environment that is still being torn down keeps its key, because its cloud resources and listener priority still exist; the request returns it with `desired_state: DESTROYED`.

## TTL reaper

Every environment has `expires_at`. Each reconciliation pass marks expired active environments with desired state `DESTROYED`. A subsequent worker claim performs provider cleanup. This is independent of PR-close delivery.

## New commits on a pull request

Each commit gets its own environment. When it reaches `READY`, older environments for the same repository and pull request are scheduled for destruction with the event `Superseded by <id>`, so the previous preview keeps serving until its replacement is healthy. `READY` previews of the same pull request do not count against the owner or repository quota when a new commit is admitted; failed or in-progress ones do. A request with `"supersede_previous": false` leaves older previews running and counts them all toward quota; Jenkins sends it when the built commit is not the pull request head, so rebuilding an old commit cannot destroy the current preview.

## Worker scheduling

Each reconciliation pass starts operations in the background and returns, so a long Terraform run never delays TTL reaping or other environments. A process runs at most one operation per environment and at most `WORKER_CONCURRENCY` in total.

A destroy request on an environment that is still `PLANNING`, `PROVISIONING`, or `HEALTH_CHECK` does not start `terraform destroy` immediately. The provisioner stops at its next stage boundary (it is not killed, so Terraform state and locks stay consistent), the environment moves to `FAILED`, and the next pass destroys it from the same workspace.

## Crash recovery

Planning, provisioning, health-check, and destroy operations have an `updated_at` lease. If it is older than `OPERATION_TIMEOUT` plus the one minute Terraform gets to stop, reconciliation marks the environment `ORPHANED` and schedules cleanup. A failed provision returns to `REQUESTED` with exponential backoff until `MAX_PROVISION_ATTEMPTS` is reached, then stays `FAILED` until a manual retry (one further attempt) or cleanup; the intermediate failures are recorded as events and in `last_error`. Destroy failures use the same backoff, capped at 64 seconds, and are retried without a limit on attempts. Errors are truncated to 4,000 characters before persistence, and the latest 100 lifecycle events are retained.

## Database schema lifecycle

When `database_mode=shared-schema` and `PREVIEW_DATABASE_URL` is configured, the provider wrapper creates the validated schema before workload provisioning. If provisioning fails, it makes a bounded best-effort cleanup. Without `PREVIEW_DATABASE_URL` the schema name is still recorded and passed to the task as `DB_SCHEMA`, but no schema is created. Normal destruction removes the workload first and then drops the schema with `CASCADE`; a schema cleanup error moves the whole operation into the retryable cleanup path.
