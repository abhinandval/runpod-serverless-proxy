# runpod-serverless-proxy

A team LLM gateway for RunPod Serverless, in the spirit of
[llama-swap](https://github.com/mostlygeek/llama-swap): one OpenAI- and
Anthropic-compatible API in front of many models and engines, where the units
being swapped are serverless endpoints instead of local processes.

The gateway is meant to:

- absorb cold starts, delays and failures so ordinary SDKs and tools keep working;
- route by model name across replicas and fallbacks;
- deploy and update the fleet from a declarative config, given only RunPod keys;
- give a team scoped keys, usage accounting and rate limits.

Starter engines: llama.cpp and Strata, each from our own image.

## Status

**The Phase 1 build order is done.** The unit agent, the llama.cpp and Strata
engine images, the gateway core with request records (SQLite) and the fleet
reconciler exist and have run on RunPod. llama.cpp units are ready to use; Strata
units have an open speed problem. What is left is in the design's
[open items](docs/design.md#open-items).

- [spike/README.md](spike/README.md): how to run the spike
- [docs/design.md](docs/design.md): Phase 1 design
- [docs/spike-findings.md](docs/spike-findings.md): what was measured, and the decisions that followed
- [CONTRIBUTING.md](CONTRIBUTING.md): setup, tasks, commit rules

## Quick start

```bash
mise trust && mise install
```

```bash
mise run test
```

## Deploying units

Copy `config.example.yaml` to `config.yaml`, describe the units, then:

```bash
mise run gateway -- fleet plan
```

shows what differs on RunPod and changes nothing.

```bash
mise run gateway -- fleet apply
```

shows it again, asks, and makes the changes. Endpoints of removed units are
deleted only with `--prune`. After a change,
workers can keep the old settings for some minutes; `-wait` waits until none has. The ids of the endpoints it created are in
`gateway.database`: keep that file. The gateway finds its endpoints there.

## Request history

With `gateway.database` set, every request leaves one row (model, unit, timings,
tokens, how it ended) and every unit state change another. Prompts and responses
are never stored. Times are Unix milliseconds; read them with any SQLite client,
also while the gateway runs:

```bash
sqlite3 -header -column gateway.db "
  SELECT model, status, count(*) AS requests, sum(input_tokens) AS input,
         sum(output_tokens) AS output, avg(first_byte_at - received_at) AS first_byte_ms
  FROM requests GROUP BY model, status"
```

## Layout

| Path | Purpose |
| --- | --- |
| `cmd/gateway` | The gateway: client API, model routing, cold-start bridge |
| `internal/gateway` | Request lifecycle, shared wake-up, keep-alives, response relay |
| `internal/fleet` | `gateway fleet`: compares the configured units with the RunPod account and changes it to match |
| `internal/record` | Request and unit history in SQLite, written off the request path |
| `internal/config` | YAML configuration with `${env.NAME}` substitution |
| `cmd/agent` | Entrypoint of every engine image: downloads the model, starts the engine, reports status, proxies requests |
| `internal/agent` | The agent's lifecycle, downloader and engine drivers |
| `images/` | Engine images (llama.cpp, Strata) |
| `cmd/probe` | Spike CLI: creates test endpoints, runs probes, records JSONL |
| `internal/runpod/manage` | RunPod REST v2 management client (endpoints, tags, releases, catalog) |
| `internal/runpod/infer` | Request-side client (queue API, `/openai/v1`, load balancer) with timing |
| `spike/` | Spike instructions; results and local state are git-ignored |
| `docs/` | Findings and design notes |
