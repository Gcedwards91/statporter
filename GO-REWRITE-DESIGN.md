# statporter Go Rewrite  -  Design Specification

**Status:** IN PROGRESS
**Target:** replaces `homelab-infra/weather-app/docker-final/statporter/` as part of the Kubernetes migration
**Estimated scope:** ~8 files created

---

## Purpose

Rewrite the Python/Flask `statporter` Prometheus exporter in Go, targeting the Kubernetes deployment that replaces the current Docker Compose stack. The Python version scrapes the Docker socket directly. This version queries the Kubernetes API.

**Why the rewrite:**

- The Docker socket is not available inside a Kubernetes pod in the same way  -  no Docker daemon to query
- Go produces a statically linked binary; the final Docker image can be distroless or scratch with no runtime dependency overhead (no Python, no Flask, no Gunicorn)
- A single goroutine-based collection loop replaces the ThreadPoolExecutor approach with less overhead
- This is the version of statporter that ships with the homelab-infra K8s stack on AWS EKS

**Feature parity target:** same 7 metrics, same `/metrics` and `/healthz` endpoints, same OTel tracing, same background collection loop behavior, same stale label cleanup semantics.

---

## Background Required

Before implementing, read:

- `CLAUDE.md`  -  module path, metrics table, configuration, gotchas, open design decision on metric source
- `homelab-infra/weather-app/docker-final/statporter/statporter.py`  -  authoritative behavioral reference for metric logic and the stale cleanup pattern
- `homelab-infra/CLAUDE.md`  -  stack architecture, existing PromQL alert expressions that reference statporter metrics by `name=` (these will break and need updates)
- `homelab-infra/weather-app/docker-final/prometheus/rules/alerts.yml`  -  the `DemoContainerDown` and `DemoContainerHighCPU` alert expressions that depend on statporter label values
- `homelab-infra/TRACE_LOGS_DESIGN.md`  -  how OTel was wired into the Python version; the Go version follows the same TracerProvider → BatchSpanProcessor → OTLPSpanExporter pattern

---

## Architecture

```
                        Kubernetes Cluster
                        ┌──────────────────────────────────────────────┐
                        │                                              │
                        │   statporter (Deployment)                    │
                        │   ┌───────────────────────────────────────┐  │
                        │   │  background collector goroutine       │  │
                        │   │    │                                  │  │
                        │   │    ├──▶ metrics-server API            │  │
                        │   │    │     (CPU + memory per container) │  │
                        │   │    │                                  │  │
                        │   │    └──▶ kubelet stats API (per node)  │  │
                        │   │          (network + blkio per pod)    │  │
                        │   │                                       │  │
                        │   │  HTTP server :9800                    │  │
                        │   │    ├── GET /metrics  (Prometheus)     │  │
                        │   │    └── GET /healthz  (liveness)       │  │
                        │   │                                       │  │
                        │   │  OTel exporter                        │  │
                        │   │    └──▶ otel-collector:4317 (gRPC)    │  │
                        │   └───────────────────────────────────────┘  │
                        │                    ▲                         │
                        │                    │ in-cluster ServiceAccount│
                        │                    │ RBAC (ClusterRole)      │
                        │                    │                         │
                        │   kube-apiserver ──┘                         │
                        │   metrics-server                             │
                        │   kubelet (per node)                         │
                        │                                              │
                        │   prometheus ──▶ statporter:9800/metrics     │
                        └──────────────────────────────────────────────┘
```

Auth model: statporter uses its in-cluster `ServiceAccount` token (automatically mounted at `/var/run/secrets/kubernetes.io/serviceaccount/`). `client-go` reads this automatically when `KUBECONFIG` is unset. For local development, set `KUBECONFIG=~/.kube/config`.

---

## Design Decisions (Resolved)

### Decision 1  -  Network and block I/O metric source

**Chosen: Option B  -  metrics-server + kubelet stats API.**

