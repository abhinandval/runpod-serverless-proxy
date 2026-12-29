# Phase 1 design

Status: **draft for review.** Based on the measurements in
[spike-findings.md](spike-findings.md). Built so far: the agent, the engine
images, the gateway core, the `requests` and `unit_events` records and the fleet
reconciler. Not yet: `cost_samples`.

## Goal

A gateway that OpenAI- and Anthropic-style clients (including Claude Code) can
point at, serving one model per serverless unit, where:

- a cold start looks to the client like a wait, never an error;
- units are deployed from a config file by the gateway itself;
- every request, unit event and cost is recorded for later display.

Out of scope for Phase 1: several units per model, failover, per-user keys and
quotas, a UI, vLLM, queue endpoints, any broker (Valkey), more than one gateway
instance.

## Decisions carried into this design

| Topic | Decision |
| --- | --- |
| Engines | llama.cpp and Strata |
| Endpoint type | RunPod load balancer |
| Images | our own, public on GitHub Container Registry |
| Model weights | downloaded at start by the agent, the same way for every engine; no network volume |
| Persistence | SQLite, written asynchronously; live state in memory |
| Timeouts | per unit, with per-engine baselines |
| Name | `runpod-serverless-proxy` for now |

## Components

```
client ──> gateway ──> RunPod load balancer ──> agent ──> engine
              │                                   (one container per worker)
              ├── SQLite (history, cost, fleet state)
              └── RunPod management API (deploy, workers, billing)
```

- **Gateway** (`cmd/gateway`): one Go binary. Serves the client API, tracks
  units and requests, runs the fleet reconciler, writes the records.
- **Agent** (`cmd/agent`): one small static Go binary copied into every engine
  image. The only thing the gateway talks to inside a unit.
- **Engine images** (`images/llamacpp`, `images/strata`): upstream image plus
  the agent as entrypoint.

## The unit contract (agent)

The agent listens on the public port and runs the engine on a private port.

| Route | Behaviour |
| --- | --- |
| `GET /ping` | 200 as soon as the agent is up. RunPod polls this; answering early lets the gateway reach the agent during a cold start. |
| `GET /agent/status` | JSON: `phase` (`starting`, `downloading`, `verifying`, `preparing`, `loading`, `ready`, `failed`), progress where known, engine model name, in-flight requests, last error, worker id. |
| anything else | If `ready`: proxied to the engine, streaming, with engine-specific auth injected. Otherwise `503` with the status body, so a request that races a cold start fails fast and identifiably. |

Agent duties:

- download the model itself (see "Model download") and place the files where
  the engine expects them, then start the engine pointing at them;
- derive the later phases from the engine (log lines for Strata, `/health` for
  llama.cpp);
- exit non-zero if the engine exits or exceeds the unit's cold-start timeout, so a
  broken unit stops billing instead of running forever;
- never see the client's credentials: RunPod authenticates the caller, the agent
  holds the engine's own key if it needs one.

### Model download

The agent downloads model files from Hugging Face before starting the engine,
instead of each engine using its own downloader.

- One strategy and one progress format for every engine: `downloading` is its
  own phase with exact bytes done and total, timed and recorded separately from
  engine loading.
- An optional Hugging Face token (`fleet.hf_token`, passed to the unit as a
  RunPod secret, never as a plain environment variable) allows gated and
  private repositories and higher rate limits.
- Files land in a fixed layout on the container disk (`/models/<repo>/<file>`),
  and the engine is started with a local path: `-m` for llama.cpp, `MODEL_PATH`
  for Strata.
- The source is a setting, so a mirror or our own bucket can replace
  Hugging Face later without touching the engines.

A unit can need more than the main model. Each file has a role, and the agent
places it where the engine looks:

| Role | What it is | llama.cpp | Strata |
| --- | --- | --- | --- |
| `model` | main weights, one file or several shards | `-m <path>` | folder passed as `MODEL_PATH` (`/models/<repo>/`) |
| `projector` | vision projector (mmproj) | `--mmproj <path>` | `/data/Strata-data/models/mmproj-Qwen3.8-Flash-Next-BF16.gguf`, with `VISION=on` |
| `draft` | MTP head or draft model for speculative decoding | `--spec-draft-model <path>`; llama.cpp detects the type | `/data/Strata-data/mtp/` (see below) |

