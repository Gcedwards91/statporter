package collector

import (
	"context"
	"encoding/json"
	"log"
	"strings"
	"sync"
	"time"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes"
	metricsv1beta1 "k8s.io/metrics/pkg/client/clientset/versioned"

	"github.com/prometheus/client_golang/prometheus"

	"go.opentelemetry.io/otel"
)

type podKey struct {
	Namespace string
	Pod       string
	Container string
}

type Collector struct {
	k8s           *kubernetes.Clientset     // core API: nodes list
	metricsClient *metricsv1beta1.Clientset // metrics-server: pod CPU/memory
	gauges        gaugeSet
	mu            sync.Mutex
	seen          map[podKey]struct{} // tracks which label sets are live
	interval      time.Duration
}

type gaugeSet struct {
	cpuPercent *prometheus.GaugeVec
	memBytes   *prometheus.GaugeVec
	memPercent *prometheus.GaugeVec
	netRxBytes *prometheus.GaugeVec
	netTxBytes *prometheus.GaugeVec
	blkioRead  *prometheus.GaugeVec
	blkioWrite *prometheus.GaugeVec
}

func New(k8s *kubernetes.Clientset, metricsClient *metricsv1beta1.Clientset, interval time.Duration) *Collector {
	return &Collector{
		k8s:           k8s,
		metricsClient: metricsClient,
		interval:      interval,
		seen:          make(map[podKey]struct{}),
		gauges:        newGaugeSet(),
	}
}

var tracer = otel.Tracer("statporter/collector")

func normalizeName(s string) string {
	return strings.ReplaceAll(s, "-", "_")
}

func newGaugeSet() gaugeSet {
	cpuPercent := prometheus.NewGaugeVec(
		prometheus.GaugeOpts{
			Name: "container_cpu_percent",
			Help: "CPU usage percentage per container",
		},
		[]string{"pod", "namespace", "container"},
	)
	prometheus.MustRegister(cpuPercent)

	memBytes := prometheus.NewGaugeVec(
		prometheus.GaugeOpts{
			Name: "container_memory_usage_bytes",
			Help: "Memory usage in bytes per container",
		},
		[]string{"pod", "namespace", "container"},
	)
	prometheus.MustRegister(memBytes)

	memPercent := prometheus.NewGaugeVec(
		prometheus.GaugeOpts{
			Name: "container_memory_percent",
			Help: "Memory usage percentage per container",
		},
		[]string{"pod", "namespace", "container"},
	)
	prometheus.MustRegister(memPercent)

	netRxBytes := prometheus.NewGaugeVec(
		prometheus.GaugeOpts{
			Name: "container_network_receive_bytes_total",
			Help: "Cumulative network bytes received per container",
		},
		[]string{"pod", "namespace", "container"},
	)
	prometheus.MustRegister(netRxBytes)

	netTxBytes := prometheus.NewGaugeVec(
		prometheus.GaugeOpts{
			Name: "container_network_transmit_bytes_total",
			Help: "Cumulative network bytes transmitted per container",
		},
		[]string{"pod", "namespace", "container"},
	)
	prometheus.MustRegister(netTxBytes)

	blkioRead := prometheus.NewGaugeVec(
		prometheus.GaugeOpts{
			Name: "container_blkio_read_bytes_total",
			Help: "Cumulative block I/O bytes read per container",
		},
		[]string{"pod", "namespace", "container"},
	)
	prometheus.MustRegister(blkioRead)

	blkioWrite := prometheus.NewGaugeVec(
		prometheus.GaugeOpts{
			Name: "container_blkio_write_bytes_total",
			Help: "Cumulative block I/O bytes written per container",
		},
		[]string{"pod", "namespace", "container"},
	)
	prometheus.MustRegister(blkioWrite)

	return gaugeSet{
		cpuPercent: cpuPercent,
		memBytes:   memBytes,
		memPercent: memPercent,
		netRxBytes: netRxBytes,
		netTxBytes: netTxBytes,
		blkioRead:  blkioRead,
		blkioWrite: blkioWrite,
	}
}

// kubelet stats API response types
type statsSummary struct {
	Pods []podStats `json:"pods"`
}

type podStats struct {
	PodRef     podRef           `json:"podRef"`
	Network    *networkStats    `json:"network"`
	Containers []containerStats `json:"containers"`
}

type podRef struct {
	Name      string `json:"name"`
	Namespace string `json:"namespace"`
}

type networkStats struct {
	RxBytes *uint64 `json:"rxBytes"`
	TxBytes *uint64 `json:"txBytes"`
}

type containerStats struct {
	Name string `json:"name"`
}