metrics-server provides CPU and memory. Network and block I/O require the kubelet stats API (`/stats/summary` per node). Feature parity is the goal; the extra complexity is contained entirely in the collector. Requires `nodes/proxy` RBAC.

---

### Decision 2  -  CPU percent computation

**Chosen: additional API call to list nodes for allocatable CPU, per node.**

Kubernetes returns CPU in nanocores, not a delta. To get percent:

```
cpu_percent = container_cpu_nanocores / pod_node_allocatable_nanocores × 100
```

List all nodes once per collection round and build a map of `node name → allocatable nanocores`. Each pod carries `pod.Spec.NodeName`  -  use that to look up the right node's CPU, not the cluster total. Summing allocatable CPU across all nodes gives the wrong denominator in multi-node clusters.

**Guard required:** if `node_allocatable_nanocores == 0`, return `0.0`.

---

### Decision 3  -  Label set

**Chosen: all three labels  -  `pod`, `namespace`, `container`.**

| Label | Value | Example |
|---|---|---|
| `pod` | Pod name | `demo-app-7d4b9c-xk2jf` |
| `namespace` | Kubernetes namespace | `default` |
| `container` | Container name within pod | `demo-container` |

**Alert strategy:** Alert expressions match on `namespace` and `container` only  -  not `pod`. Pod names are ephemeral (they change on every restart/rollout), so alerting on a specific pod name would break. Alerts fire when any container with the right name in the right namespace is missing or over threshold.

**Dashboard strategy:** Dashboards include all three labels including `pod`, so operators can see exactly which pod instance is the problem when multiple replicas exist or when a new pod starts.

This is a **breaking change** for every PromQL query and alert expression in `homelab-infra` that uses `name=`. See the Migration Path section for updated expressions.

---

## Part 1  -  Module Scaffolding

### `go.mod`

```
module github.com/Gcedwards91/statporter

go 1.22

require (
    k8s.io/client-go v0.30.0
    k8s.io/api v0.30.0
    k8s.io/metrics v0.30.0
    github.com/prometheus/client_golang v1.20.0
    go.opentelemetry.io/otel v1.28.0
    go.opentelemetry.io/otel/sdk/trace v1.28.0
    go.opentelemetry.io/otel/exporters/otlp/otlptrace/otlptracegrpc v1.28.0
)
```

Pin versions before implementing. Run `go mod tidy` after adding all imports.

### Directory structure

```
statporter/
├── cmd/
│   └── statporter/
│       └── main.go
├── internal/
│   ├── collector/
│   │   └── collector.go
│   └── server/
│       └── server.go
├── deploy/
│   ├── serviceaccount.yaml
│   ├── rbac.yaml
│   ├── deployment.yaml
│   └── service.yaml
├── go.mod
├── go.sum
├── Dockerfile
├── GO-REWRITE-DESIGN.md
├── CLAUDE.md
└── README.md
```

---

## Part 2  -  Collector (`internal/collector/collector.go`)

The collector owns all Kubernetes API interaction, all Prometheus gauge state, and the background loop.

### Core types

```go
package collector

type podKey struct {
    Namespace string
    Pod       string
    Container string
}

type Collector struct {
    k8s         *kubernetes.Clientset        // core API: nodes list
    metricsClient *versioned.Clientset       // metrics-server: pod CPU/memory
    gauges      gaugeSet
    mu          sync.Mutex
    seen        map[podKey]struct{}           // tracks which label sets are live
    interval    time.Duration
}

type gaugeSet struct {
    cpuPercent    *prometheus.GaugeVec
    memBytes      *prometheus.GaugeVec
    memPercent    *prometheus.GaugeVec
    netRxBytes    *prometheus.GaugeVec
    netTxBytes    *prometheus.GaugeVec
    blkioRead     *prometheus.GaugeVec
    blkioWrite    *prometheus.GaugeVec
}
```

All seven `GaugeVec` instances use labels `["pod", "namespace", "container"]`.