For llama.cpp all three are ordinary Hugging Face files, so `hf download` and a
flag cover every case. Its `-hf` auto-download is not used.

**Speculative decoding is on by default in every engine.** Strata uses the draft
layer in its image. For llama.cpp the agent checks the model's GGUF header for a
built-in MTP head and, if there is one, passes `--spec-type draft-mtp`; asking
for it on a model without a head would stop the model loading. A `draft` file is
needed only for a model without a head. `AGENT_SPEC_TYPE` picks another type, or
`none` to turn it off, for example when GPU memory is tight.

Strata, from reading its `setup.py` and `docker/entrypoint.sh` at v0.2.7:

- **Main model:** the agent downloads the shards and passes their folder as
  `MODEL_PATH`. That removes Strata's own download and, for the GSQ-RCO files,
  its SHA-256 pass (measured: 8 s of checking instead of about 2.5 min). The
  Unsloth files Strata pins by hash are still hashed when given this way,
  unless a `<shard>.done` mark with the pinned hash sits next to the file.
- **Projector (picture reader):** a 0.9 GB file in
  `ISTA-DASLab/Qwen3.8-Flash-Next-GSQ-RCO-GGUF`, the same for every Qwen size.
  Strata fetched it at every start, so it is **baked into our image**
  (`/opt/strata-vision`). The agent links it into the data folder's `models/`
  with the `.done` mark without which setup downloads it again. A unit can still
  name a `projector` of its own.
- **Pictures are read on the CPU** (`VISION=cpu`, set by `fleet` for Qwen). By
  itself Strata uses the GPU from 24 GB up and keeps about 1.4 GB of its memory
  for that. The price is time: Strata's docs say about 3 s for 300 tokens on 8
  cores, more in proportion. `engine_args: {vision: gpu}` switches back. On the
  CPU Strata would also cut a picture to 300 tokens; our image keeps the GPU's
  limit of 1024, or `vision_tokens`. For llama.cpp the same choice is
  `engine_args: {mmproj_offload: false}`, not measured. Measured once for
  Strata: 12 to 14 s for a new 1024-token picture, and text was much slower than
  before, for a cause not settled (see Open items).
- **Settings:** Strata is configured through environment variables (`MODEL`,
  `FAMILY`, `CONTEXT`, `PARALLEL`, `VISION` ...). The unit sets them directly;
  the agent only adds `PORT`, `MODEL_PATH` and `API_KEY`.
- **API key:** Strata does not serve without a key of its own. The agent makes
  a random one at every start and puts it on each proxied request, so callers
  only ever hold the RunPod key.
- **Draft layer:** not a file on Hugging Face. Strata reads 31 `mtp.*` tensors
  (about 5 GB) out of the 360 GB `Qwen/Qwen3.8-Flash-Next` checkpoint with range
  requests, then packs them with its own tools into `mtp/mtp-q2_0.gguf` and
  `mtp/rt/experts.bin`. Setup skips the whole step when `mtp/rt/experts.bin`
  exists. This step was 4.5 to 6 minutes of the cold start, and `hf download`
  cannot replace it. It is the same for every model in the family, so the
  prepared `mtp/` folder is **baked into our Strata image**
  (`/opt/strata-draft/mtp`): the image build runs Strata's own fetch, verify
  and pack tools once, and the agent links the result to
  `/data/Strata-data/mtp` before starting Strata. The layer is versioned
  with the image, which pins a Strata version.
- **Licence of the baked layer:** the tensors are a derivative of
  `Qwen/Qwen3.8-Flash-Next`, released under the Qwen Community License 1.0. It
  allows redistribution provided its notice travels with every copy, so the
  notice is stored next to the layer (`LICENSE.qwen`). The same licence asks
  anyone running a commercial model-as-a-service or AI work-assistant business
  on the model to get a separate licence from Qwen; internal team use is
  exempt. That applies to whoever runs the model, with or without our image.

