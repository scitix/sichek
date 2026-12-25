package metrics

import (
	"os"
	"strconv"

	"github.com/scitix/sichek/components/nvidia/collector"
	"github.com/scitix/sichek/components/nvidia/process"
	common "github.com/scitix/sichek/metrics"
)

// Never add high-cardinality labels to the existing node metrics.
type runtimeMetrics struct {
	card, owner, wait *common.GaugeVecMetricExporter
}

func newRuntimeMetrics() *runtimeMetrics {
	if os.Getenv("SICHEK_RUNTIME_EVIDENCE") != "1" {
		return nil
	}
	return &runtimeMetrics{
		card:  common.NewGaugeVecMetricExporter(MetricPrefix, []string{"index", "uuid"}),
		owner: common.NewGaugeVecMetricExporter(MetricPrefix, []string{"index", "uuid", "pid", "pid_start", "pod_uid", "container_prefix"}),
		wait:  common.NewGaugeVecMetricExporter(MetricPrefix, []string{"index", "uuid", "pid", "pid_start", "tid", "tid_start", "wait_channel"}),
	}
}

func (r *runtimeMetrics) publish(info *collector.NvidiaInfo, root string) {
	if r == nil {
		return
	}
	r.card.ResetMetric("process_inventory_complete")
	r.card.ResetMetric("process_inventory_seconds")
	r.card.ResetMetric("process_inventory_count")
	for _, k := range []string{"process_seen_seconds", "process_used_bytes", "process_d_threads"} {
		r.owner.ResetMetric(k)
	}
	r.wait.ResetMetric("blocked_seen_seconds")
	budget := process.NewBudget()
	for _, d := range info.DevicesInfo {
		if d.UUID == "" || info.Time.IsZero() {
			continue
		}
		index := strconv.Itoa(d.Index)
		var complete float64
		if d.ProcessListValid {
			r.card.SetMetric("process_inventory_count", []string{index, d.UUID}, float64(len(d.ComputeProcesses)))
			rows, ok := budget.Observe(root, d.ComputeProcesses)
			if ok {
				complete = 1
			}
			for _, p := range rows {
				labels := []string{index, d.UUID, p.PID, p.Start, p.PodUID, p.Container}
				r.owner.SetMetric("process_seen_seconds", labels, float64(info.Time.Unix()))
				if p.Memory != nil {
					r.owner.SetMetric("process_used_bytes", labels, float64(*p.Memory))
				}
				if p.Complete {
					r.owner.SetMetric("process_d_threads", labels, float64(p.Blocked))
				}
				for _, w := range p.Waits {
					r.wait.SetMetric("blocked_seen_seconds", []string{index, d.UUID, p.PID, p.Start, w.TID, w.Start, w.Channel}, float64(info.Time.Unix()))
				}
			}
		}
		r.card.SetMetric("process_inventory_seconds", []string{index, d.UUID}, float64(info.Time.Unix()))
		r.card.SetMetric("process_inventory_complete", []string{index, d.UUID}, complete)
	}
}
