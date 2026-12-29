# Cached models: findings and plan

Status: **works on a load balancer endpoint with llama.cpp and Strata** (2026-12-29). Follows the global volume test in
[spike-findings.md](spike-findings.md#global-volume-as-a-model-source-2026-12-29).

## Result

Measurements are in
[spike-findings.md](spike-findings.md#cached-models-and-the-mtp-draft-2026-12-29).

- A cache hit removes the download: 0.1 to 0.2 s instead of 19 to 26 s. The files
  are on the GPU host's local disk (4 to 12 GB/s, page cache bypassed).
- Container start to ready took 6 to 7 s when the file was also in the host's
  memory, and 20 s on one other host, against 27 s for a download in the same
  session.
- Set the field with GraphQL `saveEndpoint`: `modelReferences: ["owner/name"]`,
  with the endpoint's `id` and its other fields read back first. RunPod adds the
  pinned revision. A later REST v2 `PATCH` keeps it; REST v2 does not show it.
- The agent looks in `/runpod-volume/huggingface-cache/hub` (`AGENT_CACHE_DIR`)
  first and logs `source=cache` or `source=download`.
- Waiting for a free RTX A5000 took up to several minutes in this session, far
  more than the download. Cached models do not help with that.

## Using it

Set `cached: true` on the unit's `model`; `gateway fleet apply` does the rest.
Only the repository of the main model is cached; projector and draft files from
other repositories are still downloaded. The first start after setting it waits
for RunPod to copy the repository: it took 20 minutes with 68 GB and 25 with 37 GB
(including the wait for a GPU), so raise
`timeouts.cold_start` or send a first request ahead of time. Choose a repository that holds little
else (see below). Setting and removing it through `apply` works on RunPod. Private
repositories have not been tried.

## Why the global volume did not help

Mounting it did skip the Hugging Face download, but the volume is remote object
storage behind a FUSE driver, so the bytes still cross the network on every read.

- The best volume read (0.47 GB/s) was slower than `hf download` (0.78 GB/s).
- llama.cpp reading straight from the volume averaged about 26 MB/s. The likely
  cause is its default mmap loading, which reads in small pieces. Not confirmed:
  `--no-mmap` was not tried.

The model has to be on the GPU host's own disk, which is what RunPod's cached
models feature is meant to provide.

## How cached models work

From the [RunPod docs](https://docs.runpod.io/serverless/endpoints/model-caching):

- RunPod tries to start workers on hosts that already have the model. Otherwise
  it downloads the model before starting the worker, and does not bill that wait.
- The source is a Hugging Face repository; gated and private ones need a token.
- Files appear in the Hugging Face cache layout:
  `/runpod-volume/huggingface-cache/hub/models--{org}--{name}/snapshots/{hash}/`.
- **The whole repository is cached.** One quantization cannot be selected.
- One model per endpoint, pinned to the revision current when it is set.
- Custom images are supported but must find the files themselves.
- The API field is `modelReferences` on the
  [GraphQL `saveEndpoint`](https://docs.runpod.io/sdks/graphql/manage-endpoints)
  mutation. No equivalent was found in the REST v2 schema that
  `internal/runpod/manage` uses.

The most a cache hit can save is the download step (estimates made before the test):

| Engine | Today | With a cache hit |
| --- | --- | --- |
| llama.cpp, first request to ready | 65 s | about 40 s |
| Strata, container start to ready | 103 s | about 56 s |

## Repositories to use

The repositories we download from today are too big to cache whole: 480 GB for
`unsloth/Qwen3.8-27B-GGUF` and 295 GB for
`ISTA-DASLab/Qwen3.8-Flash-Next-GSQ-RCO-GGUF`. These public, ungated copies hold
model files with the same SHA-256 and the same paths, so only the repository name
changes in `AGENT_FILES`:

| Model | Repository | Size |
| --- | --- | --- |
| Qwen3.8-27B UD-Q4_K_XL | `OrbitLabsCo/Qwen3.8-27B-GGUF` | 18.6 GB (17.7 needed, plus a vision projector) |
| Same, backup | `fermentedDairy/Qwen3.8-27B-GGUF-Text-Only-MTP` | 19.0 GB (plus the MTP draft file) |
| Strata IQ2_XS | `baibairui/Qwen3.8-Flash-Next-GSQ-RCO-IQ2_XS` | 68.0 GB (all needed) |

They belong to third parties and can disappear, so they are for testing only.
The search was not exhaustive: two of the name searches had more result pages.

## Decisions by the project owner

- Test with existing repositories first; later move to our own private Hugging
  Face repositories. That means one per model version, plus a read token.
- Do not put model weights in the Docker image: it could be slow to start.

## Plan

1. **Test cached models on a load balancer endpoint.** Done, see Result.
2. The field is in the management client and the fleet config. Strata
   works too. **Next:** create the private repositories after checking each model's
   licence. For Qwen3.8-27B one GGUF is enough: it already contains the MTP head.
3. **Smaller llama.cpp image.** One CUDA libraries layer is 2.06 GB of the 2.64 GB
   compressed image. Check which libraries `llama-server` loads and drop the rest.
   This helps only on hosts that do not have the image yet.
4. **Saved prompt state on a volume.** Check whether restoring a saved state for
   Claude Code's long opening prompt beats recomputing it. For scale, Strata took
   16.5 s on a first 17.5k-token prompt. Whether Strata can save state is unknown.

Not worth pursuing: engine binaries, GPU kernels and Strata's draft layer are
already in the images, and the volume cannot hold the image itself because RunPod
pulls that before our code runs.