### Metric registration

All gauges registered against the default Prometheus registry at `New()` time. Metric names and help strings must match the Python version exactly  -  they are what Prometheus scrapes and what alert expressions reference.

| Go gauge field | Metric name | Help |
|---|---|---|
| `cpuPercent` | `container_cpu_percent` | CPU usage percentage per container |
| `memBytes` | `container_memory_usage_bytes` | Memory usage in bytes per container |
| `memPercent` | `container_memory_percent` | Memory usage percentage per container |
| `netRxBytes` | `container_network_receive_bytes_total` | Cumulative network bytes received per container |
| `netTxBytes` | `container_network_transmit_bytes_total` | Cumulative network bytes transmitted per container |
| `blkioRead` | `container_blkio_read_bytes_total` | Cumulative block I/O bytes read per container |
| `blkioWrite` | `container_blkio_write_bytes_total` | Cumulative block I/O bytes written per container |

### Collection logic

`collect()` runs one full round:

1. **Fetch node allocatable CPU**  -  list all nodes via core API. Build a map of `node name → allocatable nanocores` from `node.Status.Allocatable["cpu"]`. Used to look up the correct denominator per pod via `pod.Spec.NodeName`. If the list fails, log the error and return early  -  do not write partial metrics.

2. **Fetch pod metrics**  -  call metrics-server `MetricsV1beta1().PodMetricses("").List()` across all namespaces. For each container in each pod: compute CPU % and populate memory bytes and percent.

3. **Fetch kubelet stats**  -  for each node, call `GET /api/v1/nodes/{name}/proxy/stats/summary` via the core REST client. Parse the response for pod-level network stats and container-level blkio stats.

4. **Update gauges**  -  for each pod/container found, call `gauge.With(labels).Set(value)` for all seven metrics.

5. **Stale cleanup**  -  diff `seen` (label sets from the previous round) against `current` (label sets found this round). For any key in `seen` but not `current`: call `gauge.Delete(labels)` on all seven gauges. Update `seen = current`.

The `mu` lock must be held while updating gauges and `seen` to prevent a concurrent `/metrics` scrape from reading a partially-updated state.

### Background loop

```go
func (c *Collector) Run(ctx context.Context) {
    // loop: collect, sleep for interval minus elapsed, repeat until ctx cancelled
}
```

The loop subtracts collection time from the sleep duration  -  same pattern as the Python version's `time.sleep(max(0.0, SCRAPE_INTERVAL - elapsed))`. This prevents slow collection rounds from causing back-to-back scrapes.

### Kubelet stats API

The kubelet stats endpoint returns a `StatsSummary` struct. The relevant fields:

```
NodeStats.Pods[].PodRef.Name        → pod label
NodeStats.Pods[].PodRef.Namespace   → namespace label
NodeStats.Pods[].Network.RxBytes    → net_rx (pod-level, sum across containers)
NodeStats.Pods[].Network.TxBytes    → net_tx (pod-level, sum across containers)
NodeStats.Pods[].Containers[].Name  → container label
NodeStats.Pods[].Containers[].Rootfs.UsedBytes → blkio approximation (see note)
```

> **Note on blkio:** The kubelet stats API does not expose read/write I/O separately in the same way as Docker's `blkio_stats`. The `Rootfs.UsedBytes` and `Logs.UsedBytes` fields represent disk space, not I/O throughput. If the kubelet stats API cannot provide separate read/write blkio counters, set both `blkio_read` and `blkio_write` to `0` and document the deviation from the Python version. Verify the response schema against the actual kubelet before committing to this approach.

### Label value normalization

Container names in Kubernetes can contain hyphens. Normalize to underscores for Prometheus label values  -  same rule as the Python version:

```go
func normalizeName(s string) string {
    return strings.ReplaceAll(s, "-", "_")
}
```

Apply to all three label values: `pod`, `namespace`, `container`.

---

