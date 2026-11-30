# MCP discovery (POC)

Gateway-controller discovers MCP 2026-07-28 tools from a ConfigMap and publishes
an aggregate catalog and Praxis configuration to another ConfigMap. No MCPServer
CRD, Tenant binding, AIGateway lowering, or Proxy generation is involved.

```text
input ConfigMap (servers.yaml)
        │
        ▼
gateway-controller ── tools/list ──► MCP servers
        │
        ▼
output ConfigMap (catalog-<hash>.json + praxis.yaml + discovery.yaml)
        │ directory mount
        ▼
Praxis: mcp_poc classify → policy → mcp_poc respond → router → load_balancer
```

Discovery is control plane only. Praxis continues using its loaded configuration
when discovery is unavailable. The PPE policy remains hand-written and mounted
separately; discovery neither generates policy nor authorizes client requests.

## ConfigMap contract

Annotate an input ConfigMap with `mcp.praxis.io/output-configmap`. Its value names
the output ConfigMap in the **same namespace**. Put the existing discovery YAML
under `data.servers.yaml`:

```yaml
apiVersion: v1
kind: ConfigMap
metadata:
  name: mcp-discovery
  namespace: mcp-poc
  annotations:
    mcp.praxis.io/output-configmap: mcp-rendered
data:
  servers.yaml: |
    listener:
      address: 0.0.0.0:8080
      path: /mcp
    policy:
      configPath: /policy/policy.yaml
      allowPrivateIdp: true
    allowPrivateEndpoints: true
    servers:
      - name: alpha
        url: http://alpha:3001/mcp
        prefix: alpha_
      - name: beta
        url: http://beta:3002/mcp
        prefix: beta_
```

Only annotated ConfigMaps in the manager's configured namespace allowlist are
eligible. The controller cache and reconciliation gate both enforce that scope.
The deployment defaults `MCP_DISCOVERY_NAMESPACES` to the manager pod's own
namespace; set `MCP_DISCOVERY_NAMESPACES=team-a,team-b` to allow other trusted
namespaces. ConfigMap permissions are granted with namespace-local RoleBindings,
not a cluster-wide ConfigMap binding. For each additional namespace, bind
`gateway-controller-mcp-discovery-configmap-role` to the manager service account
there; the kind manifest below shows the cross-namespace binding.

The namespace list is required at startup; local runs without `POD_NAMESPACE`
must set `MCP_DISCOVERY_NAMESPACES` explicitly. An empty or invalid list fails
closed instead of creating a cluster-wide ConfigMap cache.

An allowed namespace is a trust boundary: anyone who can write an input ConfigMap
there can cause outbound requests from the controller and configure Praxis
upstreams. Restrict input write access to gateway administrators and constrain
controller egress to intended MCP backends. A ConfigMap annotation is opt-in, not
authorization.

The output is controlled by the input ConfigMap; an unrelated existing ConfigMap
is never adopted or overwritten. Controller-owned ConfigMaps cannot be sources.

The manager defaults to leader election and polls every 30 seconds. Set
`--mcp-discovery-interval=5s` for the demo. `--mcp-catalog-directory=/rendered`
sets the path **inside Praxis**, not a directory on the controller host.

The output has three kinds of file:

- `catalog-<sha256[:12]>.json`: the aggregate `mcp_poc` catalog, preserving raw
  tool definitions.
- `praxis.yaml`: the ordered filter chain, one route and cluster per included
  server, and references to the catalog and policy paths.
- `discovery.yaml`: the nonsecret source configuration snapshot used to recover
  last-good server identities after a controller restart. Praxis does not read it.

Mount the **whole output ConfigMap as a directory**, not through `subPath` and
not with a fixed list of keys: the catalog filename changes with its content.
The catalog and referencing configuration are published in one ConfigMap update.
Kubernetes projects the update asynchronously; allow for kubelet propagation
rather than expecting the discovery polling interval to bound reload latency.

`mcp_poc` only reads its catalog when the chain is built. The content hash changes
`praxis.yaml`, triggering the Praxis watcher to rebuild that chain. Changing a
catalog in place without changing the configuration would not reload it.

## Failure and update behavior

- Invalid tool names, non-object/missing `inputSchema`, and duplicate exposed names
  are dropped before publication because one invalid entry rejects the entire
  catalog in `mcp_poc`.
- A failed server retains its last-good tools only when both its name and URL
  still match. A prefix change is reapplied and validated. A changed URL never
  inherits another endpoint's cached tools.
- The last-good catalog is recovered from the owned output after controller
  restart. Healthy servers can update while another server is unavailable.
- An unavailable server with no previous entry is omitted. If every server fails
  on initial discovery, no output is created. With an existing output, deliberate
  removals or endpoint replacements still take effect even during an outage.
- Removing a server from the input removes it from the aggregate. An explicit
  `servers: []` publishes an empty catalog and removes all server routes.
- Invalid input or invalid recovery data leaves the previous output untouched.
  Failures are logged and reported as Kubernetes Events on the input ConfigMap.
- Identical output is not rewritten. Snapshot changes can update the ConfigMap
  without changing `praxis.yaml` or its catalog hash.
- Removing the opt-in annotation stops discovery and leaves the output in place.
  Deleting the input lets Kubernetes garbage-collect its owned output. Renaming
  the output annotation creates a new owned output; it does not switch existing
  pod mounts or delete the previous output.

