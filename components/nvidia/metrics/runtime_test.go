package metrics

import (
	"encoding/json"
	"github.com/NVIDIA/go-nvml/pkg/nvml"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/scitix/sichek/components/nvidia/collector"
	"os"
	"strings"
	"testing"
	"time"
)

func TestRuntimeMetrics(t *testing.T) {
	t.Setenv("SICHEK_RUNTIME_EVIDENCE", "")
	if newRuntimeMetrics() != nil {
		t.Fatal("default must be off")
	}
	t.Setenv("SICHEK_RUNTIME_EVIDENCE", "1")
	registry := prometheus.NewRegistry()
	original := prometheus.DefaultRegisterer
	prometheus.DefaultRegisterer = registry
	t.Cleanup(func() { prometheus.DefaultRegisterer = original })
	r := newRuntimeMetrics()
	root := t.TempDir()
	if err := os.MkdirAll(root+"/4567/task/5123", 0700); err != nil {
		t.Fatal(err)
	}
	for p, line := range map[string]string{
		"/4567/stat":            "4567 (app) S" + strings.Repeat(" 0", 18) + " 10",
		"/4567/task/5123/stat":  "5123 (app) D" + strings.Repeat(" 0", 18) + " 12",
		"/4567/task/5123/wchan": "wait_for_completion",
	} {
		if err := os.WriteFile(root+p, []byte(line), 0600); err != nil {
			t.Fatal(err)
		}
	}
	info := &collector.NvidiaInfo{Time: time.Unix(100, 0), DevicesInfo: []collector.DeviceInfo{{Index: 2, UUID: "GPU-12345678", ProcessListValid: true, ComputeProcesses: []nvml.ProcessInfo{{Pid: 4567, UsedGpuMemory: 80808}}}}}
	raw, err := json.Marshal(info)
	if err != nil || strings.Contains(string(raw), "4567,") || strings.Contains(string(raw), "80808") || strings.Contains(string(raw), "ProcessListValid") {
		t.Fatal("sensitive process metadata present or failed to marshal")
	}
	r.publish(info, root)
	rows, err := registry.Gather()
	if err != nil {
		t.Fatal(err)
	}
	got := map[string]float64{}
	for _, row := range rows {
		got[row.GetName()] = row.Metric[0].Gauge.GetValue()
	}
	for name, want := range map[string]float64{"process_used_bytes": 80808, "process_d_threads": 1, "blocked_seen_seconds": 100, "process_seen_seconds": 100, "process_inventory_complete": 1, "process_inventory_seconds": 100, "process_inventory_count": 1} {
		if got["sichek_nvidia_"+name] != want {
			t.Errorf("bad %s in %v", name, got)
		}
	}
	info.DevicesInfo[0].ProcessListValid = false
	r.publish(info, root)
	rows, err = registry.Gather()
	if err != nil || len(rows) != 2 || rows[0].Metric[0].Gauge.GetValue() != 0 {
		t.Fatal("stale process evidence", rows, err)
	}
}