## Part 3  -  HTTP Server (`internal/server/server.go`)

Two endpoints, standard `net/http`.

### `GET /metrics`

Use `promhttp.Handler()` from `github.com/prometheus/client_golang/prometheus/promhttp`. No locking needed  -  the Prometheus client library is thread-safe for scrapes. The collector's `mu` lock protects gauge writes, but reads via `promhttp.Handler()` are safe concurrently.

### `GET /healthz`

Calls a lightweight Kubernetes API method  -  `ServerVersion()` or a discovery endpoint  -  to verify the API server is reachable. Returns `200 ok` on success, `503 service unavailable` on any error. This is what the Dockerfile `HEALTHCHECK` uses.

```go
func (s *Server) healthz(w http.ResponseWriter, r *http.Request) {
    if _, err := s.k8s.Discovery().ServerVersion(); err != nil {
        http.Error(w, "kubernetes api unavailable", http.StatusServiceUnavailable)
        return
    }
    fmt.Fprintln(w, "ok")
}
```

### Server struct

```go
type Server struct {
    k8s  *kubernetes.Clientset
    port string
}

func (s *Server) ListenAndServe() error
```

---

## Part 4  -  OTel Instrumentation

The Go OTel SDK uses a different wiring pattern than the Python version, but the outcome is the same: spans exported via OTLP gRPC to `otel-collector:4317`.

### Provider setup (in `main.go`)

```go
func initTracer(ctx context.Context) (*sdktrace.TracerProvider, error) {
    exporter, err := otlptracegrpc.New(ctx)  // reads OTEL_EXPORTER_OTLP_ENDPOINT from env
    if err != nil {
        return nil, err
    }
    tp := sdktrace.NewTracerProvider(
        sdktrace.WithBatcher(exporter),
        sdktrace.WithResource(resource.NewWithAttributes(
            semconv.SchemaURL,
            semconv.ServiceNameKey.String("statporter"),
        )),
    )
    otel.SetTracerProvider(tp)
    return tp, nil
}
```

Call `tp.Shutdown(ctx)` deferred in `main` after the server returns.

### Span around collection

In `collector.go`, wrap `collect()` with a manual span to expose collection timing in Grafana Tempo  -  mirrors the Python version's optional span:

```go
tracer := otel.Tracer("statporter/collector")

func (c *Collector) collect(ctx context.Context) {
    ctx, span := tracer.Start(ctx, "collect_metrics")
    defer span.End()
    // ... collection logic
}
```

If `OTEL_EXPORTER_OTLP_ENDPOINT` is unset, `otlptracegrpc.New()` will fail. Handle this gracefully: if the endpoint is not configured, skip tracer setup entirely and use a no-op provider. This allows running without an otel-collector (e.g., local dev).

---

## Part 5  -  Entry Point (`cmd/statporter/main.go`)

`main.go` wires together client construction, collector, server, and OTel. It owns all environment variable reads.

### Startup sequence

1. Read env vars: `SCRAPE_INTERVAL` (default `10`), `PORT` (default `9800`), `OTEL_EXPORTER_OTLP_ENDPOINT`
2. Build Kubernetes client: try `rest.InClusterConfig()` first; fall back to `clientcmd.BuildConfigFromFlags("", os.Getenv("KUBECONFIG"))` if that fails
3. Init OTel tracer provider (skip if endpoint unset)
4. Create `Collector`, register gauges
5. Launch `collector.Run()` in a goroutine
6. Create `Server`, call `ListenAndServe()`
7. On signal (SIGTERM, SIGINT): shutdown tracer provider, exit

### Config table

| Env var | Default | Read by |
|---|---|---|
| `SCRAPE_INTERVAL` | `10` | `main.go` |
| `PORT` | `9800` | `main.go` |
| `OTEL_EXPORTER_OTLP_ENDPOINT` | _(unset)_ | OTel SDK (automatic) |
| `OTEL_SERVICE_NAME` | `statporter` | OTel SDK (automatic; override the `resource` default if needed) |
| `KUBECONFIG` | _(unset)_ | `main.go` (out-of-cluster fallback) |