The namespace is the configuration grouping for this POC, not an implementation
of the proposed Tenant API. Prefixes are explicit; no new prefix-default API is
introduced. ConfigMaps retain Kubernetes' 1 MiB limit; a rejected write preserves
the previous object. No custom response-size or tool-count limits are added.

Upstream credentials, custom upstream CAs, pagination, session-based protocols,
`list_changed` notifications, and policy generation are not supported. Never put
credentials in this ConfigMap. Endpoint userinfo, query strings and fragments are
rejected, and discovery does not follow HTTP redirects. Client authentication
remains the responsibility of PPE.

## Run on the existing kind demo

Requires the `praxis-mcp-poc` cluster, namespace `mcp-poc`, alpha/beta stateless
servers, Keycloak, `mcp-policy`, `keycloak-tls`, and the image
`localhost/praxis-ai-mcp-poc:poc` containing David's `mcp_poc` filter.

Build and deploy gateway-controller using the repository's normal deployment
workflow, explicitly selecting the demo context. For example:

docker build -t localhost/gateway-controller:mcp-discovery .
kind load docker-image localhost/gateway-controller:mcp-discovery --name praxis-mcp-poc
make deploy IMG=localhost/gateway-controller:mcp-discovery KUBECTL='kubectl --context kind-praxis-mcp-poc'
kubectl --context kind-praxis-mcp-poc apply -f hack/mcp-discovery/kind-controller.yaml
kubectl --context kind-praxis-mcp-poc -n gateway-controller-system set env deployment/gateway-controller-controller-manager MCP_DISCOVERY_NAMESPACES=mcp-poc
kubectl --context kind-praxis-mcp-poc -n gateway-controller-system patch deployment/gateway-controller-controller-manager --type=json -p='[{"op":"add","path":"/spec/template/spec/containers/0/args/-","value":"--mcp-discovery-interval=5s"}]'
kubectl --context kind-praxis-mcp-poc -n gateway-controller-system rollout status deployment/gateway-controller-controller-manager
kubectl --context kind-praxis-mcp-poc -n mcp-poc rollout status deployment/praxis-mcp
```

The demo manifest replaces the discovery init container and sidecar with a single
Praxis container mounting `mcp-rendered`. A new pod waits for the controller to
create that ConfigMap. The existing `praxis-mcp` Service is retained.

Keycloak needs a CA plus a separately signed leaf certificate; a self-signed leaf
is rejected by rustls. Praxis uses `SSL_CERT_FILE=/keycloak-ca/ca.crt`. Kubernetes
Service hostnames need per-cluster `trusted_private_endpoints`; the renderer adds
them when `allowPrivateEndpoints` is enabled. That flag alone only covers IP
literals. Private endpoint/IdP allowances in these examples are for the demo.

Local recovery assets from the previous demo may be in
`hack/mcp-discovery/kind/`. They are ignored by Git, include private test keys,
and are historical backups, not the controller deployment recipe.

## Standalone CLI

The original CLI remains available for local testing using the same library:

```console
mkdir -p /tmp/mcp
go run ./cmd/mcp-discovery -config hack/mcp-discovery/servers.yaml -out /tmp/mcp/praxis.yaml
$PRAXIS -t -c /tmp/mcp/praxis.yaml
$PRAXIS -c /tmp/mcp/praxis.yaml
go run ./cmd/mcp-discovery -config hack/mcp-discovery/servers.yaml -out /tmp/mcp/praxis.yaml -interval 5s
```

The CLI writes the catalog first, then atomically replaces `praxis.yaml`, then
removes stale catalogs. It retains last-good catalogs within its polling process;
only the controller restores them across process restarts. A one-shot invocation
returns an error if any discovery failed, even when a partial aggregate was
published.

## Verification

Run `make lint`, `make test-unit`, and `make test-integration`. The discovery
integration tests use envtest and an HTTP upstream; they do not require Praxis.

On kind, use `hack/mcp-discovery/mcp.sh` with `TOKEN` set to a demo user's bearer
token. Verify unauthenticated rejection, both servers' prefixed tools and calls,
limited-user filtering/denial, and unknown-tool rejection. Add a tool through the
stateless server's `POST /admin/addTool`, then wait for discovery and ConfigMap
projection. Confirm the tool appears with an unchanged Praxis pod UID and restart
count. Observe the output ConfigMap's resourceVersion across unchanged polls;
it must remain stable. Stop discovery and confirm Praxis still serves its loaded
catalog.

Verified on the existing kind demo with the controller polling every 5 seconds:

| Check | Result |
| --- | --- |
| No token | HTTP 401, `auth.missing_credential` |
| `demo` listing | 8 prefixed tools from alpha and beta |
| `demo` calls | Both hello tools and server-exclusive probe tools succeeded |
| `limited` listing/call | Only `alpha_hello_world`; beta call returned `-32003` |
| Unknown tool | `-32602` |
| Tools added upstream | Visible after 24 seconds; same Praxis pod and restart count |
| Unchanged discovery | Output resourceVersion unchanged over 16 seconds, at least 3 polls |
| Controller stopped | Praxis continued listing tools and calling alpha |
| Controller restarted while beta was down | Last-good catalog and output resourceVersion retained; warning Event emitted |
| Beta recovered | Fresh catalog published, including removal of the reset probe tool |

The isolated projected-volume experiment also reloaded without a restart, taking
72 seconds. These are observed timings, not latency guarantees.
