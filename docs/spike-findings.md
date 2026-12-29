# Spike findings

Status: **measured** on 2026-11-19. Queue and load-balancer behaviour is measured
for vLLM; llama.cpp and Strata are confirmed working on a load balancer; a
Claude Code session ran against Strata. Two minor items remain open (below).

## Environment

- GPU pool `ADA_24` (RTX 4090, 24 GB), FlashBoot on, min workers 0, idle timeout 30 s.
- Target `a`: queue endpoint, `runpod/worker-v1-vllm:v2.31.0`, Qwen2.5 1.5B Instruct.
- Target `b`: load balancer, `vllm/vllm-openai:latest`, same model.
- Target `c`: load balancer, `ghcr.io/ggml-org/llama.cpp:server-cuda`,
  `unsloth/Qwen3.8-27B-GGUF:UD-Q4_K_XL` (17.7 GB).
- Target `s`: load balancer, `ghcr.io/niko1221/strata:0.2.7-cuda13`, `FAMILY=qwen`
  `MODEL=IQ2_XS`, pool `AMPERE_48` (A40, 48 GB VRAM, 46 GB container RAM limit),
  200 GB container disk, no network volume, FlashBoot off, behind the shim in
  `cmd/probe/strata_shim.py`.
- Raw recordings are in `spike/results/` (git-ignored).

## Measured

### Cold start

| Target | Path | Time to headers | Time to first token | Outcome |
| --- | --- | --- | --- | --- |
| a | `/openai/v1` stream | 0.5 s | 175.6 s | 200, stream survived 175 s of silence |
| b | LB stream | 90.2 s | 90.2 s | 200 on the first attempt, no retry needed |
| b | LB non-stream (repeat) | 103.0 s | n/a | 200 |
| c | LB non-stream, 17.7 GB model | 87 s | n/a | 200 (model download about 43 s, load 5 s) |

| a | `/openai/v1` non-stream (later run) | 81.5 s | n/a | 200 |
| a | `/openai/v1` non-stream, first request after an image change | 111.1 s | n/a | 200, no edge timeout |
| b | LB, 8 parallel streams | about 80 s each | about 80 s | all 200, served by one worker |
| s | LB non-stream, Strata IQ2_XS | 734 s in total | n/a | two `400 timed out waiting for worker` (300 s each), then 200 on the third attempt |

Timeline of the Strata cold start (container start to ready: **11 min 46 s**):

| Phase | Duration |
| --- | --- |
| Download model files (39.2 GB of the 68.9 GB plan, 16 ranged connections) | about 2 min 10 s |
| Verify the files (SHA-256) | about 2 min 35 s |
| Prepare the model and download the 5 GB draft layer | about 6 min 20 s |
| Start the engine and load the model | 34 s |

Timeline of the cold queue request (`a`): workers allocated and idle by about
30 s, job picked up at about 50 s, model download and load until 175 s.

### Warm

| Target | Path | Time to first token | Total |
| --- | --- | --- | --- |
| a | `/openai/v1` stream | 0.7 s | 1.3 s |
| a | `/openai/v1` non-stream | n/a | 1.1 s |
| a | `/openai/v1/messages` stream | 0.6 s | 1.3 s |
| a | `/openai/v1/messages` stream with tool | 0.5 s | 0.7 s |
| a | `/run` + `/stream` polling | first poll 0.2 s after submit | 1.4 s |
| b | LB stream | 0.5 s | 1.0 s |
| b | LB `/v1/messages` stream with tool | 0.5 s | 0.6 s |
| s | LB stream (Strata, through the shim) | 0.4 s | 1.3 s |
| s | LB `/v1/messages` stream | 0.3 s | 1.2 s |
| s | LB `/v1/messages` stream with tool | 0.4 s | 1.3 s |
| s | 4 parallel streams | 0.8 s | 5.2 to 5.7 s each |

### Answers to the open questions

