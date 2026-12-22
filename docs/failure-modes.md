# Failure modes

| Failure | Detection | Recovery |
|---|---|---|
| Duplicate webhook | Unique idempotency key | Return existing environment |
| CI re-run after the preview was destroyed | Key matches a `DESTROYED`/`FAILED_CLEANED` record | Release the old key and provision a fresh environment |
| CI re-run while the preview is being torn down | Returned environment has `desired_state: DESTROYED` | Jenkins fails fast; re-run once cleanup finishes |
| API started with `PROVIDER=terraform` and no `EPHEMERAL_API_KEY` | Startup validation | API refuses to start instead of serving unauthenticated provisioning |
| CI dies after create | Durable desired state | Worker continues independently |
| Terraform apply fails | Provider error | Retry with backoff up to `MAX_PROVISION_ATTEMPTS`, then mark `FAILED`, preserve diagnostics, allow retry/cleanup |
| Partial AWS resources | Terraform workspace state | Destroy from the same workspace |
| Preview never becomes healthy | Health polling hits operation deadline | Counts as a failed attempt: retried like any other, then `FAILED` for an operator to inspect |
| PR-close webhook is missed | `expires_at` scan | TTL reaper schedules destroy |
| Worker dies mid-operation | Stale `updated_at` lease | Mark `ORPHANED`, reconcile toward destroyed |
| Terraform destroy fails | Provider error | `DESTROY_FAILED` with bounded retry backoff |
| Database schema cleanup fails | SQL error | Treat destroy as failed and retry the complete cleanup |
| Two workers see the same job | Atomic row lock and status check | Only one status claim succeeds |
| Two environments hash to the same ALB priority | Admission checks every live priority under a lock | Assign the next free priority |
| State lock contention | S3 native lockfile | Terraform fails without touching state; the operation is retried with backoff |
| `OPERATION_TIMEOUT` expires, or the control plane is stopped, while Terraform runs | The operation is cancelled | Terraform is interrupted and gets one minute to save its state and release the lock; the control plane waits for it before exiting |
| Terraform is killed outright (host failure, a container stop timeout that is too short, or any cancellation on Windows) | Later runs fail to acquire the state lock | Confirm nothing is running, then run `terraform force-unlock` in that workspace with the lock ID from `last_error`. The next retry or cleanup can then proceed |
| Registry unavailable | `/readyz` fails | Load balancer removes the API instance; state remains durable |

## Deliberate V1 trade-offs

- The worker scans the registry instead of using SQS/Redis. PostgreSQL row locking provides correctness at this scale; a durable queue is a straightforward V2 optimization.
- The reference VPC avoids NAT gateway cost by using public task IPs with security-group ingress restricted to the ALB. Production can use private subnets and VPC endpoints.
- The local file store is single-process only. The standalone worker refuses to start without PostgreSQL.
