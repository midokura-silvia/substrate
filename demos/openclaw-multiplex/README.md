# OpenClaw Multiplex Demo

A demo of three [OpenClaw](https://openclaw.ai) personal-assistant agents sharing two Agent Substrate pods. Substrate suspends idle agents and resumes them on demand, so the cluster runs *fewer pods than agents* — and each agent's persona, memory, skills, and chat-channel sessions survive the hibernation through substrate's full RAM + filesystem snapshot.

This is the OpenClaw counterpart of [`demos/claude-code-multiplex/`](../claude-code-multiplex/README.md). The shape is the same (3 actors on a 2-pod `WorkerPool`); the workload is different. Where the Claude Code demo runs a one-shot `claude --print` loop, OpenClaw is a **long-running gateway daemon** (it connects to WhatsApp, Telegram, Discord, etc. and idles between messages) — which is exactly the "agent-like workload that tends to be idle most of the time" Agent Substrate is built for.

## What this shows

- Three OpenClaw agents (`lobster-luna`, `lobster-mars`, `lobster-orion`) registered as Substrate actors.
- A `WorkerPool` of two pods.
- Substrate handles the hard parts: full-state snapshot on suspend (OpenClaw's process memory + `/sandbox/.openclaw/` filesystem), scheduling decisions, resume-correctness when a pod becomes available.
- On resume, each OpenClaw instance wakes with its persona, memory, and skill state intact — no explicit save logic in the workload.

## How it differs from running OpenClaw in OpenShell

OpenShell isolates a single OpenClaw in a sandbox and enforces egress/policy; it does not multiplex idle sandboxes or snapshot their RAM. This demo does the complementary thing: it multiplexes many OpenClaw instances onto few pods and preserves their full state across hibernation, but does **not** provide OpenShell's policy/privacy layer (see `docs/architecture.md` — control-plane authn/z and pluggable authorization are planned, not implemented). The two compose: an OpenShell policy engine can run inside each Substrate actor alongside OpenClaw.

## Caveat: chat-platform connections during suspend

OpenClaw keeps persistent connections to chat platforms (WhatsApp via Baileys, Discord, Telegram, …). When substrate suspends an actor:

- Those connections are checkpointed as part of the RAM snapshot. gVisor's `--allow-connected-on-save` flag (already set by `ateom-gvisor`) is the workaround that lets the sandboxed sockets resume.
- The remote endpoints, however, will have seen the TCP connection drop by the time the actor resumes; OpenClaw reconnects on resume as it would after any network blip.
- While an actor is suspended, **incoming chat messages are not delivered to it in real time**. Platform-dependent behavior: Telegram and WhatsApp hold undelivered messages and push them on reconnect; webhook-based channels (Telegram bot API, Slack, Discord interactions) could instead be routed through substrate's `atenet-router`, which parks the inbound request and resumes the actor before forwarding (see [`demos/parking/`](../parking/README.md) and [`docs/request-parking.md`](../../docs/request-parking.md)).

For this demo the actors start without live chat-platform credentials, so the suspend/resume cycle is driven by the heartbeat in `workload/run.sh` rather than by inbound messages — the same observability mechanism the claude-code-multiplex demo uses.

## Prerequisites

- A Kubernetes cluster with **Agent Substrate** installed.
  - **Local (recommended for trying this out):** a `kind` cluster via `hack/create-kind-cluster.sh`, then `hack/install-ate-kind.sh --deploy-ate-system`. The kind install deploys **rustfs** (an in-cluster S3-compatible object store, `rustfs/rustfs:1.0.0-beta.3`) into `ate-system`, auto-creates the `ate-snapshots` bucket via a `rustfs-bucket-init` Job, and wires `atelet` to it (`ATE_STORAGE_BACKEND=s3`, `AWS_ENDPOINT_URL=http://rustfs.ate-system.svc:9000`, creds `rustfsadmin`/`rustfsadmin`). On this path `BUCKET_NAME` defaults to `ate-snapshots` and `KO_DOCKER_REPO` defaults to `localhost:5001` (the kind local registry) — you don't set either.
  - **GKE:** `go run ./tools/setup-gcp bootstrap` provisions the GCS bucket and IAM, then `./hack/install-ate.sh --deploy-ate-system`. Here `BUCKET_NAME` is your GCS bucket name (see `hack/ate-dev-env.sh.example`).
- A **self-hosted, OpenAI-compatible model endpoint** reachable from inside the cluster. This is any server that exposes `POST /v1/chat/completions` — vLLM, Ollama, TGI, llama.cpp server, LM Studio, LocalAI, etc. For an in-cluster deployment, use the Service DNS name (e.g. `http://vllm.models.svc.cluster.local:8000/v1`); for a model server on the node host, use `http://host.docker.internal:<port>/v1`.
- `OPENAI_API_KEY` if your endpoint requires auth. For a no-auth server (typical for self-hosted vLLM/Ollama), leave it unset — the demo defaults it to a non-empty placeholder.
- `OPENCLAW_MODEL_ID` — the model id your endpoint serves (e.g. `glm-5.2-nvfp4`, `llama-3.1-8b`).
- `OPENCLAW_MODEL_NAME` — a human-readable display name for the model; defaults to `OPENCLAW_MODEL_ID`.
- A GCS bucket for substrate state snapshots (configured during Substrate install).
- `KO_DOCKER_REPO` set to a registry you can push to. The deploy step builds and pushes the workload image with `docker buildx` and pins it by sha256 digest.

## Components

| Path | Purpose |
|---|---|
| `demos/openclaw-multiplex/openclaw-multiplex.yaml.tmpl` | Namespace, WorkerPool, and ActorTemplates in a single envsubst template |
| `hack/install-demo-openclaw-multiplex.sh` | Sourced by `install-ate.sh`; registers `--deploy-demo-openclaw-multiplex` and `--delete-demo-openclaw-multiplex` |
| `demos/openclaw-multiplex/workload/` | The agent container image source (Dockerfile + entrypoint that runs the OpenClaw gateway; built and pushed by the deploy step) |
| `demos/openclaw-multiplex/ui/` | Static dashboard (`index.html` + `server.go`) that talks to the cluster |

| `demos/openclaw-multiplex/ui/` | Static dashboard (`index.html` + `server.go`) that talks to the cluster |

## How to Run

### 1. Deploy the demo

**On kind (local):** `hack/install-ate-kind.sh` is the kind-aware wrapper around `hack/install-ate.sh` that sets `BUCKET_NAME=ate-snapshots` (served by the in-cluster rustfs) and `KO_DOCKER_REPO=localhost:5001` (the kind local registry) for you. You only need to pass the model endpoint and model id:

```bash
OPENAI_BASE_URL=http://vllm.models.svc.cluster.local:8000/v1 \
OPENCLAW_MODEL_ID=llama-3.1-8b \
  ./hack/install-ate-kind.sh --deploy-demo-openclaw-multiplex
```

For a no-auth endpoint, `OPENAI_API_KEY` may be omitted. For an endpoint that requires a key (e.g. a gateway in front of vLLM), set it explicitly:

```bash
OPENAI_BASE_URL=http://vllm.models.svc.cluster.local:8000/v1 \
OPENCLAW_MODEL_ID=llama-3.1-8b \
OPENAI_API_KEY=your-key-here \
  ./hack/install-ate-kind.sh --deploy-demo-openclaw-multiplex
```

**On GKE:** use `./hack/install-ate.sh` directly and also set `BUCKET_NAME` (your GCS bucket) and `KO_DOCKER_REPO` (your pushable registry):

```bash
OPENAI_BASE_URL=http://vllm.models.svc.cluster.local:8000/v1 \
OPENCLAW_MODEL_ID=llama-3.1-8b \
BUCKET_NAME=your-gcs-bucket \
KO_DOCKER_REPO=gcr.io/your-project/ate-images \
  ./hack/install-ate.sh --deploy-demo-openclaw-multiplex
```

The deploy function builds the workload image with `docker buildx`, pushes it to `${KO_DOCKER_REPO}/openclaw-multiplex-demo-workload`, resolves the pushed sha256 digest, and substitutes the digest-pinned reference plus `OPENAI_BASE_URL`, `OPENAI_API_KEY`, `OPENCLAW_MODEL_ID`, `OPENCLAW_MODEL_NAME`, and `BUCKET_NAME` into the manifest template at apply time. The `snapshotsConfig.location` in the template resolves to `gs://${BUCKET_NAME}/openclaw-multiplex-demo/` on GKE or `s3://ate-snapshots/...` semantics against rustfs on kind (same `${BUCKET_NAME}` placeholder, different backend — `atelet` reads `ATE_STORAGE_BACKEND` to pick).

### 2. Observe the multiplex

With three actors and two pods, the third actor stays suspended (state snapshotted) until a pod frees up. Watch the rotation with `kubectl-ate`:

```bash
go install ./cmd/kubectl-ate
kubectl ate get actors -A
kubectl ate get workers -A
```

Or run this demo's own dashboard:

```bash
kubectl port-forward svc/api 8080:443 -n ate-system
go build -o bin/openclaw-ui ./demos/openclaw-multiplex/ui
PORT=8090 ATEAPI_ADDR=localhost:8080 ./bin/openclaw-ui
```

The dashboard serves on `http://localhost:8090`. `bin/` is gitignored at the repo root, so the built binary won't show up in `git status`.

Each actor's `phase` cycles `Running → Suspending → Suspended → Resuming → Running` as substrate rotates pod ownership. Per-pod logs show the `[openclaw-actor: lobster-luna]` heartbeat and the OpenClaw gateway's own output; the ownership of a given pod's log stream switches between actors over time — that is the multiplex in action.

## Onboarding real chat-platform connections

OpenClaw's interactive `openclaw onboard` (persona + chat-app setup) is not run by the demo entrypoint. To run real chat channels against this demo, either:

- Pre-onboard an OpenClaw instance, then bake the configured `/sandbox/.openclaw/` into a custom workload image (`FROM` this demo's image, `COPY` your configured state, rebuild).
- Or drive non-interactive onboarding through [NemoClaw's](https://github.com/NVIDIA/NemoClaw) blueprint path, which is the supported way to run OpenClaw headless inside a sandbox.

## Teardown

```bash
./hack/install-ate.sh --delete-demo-openclaw-multiplex
```

This removes the `openclaw-multiplex-demo` namespace and all resources created by the deploy step.