| Question | Answer |
| --- | --- |
| Does `/openai/v1` bypass the queue? | **No.** Queue `/health` showed `inQueue: 1` for the whole cold wait. The worker README's "bypasses the queue" claim is wrong for this route. |
| Edge timeout on cold requests | **Not observed.** A streaming request got headers in 0.5 s and survived 175 s with no bytes and no keep-alives. A non-streaming request on the queue route waited 111 s with no response at all and still returned 200, so the reported 100 s cutoff did not apply. The load balancer's own limit is 300 s. |
| Cold load balancer behaviour | **It waits, it does not fail fast.** The request is held with no response bytes at all until a worker is healthy. With no healthy worker it returns `400 {"detail":"timed out waiting for worker"}` after about **300 s** (docs say 2 minutes). |
| Latency added by `/stream` polling | Small when warm: 1.4 s end to end vs 1.3 s direct. Each poll takes 200 to 400 ms and returns a batch. |
| `/stream` chunk shape | Each item is `{"output": "<raw SSE text>"}`: several `data: {...}\n\n` lines concatenated. The `openai_route` job shape and the worker's native shape produce identical output. |
| `/status-sync` | Not useful: with `wait=30000` it held the call for the full 30 s although the job finished in under 1 s. |
| Anthropic `/messages` fidelity (vLLM) | Correct event order (`message_start` ... `message_delta` with stop reason and usage ... `message_stop`), proper `tool_use` blocks with streamed `input_json_delta`. Works on both the queue route and the load balancer. No `ping` events are sent. |
| FlashBoot | After the worker had scaled down for 150 s, a `/runsync` request completed in 2.9 s with `delayTime` 1.6 s: FlashBoot restored a worker in under two seconds. First starts and starts after an image change are still full cold starts. |
| Rollout on image change | `PATCH image` moved the endpoint from version 1 to 2 at once. Standby workers were replaced progressively with no traffic: 0, 29, 43 then 57 percent on the latest version within 100 s. The next request waited 111 s for a worker on the new image. |
| Claude Code | A headless session against the Strata endpoint (base URL = the load balancer URL, auth token = the RunPod inference key) completed a task using the Bash and Read tools in 3 turns and 3.7 s. Claude Code prints an `unrecognized_model` notice for the custom model name; it is harmless. |
| Billing of standby workers | Day totals from `/billing/serverless` match the time workers were actually running; the extra `IDLE`, `INITIALIZING` and `THROTTLED` worker records do not appear to be billed. Billing data lags, so re-check the next day. |
| Docker HEALTHCHECK | RunPod runs the image's own `HEALTHCHECK` (seen as periodic `/v1/models` calls inside the Strata container), separately from the load balancer's `/ping` polling. |
| Concurrency | 8 parallel requests on `a` all succeeded within 1.7 s; one worker ran 4 jobs at once. |
| Client disconnect | On the queue endpoint, work stops: the job left in-progress within about 3 s of the drop (full generation would have taken about 20 s). RunPod counts it as completed, not cancelled. On a load balancer the worker state gives no signal either way (the worker just idled out after its timeout), so this is unconfirmed there. |
| Health path on load balancers | **RunPod polls `GET /ping` and ignores `HEALTH_CHECK_PATH`**, even though the endpoint's `requestUrls.health` echoes the configured path. vLLM's access log shows only `/ping` polls. An engine without `/ping` never becomes healthy. |
| Unhealthy load-balancer workers | **They keep running and billing.** A worker that never passed its health check stayed `RUNNING` for over 10 minutes; the idle timeout did not apply. |
| Worker counts | The management API listed 5 to 7 worker records for endpoints with max workers 2, spread over several data centres, mostly `INITIALIZING`, `THROTTLED` or `IDLE` with no uptime. Whether any of these standby records are billed is unconfirmed. |
| Queue health counters | Coarse: the job stayed `inQueue` after a worker had picked it up and was loading the model. |
| Management rate limits | 180 per minute, 7 200 per hour, 86 400 per day (from `RateLimit-Policy`). |
| API key scopes | Management (REST API) and inference (`api.runpod.ai`) are separate permissions; a management-only key gets 403 on requests. Worker logs need serverless read on the REST API. |
| Resource tagging | Not enabled on this account (`403 Resource tagging is not enabled for this user`). |
| Load balancer response headers | Include `X-Runpod-Worker-Id`. All traffic passes through Cloudflare. |
| Model download speed | 17.7 GB from Hugging Face in about 43 s on the worker. |
| Strata on serverless | **Works with the stock image plus a shim.** The shim answers `/ping` (204 while loading, 200 when `/v1/models` answers) and injects Strata's own API key, so callers only need the RunPod key. Strata ran without the Docker memlock and shm options. It ignores the request's `model` field and reports `qwen3.8-flash-next-iq2_xs`. About 157 tokens/s on an A40. |
| Strata Anthropic fidelity | Correct event order with `thinking` blocks before `tool_use`, streamed `input_json_delta`, `: keep-alive` SSE comments, and cache usage fields in `message_delta`. |
| Strata downloader | Its own stdlib downloader (not `huggingface_hub`): pinned Hugging Face `resolve` URLs, 16 ranged connections for files over 256 MB, resumable, SHA-256 verified. `HF_ENDPOINT` selects a mirror. |
| FlashBoot limit | This plan allows FlashBoot on 3 endpoints; a fourth create fails with 400 until FlashBoot is off. |
| Container memory | The A40 worker has a 46 GB memory limit; Strata warns about it but IQ2_XS loaded. Host RAM per pool is in the catalog (`minRam`): 16 GB pools have about 31 GB, so they cannot run Strata's standard sizes. |
| Schema surprises | None on create or patch. `args` is stored as `{"cmd":[...]}` JSON. A PATCH of entrypoint, cmd, disk and env produced endpoint version 2. |