**Downloader: the Hugging Face CLI** (`hf download` with
`HF_XET_HIGH_PERFORMANCE=1`), run by the agent as a child process. Measured on a
worker it took about 15 s for 17.7 GB, against 32 to 40 s for `aria2c` and 72 to
111 s for one `curl` stream, with or without a token. Every engine image
therefore carries Python and `huggingface_hub`; the agent reads progress from
the size of the files on disk against the sizes the Hub API reports, rather than
parsing the CLI's output.

**Verified on RunPod (2026-11-19, RTX A5000, our llama.cpp image):** RunPod
routes to the agent as soon as `/ping` answers, so `/agent/status` was readable
through the load balancer while the model was still downloading, and polling it
kept the worker up. First status answer came 40 s after the first request
(worker allocation and container start); the agent itself needed 25.7 s to
download 17.7 GB and 12.5 s to load, and reported `ready` 65 s after the first
request. Requests then streamed through the agent in both API formats.

## Config

```yaml
gateway:
  listen: ":8080"
  api_keys: ["${env.GATEWAY_KEY}"]        # static keys in Phase 1
  database: "/data/gateway.db"

fleet:
  provider: runpod
  management_key: ${env.RUNPOD_MANAGEMENT_KEY}
  inference_key:  ${env.RUNPOD_INFERENCE_KEY}  # optional; empty: management_key is used
  hf_token: ${env.HF_TOKEN}                # optional; gated or private models
  name_prefix: "rsp-"                      # ownership: prefix + stored ids (tags are optional)

units:
  qwen27-a5000:
    engine: llama.cpp                      # llama.cpp | strata
    engine_version: sha-46d8def            # tag of our image for that engine; "latest" is refused
    model:
      source: huggingface
      repo: unsloth/Qwen3.8-27B-GGUF
      files: ["Qwen3.8-27B-UD-Q4_K_XL.gguf"]
      cached: false                          # true: RunPod keeps the whole repo on its hosts (cached-models.md)
      projector: {file: "mmproj-F16.gguf"}   # optional; repo defaults to the model's
      draft: {repo: <org/repo>, file: "<mtp head>.gguf", spec_type: draft-mtp}   # optional; not needed when the model has an MTP head. {spec_type: none} turns it off
    engine_args: {ctx_size: 16384, parallel: 2}
    spec:
      gpu: {pools: [AMPERE_24], exclude_types: ["NVIDIA L4"], count: 1}
      disk_gb: 40
      flashboot: on
    scaling: {min_workers: 0, max_workers: 1, concurrency_per_worker: 2}
    timeouts: {cold_start: 5m, idle: 60s, request: 5m}   # optional; engine baselines apply

  strata-a5000:
    engine: strata
    engine_version: sha-46d8def
    model: {family: qwen, size: IQ2_XS}     # repo and files follow from these for qwen
    engine_args: {context: 32768}
    spec:
      gpu: {pools: [AMPERE_24], exclude_types: ["NVIDIA L4"], count: 1, min_cuda: "13.0"}
      disk_gb: 200
      flashboot: off
    scaling: {min_workers: 0, max_workers: 1, concurrency_per_worker: 4}

models:
  qwen-27b:
    unit: qwen27-a5000
    aliases: [gpt-4o-mini]
  qwen-flash:
    unit: strata-a5000
    aliases: [claude-sonnet, claude-haiku]
```

`engine_args` are the engine's own settings. For llama.cpp they are
`llama-server` flags by long name with underscores (`ctx_size: 16384` becomes
`--ctx-size 16384`, `mmap: false` becomes `--no-mmap`), and all layers go to the
GPU unless `n_gpu_layers` says otherwise. For Strata they are its environment
variables in lower case. Unset fields default to one GPU, FlashBoot off, 0 to 1
workers and one request per worker; Strata gets `min_cuda: "13.0"`.

Timeout baselines when a unit sets none:

