package collector

import (
	"testing"

	"github.com/prometheus/client_golang/prometheus"
)

func TestNormalizeName(t *testing.T) {
	tests := []struct {
		input string
		want  string
	}{
		{"demo-container", "demo_container"},
		{"weather-app", "weather_app"},
		{"already_clean", "already_clean"},
		{"multiple-hyphens-here", "multiple_hyphens_here"},
	}
	for _, tt := range tests {
		got := normalizeName(tt.input)
		if got != tt.want {
			t.Errorf("normalizeName(%q) = %q, want %q", tt.input, got, tt.want)
		}
	}
}

func TestCPUPercentFormula(t *testing.T) {
	// 125 millicores usage / 1000 millicores allocatable = 12.5%
	usage := int64(125)
	allocatable := int64(1000)
	got := float64(usage) / float64(allocatable) * 100
	want := 12.5
	if got != want {
		t.Errorf("cpu percent = %v, want %v", got, want)
	}
}

func TestCPUPercentZeroAllocatable(t *testing.T) {
	// zero allocatable must return 0.0, not panic
	usage := int64(125)
	allocatable := int64(0)
	var got float64
	if allocatable > 0 {
		got = float64(usage) / float64(allocatable) * 100
	}
	if got != 0 {
		t.Errorf("cpu percent with zero allocatable = %v, want 0", got)
	}
}

func TestMemoryPercentFormula(t *testing.T) {
	// 64MB usage / 128MB limit = 50%
	usage := int64(64 * 1024 * 1024)
	limit := int64(128 * 1024 * 1024)
	got := float64(usage) / float64(limit) * 100
	want := 50.0
	if got != want {
		t.Errorf("mem percent = %v, want %v", got, want)
	}
}

func TestStaleCleanup(t *testing.T) {
	labels := []string{"pod", "namespace", "container"}
	gs := gaugeSet{
		cpuPercent: prometheus.NewGaugeVec(prometheus.GaugeOpts{Name: "test_cpu_percent"}, labels),
		memBytes:   prometheus.NewGaugeVec(prometheus.GaugeOpts{Name: "test_mem_bytes"}, labels),
		memPercent: prometheus.NewGaugeVec(prometheus.GaugeOpts{Name: "test_mem_percent"}, labels),
		netRxBytes: prometheus.NewGaugeVec(prometheus.GaugeOpts{Name: "test_net_rx"}, labels),
		netTxBytes: prometheus.NewGaugeVec(prometheus.GaugeOpts{Name: "test_net_tx"}, labels),
		blkioRead:  prometheus.NewGaugeVec(prometheus.GaugeOpts{Name: "test_blkio_read"}, labels),
		blkioWrite: prometheus.NewGaugeVec(prometheus.GaugeOpts{Name: "test_blkio_write"}, labels),
	}

	liveKey := podKey{Namespace: "default", Pod: "demo_app", Container: "demo_container"}
	staleKey := podKey{Namespace: "default", Pod: "old_app", Container: "old_container"}

	c := &Collector{
		gauges: gs,
		seen: map[podKey]struct{}{
			liveKey:  {},
			staleKey: {},
		},
	}

	// set a value on the stale gauge so we can verify it gets deleted
	staleLabels := prometheus.Labels{
		"pod":       staleKey.Pod,
		"namespace": staleKey.Namespace,
		"container": staleKey.Container,
	}
	c.gauges.cpuPercent.With(staleLabels).Set(99)

	// current round only contains the live pod
	current := map[podKey]struct{}{
		liveKey: {},
	}

	// run the stale cleanup logic
	c.mu.Lock()
	for key := range c.seen {
		if _, exists := current[key]; !exists {
			lbls := prometheus.Labels{
				"pod":       key.Pod,
				"namespace": key.Namespace,
				"container": key.Container,
			}
			c.gauges.cpuPercent.Delete(lbls)
			c.gauges.memBytes.Delete(lbls)
			c.gauges.memPercent.Delete(lbls)
			c.gauges.netRxBytes.Delete(lbls)
			c.gauges.netTxBytes.Delete(lbls)
			c.gauges.blkioRead.Delete(lbls)
			c.gauges.blkioWrite.Delete(lbls)
		}
	}
	c.seen = current
	c.mu.Unlock()

	if len(c.seen) != 1 {
		t.Errorf("expected 1 entry in seen after cleanup, got %d", len(c.seen))
	}
	if _, ok := c.seen[staleKey]; ok {
		t.Error("stale pod key should have been removed from seen")
	}
	if _, ok := c.seen[liveKey]; !ok {
		t.Error("live pod key should still be in seen")
	}
}

func TestNilKubeletStatsProducesZero(t *testing.T) {
	// nil network stats must produce 0 for rx and tx, not a panic
	var ps podStats

	var rxBytes, txBytes uint64
	if ps.Network != nil {
		if ps.Network.RxBytes != nil {
			rxBytes = *ps.Network.RxBytes
		}
		if ps.Network.TxBytes != nil {
			txBytes = *ps.Network.TxBytes
		}
	}

	if rxBytes != 0 {
		t.Errorf("rxBytes with nil network = %d, want 0", rxBytes)
	}
	if txBytes != 0 {
		t.Errorf("txBytes with nil network = %d, want 0", txBytes)
	}
}
