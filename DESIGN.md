# CItrust design

CItrust batches costly integration checks across several reviewed changes. It runs a smaller, platform-controlled preflight on each candidate revision, runs the full suite on the combined source snapshot, and advances the target ref only to a verified snapshot. A pipeline owner controls CI timing and release timing independently.

## Goals

- Reduce total runner time per merged change while keeping queue latency measurable.
- Give owners actionable failure reports and let independent changes continue after a failure.
- Reuse evidence only for the exact inputs and checks it covers.
- Support both frequent releases and services with a local-time release window.

## Execution flow

```mermaid
flowchart LR
    A[Reviewed change] --> P[Trusted preflight Job]
    P --> S[Result signer]
    S --> E[(Evidence store)]
    E --> Q[CI admission and merge queue]
    Q --> C[Build ordered merge candidate]
    C --> I[Full build and integration suite]
    I --> S
    S --> D{Verified integration outcome}
    D -->|Pass| M[Advance target ref]
    D -->|Fail| F[Probe prefixes and isolate change]
    F --> C
    M --> R[Release policy and verified artifact]
```

A production change record also carries its owners, review status, target ref, and explicit dependencies. Admission verifies preflight for the submitted head. A head update withdraws the older queued revision. The demo models review as an input assumption and rechecks proof freshness and policy when it selects a batch.

The scheduler freezes the target base and ordered list of eligible revisions when it starts a batch. A VCS adapter creates a synthetic merge commit and records its ID as the integration subject. The integration job builds that checkout and runs the required suite, including end-to-end tests. A valid pass permits the target ref to advance only if it still points to the tested base. When the ref moves, the scheduler must create and test a new candidate. Merge conflicts are diagnosed during candidate construction in production.

The fixture tracks the merged snapshot as an ordered list of change heads. It derives a stable candidate ID from the base and ordered change identities. A mutex and compare-and-swap model the final ref update.

## Pipeline policy

| CI trigger | Rule |
| --- | --- |
| Count or age, default | Start when 10 eligible changes are waiting or the oldest eligible change has waited 20 minutes. Both thresholds are configurable. |
| Immediate | Start as soon as an eligible change and a runner slot are available. Changes arriving during a run can share the next batch. |
| Scheduled | Start one batch per local calendar date while the configured CI window is open and eligible work exists. |

The owner also sets a maximum batch size. A deployed configuration API should validate positive limits, require the count threshold to fit the batch limit, and validate the IANA time zone and window bounds. Dependency-blocked changes, parked revisions, and changes with stale preflight evidence do not satisfy a trigger. The prototype processes one batch at a time per pipeline. A production scheduler applies cluster-wide capacity limits and grants each pipeline a bounded share of available slots.

Scheduled windows use local wall-clock minutes, with an inclusive start and exclusive end on the same local date. A fall-back hour can contain two opportunities for the same date, so a durable claim keyed by pipeline and local date deduplicates them. A window wholly inside a skipped hour, or missed during downtime, produces no run and leaves the changes queued. The in-memory demo assumes ordered ticks and loses its daily records on restart.

Release policy can allow each verified tip to publish, or permit one successful release per pipeline and local date within a separate window. For example, a service can run CI throughout the day and publish its latest admissible artifact from 00:00 to 01:00 in `America/Los_Angeles`. If no candidate is eligible while the window is open, the release waits. When evidence is due to expire before the next window, a production scheduler can revalidate the same snapshot ahead of that window. The production adapter deploys the artifact digest bound to the exact passed run and persists a release claim. The demo simulates release with the verified snapshot ID. It includes no artifact upload or deployment.

## Failure diagnosis

1. Verify the base is green under the same integration policy. Reuse proof if available, or run the suite on the base. A failing or inconclusive base stops attribution.
2. Search the ordered prefixes between the passing base and the failed full candidate. Evaluate each probe as a complete merge candidate on the same base. Binary search bounds the number of probes when it can repeatedly choose a passing or failing half.
3. Run the failing side of the resulting adjacent boundary again. If the failure disappears or infrastructure retries are exhausted, stop without assigning blame.
4. Merge the verified passing prefix if it is non-empty. Park the revision at the boundary and notify its owner with the candidate IDs, relevant dependency information, and test logs. A fresh revision can be admitted again.
5. Test the remaining independent changes on the new base. Keep explicit dependents queued until their requirement is available. This recovery is part of the existing CI run and can continue after a scheduled window closes.

A deterministic, monotone pass-to-fail sequence makes the boundary the first failing prefix. A later fix, cross-change interaction, or flaky test can violate that assumption. The reported evidence identifies a passing prefix followed by a reproduced failing prefix. It cannot establish that the isolated change fails on its own. The fixture models a single pass/fail outcome per execution. A production diagnosis can compare failure signatures and fall back to a targeted probe or operator triage when different failures are mixed together.

