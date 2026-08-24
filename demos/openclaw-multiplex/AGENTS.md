# OpenClaw Multiplex Demo — Notes for Agents

What this demo is, how it maps OpenClaw onto Agent Substrate, and the
operational gotchas we hit while building it. Read this before changing the
demo or debugging a broken cluster.

## What this demo does

Runs three long-running OpenClaw personal-assistant gateways as Substrate
*actors* multiplexed onto a 2-pod gVisor *WorkerPool*. Substrate suspend/resume
snapshots each actor's full RAM + filesystem (persona, memory, chat sessions), so
an idle actor frees its worker pod for another actor. The dashboard drives it:

- **Give a task** — `ResumeActor` + `POST /v1/chat/completions` to that
  actor's OpenClaw gateway (through `atenet-router` → `atunnel` → actor
  port 80 → `socat` → OpenClaw port 18789).
- **Suspend** — `SuspendActor`, freeing the worker.

Substrate has **no auto-suspend on idle**. A running actor holds its worker
forever unless something calls `SuspendActor`.

## OpenClaw integration facts (non-obvious)

- OpenClaw is a **long-running gateway daemon**, NOT a one-shot CLI. There is no
  equivalent of `claude --print`. The entrypoint must run `openclaw gateway run`.
- The gateway is configured by `~/.openclaw/openclaw.json` (JSON5, env
  substitution with `${VAR}`). Shows the OpenAI-compatible HTTP API
  (`gateway.http.endpoints.chatCompletions`) and the model provider.
- Model id/name are env-parameterized (`OPENCLAW_MODEL_ID`,
  `OPENCLAW_MODEL_NAME`); the base URL/key are `OPENAI_BASE_URL` /
  `OPENAI_API_KEY`.
- The gateway refuses a non-loopback bind without auth; the demo uses
  `gateway.auth.mode: "token"` + a baked-in token (`bind: "lan"` fails with
  `auth.mode: "none"`).
- `openclaw` with no args launches the TUI, which needs a TTY.

## Operational gotchas (all hit this session, in order)

### 1. Expired Valkey/PodCertificate certs (kind clusters age out)

The kind local CA issues ~24h PodCertificates. Symptom: every ateapi RPC fails
with `tls: expired certificate`, and `kubectl ate` returns `Internal` errors.

Fix, in order:

```bash
kubectl -n podcertificate-controller-system delete pod -l app=podcertificate-controller
kubectl -n ate-system delete statefulset valkey-cluster \
  && kubectl -n ate-system delete pvc -l app=valkey-cluster \
  && kubectl -n ate-system delete job valkey-cluster-init
./hack/install-ate-kind.sh --deploy-ate-system
```

Merely deleting pods is NOT enough — the Valkey cluster topology (slots) lives in
its PVCs, so those must go too for a clean re-init.

### 2. Router 10s request timeout → 504

`atenet-router` (Envoy) defaults to a **10s** end-to-end route timeout
(`cmd/atenet/internal/router/xds.go`). An OpenClaw agent turn (plugin load +
model call) exceeds it, so tasks fail with `504 upstream request timeout`.

Fix: raise the route timeout on the running deployment:

```bash
kubectl -n ate-system patch deploy atenet-router --type=json \
  -p='[{"op":"add","path":"/spec/template/spec/containers/0/args/-","value":"--route-timeout=5m"}]'
```

This patch is lost on `--deploy-ate-system` redeploy; see
`manifests/ate-install/atenet-router.yaml` for the (commented) `--route-timeout`
flag to make it permanent.

### 3. ActorTemplate spec is immutable

You cannot `kubectl apply` (patch) an `ActorTemplate` with a changed image —
`spec is immutable`. Delete the template (and its golden-snapshot actor) first,
then re-apply.

### 4. Golden snapshots go stale when the image digest changes

Each `ActorTemplate` pins an image digest; its golden snapshot is captured from
that exact image. Rebuild the workload image → new digest → the golden snapshot
is stale → `runsc restore` fails (`exit status 128`) with `runsc restore`
errors. Fix: resume with `--boot` (cold-boot from the image, skipping the
snapshot), or delete the golden actor so it's rebuilt from the new image.

### 5. kubectl context / port-forward instability

- The dashboard server auto-port-forwards to `svc/api` and expects to reach the
  cluster via kube context. Kind contexts live under `kind-kind`; a stray
  `userk3s` (or similar) context silently breaks `kubectl apply`.
  `kind export kubeconfig --name kind` fixes it.
- Port-forwards started with plain `&` behind a shell get killed when that shell
  exits. Use `setsid … < /dev/null &` so they survive.

### 6. Dashboard "404 page not found"

`index.html` is **embedded** into the binary (`//go:embed` in `ui/server.go`),
so the binary is self-contained and CWD-independent. If you hit a 404, you are
running a stale binary from before the embed change — rebuild it.

### 7. "chat completion failed: HTTP 408 / upstream provider timeout" → egress reset

Symptom: tasks fail with `error: chat completion failed: HTTP 408 …
upstream provider timeout`, while the actor's OpenClaw log shows
`model-fetch … causeCode=ECONNRESET elapsedMs=~10 fetch failed` (a connection
reset, *not* a 120s timeout — OpenClaw relabels network failures as timeouts).

Cause (seen after the model endpoint was redeployed `:30090` → `:8080`): the
`atenet-egress` gateway's `dynamic_forward_proxy` DNS cache kept stale state for
the model host, so the actor's egress CONNECT to the new port was reset *before*
the egress access log (no `authority=<host>:8080` line ever appears, while
other destinations like the Cloudflare catalog and the old `:30090` still log).

This is NOT a model/network problem — the endpoint is reachable (401/200) from
the host, a cluster pod, and the kind node alike. Fix:

```bash
kubectl -n ate-system rollout restart deploy/atenet-egress
```

Diagnostic clue: `kubectl -n ate-system logs deploy/atenet-egress | grep -o
'authority=[0-9.]+:[0-9]+'` — the new endpoint host:port never appears while
other destinations do.

## Key architecture facts worth remembering

- An "actor" is NOT a pod. The worker pod is a reusable slot; the actor's real
  state is RAM + filesystem, snapshotted at suspend.
- Snapshots are: gVisor `checkpoint.img` + `pages.img` (RAM + writable upper),
  stored sparsely-zstd-compressed to the snapshot bucket (rustfs on kind, GCS on
  GKE). Spec: dependency-free record where an actor estimates first.
- Snapshot/worker compatibility = `sandboxClass` (hard gate, never relaxed) +
  content-addressed sandbox binaries pinned in each snapshot's `manifest.json` +
  digest-pinned OCI image.
- The rootfs overlay (image layers = read-only lower, `bundle/upper` = writable)
  is composed by substrate's own code, not gVisor: `atelet` writes
  `rootfs-overlay.json` (it can't mount); `ateom` mounts it.

## Deploy cheat-sheet (kind/local)

```bash
kind export kubeconfig --name kind
OPENAI_BASE_URL=http://<model-server>/v1 \
OPENCLAW_MODEL_ID=<id> \
  ./hack/install-ate-kind.sh --deploy-demo-openclaw-multiplex
```

For a no-auth self-hosted endpoint, `OPENAI_API_KEY` may be omitted; the
installer defaults it to a placeholder.
