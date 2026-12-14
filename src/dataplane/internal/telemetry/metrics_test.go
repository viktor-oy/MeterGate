package telemetry

import (
	"errors"
	"testing"

	"github.com/prometheus/client_golang/prometheus"
	dto "github.com/prometheus/client_model/go"
)

func gather(t *testing.T) (map[string]*dto.MetricFamily, error) {
	t.Helper()
	mfs, err := prometheus.DefaultGatherer.Gather()
	byName := map[string]*dto.MetricFamily{}
	for _, mf := range mfs {
		byName[mf.GetName()] = mf
	}
	return byName, err
}

func TestRuntimeLatencyMetricsAreExported(t *testing.T) {
	mfs, err := gather(t)
	if err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{
		"go_sched_pauses_total_gc_seconds", "go_sched_pauses_total_other_seconds", "go_sched_latencies_seconds",
		"go_memstats_mallocs_total", "metergate_gateway_overhead_seconds", "metergate_requests_total",
	} {
		if mfs[name] == nil {
			t.Errorf("%s is not exported", name)
		}
	}
}

func TestXDPCounters(t *testing.T) {
	t.Cleanup(func() { TrackXDP(nil) })
	mfs, _ := gather(t)
	if mfs["metergate_xdp_packets_total"] != nil {
		t.Fatal("exported with no shield attached")
	}

	TrackXDP(func() (uint64, uint64, error) { return 7, 3, nil })
	mfs, err := gather(t)
	if err != nil {
		t.Fatal(err)
	}
	got := map[string]float64{}
	for _, m := range mfs["metergate_xdp_packets_total"].GetMetric() {
		got[m.GetLabel()[0].GetValue()] = m.GetCounter().GetValue()
	}
	if got["pass"] != 7 || got["drop"] != 3 {
		t.Fatalf("got %v, want pass 7 drop 3", got)
	}

	TrackXDP(func() (uint64, uint64, error) { return 0, 0, errors.New("map gone") })
	if _, err := gather(t); err == nil {
		t.Fatal("a failed map read should fail the scrape")
	}
}