Only a ref tip that passed the full suite is published by the batch merge. A passing final tip alone provides no independent evidence for each intermediate revision. A repository that requires such evidence for every mainline commit must enforce a stricter gate or publish the batch as one commit.

## Kubernetes runner and evidence

The production control plane assigns Jobs to a managed runner pool. A trusted controller creates the Job from a versioned check policy, pins the input source and runner image, observes the Job and its required test steps, and supplies measured metadata to the signing service. Build and test code runs in isolated workloads with narrow permissions. Preflight and integration can use different runner pools and environments.

The controller can authenticate using an automatically rotated, audience-bound Kubernetes ServiceAccount token. Kubernetes authenticates the controller's workload identity. The signing service issues the separate test attestation after validating the run against the controller's record. PR-controlled code must not have access to signing credentials or be able to declare its own outcome. Keep the signer in the trusted control plane, and use sandboxed execution where the runner handles untrusted code. [Kubernetes Service Accounts](https://kubernetes.io/docs/concepts/security/service-accounts/) · [Kubernetes multi-tenancy](https://kubernetes.io/docs/concepts/security/multi-tenancy/) · [SLSA build requirements](https://slsa.dev/spec/v1.2/build-requirements)

The signing endpoint accepts a run ID and builds the attestation from trusted records. Its production control flow would look like this:

```text
identity = review_service_account_token(token, audience = "ci-signer")
require authorized_controller(identity)
run = controller_store.load_completed(run_id)
require run.controller_identity == identity
require valid_execution_trace(run.observed_steps, run.pinned_policy, run.outcome)
return proof_store.put_if_absent(run.id, signer.sign(run.statement()))
```

The signed statement identifies the pipeline, repository, stage, immutable source subject, policy revision, runner image, environment, outcome, run ID, and completion time. Production statements also bind the resulting artifact digest where applicable. CI validates the signature with locally trusted public keys, matches the full input to the expected request, applies key revocation, and checks freshness against the current policy. Key rotation preserves old public keys for the proof validity period unless a key is revoked.

The default retention is 60 days. Retention controls storage lifetime. Freshness controls whether a stored result can satisfy a gate. The demo uses seven days for preflight and 24 hours for integration, even when the signed evidence is retained longer. A policy update creates a distinct cache key immediately. Preflight applies to the exact submitted revision and its checks. If a real preflight reads the target branch, resolved dependencies, or another mutable input, its request must include a pinned identity for that input. Integration evidence applies only to its exact merged snapshot and environment. Externally mutable E2E environments may require explicitly shorter freshness or a fresh run each time.

Use durable metadata and object storage for proofs, logs, and artifacts. Cache passing results for reuse and keep failed run records for diagnosis. An inconclusive run cannot authorize admission, merge, or release. The demo keeps reusable proofs in a process-local map and lazily expires entries on lookup. It uses an ephemeral Ed25519 key through the Go standard library. The fixture controller and signer share one process for readability.

## Retry and concurrency boundaries

Kubernetes Jobs can run the same work more than once. A production controller should associate completions with a stable run ID and apply repeated completion events idempotently. A durable execution claim on the full request key lets simultaneous requests share an in-flight run. Track both the active batch and its frozen revisions so cancellation, retry, or a late completion cannot promote an obsolete candidate. Use a bounded retry policy for infrastructure errors. [Kubernetes Jobs](https://kubernetes.io/docs/concepts/workloads/controllers/job/)

Reconcile queue state against target ref changes after restarts. Persist promotion and release intent, and use stable idempotency keys with external systems so a crash during publication can be reconciled. Use a pipeline and local-date release record for nightly limits. The demo serializes callbacks, performs one immediate retry for an inconclusive probe, and logs owner notification and release events. It has no persistent scheduler, provider API, network service, or real Kubernetes control plane.

## Cost model

For N ready changes, a batch limit B, and full-suite cost T, an all-green run uses about ceil(N/B) full suites plus the preflight work. The corresponding per-PR baseline uses N full suites. One failed batch can add up to ceil(log2(B)) prefix probes, plus any baseline run, failure confirmation, infrastructure retries, and checks of recomposed candidates. Multiple failures increase this cost. Runner minutes sum the work across all pools. Wall-clock merge latency also includes time spent waiting to form a batch or obtain runner capacity.

The fixture charges two runner minutes per preflight and twenty per full integration run. Three passing changes use twenty-six runner minutes with batching and sixty in the per-PR baseline. Use production measurements to compare runner minutes per merged change, P95 time from admission to merge, cache hit rate, and extra runs per failed batch. Count preflight, infrastructure retries, and recovery work in the comparison.

## Why Go

Go keeps the demo small and leaves a direct path to Kubernetes client libraries and controller tooling. The standard library covers time zones, signing, synchronization, and tests, so readers can run the prototype with a stock toolchain. Rust is also viable when the organization already builds its platform tooling in Rust.