### Still open

- `/runsync` when the wait expires before the job finishes: the test job completed
  inside the minimum 1 s wait, so the expiry path was not exercised.
- Whether a client disconnect stops generation on a load balancer (check engine logs).
- Scale-out to a second worker under sustained load.

### Cheaper GPUs (pool `AMPERE_24`, $0.75 per GPU-hour)

Both engines were redeployed on `AMPERE_24` with the L4 and the MIG slice excluded,
which leaves the RTX A5000 and RTX 3090. Both endpoints were placed on an RTX A5000
(24 GB VRAM, about 50 GB host RAM) within seconds, despite the catalog rating
availability as low.

| Engine and model | GPU | $/hour | Cold start | Speed |
| --- | --- | --- | --- | --- |
| llama.cpp, Qwen3.8-27B UD-Q4_K_XL | RTX 4090 | 1.34 | 87 s | not captured |
| llama.cpp, Qwen3.8-27B UD-Q4_K_XL | RTX A5000 | 0.75 | 77 s | 33.6 tokens/s |
| Strata, IQ2_XS | A40 (48 GB) | 1.22 | 11 min 46 s | 156.8 tokens/s |
| Strata, IQ2_XS | RTX A5000 | 0.75 | about 10 min | 88.8 tokens/s |

- Strata IQ2_XS loads and serves on a 24 GB card: it keeps part of the model in
  host RAM, at a little over half the A40's speed.
- Per dollar the two are close for a single stream (about 118 tokens/s per $/hour
  on the A5000, 129 on the A40); the A5000 is cheaper per cold start (about $0.13
  against $0.24) and the A40 is faster for the user.
- No RTX 3090 was allocated, so the 3090 (about 30 GB host RAM) is untested; with
  less RAM it is the riskier card for Strata.
- A pool cannot be restricted to named cards directly; it is narrowed with
  `gpu.excludedTypes`, so a card added to the pool later becomes eligible.
- Endpoint names must be unique, and a deleted endpoint's name stays reserved for
  a while (`400 endpoint template names must be unique`).

### Download tools (A/B on one worker)