---

## Part 6  -  Dockerfile

Multi-stage build. Builder stage compiles the binary; final stage is distroless.

```dockerfile
FROM golang:1.22-alpine AS builder
WORKDIR /app
COPY go.mod go.sum ./
RUN go mod download
COPY . .
RUN CGO_ENABLED=0 GOOS=linux go build -o statporter ./cmd/statporter

FROM gcr.io/distroless/static-debian12
LABEL maintainer="George Edwards gcedwards91@gmail.com"
LABEL description="Custom Prometheus exporter for Kubernetes container metrics."
COPY --from=builder /app/statporter /statporter
EXPOSE 9800
HEALTHCHECK --interval=30s --timeout=5s --start-period=15s --retries=3 \
  CMD ["/statporter", "-healthcheck"]
ENTRYPOINT ["/statporter"]
```

> **Note on HEALTHCHECK:** distroless has no shell and no `curl`. Implement a `-healthcheck` flag in `main.go` that makes a single HTTP GET to `http://localhost:{PORT}/healthz` and exits `0` or `1`. This is how distroless images handle `HEALTHCHECK`. Alternatively, accept a `GET /healthz` response directly in the `CMD` using the binary itself as the checker. Decide which approach before implementing.

`CGO_ENABLED=0` is required for the binary to run in distroless (no glibc). `GOOS=linux` ensures cross-compilation works if building on macOS.

---

## Part 7  -  Kubernetes Manifests (`deploy/`)

### `deploy/serviceaccount.yaml`

```yaml
apiVersion: v1
kind: ServiceAccount
metadata:
  name: statporter
  namespace: default
```

### `deploy/rbac.yaml`

```yaml
apiVersion: rbac.authorization.k8s.io/v1
kind: ClusterRole
metadata:
  name: statporter
rules:
  # Core API: list pods (for container enumeration) and nodes (for allocatable CPU)
  - apiGroups: [""]
    resources: ["pods", "nodes"]
    verbs: ["get", "list"]
  # Kubelet stats API: required for network and blkio metrics
  - apiGroups: [""]
    resources: ["nodes/proxy"]
    verbs: ["get"]
  # Metrics API: pod and container CPU/memory via metrics-server
  - apiGroups: ["metrics.k8s.io"]
    resources: ["pods", "nodes"]
    verbs: ["get", "list"]
---
apiVersion: rbac.authorization.k8s.io/v1
kind: ClusterRoleBinding
metadata:
  name: statporter
subjects:
  - kind: ServiceAccount
    name: statporter
    namespace: default
roleRef:
  kind: ClusterRole
  name: statporter
  apiGroup: rbac.authorization.k8s.io
```

> **Note:** `nodes/proxy` is the permission that allows calling the kubelet's `/stats/summary` endpoint via the API server. If network and blkio metrics are dropped (Decision 1 Option A), remove the `nodes/proxy` rule.

### `deploy/deployment.yaml`

```yaml
apiVersion: apps/v1
kind: Deployment
metadata:
  name: statporter
  namespace: default
  labels:
    app: statporter
spec:
  replicas: 1
  selector:
    matchLabels:
      app: statporter
  template:
    metadata:
      labels:
        app: statporter
    spec:
      serviceAccountName: statporter
      containers:
        - name: statporter
          image: burningstar4/statporter:latest
          ports:
            - containerPort: 9800
          env:
            - name: SCRAPE_INTERVAL
              value: "10"
            - name: OTEL_EXPORTER_OTLP_ENDPOINT
              value: "http://otel-collector:4317"
            - name: OTEL_SERVICE_NAME
              value: "statporter"
          resources:
            limits:
              cpu: "250m"
              memory: "128Mi"
            requests:
              cpu: "50m"
              memory: "32Mi"
          livenessProbe:
            httpGet:
              path: /healthz
              port: 9800
            initialDelaySeconds: 15
            periodSeconds: 30
            timeoutSeconds: 5
          readinessProbe:
            httpGet:
              path: /healthz
              port: 9800
            initialDelaySeconds: 5
            periodSeconds: 10
```

