# CItrust

CItrust takes its name from *citrus*. The goal is to build a CI system that everyone can trust.

This Go prototype batches expensive integration checks and verifies signed test results. Each pipeline controls when CI starts and when a verified version can be released.

## Run

Use Go 1.22 or later with IANA time zone data available. The project uses the standard library and runs without a Kubernetes cluster.

```sh
go run .
go test ./...
```

The demo uses a simulated clock, build results, and runner costs. The all-green example spends 26 simulated runner minutes on three changes, including six minutes of preflight work. Its per-PR baseline spends 60 runner minutes. The difference illustrates the cost model and is unrelated to the runtime of the Go program.

## Read the code

| File | What it shows |
| --- | --- |
| [DESIGN.md](DESIGN.md) | System design, trust boundaries, scheduling semantics, and production integration |
| [main.go](main.go) | All-green batching, failure isolation, cache reuse and policy changes, nightly release, and scheduled CI |
| [queue.go](queue.go) | Admission, ordered candidate construction, prefix diagnosis, compare-and-swap merge, and release |
| [scheduling.go](scheduling.go) | Count or age, immediate, and local-time CI triggers, plus an independent release window |
| [evidence.go](evidence.go) | Simulated runner controller, signed test results, verification, and positive-result cache |
| [ci_test.go](ci_test.go) | Checks for stale or altered evidence, failure recovery, daylight saving time, and stale merges |

Each pipeline's settings are defined in Go. Change the examples in [main.go](main.go) to try different policies.
