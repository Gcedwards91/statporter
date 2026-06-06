# statporter

A custom Prometheus exporter for Kubernetes pod and container metrics, written in Go.

statporter queries the Kubernetes API and exposes per-container CPU, memory, network, and block I/O metrics in the Prometheus exposition format. It runs as a Deployment inside the cluster and is part of the [homelab-infra](https://github.com/Gcedwards91/homelab-infra) Kubernetes migration, targeting AWS EKS.

This is a Go rewrite of the original Python/Flask implementation, rebuilt for Kubernetes. Same metrics, same endpoints  -  Kubernetes API instead of Docker socket, smaller image, single binary.

---

## Metrics

| Metric | Description |
|---|---|
| `container_cpu_percent` | CPU usage % per container |
| `container_memory_usage_bytes` | Memory usage in bytes per container |
| `container_memory_percent` | Memory usage % per container |
| `container_network_receive_bytes_total` | Cumulative network bytes received per container |
| `container_network_transmit_bytes_total` | Cumulative network bytes transmitted per container |
| `container_blkio_read_bytes_total` | Cumulative block I/O bytes read per container |
| `container_blkio_write_bytes_total` | Cumulative block I/O bytes written per container |

All metrics carry three labels: `pod`, `namespace`, and `container`.

Metrics are collected on a background loop and cached. Scrape requests return in ~50ms regardless of how many pods are running. When a pod terminates, its label set is removed from all gauges so `absent()` PromQL alerts fire correctly.

---

## Endpoints

| Endpoint | Description |
|---|---|
| `GET /metrics` | Prometheus text exposition |
| `GET /healthz` | Liveness check  -  checks Kubernetes API connectivity, returns `200 ok` or `503` |

---

## Configuration

| Variable | Default | Description |
|---|---|---|
| `SCRAPE_INTERVAL` | `10` | Seconds between collection rounds |
| `KUBECONFIG` | _(unset)_ | Path to kubeconfig file. Unset in-cluster (production); set for local dev. |
| `OTEL_EXPORTER_OTLP_ENDPOINT` | _(unset)_ | OTLP gRPC endpoint for trace export |
| `PORT` | `9800` | HTTP listen port |

---

## Prerequisites

- Go 1.22+
- Docker (for building the image)
- A Kubernetes cluster with metrics-server installed, or a kubeconfig pointing at one for local development

---

## Building

```bash
# Build the binary
go build -o statporter ./cmd/statporter

# Build the Docker image
docker build -t burningstar4/statporter:latest .
```

---

## Running Locally

Out-of-cluster mode uses your local kubeconfig (the same one `kubectl` uses).

```bash
# Point at your cluster via kubeconfig
KUBECONFIG=~/.kube/config ./statporter

# Verify metrics are being collected
curl http://localhost:9800/metrics

# Check health
curl http://localhost:9800/healthz
```

---

## Deploying to Kubernetes

Apply the manifests in `deploy/` to run statporter inside the cluster. The Deployment uses the pod's in-cluster ServiceAccount  -  no `KUBECONFIG` needed.

```bash
kubectl apply -f deploy/
```

The manifests create:
- A `ServiceAccount` for statporter
- A `ClusterRole` with read access to pods, nodes, and the metrics API
- A `ClusterRoleBinding` linking them
- A `Deployment` running the statporter container
- A `Service` exposing port `9800` for Prometheus to scrape

Prometheus should be configured to scrape `statporter.<namespace>.svc.cluster.local:9800/metrics`.

See the [homelab-infra README](https://github.com/Gcedwards91/homelab-infra) for full stack context.

---

## Project Structure

```
statporter/
├── cmd/
│   └── statporter/
│       └── main.go          # entry point
├── internal/
│   ├── collector/
│   │   └── collector.go     # Kubernetes API queries, gauge updates, stale cleanup
│   └── server/
│       └── server.go        # HTTP handlers: /metrics, /healthz
├── deploy/                  # Kubernetes manifests
│   ├── deployment.yaml
│   ├── service.yaml
│   ├── serviceaccount.yaml
│   └── rbac.yaml
├── go.mod
├── go.sum
└── Dockerfile
```

---

## What's Next

- [ ] Initial Go implementation
- [ ] Kubernetes manifests (`deploy/`)
- [ ] Dockerfile (multi-stage, distroless final image)
- [ ] Unit tests  -  collector logic, CPU conversion, stale cleanup
- [ ] Deploy to EKS as part of homelab-infra Kubernetes migration
- [ ] Update homelab-infra Prometheus alert expressions and Grafana dashboards for new label set (`pod`/`namespace`/`container` replaces `name`)
- [ ] CI workflow in homelab-infra to build and push this image

---

## Author

**George "Cliff" Edwards**
[GitHub](https://github.com/Gcedwards91) · [LinkedIn](https://www.linkedin.com/in/gcedwards91/)
# statporter