One RTX A5000 worker (96 host cores, container disk) downloaded the same 17.7 GB
file (`unsloth/Qwen3.8-27B-GGUF`, UD-Q4_K_XL) with each tool, in the order
shown, first without and then with a Hugging Face token (a different worker of
the same type). `cmd/probe/dlbench.py` is the harness. Seconds, two runs each:

| Tool | No token | With token |
| --- | --- | --- |
| `aria2c` 1.37, 16 connections | 32.4, 40.1 | 34.3, 40.1 |
| `hf download` 2.4.0 (Xet) | 36.4, 17.0 | 21.0, 19.7 |
| `hf download` with `HF_XET_HIGH_PERFORMANCE=1` | 15.0, 16.0 | 15.3, 15.0 |
| `curl`, one stream | 72.2 | 110.9 |

- The Hugging Face CLI in high-performance mode is the fastest and the most
  consistent: about 15 s (roughly 1.15 GB/s), a little over twice as fast as
  `aria2c` (about 0.45 to 0.55 GB/s) in all four of its runs.
- The token makes no difference to speed for a public file; it is needed only
  for gated or private repositories.
- Plain `hf download` ranged from 17 to 36 s; high-performance mode removes
  that variance.
- Not tried on a worker with fewer host cores.

### Our llama.cpp image with the agent (first Phase 1 check)

Image `ghcr.io/abhinandval/runpod-serverless-proxy/llamacpp:sha-affe7de` on an
RTX A5000, Qwen3.8-27B UD-Q4_K_XL, configured only through environment
variables, polled through the load balancer from a cold start.

| Moment | Seconds after the first request |
| --- | --- |
| First `/agent/status` answer (phase `downloading`, 7.1 of 17.7 GB) | 40 |
| Phase `loading` | 51 |
| Phase `ready` | 65 |

- The agent's own phases: download 25.7 s, load 12.5 s. The remaining 25 s or so
  is RunPod allocating the worker and starting the container.
- Cold start to ready was 65 s, against 77 to 87 s for the stock image with
  llama.cpp's own downloader.
- Warm: first token in 0.8 s for OpenAI streaming; Anthropic streaming with a
  tool returned the correct event order.
- RunPod routed to the agent during the download, which confirms the
  early-`/ping` design; a request before ready would get the agent's 503.

### Our Strata image with the agent

Image `ghcr.io/abhinandval/runpod-serverless-proxy/strata` (upstream 0.2.7
cuda13, agent entrypoint, draft layer packed at build time; CI builds it in
about 9 minutes). One RTX A5000 worker, `FAMILY=qwen MODEL=IQ2_XS`, 200 GB
container disk, no network volume, FlashBoot off.

| Phase | Stock image (earlier run) | Our image |
| --- | --- | --- |
| Download model files | about 2 min 10 s | 46.6 s (68.0 GB, two shards, `hf download`) |
| Verify the files | about 2 min 35 s | 8 s |
| Prepare the model and the draft layer | 4.5 to 6 min | under 1 s for the draft layer (read from the image) |
| Start the engine and load | about 35 s | about 40 s |
| **Container start to ready** | **about 10 min** | **103 s** |

- From the first request to ready took 245 s; the rest is RunPod allocating
  the worker and pulling the image.
- Output speed: 94 to 98 tokens/s on two 700-token completions, with the draft
  layer active (`draft_n_accepted` about 300 of 500). The stock image gave
  88.8 tokens/s on the same card.
- OpenAI and Anthropic streaming both work through the agent, which swaps the
  RunPod key for the key it generated for Strata. A call without the RunPod key
  gets 401 from RunPod.
- Strata accepted the pre-placed draft layer through a symlink and logged that
  it reads it from `/opt/strata-draft`.
- With `MODEL_PATH`, Strata did not run its long SHA-256 pass on these files:
  that pass only applies to the files it pins by hash (the Unsloth ones).

### Gateway end to end (local gateway, llama.cpp unit on RunPod)

The gateway ran on a laptop against a cold unit (RTX A5000, our llama.cpp image,
Qwen3.8-27B, 32k context).

