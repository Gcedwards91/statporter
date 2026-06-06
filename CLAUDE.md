# CLAUDE.md : statporter (Go)

Persistent context for Claude Code sessions. Read this before doing any work in this repo.

---

## Project Overview

A Go rewrite of the Python/Flask `statporter` Prometheus exporter. This version is built for the Kubernetes migration of the `homelab-infra` stack  -  the Python version scrapes the Docker socket; this one queries the Kubernetes API. Same metrics, same endpoints, different data source.

The target deployment is AWS EKS, as part of the broader `homelab-infra` Kubernetes migration. The Go binary runs as a Deployment inside the cluster and uses an in-cluster ServiceAccount to authenticate against the Kubernetes API.

**Module:** `github.com/Gcedwards91/statporter`
**Port:** `9800`
**Owner:** George "Cliff" Edwards (`gcedwards91@gmail.com`)
**DockerHub:** `burningstar4/statporter`
**GitHub:** `Gcedwards91/statporter`

The original Python source (`homelab-infra/weather-app/docker-final/statporter/statporter.py`) is the behavioral reference for metrics logic. The deployment model (Docker socket, Compose service) does not carry over.

---

## Repository Layout

```
statporter/
├── cmd/
│   └── statporter/
│       └── main.go          # entry point: wires collector, server, OTel
├── internal/
│   ├── collector/
│   │   └── collector.go     # Kubernetes API queries, gauge updates, stale cleanup
│   └── server/
│       └── server.go        # HTTP server: /metrics and /healthz handlers
├── deploy/                  # Kubernetes manifests
│   ├── deployment.yaml
│   ├── service.yaml
│   ├── serviceaccount.yaml
│   └── rbac.yaml            # ClusterRole + ClusterRoleBinding
├── go.mod
├── go.sum
├── Dockerfile
├── CLAUDE.md
└── README.md
```

---

## What It Does

statporter runs as a Deployment inside the Kubernetes cluster. It:

1. Authenticates to the Kubernetes API using the pod's in-cluster ServiceAccount token
2. On a configurable interval (default 10s), queries the Kubernetes API for per-pod/container resource metrics
3. Populates Prometheus gauges with per-container CPU, memory, network, and block I/O metrics
4. Removes label sets for pods/containers that have terminated so `absent()` PromQL alerts fire correctly
5. Exposes metrics at `GET /metrics` and a liveness check at `GET /healthz`
6. Exports OTel spans via OTLP gRPC to the otel-collector

**Open design decision  -  metric source:** The Kubernetes metrics-server API (`metrics.k8s.io/v1beta1`) provides CPU and memory for pods and containers. Network and block I/O metrics are not available from metrics-server; those require the kubelet stats API (`/api/v1/nodes/{node}/proxy/stats/summary`), which needs additional RBAC. Decide which API(s) to use before implementing the collector.

---

## Metrics

| Metric | Type | Description |
|---|---|---|
| `container_cpu_percent` | Gauge | CPU usage % (delta of cpu/precpu totals × num_cpus) |
| `container_memory_usage_bytes` | Gauge | Memory usage in bytes |
| `container_memory_percent` | Gauge | Memory usage % (usage / limit × 100) |
| `container_network_receive_bytes_total` | Gauge | Cumulative network bytes received (all interfaces summed) |
| `container_network_transmit_bytes_total` | Gauge | Cumulative network bytes transmitted (all interfaces summed) |
| `container_blkio_read_bytes_total` | Gauge | Cumulative block I/O bytes read |
| `container_blkio_write_bytes_total` | Gauge | Cumulative block I/O bytes written |

In the Docker version, all metrics carried a single `name` label (the container name). The Kubernetes version will use `pod`, `namespace`, and `container` labels instead  -  this is a **breaking change** for any existing PromQL queries or alert expressions in `homelab-infra` that filter by `name=`. Those will need to be updated when the k8s migration goes live.

---

## Configuration

All configuration is via environment variables.

| Variable | Default | Description |
|---|---|---|
| `SCRAPE_INTERVAL` | `10` | Seconds between collection rounds |
| `KUBECONFIG` | _(unset)_ | Path to kubeconfig file. Unset = in-cluster ServiceAccount (production). Set for local dev. |
| `OTEL_EXPORTER_OTLP_ENDPOINT` | _(none)_ | OTLP gRPC endpoint (e.g. `otel-collector:4317`) |
| `PORT` | `9800` | HTTP server listen port |

In-cluster config is automatic when running inside Kubernetes  -  the client reads the ServiceAccount token and CA cert from the pod's mounted secret. `KUBECONFIG` is only needed when running the binary outside the cluster (local development, testing).

---

## Go Dependencies (planned)