> No `hostNetwork: true` or Docker socket volume mount needed  -  this is the key architectural difference from the Compose version.

### `deploy/service.yaml`

```yaml
apiVersion: v1
kind: Service
metadata:
  name: statporter
  namespace: default
  labels:
    app: statporter
spec:
  selector:
    app: statporter
  ports:
    - name: metrics
      port: 9800
      targetPort: 9800
  type: ClusterIP
```

Prometheus scrapes `statporter.default.svc.cluster.local:9800/metrics`. If using the prometheus-operator, add a `ServiceMonitor` resource instead of a static scrape config.

---

## Part 8  -  Unit Tests

No stack, no Kubernetes cluster required. Mirror the Python unit test approach: mock the API clients, test the pure logic functions directly.

### Test targets

| File | What to test |
|---|---|
| `internal/collector/collector_test.go` | CPU percent formula (nanocores → percent, zero allocatable guard), memory percent formula, `normalizeName()` (hyphens→underscores), stale label cleanup (keys present in `seen` but not `current` are deleted), nil/empty kubelet stats response produces `(0, 0)` for network and blkio |
| `internal/server/server_test.go` | `/healthz` returns 200 when API reachable, `/healthz` returns 503 when API call fails |

### Test conventions

- File names include the package they test (consistent with homelab-infra CI label detection convention)
- No `__init__.py` equivalent needed in Go (test files live alongside source)
- Use `testing` standard library only for unit tests  -  no external test framework required
- Mock Kubernetes clients using the `k8s.io/client-go/kubernetes/fake` package

---

## Part 9  -  CI Integration (homelab-infra)

When the Go rewrite is ready to replace the Python version, update the existing `docker-build-statporter.yml` workflow in `homelab-infra`:

```yaml
# homelab-infra/.github/workflows/docker-build-statporter.yml
# Change the build context from the Python source to this repo

jobs:
  build-statporter:
    steps:
      - name: Build and push statporter
        uses: docker/build-push-action@v6
        with:
          context: .   # or reference the external repo if building from homelab-infra CI
          push: true
          tags: burningstar4/statporter:latest
```

The cleanest approach is a separate workflow in this repo (`statporter`) that triggers on push to `main` and pushes the image. The homelab-infra workflow then becomes a pull-only reference.

---

## Migration Path (Python → Go)

When the Go implementation is production-ready and the Kubernetes stack is deployed:

**Step 1  -  Update alert expressions in `homelab-infra/weather-app/docker-final/prometheus/rules/alerts.yml`:**

| Alert | Old expression (Docker/name=) | New expression (K8s labels) |
|---|---|---|
| `DemoContainerDown` | `absent(container_cpu_percent{name="demo_container"})` | `absent(container_cpu_percent{namespace="default",container="demo_container"})` |
| `DemoContainerHighCPU` | `container_cpu_percent{name="demo-container"} > 80` | `container_cpu_percent{namespace="default",container="demo_container"} > 80` |

> Pod name is intentionally omitted from alert expressions  -  pod names are ephemeral and change on every restart or rollout. Alerts fire on `namespace` + `container` only.
>
> Dashboards retain all three labels (`pod`, `namespace`, `container`) so operators can see which pod instance is affected.
>
> Use underscores in label values (`demo_container`, not `demo-container`)  -  normalizeName convention.

**Step 2  -  Update Grafana dashboards:**

Any panel in `homelab-infra/grafana/dashboards/` that queries by `name=` against statporter metrics must be updated to use `pod=`, `namespace=`, `container=` label matchers.

**Step 3  -  Remove Python source:**