- **Cold streaming request:** `200` and SSE headers at once, a keep-alive every
  10 s (5 in total), first model output at 52.9 s, finished at 54.0 s. The client
  saw one uninterrupted stream.
- **Warm non-streaming request:** 1.3 s.
- **Claude Code through the gateway:** a headless session using the Bash and
  Read tools completed in 3 turns and 31 s with the correct answer.
- **Claude Code sends system-role messages inside `messages`**, next to the
  top-level `system` field. llama.cpp passes them to the chat template, and
  Qwen's template rejects them (`500 System message must be at the beginning`).
  The gateway now rewrites them, for llama.cpp units, into user messages wrapped
  in `<system-reminder>` tags, kept in place so the prompt cache still applies.
  Strata accepted the same requests unchanged.
- The model needs a context larger than Claude Code's roughly 12k-token prompt:
  the unit ran with `-c 32768 -np 1`.

### Global volume as a model source (2026-12-29)

RunPod's global volumes (beta) are not tied to a data centre and the first
100 GB per account is free. One was attached to load balancer endpoints running
our llama.cpp image on RTX A5000 workers, with `mounts.global[].volumeId` in the
create request. It mounts at `/runpod-volume` through GeeseFS, a FUSE file
system over object storage. The file is the usual 17.7 GB GGUF; each read used a
separate copy that this worker had not read before.

| Step (same worker, EU-SE-1) | Seconds | GB/s |
| --- | --- | --- |
| `hf download` to local disk | 22.7 | 0.78 |
| Read from the volume, 32 parallel readers | 64.8 | 0.27 |
| Read from the volume, 128 parallel readers | 37.2 | 0.47 |
| llama.cpp ready, model on local disk (just downloaded) | 7.2 | |
| llama.cpp ready, model read straight from the volume | 672.6 | |

- On the worker that filled the volume (CA-MTL-1), `hf download` took 33.0 s and
  writing a copy took 110 to 162 s (0.11 to 0.16 GB/s).
- One run per row. Reading in the data centre that wrote the files was not
  measured: no A5000 was free there.
- Not tested: llama.cpp without mmap, more than 128 readers, Strata.
- With `max_workers: 1` a worker stayed `THROTTLED` for lack of a free GPU and
  blocked the endpoint; raising it to 3 let RunPod place one elsewhere.

### Streaming fixes on a real unit (2026-12-29)

Local gateway, cold llama.cpp unit on an RTX A5000.

- Cold stream: status after 5.0 s, a keep-alive every 10 s, first output at
  43.6 s. This replaces the immediate `200` recorded above.
- A malformed streaming request to a unit not checked for over 15 s: `400` in
  1.7 s.
- Long prompt: headers after 1.2 s, then keep-alives until the first output at
  29.6 s.
- With `request: 15s`: OpenAI and Anthropic streams ended with an error event,
  a non-streaming request got `504`, and the unit still answered afterwards.

### Strata through the gateway (2026-12-29)

Local gateway with request records on, our Strata image, `IQ2_XS`, one RTX A5000,
FlashBoot off.

- **Cold stream:** headers at 5 s, first output at 145 s, one uninterrupted
  stream. Recorded unit events: first agent answer after 44 s, `loading` at 88 s,
  `ready` at 145 s.
- **Usage:** Strata accepts `stream_options.include_usage` but behaves the same
  without it: the counts always sit on the last content chunk, next to
  `finish_reason`, not on a chunk of their own. The gateway records them and has
  nothing to strip, so clients see them either way.
- OpenAI (streaming or not) and Anthropic (text and tool use) requests worked,
  with token counts recorded for each. A malformed streaming request got its
  `400` in 0.3 s.
- **Claude Code:** the Bash and Read task finished correctly in 3 turns and
  20 s. The first 17.5k-token prompt took 16.5 s; the next two turns reused about
  17.6k cached tokens and took 1 to 2 s.
- `first_byte_at` is the engine's first byte, not its first token: Strata opens
  the stream before it has read the prompt (0.3 to 1.4 s here).