func (c *Collector) collect(ctx context.Context) {
	ctx, span := tracer.Start(ctx, "collect_metrics")
	defer span.End()

	// step 1: list nodes, build nodeName → allocatable millicores map
	nodes, err := c.k8s.CoreV1().Nodes().List(ctx, metav1.ListOptions{})
	if err != nil {
		log.Printf("error listing nodes: %v", err)
		return
	}
	nodeAllocatable := make(map[string]int64)
	for _, node := range nodes.Items {
		cpu := node.Status.Allocatable[corev1.ResourceCPU]
		nodeAllocatable[node.Name] = cpu.MilliValue()
	}

	// step 2: list pods to get memory limits and pod → node mapping
	podList, err := c.k8s.CoreV1().Pods("").List(ctx, metav1.ListOptions{})
	if err != nil {
		log.Printf("error listing pods: %v", err)
		return
	}
	type podContainerKey struct{ namespace, pod, container string }
	memLimits := make(map[podContainerKey]int64)
	podNodes := make(map[string]string)
	for _, pod := range podList.Items {
		podNodes[pod.Namespace+"/"+pod.Name] = pod.Spec.NodeName
		for _, ctr := range pod.Spec.Containers {
			if limit, ok := ctr.Resources.Limits[corev1.ResourceMemory]; ok {
				key := podContainerKey{pod.Namespace, pod.Name, ctr.Name}
				memLimits[key] = limit.Value()
			}
		}
	}

	// step 3: fetch pod metrics from metrics-server, write cpu and memory gauges
	podMetrics, err := c.metricsClient.MetricsV1beta1().PodMetricses("").List(ctx, metav1.ListOptions{})
	if err != nil {
		log.Printf("error listing pod metrics: %v", err)
		return
	}

	current := make(map[podKey]struct{})

	c.mu.Lock()
	for _, pm := range podMetrics.Items {
		ns := normalizeName(pm.Namespace)
		pod := normalizeName(pm.Name)
		allocatable := nodeAllocatable[podNodes[pm.Namespace+"/"+pm.Name]]

		for _, ctr := range pm.Containers {
			ctrName := normalizeName(ctr.Name)
			labels := prometheus.Labels{
				"pod":       pod,
				"namespace": ns,
				"container": ctrName,
			}

			var cpuPct float64
			if allocatable > 0 {
				cpuPct = float64(ctr.Usage.Cpu().MilliValue()) / float64(allocatable) * 100
			}

			memUsage := ctr.Usage.Memory().Value()
			var memPct float64
			if limit := memLimits[podContainerKey{pm.Namespace, pm.Name, ctr.Name}]; limit > 0 {
				memPct = float64(memUsage) / float64(limit) * 100
			}

			c.gauges.cpuPercent.With(labels).Set(cpuPct)
			c.gauges.memBytes.With(labels).Set(float64(memUsage))
			c.gauges.memPercent.With(labels).Set(memPct)
			current[podKey{Namespace: ns, Pod: pod, Container: ctrName}] = struct{}{}
		}
	}
	c.mu.Unlock()

	// step 4: fetch kubelet stats per node for network and blkio
	for _, node := range nodes.Items {
		data, err := c.k8s.CoreV1().RESTClient().Get().
			Resource("nodes").
			Name(node.Name).
			SubResource("proxy").
			Suffix("stats/summary").
			DoRaw(ctx)
		if err != nil {
			log.Printf("error fetching kubelet stats for node %s: %v", node.Name, err)
			continue
		}

		var summary statsSummary
		if err := json.Unmarshal(data, &summary); err != nil {
			log.Printf("error parsing kubelet stats for node %s: %v", node.Name, err)
			continue
		}

		c.mu.Lock()
		for _, ps := range summary.Pods {
			ns := normalizeName(ps.PodRef.Namespace)
			pod := normalizeName(ps.PodRef.Name)

			var rxBytes, txBytes uint64
			if ps.Network != nil {
				if ps.Network.RxBytes != nil {
					rxBytes = *ps.Network.RxBytes
				}
				if ps.Network.TxBytes != nil {
					txBytes = *ps.Network.TxBytes
				}
			}

			for _, ctr := range ps.Containers {
				ctrName := normalizeName(ctr.Name)
				labels := prometheus.Labels{
					"pod":       pod,
					"namespace": ns,
					"container": ctrName,
				}
				c.gauges.netRxBytes.With(labels).Set(float64(rxBytes))
				c.gauges.netTxBytes.With(labels).Set(float64(txBytes))
				c.gauges.blkioRead.With(labels).Set(0)
				c.gauges.blkioWrite.With(labels).Set(0)
			}
		}
		c.mu.Unlock()
	}

	// step 5: stale cleanup — delete gauges for pods that disappeared
	c.mu.Lock()
	for key := range c.seen {
		if _, exists := current[key]; !exists {
			labels := prometheus.Labels{
				"pod":       key.Pod,
				"namespace": key.Namespace,
				"container": key.Container,
			}
			c.gauges.cpuPercent.Delete(labels)
			c.gauges.memBytes.Delete(labels)
			c.gauges.memPercent.Delete(labels)
			c.gauges.netRxBytes.Delete(labels)
			c.gauges.netTxBytes.Delete(labels)
			c.gauges.blkioRead.Delete(labels)
			c.gauges.blkioWrite.Delete(labels)
		}
	}
	c.seen = current
	c.mu.Unlock()
}

func (c *Collector) Run(ctx context.Context) {
	for {
		start := time.Now()
		c.collect(ctx)
		remaining := c.interval - time.Since(start)
		if remaining < 0 {
			remaining = 0
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(remaining):
		}
	}
}