| Setting | Meaning | llama.cpp | Strata |
| --- | --- | --- | --- |
| `cold_start` | longest a request waits for the unit to become ready | 5 min | 20 min |
| `idle` | how long a worker stays up without traffic | 60 s | 15 min |
| `request` | longest one request may run once the unit is ready | 10 min | 10 min |

RunPod documents a cap of 5.5 minutes per load-balancer request, but a streamed
answer ran for 12 minutes until our own `request` limit ended it. Not measured:
longer ones, and long answers without streaming, which send no bytes meanwhile.

## Request lifecycle

Every request gets a gateway id (`X-Request-Id` on the response) and moves
through one state machine, independent of endpoint type:

```
received -> waking -> waiting_for_unit -> streaming -> completed
                                      \-> failed | cancelled | timed_out
```

1. Authenticate with a gateway key; resolve `model` (or alias) to a unit.
2. If the unit is `ready`, forward at once.
3. Otherwise mark it `waking` and poll `/agent/status` through the load
   balancer (the first poll wakes a worker). Requests for the same unit share
   one wake-up.
4. While waiting, for the unit or for the engine's first byte:
   - **streaming request:** hold the status back for 5 s, so an error that comes
     quickly keeps its real HTTP status; then reply `200` and send a keep-alive
     every 10 s (`: keep-alive` for OpenAI, a `ping` event for Anthropic);
   - **non-streaming request:** hold the connection silently.
5. When the agent reports `ready`, forward the request with `model` rewritten to
   the engine's name, and relay the response unbuffered.
6. If `cold_start` expires or the agent reports `failed`:
   - non-streaming: `503` with `Retry-After` and the request id;
   - streaming, once the 200 is sent: an error event in the stream's own format.
7. If the unit's response breaks off or reaches the `request` limit, a stream
   ends with an error event; a non-streaming connection is dropped, so the
   client cannot mistake a partial body for a complete one.
8. A client disconnect cancels the upstream request.

Retries happen only before the first upstream byte reaches the client, and never
after the `request` limit: the engine has already spent that time, so the client
gets a `504` (or an error event once the stream has started).

### Engine quirks

The gateway passes requests through unchanged, with small per-engine fixes
where an engine's API layer and a real client disagree. So far there is one:
for llama.cpp units, Anthropic messages with role `system` in the middle of a
conversation (Claude Code sends these) become user messages wrapped in
`<system-reminder>` tags, because the model's chat template rejects them
otherwise. They stay in place, not hoisted into `system`, to keep the prompt
cache valid.

## Live state and records

- **Live state is in memory:** units (state, phase, workers, in-flight count)
  and in-flight requests. The request path reads and writes only this.
- **SQLite is the durable record**, written off the request path: events go
  into a buffered channel and a single writer flushes them in batches (about
  once a second, and on shutdown). A request never waits on the database.
- **Exception:** fleet state (endpoint ids) is written synchronously when an
  endpoint is created or deleted. It is rare, not on the request path, and
  losing it would orphan a billable endpoint.
- On start the gateway rebuilds unit state from the RunPod API and the agents,
  so a crash loses at most the last second of history, never fleet state.

Tables:

| Table | Holds |
| --- | --- |
| `requests` | id, key label, model, unit, worker id, format, streaming, cold start or not, lifecycle timestamps, input/cached/output tokens, HTTP status, how it ended, error |
| `unit_events` | unit, worker id, from/to state or phase, timestamp (gives cold-start history) |
| `cost_samples` | unit, period, worker-seconds, price per hour, estimated cost, billed cost once RunPod reports it |
| `fleet` | unit, endpoint name and id, applied spec hash, image, version, timestamps |
| `fleet_secrets` | name, RunPod id and value fingerprint of account secrets we created |

A request is written once, when it ends (`completed`, `failed`, `cancelled` or
`timed_out`); requests without a valid key are not recorded. The key label is a
short hash of the gateway key. If the database cannot be written, up to about
8,000 rows are kept for a retry and then dropped, so history can have gaps but
requests never wait.

Prompt and response bodies are **not** stored; only metadata. An engine's error
text is left out for the same reason: it can quote the prompt. Body capture is a
later, explicit opt-in.