### Cached models and the MTP draft (2026-12-29)

Our llama.cpp image (`sha-cb2c2cd`, llama.cpp b12464) on load balancer endpoints,
RTX A5000, FlashBoot off, Qwen3.8-27B UD-Q4_K_XL. The model came from
`fermentedDairy/Qwen3.8-27B-GGUF-Text-Only-MTP`, whose model and MTP files have
the same SHA-256 as Unsloth's.

**Start-up**, from the agent's own phases:

| Start | Data centre | Fetch | Load | Container start to ready |
| --- | --- | --- | --- | --- |
| No cached model (`hf download`) | US-IL-1 | 19.3 s | 8.0 s | 27.3 s |
| Cached, first start of the endpoint | EU-SE-1 | 0.16 s | 5.9 s | 6.1 s |
| Cached | CA-MTL-1 | 0.08 s | 6.3 s | 6.4 s |
| Cached, same worker again | CA-MTL-1 | 0.07 s | 6.7 s | 6.8 s |
| Cached, model and MTP file | US-IL-1 | 0.19 s | 19.9 s | 20.1 s |

- The agent logged `source=cache` in all four cached starts. Reading 4.3 GB of
  the cached file with direct I/O gave 6.3, 12.2 and 4.4 GB/s on the three
  workers measured, against 0.47 GB/s at best for the global volume.
- **Cache miss:** RunPod started no worker until the model was in place, so the
  agent never saw one. The first worker record appeared 95 s after the first
  request. The container started after about 446 s, mostly `THROTTLED` or with
  no worker listed, so the model preparation time could not be separated from
  the wait for a GPU.
- **First request to ready is not comparable** with the earlier 65 s: every start
  here first waited for a free A5000, although the catalog said `HIGH`.
- On one later start in EU-SE-1 the whole file was already in the host's page
  cache. That probably explains the 6 s loads; the 20 s load was probably a cold
  read, which was not checked on that worker.

llama.cpp start time on that EU-SE-1 worker, after dropping the file from the
page cache (process start to healthy, two runs each):

| `--load-mode` | Seconds |
| --- | --- |
| default (mmap) | 8.4, 9.8 |
| `none` | 9.9, 8.6 |
| `dio` | 5.0, 5.3 |

With the file in the page cache: default 5.3 s, `none` 3.7 s (one run each).

**Speculative decoding**, all rows on one worker (CA-MTL-1), temperature 0, 512
output tokens, default draft length of 3. Two runs per cell at 16k, within 1
percent of each other; one run per cell at 32k. Tokens/s:

| Prompt | No draft | Separate MTP file | MTP head inside the model file |
| --- | --- | --- | --- |
| Code | 33.5 | 56.0 | 56.8 |
| Story | 33.5 | 50.8 | 50.8 |
| JSON | 33.4 | 84.5 | 80.9 |
| 14.7k-token prompt, 32k context | 31.9 | 71.4 | 69.9 |
| GPU memory once loaded, `-c 16384 -np 2` | 17.6 GB | 19.8 GB | 19.0 GB |
| GPU memory once loaded, `-c 32768 -np 1` | 18.4 GB | 20.3 GB | 19.5 GB |

- Memory is in units of 1000 MiB, of 24.6 available. The peak seen with the
  separate file was 20.4.
- **The separate file is not needed.** The model GGUF already contains the MTP
  head (`blk.64.nextn.*`); `--spec-type draft-mtp` alone uses it.
- A second worker, reading both files from the cache, gave the same speeds with
  the separate file (56.8, 51.1 and 85.0).
- Not tested: several requests at once, other draft lengths, higher temperature.

**Config changes:** after a `PATCH` of the environment, the next request was
several times served by a standby worker still running the old configuration.
Do not assume the first worker after a change has the new settings.

### Fleet reconciler on a real account (2026-12-29)

`gateway fleet` deployed one llama.cpp unit (image `sha-46d8def`, RTX A5000,
FlashBoot off, `max_workers: 2`, `OrbitLabsCo/Qwen3.8-27B-GGUF` as cached model)
and requests went through a local gateway that took the endpoint id from the
database.

