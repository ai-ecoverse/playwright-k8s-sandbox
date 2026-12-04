# OpenSandbox backend

[OpenSandbox](https://aaif.io/projects/opensandbox) is another implementation
option alongside agent-sandbox, OpenShell, isola, KARS, and substrate.
Set `BACKEND=opensandbox` to create one
`sandbox.opensandbox.io/v1alpha1` **BatchSandbox** per `playwright-id` in the
proxy's namespace. This adapter uses the Kubernetes controller directly, not
the lifecycle REST API, SDK, ingress gateway, or Fast Sandbox runtime.

The API contract was checked against upstream **release-1.3.0**:
[resource types](https://github.com/opensandbox-group/OpenSandbox/blob/release-1.3.0/kubernetes/apis/sandbox/v1alpha1/batchsandbox_types.go),
[readiness](https://github.com/opensandbox-group/OpenSandbox/blob/release-1.3.0/kubernetes/internal/controller/batchsandbox_status.go),
and [endpoint annotations](https://github.com/opensandbox-group/OpenSandbox/blob/release-1.3.0/kubernetes/pkg/utils/endpoints.go).
No live-cluster benchmark results are claimed for this adapter.

## Install the controller

Install the base CRDs and controller once per cluster. From a separate upstream
checkout (do not run these Helm commands a second time on a shared installation):

```sh
git clone --branch release-1.3.0 --depth 1 \
  https://github.com/opensandbox-group/OpenSandbox.git
cd OpenSandbox
helm install opensandbox-base manifests/charts/base
helm install opensandbox-controller manifests/charts/controller \
  --namespace opensandbox-system --create-namespace
kubectl -n opensandbox-system rollout status \
  deployment/opensandbox-controller-manager --timeout=180s
```

See the [upstream Kubernetes deployment guide](https://github.com/opensandbox-group/OpenSandbox/blob/release-1.3.0/docs/deployment/index.md)
for chart configuration and image registry overrides. The REST server and
gateway in that full-stack guide are unnecessary for this in-cluster,
direct-CRD adapter. If the controller's namespace watch list is restricted,
include the namespace where this proxy and its sandboxes run.

## Build the browser image and deploy the proxy

Use the repository's shared dual-protocol browser image: it contains
`/server.js`, globally installed Playwright, Chromium under `/ms-playwright`,
and `@playwright/mcp`. A stock Playwright image alone does not satisfy this
entrypoint contract.

From this repository's root, substitute a registry/tag your cluster can pull:

```sh
BROWSER_IMAGE=registry.example.com/playwright-browser:opensandbox
docker build -t "$BROWSER_IMAGE" -f test/playwright-substrate.Dockerfile test
docker push "$BROWSER_IMAGE"

NAMESPACE=playwright-opensandbox
kubectl create namespace "$NAMESPACE"
for file in deploy/rbac.yaml deploy/examples/opensandbox/rbac.yaml \
  deploy/proxy.yaml deploy/examples/opensandbox/networkpolicy.yaml; do
  sed "s/NAMESPACE/$NAMESPACE/g" "$file" | kubectl apply -f -
done
kubectl -n "$NAMESPACE" set env deployment/playwright-proxy \
  BACKEND=opensandbox OPENSANDBOX_IMAGE="$BROWSER_IMAGE" \
  SANDBOX_PORT=9222 SANDBOX_MCP_PORT=9223 ENSURE_TIMEOUT=180s
kubectl -n "$NAMESPACE" rollout status deployment/playwright-proxy
```

The base deployment initially selects SandboxClaim; set the environment before
sending client traffic. Use a proxy image built from a revision containing the
OpenSandbox adapter, and pin production image digests. The additional
namespace-scoped Role grants only BatchSandbox get/list/create/delete;
the base Role provides the caller-pod informer permissions.

| Variable | Meaning |
|---|---|
| `BACKEND=opensandbox` | Select this adapter |
| `OPENSANDBOX_IMAGE` | Required browser image with `/server.js` |
| `OPENSANDBOX_RUNTIME_CLASS` | Optional installed Kubernetes RuntimeClass; unset uses the cluster default |
| `SANDBOX_PORT` | Native WebSocket listener; default `9222` |
| `SANDBOX_MCP_PORT` | Optional separate MCP HTTP listener, e.g. `9223`; unset/`0` disables MCP startup and retains the common same-port routing fallback |
| `ENSURE_TIMEOUT` | Provisioning budget; increase from the default `30s` for cold pulls |

When enabled, the MCP port must differ from the native WebSocket port. The
shared server starts MCP before opening the WebSocket listener, so its TCP
readiness probe gates both protocols. If you change ports, change both
NetworkPolicies in `networkpolicy.yaml` to match.

**Isolation is a deployment choice:** OpenSandbox does not automatically make
these pods gVisor- or VM-isolated. For gVisor, install and verify the runtime on
every eligible node, then set `OPENSANDBOX_RUNTIME_CLASS` to that RuntimeClass
name. The adapter does not install runtimes, request privileged containers,
or mount service account credentials into browser pods. The bundled browser
launches Chromium with `--no-sandbox`; choose appropriate runtime and network
boundaries before browsing untrusted content.

The companion NetworkPolicies restrict browser ingress to same-namespace proxy
pods and permit proxy egress on both browser ports. They require a
NetworkPolicy-capable CNI; other additive policies can grant broader access.
They do **not** restrict browser egress: supply destination-scoped DNS/web
egress rules appropriate to your workload, particularly on private networks.
The base proxy policy can be applied separately; the companion egress policy
adds its otherwise-missing MCP port permission.

## Lifecycle and verification

`Ensure` idempotently creates `spec.replicas=1` with an on-demand pod template,
waits for current-generation `phase=Succeed`, `ready=1`, and `Ready=True`,
then reads the single pod IP from the controller's JSON
`sandbox.opensandbox.io/endpoints` annotation. A ready phase can precede that
annotation; the adapter waits for both. Browser HTTP and WebSocket traffic go
directly to that IP, without gateway authentication headers. Unmanaged or
wrong-identity CRs are not adopted or deleted.

Clients use the normal `playwright-id` pod label and
`playwright-proxy:9000` address. After a labelled client connects:

```sh
kubectl -n "$NAMESPACE" get batchsandboxes,pods
kubectl -n "$NAMESPACE" get batchsandboxes \
  -l playwright-proxy/managed=true -o yaml
kubectl -n "$NAMESPACE" logs deployment/playwright-proxy --tail=50
```

Check `status.observedGeneration`, `status.conditions`, and the endpoints
annotation on a sandbox if provisioning times out. `Failed` or `Completed`
phases surface errors rather than returning an unusable endpoint.

Sessions stay sticky while alive. Idle reaping calls `Delete` on the CR;
the controller removes its pods and the next request starts a fresh browser.
This adapter does not use warm Pools, tasks, pause/resume, or snapshots.
OpenSandbox's upstream support for those features is not a promise of browser
state persistence here. The existing kind/bench harness does not yet include
an OpenSandbox target; historical results cover the older integrations only.