Token counts come from the response's usage data. For OpenAI-format streaming
the gateway adds `stream_options.include_usage` and strips the extra chunk if
the client did not ask for it.

## Fleet reconciler

- `gateway fleet plan` shows how RunPod differs from the config and only reads.
  `gateway fleet apply` shows the same plan, asks, then makes it so (`-yes` skips
  the question).
- One endpoint per unit with a `spec`, named `name_prefix + unit`, with inline
  container config. A unit with a `url`, or with an `endpoint_id` and no `spec`,
  is not ours to deploy and is skipped.
- **Ownership** needs both the name prefix and an id recorded in the `fleet`
  table. Any other endpoint is never changed, even with a matching name. Setting
  `endpoint_id` on a unit with a `spec` hands that endpoint over, which is also
  the way back after losing the database.
- The row is written before the endpoint is created and completed with its id
  afterwards, so an interrupted create is found again by name.
- Mutable changes use `PATCH` (always the full `env` and full `gpu` block).
  Immutable changes (endpoint type, GPU/CPU family) are reported and refused.
- An endpoint whose unit left the config is deleted only with `apply --prune`,
  after the creates and updates.
- One unit's failure does not stop the others; the command then exits with an
  error. RunPod's answer is compared with what was asked for.
- Unknown pools and card types are caught by `plan` from the GPU catalog. The
  FlashBoot quota and reserved names only show up in `apply`, with an
  explanation.
- With `hf_token` set, `apply` stores it as the account secret
  `<name_prefix>hf-token` and units refer to it. RunPod never returns a secret's
  value, so a fingerprint in the database tells when it has to be replaced.
  `--prune` does not delete the secret.
- `model.cached` is set through RunPod's GraphQL API after the REST calls,
  because REST v2 does not have it. That call rewrites the endpoint, so `apply`
  reads it again and restores what was lost. The revision RunPod pins is not
  compared: a newer one is picked up only by removing and setting the field.
- Not compared, so changes made by hand there go unnoticed: data centers,
  volumes, start command, tags.
- `plan` and `apply` end with the account balance, or say why it is unknown (a
  key may lack access to billing).
- The gateway reads the endpoint ids when it starts; restart it after `apply`
  created endpoints.

**Open:** after a change to the container settings, running workers keep the old
ones, and so can a standby worker that starts more than a minute later. `apply`
says so, and with `-wait` it reports and waits until RunPod marks no worker
`isStale`, for at most 15 minutes. It can be run again later just to check. The
gateway itself does not look at this.

## Build order

1. **Agent + images:** agent binary, llama.cpp and Strata images, CI publishing
   to the registry, and the early-`/ping` verification on a real endpoint.
2. **Gateway core:** config, auth, routing, lifecycle, keep-alive bridge,
   async SQLite writer, `/v1/models`; tested against a scripted fake unit, then
   live with the OpenAI and Anthropic SDKs and Claude Code.
3. **Reconciler:** `plan` and `apply`, replacing the spike's `up` and `down`.

Small interfaces sit around the request queue, the unit-state store and the
record writer, so a shared store (Valkey) can be added when a second gateway
instance or asynchronous jobs are needed.

## Open items

- **Strata text speed (parked).** With pictures read on the CPU, text ran at
  about 10 tok/s instead of about 100. Suspected: Strata's setup sizes for the
  host's RAM, not the container's limit, and keeps a 28.8 GB table in RAM that
  does not fit. Next step: run once with `engine_args: {strata_set:
  "ple-io=direct"}` and once with `vision: gpu`, then fix the default. Do not
  rely on Strata units until then. Details in spike-findings.md.
- The gateway does not notice workers that still run old settings (`isStale`).
- llama.cpp ignores Anthropic's `disable_parallel_tool_use`; the gateway could
  send `parallel_tool_calls: false` instead, which works.
- Private or gated repositories: neither the token secret on a worker nor the
  cache has been tried with one. Needed before moving to our own private repos.
- Skipping Strata's SHA-256 pass for the Unsloth files, which it pins by hash.
- Answers over 5.5 minutes without streaming (streamed ones work).