- `plan` after the create, after a settings change and after removing the cached
  model each found nothing left to change. `min_cuda: "12.8"` was in place after
  the GraphQL call that sets the cached model.
- **Cold stream, cached model:** complete after 222 s, almost all of it waiting
  for a free A5000 (`THROTTLED`, catalog `HIGH`). Fetch 0.07 s, load 6.7 s.
- **Cold stream, cached model removed:** complete after 63 s. Download 31.8 s,
  load 7.4 s.
- **Automatic MTP works in the published image:** 57 to 58 tokens/s on the code
  prompt, 308 of 608 drafted tokens accepted.
- **Old settings outlive a change by more than one worker.** The running worker
  kept answering, and a standby worker that cold-started about 75 s after the
  change still had the old environment. The API marked both `isStale`. Once no
  worker was marked, about three and a half minutes after the change, the next
  one had the new settings.
- `apply` without `--prune` left the endpoint of a removed unit alone; with it,
  the endpoint was deleted.
- **Not shown:** that `{{ RUNPOD_SECRET_... }}` reaches the worker as the real
  token. The repository is public, and Hugging Face ignores a bad token there.

### Strata through the fleet reconciler, cached (2026-12-29)

Image `sha-13e40a4`, IQ2_XS from `baibairui/Qwen3.8-Flash-Next-GSQ-RCO-IQ2_XS`
(68 GB) as cached model, RTX A5000, FlashBoot off, one run each.

| Start | First request to first agent answer | Agent start to ready |
| --- | --- | --- |
| First, right after setting the cached model | 19 min 47 s | 51 s |
| Second, another worker in the same data center | 20 s | about 50 s |

- Both files came from the cache (0.1 s) in the first start; container start to
  ready was 103 s without it.
- The first start's wait is RunPod copying the model plus the wait for a GPU,
  which could not be told apart. Strata's default `cold_start` of 20 min would
  not have been enough; the test used 25 min.
- About 103 tokens/s on the code prompt, draft layer active.
- `apply -wait` after changing `context`: 4 of 5 workers were marked at once, none
  after 82 s, and the next worker had the new context size.
- Strata fetched its 0.9 GB vision projector itself at the start that was
  checked, before the file was baked into our image.

### Strata with pictures read on the CPU (2026-12-29, stopped early)

Same model and card, `sha-5031e35`, `VISION=cpu`, 1024 tokens per picture. The
comparison with the GPU reader was stopped, so the cause below is not proven.

- A new 1280x800 picture took 12 to 14 s to read; the same one again about 1 s.
  Small text: 68 of 72 codes and 72 of 72 values correct.
- Text ran at 10 to 70 tok/s and ended at 11, against about 100 in the run
  above. The container used 43.4 of 46.6 GiB, against 37 to 38 before.
- Likely cause, from Strata's source: `setup.py` reads the host's RAM (503 GB)
  and passes `--ple-io ram`, which keeps the 28.8 GB n-gram table in RAM. With
  33.8 GB of experts already there it cannot fit in the container, so its pages
  are dropped and read again. The engine's own check does respect container
  limits, but an explicit flag overrides it. The flag was there in the fast run
  too, so the CPU reader's extra RAM, or a slow host, may also play a part.
- Untested workaround: `engine_args: {strata_set: "ple-io=direct"}`.

## Decisions

- **Primary endpoint type: load balancer.** It needs no handler code, works with
  any engine's own HTTP server, passes OpenAI and Anthropic requests through
  unchanged, and cold-started in about half the time of the queue endpoint here.
  The queue adapter stays as a second type; it is the only one that returns
  headers immediately and holds requests longer than 5 minutes.
- **Every engine image must serve `GET /ping`** on its port (200 when ready,
  204 while loading). This is the main reason to build our own images.