| Package | Purpose |
|---|---|
| `k8s.io/client-go` | Kubernetes API client: in-cluster/out-of-cluster config, pod listing |
| `k8s.io/metrics` | Metrics API client: pod and container CPU/memory via metrics-server |
| `github.com/prometheus/client_golang/prometheus` | Gauge registration and metric exposition |
| `github.com/prometheus/client_golang/prometheus/promhttp` | `/metrics` HTTP handler |
| `go.opentelemetry.io/otel` | OTel API |
| `go.opentelemetry.io/otel/exporters/otlp/otlptrace/otlptracegrpc` | OTLP gRPC span exporter |
| `go.opentelemetry.io/otel/sdk/trace` | TracerProvider and BatchSpanProcessor |

---

## Naming Conventions

**Go:** standard Go conventions throughout. Exported identifiers use `PascalCase`; unexported use `camelCase`. No abbreviations except established Go idioms (`ctx`, `err`, `w`, `r`).

**Commit messages:** conventional commits: `feat:`, `fix:`, `docs:`, `chore:`, `test:`. Body explains the why. Co-authored with Claude via `Co-Authored-By: Claude Sonnet 4.6 <noreply@anthropic.com>`.

**Label values:** Kubernetes pod and container names follow RFC 1123 (lowercase alphanumeric and hyphens). Hyphens should still be converted to underscores in Prometheus label values for consistency with the rest of the homelab-infra alert expressions.

---

## Known Gotchas

1. **Stale gauge cleanup is critical.** When a pod terminates, its label set must be actively removed from every gauge. If it is not, Prometheus retains the last value indefinitely and `absent()` PromQL expressions never fire. The Python Docker version did this with `gauge.remove(name)` after diffing seen names against current names. The Go version must do the same using `prometheus.GaugeVec.Delete()` with the full label set (`pod`, `namespace`, `container`).

2. **CPU units from metrics-server are nanocores, not percent.** The Kubernetes metrics API returns CPU as a `resource.Quantity` in nanocores (1 CPU core = 1,000,000,000 nanocores). To compute a percentage, divide by node allocatable CPU nanocores. This is different from the Docker delta formula  -  there is no precpu/cpu delta math needed. Guard for zero allocatable CPU to avoid division by zero.

3. **metrics-server does not expose network or block I/O.** The `metrics.k8s.io` API only covers CPU and memory. Network and blkio metrics require the kubelet stats API (`/stats/summary`). This endpoint requires a separate RBAC permission (`nodes/proxy`) and HTTP calls to each node's kubelet. Decide whether to include these before writing the collector; they add meaningful complexity.

4. **RBAC must be explicit.** statporter needs at minimum: `get`/`list` on `pods` (core), `get`/`list` on `nodes` (core), and `get`/`list` on `pods.metrics.k8s.io` and `nodes.metrics.k8s.io`. If kubelet stats are used, also `nodes/proxy`. These go in the ClusterRole in `deploy/rbac.yaml`. Missing permissions surface as 403 errors at runtime, not at startup.

5. **In-cluster vs. out-of-cluster config.** `k8s.io/client-go` detects the environment automatically via `rest.InClusterConfig()`. If `KUBECONFIG` is set, fall back to `clientcmd.BuildConfigFromFlags`. Wire this in `main.go` before passing the client to the collector  -  the collector itself should not care which mode it is in.

6. **`/healthz` must check Kubernetes API connectivity.** The healthz handler should make a lightweight API call (e.g., list the server version or check the readyz endpoint) and return `503` if it fails. This is what the Dockerfile `HEALTHCHECK` relies on.

7. **Scrape interval vs. Prometheus timeout.** The Prometheus scrape config in homelab-infra sets `scrape_interval: 10s` and `scrape_timeout: 5s`. The background collection loop means `/metrics` returns cached data in ~50ms. Do not raise the scrape_interval without also raising `SCRAPE_INTERVAL`.

8. **Label set change is a breaking PromQL change.** The Python version used `name="demo_container"`. The Kubernetes version uses `pod=`, `namespace=`, `container=`. Every alert expression and dashboard query in `homelab-infra` that references a statporter metric by `name=` must be updated when the migration goes live.

---

## Relationship to homelab-infra

The Python statporter (`homelab-infra/weather-app/docker-final/statporter/`) is the current live image and runs against the Docker Compose stack. That entire `weather-app/` subtree is being migrated to Kubernetes.

This Go rewrite is the statporter that ships with the Kubernetes stack. When the k8s migration is production-ready:

- This repo's Dockerfile builds `burningstar4/statporter:latest`
- The `deploy/` manifests in this repo define the in-cluster deployment
- The `docker-build-statporter.yml` CI workflow in homelab-infra is updated to point here
- The Python source in `homelab-infra/weather-app/docker-final/statporter/` is retired
- Alert expressions and Grafana queries that reference statporter metrics by `name=` are updated to use `pod=`/`namespace=`/`container=`

Until the k8s migration is live, the Python version remains the running image.
