# Architecture

For a standalone visual comparison of the sandbox implementations, open
[the architecture comparison](comparison.html) in a browser.

**Release update (October 2026):** see the
[pinned release migration and kind rerun](blog/sandbox-updates-2026-10.md) for
agent-sandbox v1.0.7, isola v0.7.0, KARS v0.1.26 and substrate v0.5.0.
The benchmark tables below are historical measurements, not current results.
The pre-v0.5 substrate sequence and boot workaround are retained as history
and must not be used as deployment instructions.

A per-namespace HTTP/WebSocket proxy that fronts Playwright (MCP over HTTP +
the native Playwright WebSocket server) and routes each calling agent pod to a
dedicated Playwright sandbox. Six backends are pluggable behind a single
interface; agent-sandbox and OpenShell share the same SandboxClaim machinery,
substrate uses ate.dev's Actor lifecycle and atenet-router as the data plane,
KarsSandbox uses Azure's KARS controller for isolated namespace-scoped sandboxes,
isola runs each sandbox as a gVisor-isolated `Sandbox` CR in a single shared
namespace, and [OpenSandbox](https://aaif.io/projects/opensandbox) uses a
single-replica `BatchSandbox` CR in the proxy namespace.

- [Components](#components)
- [Identity model](#identity-model)
- [Session manager and idle reaper](#session-manager-and-idle-reaper)
- [Backends](#backends)
  - [agent-sandbox](#agent-sandbox)
  - [isola](#isola)
  - [OpenShell](#openshell)
  - [substrate](#substrate)
  - [KarsSandbox](#karssandbox)
  - [OpenSandbox](#opensandbox)
- [Bench harness and results](#bench-harness-and-results)

## Components

```
┌─ agent pod ─┐                ┌─ playwright-proxy ─┐                ┌─ backend ──────────┐
│  labels:    │                │ identify (informer)│                │                    │
│   playwright├──HTTP / WS────▶│ session.Manager    ├──Ensure(id)───▶│ SandboxClaim       │
│   -id: ...  │                │  (singleflight)    │                │   or Actor (gRPC)  │
└─────────────┘                │ reverse proxy      │                └─────────┬──────────┘
                               │ idle reaper        │                          │
                               │ /healthz /readyz   │                ┌─────────▼──────────┐
                               └────────┬───────────┘                │ Playwright sandbox │
                                        │                            │ pod or actor       │
                                        └──HTTP / WS upgrade────────▶│ chromium WS server │
                                                                     └────────────────────┘
```

| Layer                       | Source                                | Responsibility |
|-----------------------------|---------------------------------------|----------------|
| `internal/identify`   | client-go shared informer on labelled pods + API list fallback | `podIP → playwright-id` lookup with cache-miss fallback to a `fieldSelector=status.podIP=X` API list. Bounded polling (100ms × 100) covers the pod-IP-not-yet-populated race. |
| `internal/session`    | Map keyed by playwright-id            | `Ensure` is singleflight per id; `Get` returns the cached endpoint or waits on the in-flight Ensure. Reaper sweeps idle sessions when both `lastActive` and `activeConns` say it's safe. |
| `internal/backend`    | `Backend` interface (Ensure/Delete/List) | Five adapters for six implementations: `SandboxClaim` (agent-sandbox + openshell), `Substrate` (ate.dev), `KarsSandbox` (Azure KARS), `IsolaBackend` (isola/gVisor), `OpenSandbox` (BatchSandbox). |
| `cmd/playwright-proxy`| `main.go`                             | Wires it together. `/readyz` blocks until `identify.Index.Ready()` (i.e. the informer cache has synced) so kube probes don't admit traffic before pod identity is resolvable. |

## Identity model

Each agent pod sets a stable **label** in its pod spec:

```yaml
metadata:
  labels:
    playwright-id: my-app-prod    # any stable id; one sandbox per id
```

On every incoming request:

1. Source IP is read from `r.RemoteAddr`. In-cluster pod→ClusterIP traffic
   preserves the client pod IP on every modern CNI.
2. The identify index translates IP → `playwright-id`. Cache miss?
   - Fall back to a one-shot `kubectl get pods -A --field-selector=status.podIP=<ip>` via the API.
   - Then bounded polling for up to 10s in case the informer hasn't seen the
     pod yet (a labelled pod that started in the last few ms).
3. Pod is unlabelled → 403. Identifier can't be resolved within budget → 403.
4. With an id in hand, the session manager either returns a cached endpoint or
   does `Backend.Ensure` (singleflight).
5. HTTP body and WebSocket upgrades are reverse-proxied to the backend endpoint.

Identity is **label-driven**, not annotation-driven, so the workload owner sets
it once in their Deployment and a pod reschedule keeps the same identifier.

## Session manager and idle reaper

```mermaid
sequenceDiagram
    autonumber
    participant C as Caller goroutine<br/>(per request)
    participant SM as session.Manager
    participant B as Backend
    participant R as Reaper goroutine

    C->>SM: Get(playwright-id)
    alt new id
        SM->>SM: sessions[id] = Session{ready: chan}
        SM-->>+B: go resolve():<br/>Ensure(id) with EnsureTimeout
        B-->>-SM: Endpoint or err
        SM->>SM: close(ready)
    end
    SM-->>C: wait on ready, then return Endpoint

    Note over R: every IDLE_CHECK_INTERVAL
    R->>SM: scan sessions
    R->>R: skip if activeConns > 0<br/>or lastActive > now - IDLE_TTL
    R->>B: Delete(id)
    R->>SM: drop session
```

Soft-policy reaper: a session is reaped only when **both** `lastActive < now -
IDLE_TTL` **and** `activeConnections == 0`. A long-lived but silent WebSocket
keeps the sandbox alive.

## Backends

All six implementations use the same interface:

```go
type Backend interface {
    Ensure(ctx context.Context, id string) (Endpoint, error)
    Delete(ctx context.Context, id string) error
    List(ctx context.Context)              ([]string, error)
}
```

Quick comparison:

| Backend       | Sandbox unit       | State across reaps? | Cold-start cost |
|---------------|--------------------|---------------------|-----------------|
| agent-sandbox | `SandboxClaim` → warm pod | **No** — claim deleted ⇒ pod destroyed; next call gets a fresh pod | ~0.6s (warmpool is pre-warmed; main cost is the WS handshake) |
| isola         | `Sandbox` CR → gVisor-isolated pod in a shared namespace | **No** — CR deleted (default `TerminationPolicy=Delete`) ⇒ pod destroyed; next call gets a fresh sandbox. (A `SnapshotRootfs` termination type exists in isola but is unused by this backend.) | Variable (gVisor pod cold-start + image pull; no warm pool) |
| openshell     | `SandboxClaim` → warm pod (openshell image) | **No** — same as agent-sandbox | ~0.6s |
| substrate     | API `Actor` → gVisor sandbox on a worker pod | Explicit suspend/resume supports memory snapshots; `Delete`/idle reap deletes the Actor, not hibernates it | See current release measurements; no force-boot override |
| karssandbox   | `KarsSandbox` CR → namespaced pod | **No** — CR deleted ⇒ namespace + pod destroyed; next call gets a fresh isolated sandbox | Variable (depends on KARS controller + image pull; typically similar to agent-sandbox) |
| opensandbox   | Single-replica `BatchSandbox` CR → on-demand pod | **No** — CR deleted ⇒ pod destroyed; no snapshots or pause/resume in this adapter | Not benchmarked; pod scheduling + image pull + browser startup |

Across all six, "sticky while alive" still holds: as long as the proxy's
session is not reaped (idle timer + no live connections), repeat calls from
the same id always hit the same sandbox. The difference is whether state
*survives* a reap/restart.

### agent-sandbox

One `SandboxClaim` per `playwright-id`, claiming from a `SandboxWarmPool`.
The agent-sandbox controller binds the claim to a warm pod from the pool.

**State across runs:** none. A SandboxClaim binds a pod from the warmpool; when
the claim is deleted (idle reap, or `Delete(id)`) the pod is destroyed and the
warmpool is replenished with a fresh one. There is no checkpoint/restore — the
next caller for the same id gets a brand-new sandbox with no memory of the
previous session (no cookies, no in-memory page state, no open Chromium
contexts). Reuse only happens *while the sandbox is alive*: same id within
IDLE_TTL with no claim deletion in between sticks to the same pod.

```mermaid
sequenceDiagram
    autonumber
    participant Cl as Client pod<br/>(playwright-id=alpha)
    participant P as playwright-proxy
    participant K as kube-apiserver
    participant Ctl as agent-sandbox<br/>controller
    participant SBox as Sandbox pod<br/>(from warmpool)

    Cl->>P: WS upgrade<br/>HTTP/1.1 GET / Upgrade: websocket
    P->>P: identify by source IP →<br/>playwright-id=alpha
    P->>P: session cache miss →<br/>Backend.Ensure("alpha")

    P->>K: GET SandboxClaim pw-alpha
    K-->>P: 404 NotFound
    P->>K: POST SandboxClaim pw-alpha<br/>spec.warmPoolRef=playwright
    K-->>P: 201 Created

    Note over Ctl: SandboxClaim reconcile
    Ctl->>K: pick warm pod from pool<br/>add binding label
    K-->>Ctl: ok
    Ctl->>K: SandboxClaim.status.podName,<br/>endpoint, phase=Bound
    K-->>Ctl: ok

    loop until phase=Bound
        P->>K: GET SandboxClaim pw-alpha
        K-->>P: phase=Pending → poll
    end
    K-->>P: phase=Bound, endpoint=10.244.x.y:9222

    P-->>Cl: hijack TCP, forward upgrade
    P->>SBox: HTTP/1.1 GET / Upgrade: websocket
    SBox-->>P: 101 Switching Protocols
    P-->>Cl: 101 Switching Protocols
    Note over Cl,SBox: bidirectional bytes via hijacked TCP
```

Idempotency: a second caller for the same id finds the existing claim and
short-circuits to the bound endpoint. `Delete` deletes the claim; the
controller releases the pod back to the pool.

### isola

One `Sandbox` custom resource (`sandbox.isola.run/v1alpha1`) per `playwright-id`,
using [isola](https://github.com/isola-run/isola)'s Kubernetes operator and
gVisor for per-pod syscall-level isolation. **Unlike agent-sandbox, there is no
warm pool**: every `Ensure` for a new id creates a brand-new Sandbox CR and
waits for the operator to schedule and start a pod from scratch, rather than
binding an already-running pod from a pre-warmed `SandboxWarmPool`. All Sandbox
CRs (and their pods) still live in one shared, pre-existing namespace
(`ISOLA_NAMESPACE`, e.g. `isola-sandboxes`) — topologically similar to
agent-sandbox's warm-pool namespace, just without the pool. The proxy polls the
CR's `status.conditions[type=Ready]` until `status=True`, then reads
`status.podIP` directly off the CR — structurally the same single-CR-poll
pattern as agent-sandbox's `SandboxClaim.status.podName`/`endpoint`, just
without a pool to bind from.

**State across runs:** none. A Sandbox CR's default `TerminationPolicy.Type`
is `Delete`: when the CR is deleted (idle reap, or `Delete(id)`) the pod is
torn down and the next caller for the same id gets a brand-new sandbox — same
"no memory of the previous session" behavior as agent-sandbox. (isola also
supports a `SnapshotRootfs` termination type that snapshots the rootfs overlay
to S3/GCS/Azure for later restore into a new sandbox via
`rootfsSnapshotSources` — the closest isola analogue to substrate's gVisor
checkpoint/restore, but simpler and more mature: it's an async job backed by
cloud storage rather than a live sentry checkpoint. This backend does not use
it today; wiring it in is a natural follow-up for state persistence across
reaps.)

**Key differences from agent-sandbox:**
- **No warm pool**: agent-sandbox binds an already-running pod from a
  `SandboxWarmPool` in ~0.6s; isola creates a pod from scratch on every
  `Ensure`, so cold start is bounded by image pull + gVisor pod scheduling
  rather than a claim-and-bind operation.
- **gVisor isolation, not just the node's default runtime**: agent-sandbox
  pods run under whichever container runtime the cluster uses by default
  (typically runc — standard Linux namespace/cgroup isolation); isola pods run
  under a gVisor `RuntimeClass`, adding a syscall-interception security
  boundary — relevant for untrusted or AI-generated code — at the cost of
  gVisor's overhead.
- **Sandbox spec embedded in the CR, not a separate template**: agent-sandbox
  pods are defined ahead of time via a separate `SandboxTemplate` +
  `SandboxWarmPool` that the claim references; isola's Sandbox CR embeds the
  pod spec directly (`spec.podTemplate`), so there's no separate
  template/pool object to provision.
- **NetworkPolicy required for proxy ingress**: agent-sandbox pods have no
  special NetworkPolicy restricting proxy access — the proxy just reaches the
  bound pod's IP directly. isola's Helm chart installs a default-deny
  NetworkPolicy on every sandbox pod that blocks all ingress except from
  isola's own api-gateway, so a companion NetworkPolicy must be applied for
  the proxy to reach the Playwright port at all (see the callout below).

```mermaid
sequenceDiagram
    autonumber
    participant Cl as Client pod<br/>(playwright-id=epsilon)
    participant P as playwright-proxy
    participant K as kube-apiserver
    participant Op as isola operator
    participant SBox as Sandbox pod<br/>(gVisor, ns isola-sandboxes)

    Cl->>P: WS upgrade<br/>HTTP/1.1 GET / Upgrade: websocket
    P->>P: identify by source IP →<br/>playwright-id=epsilon
    P->>P: session cache miss →<br/>Backend.Ensure("epsilon")

    P->>K: GET Sandbox pw-epsilon -n isola-sandboxes
    K-->>P: 404 NotFound
    P->>K: POST Sandbox pw-epsilon<br/>spec.podTemplate.spec.containers[0].image=playwright-image
    K-->>P: 201 Created

    Note over Op: Sandbox reconcile
    Op->>K: create pod (gVisor RuntimeClass,<br/>label isola.run/sandbox=true)
    K-->>Op: ok
    Op->>K: Sandbox.status.conditions[Ready]=False<br/>reason=PodPending
    Op->>K: Sandbox.status.conditions[Ready]=True<br/>reason=PodRunning, podIP=10.244.x.y
    K-->>Op: ok

    loop until Ready=True
        P->>K: GET Sandbox pw-epsilon
        K-->>P: Ready=False, reason=PodPending → poll
    end
    K-->>P: Ready=True, reason=PodRunning, podIP=10.244.x.y

    P-->>Cl: hijack TCP, forward upgrade
    P->>SBox: HTTP/1.1 GET / Upgrade: websocket<br/>10.244.x.y:9222
    SBox-->>P: 101 Switching Protocols
    P-->>Cl: 101 Switching Protocols
    Note over Cl,SBox: bidirectional bytes via hijacked TCP<br/>(requires the NetworkPolicy callout below!)
```

> **NetworkPolicy gotcha — read this before deploying isola.**
> isola's Helm chart installs a `sandbox-default-deny` `NetworkPolicy` that
> denies **all** ingress and egress to every pod labeled `isola.run/sandbox: "true"`
> in the sandbox namespace, plus a `sandbox-allow-api-gateway-ingress` policy
> that opens ingress **only** from isola's own `api-gateway` pod, and **only**
> on port `10032` (the sandbox sidecar's control port for command/file exec —
> not the Playwright/Chromium port). playwright-proxy is not isola's
> api-gateway, so **out of the box the proxy cannot reach a sandbox pod's
> Playwright port at all** — every WS upgrade will hang/timeout after
> `Ensure` succeeds. You must apply
> `deploy/examples/isola/networkpolicy-allow-proxy.yaml` once (cluster-side,
> in the sandbox namespace) to open ingress from the playwright-proxy pod to
> `isola.run/sandbox=true` pods on `SANDBOX_PORT`. This is a single static,
> label-selector-based policy — it is **not** created per-sandbox by the
> backend code, since one rule already covers every Sandbox CR the proxy
> creates.

**Egress:** the operator's own default is deny-all egress *and* a DNS sink,
which would leave a sandbox unable to resolve or reach anything an agent
navigates to. `IsolaBackend` therefore sets `spec.network.allowInternetEgress`
and `allowClusterDNS` to `true` on every Sandbox it creates — a sensible
default for a backend whose whole purpose is browsing arbitrary pages. Note
that `allowInternetEgress` does **not** open private/cluster-internal ranges
(isola excepts them even with internet egress on), so reaching an in-cluster
target (e.g. a test fixture Service) requires a separate destination-scoped
NetworkPolicy. In v0.7, `allowedEgressCIDRs` is ignored when internet egress is
enabled and does not provide a private-network exception. The harness applies
`test/isola-allow-test-target.yaml` for this purpose.

**Configuration:**
```bash
BACKEND=isola
ISOLA_NAMESPACE=isola-sandboxes                # Default; must match isola's
                                                # Helm value sandboxNamespace.name
ISOLA_SANDBOX_IMAGE=<your-playwright-image>    # Required: sandbox container image
SANDBOX_PORT=9222                              # Default: application listen port
```

**RBAC requirements:**
```yaml
apiVersion: rbac.authorization.k8s.io/v1
kind: ClusterRole
metadata:
  name: playwright-proxy-isola
rules:
- apiGroups: ["sandbox.isola.run"]
  resources: ["sandboxes"]
  verbs: ["get", "list", "watch", "create", "delete"]
- apiGroups: ["sandbox.isola.run"]
  resources: ["sandboxes/status"]
  verbs: ["get"]
```
Note: no `pods` RBAC is needed — `status.podIP` comes straight off the Sandbox CR.

See `deploy/examples/isola/` for complete deployment manifests, including the
mandatory NetworkPolicy described above.

**Testing:**
```bash
# Install isola (operator + CRDs) into the existing cluster.
# up-isola installs checksum-verified runsc, its
# containerd shim/configuration, and the gvisor RuntimeClass.
./test/harness.sh up-isola

# Run integration tests
./test/harness.sh test isola

# Run benchmarks (cold/warm/restore)
./test/bench.sh isola

# Cleanup
./test/harness.sh down-isola
```

### OpenShell

Mechanically identical to agent-sandbox — same `SandboxClaim` CRD, same
controller. The difference is the `SandboxTemplate` and `SandboxWarmPool` that
the claim points at (OpenShell flavour ships a different image). The proxy
only sees `WARMPOOL_NAME=playwright-openshell` instead of `playwright`.

**State across runs:** none, same as agent-sandbox. Claim destroyed → pod
destroyed → next call gets a fresh sandbox.

```mermaid
sequenceDiagram
    autonumber
    participant Cl as Client pod<br/>(playwright-id=beta)
    participant P as playwright-proxy<br/>WARMPOOL_NAME=<br/>playwright-openshell
    participant K as kube-apiserver
    participant Ctl as agent-sandbox<br/>controller
    participant SBox as OpenShell sandbox<br/>pod (from warmpool)

    Cl->>P: WS upgrade
    P->>P: identify → playwright-id=beta
    P->>P: Ensure("beta")

    P->>K: POST SandboxClaim pw-beta<br/>warmPoolRef=playwright-openshell
    K-->>P: 201
    Ctl->>K: bind warm pod from<br/>playwright-openshell pool
    K-->>P: phase=Bound, endpoint=10.244.x.z:9222

    P->>SBox: forward upgrade
    Note over Cl,SBox: bidirectional traffic
```

Run both backends in the same cluster by deploying two proxies pointed at
different warm pools.

### substrate

In v0.5, `atenet-router` dispatches by the trusted
`ate-target-actor: <atespace>/<actor-name>` header. The proxy creates and resumes
Actors using the Control gRPC API, waits for `ACTOR_STATE_RUNNING`, and probes
the router with that same header before forwarding a WebSocket upgrade.
Caller-supplied actor headers are stripped/overwritten on HTTP, WebSocket and
retry paths.

Actors and ActorTemplates are atespace-scoped API resources, not Kubernetes
CRDs. WorkerPools use `workerImage` and `sandboxClasses`; ActorTemplates use a
named SandboxConfig, `wakeupProbe` and `snapshotConfig.preferredFidelity`.
The proxy projects a token with audience `api.ate-system.svc`; its namespace
needs the `ate.dev/api-access=true` network allowance. Neither is per-resource
authorization. Actor egress, including DNS, requires an explicit policy.
See the [deployment guide](../deploy/examples/substrate/README.md).

**State across runs:** explicit suspend/resume can preserve a memory snapshot.
The latest kind run successfully resumed Chromium with memory fidelity.
The proxy's idle reaper still **deletes** actors; it is not a hibernation API.
`SUBSTRATE_FORCE_BOOT=true` is now rejected because v0.5 removed the Boot option.

**Historical, pre-v0.5 sequence (not the current API or routing contract):**

```mermaid
sequenceDiagram
    autonumber
    participant Cl as Client pod<br/>(playwright-id=gamma)
    participant P as playwright-proxy
    participant API as ate-api-server<br/>(Control gRPC)
    participant AN as atenet-router<br/>(Envoy + ext_proc)
    participant At as atelet
    participant W as Worker pod<br/>(ateom + gVisor)

    Cl->>P: WS upgrade<br/>HTTP/1.1 GET / Upgrade: websocket
    P->>P: identify → playwright-id=gamma
    P->>P: Ensure("gamma")

    P->>API: GetActor pw-gamma
    API-->>P: NotFound
    P->>API: CreateActor pw-gamma<br/>actorTemplate=pw-substrate/playwright
    API-->>P: STATUS_SUSPENDED
    P->>API: ResumeActor pw-gamma<br/>Boot=true
    API->>API: workflow:<br/>AssignWorker → AteletRestore<br/>(boot-from-spec path)
    API->>At: AteletRestore (Run RPC)
    At->>W: ateom Run:<br/>runsc create pause + restore<br/>runsc create playwright + restore
    W->>W: pause sandbox + node /server.js<br/>+ headless_shell
    At-->>API: ok
    API-->>P: STATUS_RUNNING<br/>ateom_pod_ip=10.244.x.y

    loop until upstream non-503
        P->>AN: HEAD /<br/>Host: pw-gamma.actors.resources.substrate.ate.dev
        AN->>API: ext_proc: ResumeActor pw-gamma (Boot=true)
        API-->>AN: RUNNING (no-op, already running)
        AN->>W: TCP dial 10.244.x.y:80
        W-->>AN: refused (Chromium not yet listening)
        AN-->>P: 503 UF
    end
    AN->>W: TCP dial 10.244.x.y:80
    W-->>AN: 200 (Chromium accepting)
    AN-->>P: 200

    P-->>Cl: hijack TCP, forward upgrade
    P->>AN: HTTP/1.1 GET / Upgrade: websocket<br/>Host: pw-gamma.actors...
    AN->>API: ext_proc: ResumeActor (no-op)
    AN->>W: forward WS upgrade
    W-->>AN: 101 Switching Protocols
    AN-->>P: 101
    P-->>Cl: 101
    Note over Cl,W: bidirectional WS via atenet
```

#### Why `Boot=true`

**Historical workaround, removed in the v0.5 adapter.** The old snapshot restore left the playwright
sub-container in `status: stopped, pid: -1` in the gVisor sandbox in this
environment — `runsc list` confirms the pause container runs but the
`node /server.js` process never reattached. We previously enabled boot-from-spec
with `SUBSTRATE_FORCE_BOOT=true`. The historical substrate-side companion fix
(local commits `c4338f8 fix(atenet): enable WebSocket upgrades in HCM` +
`caa2158 fix(resume): honor Boot=true for per-actor snapshot, propagate via
atenet`) makes Boot=true bypass the per-actor snapshot path and propagates it
through atenet's own per-request resumer so the workaround is consistent
end-to-end.

#### Why the upstream readiness probe

`runsc restore … -direct -background -detach` returns exit 0 as soon as the
sentry has accepted the restore request. With those flags the sandbox lazily
pages in memory and the in-sandbox Node process is not yet bound to port 80
when `STATUS_RUNNING` is reported. atenet would forward the WS upgrade
immediately, get a `connect 111 refused`, and return 503 to the client. The
proxy's `waitUpstreamReady` runs HEAD probes against atenet with the trusted
actor-routing header until the upstream responds successfully. Failure to
become ready is now an error, not a success-shaped endpoint.

### KarsSandbox

One `KarsSandbox` custom resource (CR) per `playwright-id`, using Azure's KARS
(Kubernetes Azure Runtime Sandboxes) controller. The KARS controller provisions
an isolated namespace per sandbox and creates the sandbox pod within it. The
proxy polls `status.phase=Running`, then locates the pod IP via the CoreV1 API.
It waits for actual Pod readiness and creates a separate ingress policy
allowing only the proxy namespace/pod selector to reach the browser port.
The generated KARS Service exposes inference, not the BYO browser port.
KARS' egress guard and private-address blocking remain enabled; this matters
when choosing a browser test target.

**State across runs:** none. A KarsSandbox CR creates a dedicated namespace
and pod; when the CR is deleted (idle reap, or `Delete(id)`) both the namespace
and pod are destroyed by the KARS controller. The next caller for the same id
gets a brand-new isolated sandbox. Like agent-sandbox and openshell, reuse only
happens *while the sandbox is alive*.

**Key differences from agent-sandbox:**
- **Namespace isolation**: Each sandbox gets its own namespace, not just a pod
- **No warm pool**: KARS creates pods on-demand rather than binding from a pre-warmed pool
- **Azure integration**: Designed for Azure Kubernetes Service (AKS) with optional
  InferencePolicy support for AI/GPU workloads
- **BYO runtime**: Uses "Bring Your Own" runtime mode, allowing custom sandbox images

```mermaid
sequenceDiagram
    autonumber
    participant Cl as Client pod<br/>(playwright-id=delta)
    participant P as playwright-proxy
    participant K as kube-apiserver
    participant KC as KARS controller
    participant NS as Namespace<br/>pw-delta
    participant SBox as Sandbox pod<br/>(in ns pw-delta)

    Cl->>P: WS upgrade<br/>HTTP/1.1 GET / Upgrade: websocket
    P->>P: identify by source IP →<br/>playwright-id=delta
    P->>P: session cache miss →<br/>Backend.Ensure("delta")

    P->>K: GET KarsSandbox pw-delta
    K-->>P: 404 NotFound
    P->>K: POST KarsSandbox pw-delta<br/>spec.runtime=BYO<br/>spec.image=playwright-image<br/>inferenceRef=ai-policy
    K-->>P: 201 Created

    Note over KC: KarsSandbox reconcile
    KC->>K: create namespace pw-delta
    K-->>KC: ok
    KC->>K: create pod in ns pw-delta<br/>with sandbox image
    K-->>KC: ok
    KC->>K: KarsSandbox.status.phase=Running<br/>podName=pw-delta-xyz
    K-->>KC: ok

    loop until phase=Running
        P->>K: GET KarsSandbox pw-delta
        K-->>P: phase=Pending → poll
    end
    K-->>P: phase=Running, namespace=pw-delta

    P->>K: GET Pod -n pw-delta -l kars.azure.com/component=sandbox
    K-->>P: podIP=10.244.x.w (confirm ready)

    Note over P: Use Service DNS for cross-namespace access:<br/>pw-delta.pw-delta.svc.cluster.local:9222
    P-->>Cl: hijack TCP, forward upgrade
    P->>SBox: HTTP/1.1 GET / Upgrade: websocket<br/>via Service DNS
    SBox-->>P: 101 Switching Protocols
    P-->>Cl: 101 Switching Protocols
    Note over Cl,SBox: bidirectional bytes via hijacked TCP
```

**Network isolation:**
KARS sandboxes run in isolated namespaces with NetworkPolicies that block
cross-namespace pod-to-pod traffic. The proxy uses Service DNS names
(`<sandbox-name>.<sandbox-namespace>.svc.cluster.local`) instead of pod IPs
to route traffic. Currently, KARS Services only expose port 8443 (inference-router);
additional configuration may be needed to expose custom application ports.

**Configuration:**
```bash
BACKEND=karssandbox
KARS_SANDBOX_IMAGE=<your-playwright-image>     # Required: sandbox container image
KARS_INFERENCE_REF=<inference-policy-name>     # Optional: for AI/GPU workloads
SANDBOX_PORT=9222                              # Default: application listen port
```

**RBAC requirements:**
The proxy needs additional permissions to interact with KarsSandbox CRs:
```yaml
apiVersion: rbac.authorization.k8s.io/v1
kind: ClusterRole
metadata:
  name: playwright-proxy-kars
rules:
- apiGroups: ["kars.azure.com"]
  resources: ["karssandboxes"]
  verbs: ["get", "list", "watch", "create", "delete"]
- apiGroups: ["kars.azure.com"]
  resources: ["karssandboxes/status"]
  verbs: ["get"]
- apiGroups: [""]
  resources: ["pods"]
  verbs: ["get", "list"]  # To locate pod IP after KarsSandbox is Running
- apiGroups: ["networking.k8s.io"]
  resources: ["networkpolicies"]
  verbs: ["get", "create"]  # Browser ingress in dynamic sandbox namespaces
```

See `deploy/examples/kars/` for complete deployment manifests including
proxy configuration, RBAC patches, and InferencePolicy examples.

**Testing:**
```bash
# Create KARS cluster with controller
./test/harness.sh up-kars

# Run integration tests
./test/harness.sh test kars

# Run benchmarks (cold/warm/restore)
./test/bench.sh kars

# Cleanup
./test/harness.sh down-kars
```

### OpenSandbox

[OpenSandbox](https://aaif.io/projects/opensandbox) is integrated directly with
its Kubernetes controller through
`sandbox.opensandbox.io/v1alpha1` **BatchSandbox**, using `BACKEND=opensandbox`.
Each identity gets a namespaced CR with `spec.replicas=1` and an on-demand
Playwright pod template. The lifecycle REST server, SDK, ingress gateway,
task executor, and Fast Sandbox runtime are not part of this path.

```mermaid
sequenceDiagram
    participant A as Labelled agent pod
    participant P as playwright-proxy
    participant K as kube-apiserver
    participant C as OpenSandbox controller
    participant B as Browser pod
    A->>P: HTTP / native Playwright WebSocket
    P->>P: Resolve source IP to playwright-id
    P->>K: Get or create single-replica BatchSandbox
    C->>K: Reconcile spec.template into browser pod
    B-->>C: PodReady (browser TCP probe)
    C->>K: status.phase=Succeed, ready=1, Ready=True
    C->>K: endpoints annotation = JSON array of pod IPs
    P->>K: Poll current-generation status and endpoints
    K-->>P: Single ready pod IP
    P->>B: Direct WS :9222 / MCP HTTP :9223
    Note over P,B: No gateway or actor-routing header
```

The backend waits for both readiness and the
`sandbox.opensandbox.io/endpoints` annotation: they are separate controller
updates. It rejects malformed or multiple endpoints, reports terminal phases
as errors, and does not adopt/delete CRs without matching management and
identity labels. Names that do not fit a DNS label are hashed; the original
identity remains in the configured label for startup reconciliation.

`OPENSANDBOX_IMAGE` must contain the shared `/server.js` entrypoint.
`SANDBOX_MCP_PORT` starts the optional second listener; omit it for WS-only
mode. `OPENSANDBOX_RUNTIME_CLASS` optionally selects an already-installed
runtime such as gVisor. Without it, the cluster's default runtime applies:
**OpenSandbox's resource model alone does not provide a gVisor/VM boundary.**
The generated browser pod does not mount ServiceAccount credentials.

Idle reaping deletes the BatchSandbox and its owned pod. No warm Pools,
tasks, snapshots, or pause/resume are used; repeat calls reuse browser state
only while that sandbox stays alive. See the
[deployment guide](../deploy/examples/opensandbox/README.md) for the checked
upstream release, installation, namespace RBAC, browser image, and two-port
NetworkPolicies. OpenSandbox is not yet a kind/bench harness target, and no
historical timing below should be interpreted as its performance.

## Bench harness and results

`test/bench.sh` exercises three scenarios per backend. The table below is
historical; see the [release-upgrade results](blog/sandbox-updates-2026-10.md)
for the current four-backend rerun, including the KARS limitation.

| Scenario   | What it measures |
|------------|------------------|
| `cold`     | First request after the prior session is wiped: full Ensure (CreateActor + ResumeActor + readiness probe for substrate; CreateClaim + bind for sandboxclaim). |
| `warm`     | Second request reusing the cached session: just the proxy hop + WS upgrade. |
| `restore`  | Delete/recreate for sandboxclaim, isola and KARS. For substrate: restart the proxy first, suspend and verify the actor, then measure request-triggered resume. |

The bench's Playwright client (`test/playwright-scripts.yaml`) emits a
single `BENCH {…}` JSON line with per-phase timings:

- `connect_ms` — `chromium.connect(wsEndpoint)` round-trip (includes
  Ensure + WS upgrade + handshake).
- `newPage_ms` — `browser.newContext().newPage()` after connect.
- `goto_ms`    — `page.goto(targetURL)` to an in-cluster `whoami` upstream.
- `total_ms`   — wall-clock total of the three above.

### Results

Historical run on Colima 16 GiB / 6 CPU, kind 1.33, arm64. All nine scenarios
passed in that older setup. These are not v0.5 restore measurements.

| backend       | scenario | result | connect_ms | newPage_ms | goto_ms | total_ms |
|---------------|----------|--------|-----------:|-----------:|--------:|---------:|
| agent-sandbox | cold     | PASS   |        579 |        192 |      34 |      805 |
| agent-sandbox | warm     | PASS   |         23 |         23 |      13 |       59 |
| agent-sandbox | restore  | PASS   |        544 |         37 |      14 |      595 |
| openshell     | cold     | PASS   |        556 |         42 |      19 |      617 |
| openshell     | warm     | PASS   |         23 |         32 |      13 |       68 |
| openshell     | restore  | PASS   |        549 |         47 |      16 |      612 |
| substrate     | cold     | PASS   |       3610 |         72 |      33 |     3715 |
| substrate     | warm     | PASS   |         29 |         48 |      27 |      104 |
| substrate     | restore  | PASS   |        133 |         50 |      15 |      198 |

Reading the numbers:

- **Warm is dominated by the WS handshake** for all three backends (~20–30ms
  connect, ~30–50ms newPage, ~15–30ms goto). The proxy-hop itself adds
  single-digit ms.
- **agent-sandbox / openshell cold ≈ 550–600ms**: the SandboxClaim controller
  binds the warm pod almost immediately, so most of the time is the WS
  handshake to a Playwright server that was already serving.
- **substrate cold is ~6× higher** (3.6s) because boot-from-spec actually
  starts Node + Chromium from scratch in a fresh gVisor sandbox. There is no
  warm pool of pre-booted actors — substrate's pool is pre-booted *worker
  pods* (ateom + gVisor) that still need to launch the user workload.
- **substrate restore is fast** (198ms) because the bench suspends and
  immediately re-resumes on the *same* worker pod; the OCI bundle is still
  laid out and Node spins up quickly.
- **agent-sandbox / openshell restore ≈ cold** because for SandboxClaim there
  is no snapshot — the bench wipes the claim and lets the controller bind a
  fresh warm pod.

### Reproducing

```sh
# Bring up all kind clusters (one-time per machine)
./test/harness.sh up                            # 'playwright-proxy' cluster for sandboxclaim
./test/harness.sh e2e                           # browser WS + MCP, agent-sandbox
./test/harness.sh up-substrate                  # pinned substrate release, 'kind' cluster
./test/harness.sh test substrate                # browser worker + API template
./test/harness.sh up-kars                       # KARS cluster with controller
./test/harness.sh test kars                     # records the known private-fixture failure
./test/harness.sh up-isola                      # isola cluster with operator (gVisor RuntimeClass)
./test/harness.sh test isola

# Run the full bench
./test/bench.sh agent-sandbox
./test/bench.sh substrate                       # substrate only
./test/bench.sh kars                            # KARS only
./test/bench.sh isola                           # isola only
```

The current harness does not flush storage caches or recycle workers between
measurements. Images and worker-side bundles may remain cached; current
release results must be interpreted with that limitation.

## Caveats

- Source-IP identity assumes in-cluster pod→ClusterIP traffic. Going through
  an Ingress, LB, or `externalTrafficPolicy: Cluster` Service loses the source
  IP — the proxy will return 403 because it can't identify the caller.
- `hostNetwork` clients share the node IP and cannot be identified; reject
  them at the pod-admission layer or layer in SPIFFE / token validation.
- Label values must satisfy Kubernetes label constraints (≤63 chars,
  `[a-zA-Z0-9._-]`). For longer/free-form ids, hash into the label and stash
  the original in an annotation. isola's Sandbox CRD has an even tighter
  constraint — `metadata.name` is capped at 47 chars — so `internal/backend/isola.go`'s
  `isolaName` hashes into the CR name itself when `"pw-" + id` would exceed it
  (see the [isola](#isola) section).
- Substrate v0.5 rejects `SUBSTRATE_FORCE_BOOT=true`; the old workaround is
  historical only. Configure snapshot fidelity on the API ActorTemplate.