- **Cold-start strategy:** the gateway answers the client immediately and sends
  keep-alives itself, since the load balancer sends nothing while waiting. It
  retries a `400 timed out waiting for worker`, because cold starts with large
  models can exceed 300 s.
- **Unit health watchdog:** the gateway must detect a unit that is running but
  never healthy and scale it to zero, or it bills indefinitely.
- **Ownership without tags:** the reconciler identifies its endpoints by name
  prefix plus stored ids; tags are optional.
- **Startup key check:** verify that the inference key can reach each endpoint
  and the management key can read logs, and report scope problems clearly.
- **Downloader: the Hugging Face CLI with `HF_XET_HIGH_PERFORMANCE=1`,** run by
  the agent. It needs Python in every engine image.
- **Model weights: download at start, no network volume.** Decided by the
  project owner; the cold-start delay is accepted. Measured cost: under a minute
  for a 17.7 GB GGUF, about 12 minutes for Strata IQ2_XS, most of which is
  verification and preparation rather than download.
- **Global volumes do not replace the download.** Hugging Face to local disk was
  faster than the volume in every test (2026-12-29), so the no-volume decision
  stands.
- **Cold starts longer than 300 s are normal for large engines**, so the
  gateway's retry of `400 timed out waiting for worker` is required, not an
  edge case. Each retry must keep the client connection alive.
- **Every engine image carries a small shim** (as prototyped for Strata) that
  serves `/ping` from real readiness and handles engine-specific auth, so the
  gateway talks to all engines the same way.
- **Speculative decoding is the standard in every engine.** Decided by the
  project owner (2026-12-29) after the llama.cpp result above. Units opt out,
  not in; new engines must support it or say why not.
- **FlashBoot is a per-plan quota**, so the fleet config needs it per unit and
  the reconciler must report the limit clearly.

## Qwen4-35B through the gateway, cached (2026-12-29)

`Qwen4-35B-A3B` UD-Q4_K_XL with its picture reader, llama.cpp b13741
(`sha-8018a34`), RTX A5000, `ctx_size: 16384`, `parallel: 1`,
`n_gpu_layers: auto`. Cached from a public mirror that holds only this size
(37 GB); Unsloth's own repository holds every size, about 1 TB, and RunPod
caches whole repositories.

| | First start | Second start, from zero |
|---|---|---|
| Request to first token | about 26 min after the endpoint was created | 120 s |
| Of which agent start to ready | 16 s | 42 s |
| Code, 600 tokens (two prompts) | 114 and 131 tok/s | 96 and 129 tok/s |
| Accepted drafts (same prompts) | 418/542, 423/526 | the same |
| 1280x800 picture of a table, to first token | 2.8 s | 2.4 s |
| Codes and values read correctly | 24/24, 24/24 | 24/24, 24/24 |

- No worker was listed at all for most of the first wait. The first request ran
  into `cold_start: 15m` and got a clear error; use 30m for the first start of
  a newly cached model.
- The model's MTP head was found and used without any setting.
- Streaming, keep-alives and a streamed tool call worked.
- The worker scaled to zero after the idle timeout.

### FlashBoot, tool calls and long answers (2026-12-29)

Same model and card with `flashboot: on` and `ctx_size: 65536`.

- **FlashBoot** set through `apply` was accepted, and `plan` settled. From zero
  to the first token took 15.0 s and 7.7 s, against 120 s without it. Both
  restarts came within seconds of scaling down; after a longer pause it may
  take longer.
- **Several tool calls at once** need thinking, which is on by default. With it,
  the model called the tool for all two or three cities, in the OpenAI and the
  Anthropic format. With `enable_thinking: false` it called for one only, even
  with `parallel_tool_calls: true`.
- `parallel_tool_calls: false` works. Anthropic's `disable_parallel_tool_use`
  is ignored by llama.cpp.
- **Long answers:** a streamed answer ran for 720 s, until our own `request`
  limit ended it with a clear error. RunPod's documented 5.5 minute cap did not
  apply. The default limit was raised from 5 to 10 minutes. Without streaming
  this was not tried.