Retire `homelab-infra/weather-app/docker-final/statporter/` once the Go image is live and metrics are confirmed flowing in Prometheus.

**Step 4  -  Update `homelab-infra/CLAUDE.md` gotchas 10–11:**

Remove the Docker-specific gotchas (scrape interval, underscore convention for `name=`) and replace with k8s equivalents.

---

## Testing Checklist

### Unit tests (no cluster)

- [ ] `go test ./internal/...` passes with zero failures
- [ ] CPU formula: `125_000_000 nanocores / 1_000_000_000 allocatable = 12.5%`  -  verify correct
- [ ] CPU formula: `allocatable = 0` returns `0.0`, no divide-by-zero panic
- [ ] `normalizeName("demo-container")` returns `"demo_container"`
- [ ] `normalizeName("weather-app")` returns `"weather_app"`
- [ ] Stale cleanup: label set present in previous round but absent in current round triggers `GaugeVec.Delete()`
- [ ] Nil kubelet stats response produces `netRxBytes=0`, `netTxBytes=0`, `blkioRead=0`, `blkioWrite=0`
- [ ] `/healthz` returns 503 when fake k8s client returns an error

### Build verification (no cluster)

- [ ] `go build ./cmd/statporter` produces binary with no errors
- [ ] `docker build .` produces image with no errors
- [ ] Final image layer count: two stages (builder + distroless)
- [ ] `docker run --rm <image> -healthcheck` exits non-zero (no API server reachable)

### Integration (live Kubernetes cluster)

- [ ] `kubectl apply -f deploy/` succeeds with no errors
- [ ] `kubectl get pods -n default` shows statporter pod in `Running` state
- [ ] `kubectl describe pod <statporter-pod>` shows liveness/readiness probes passing
- [ ] `kubectl exec <prometheus-pod> -- wget -q -O- http://statporter.default.svc.cluster.local:9800/metrics` returns Prometheus text output
- [ ] Output contains all 7 metric names with `pod=`, `namespace=`, `container=` labels
- [ ] Stop a pod  -  within two collection rounds, its label set is absent from `/metrics`
- [ ] `absent()` PromQL fires as expected in Prometheus after pod terminates
- [ ] OTel spans appear in Grafana Tempo under service `statporter`
- [ ] `kubectl delete -f deploy/` cleans up all resources

### Migration verification (post-cutover)

- [ ] `DemoContainerDown` alert fires in Prometheus after stopping the demo pod
- [ ] `DemoContainerDown` alert resolves after restarting the demo pod
- [ ] `DemoContainerHighCPU` alert fires when demo pod CPU spikes above 80%
- [ ] Grafana unified observability dashboard shows statporter metrics with new label set
- [ ] No stale `name=` label references remain in Prometheus rules or Grafana dashboards

---

## What This Does Not Cover

- **Prometheus Operator / ServiceMonitor**  -  static scrape config is assumed. If the K8s stack deploys the prometheus-operator, a `ServiceMonitor` resource is needed. Not in scope here.
- **Horizontal scaling**  -  `replicas: 1` is correct. Multiple replicas would duplicate metrics. If HA is needed, use a leader election pattern. Deferred.
- **Tail-based trace sampling**  -  all spans are exported at 100% head-based sampling. Acceptable at homelab scale. Deferred to production tuning.
- **Separate per-namespace RBAC**  -  the `ClusterRole` covers all namespaces. If namespace isolation is required, replace with `Role` + `RoleBinding` per namespace. Deferred.
- **Metrics for system pods (`kube-system`)**  -  the collector will pick up kube-system pods unless filtered. Decide whether to filter by namespace at the implementation stage.
- **alertmanager.yml updates**  -  alerts route to a null receiver. No routing changes needed for this migration.
- **`about_me.html` hyperlink update**  -  the Grafana dashboard hyperlink references the homelab-observability dashboard. No change needed unless the dashboard UID changes.
