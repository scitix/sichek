package dmesg

import (
	"os"
	"regexp"
	"strings"
	"time"

	common "github.com/scitix/sichek/metrics"
)

// Keep a bounded set of observations from the existing live reader. Never
// forward message text, process names, addresses in call traces or arguments.
const maxSignals = 32
const signalMetric = "kernel_event_seconds"

var (
	signalDevice = regexp.MustCompile(`\b(mlx5_[0-9]{1,4}|[0-9a-f]{4}:[0-9a-f]{2}:[0-9a-f]{2}(?:\.[0-7])?)\b`)
	signalActor  = regexp.MustCompile(`(?:\bpid[ =:]+|killed process )([1-9][0-9]{0,8})(?:\)| blocked for more than|\s*[, ]|$)`)
	hung         = regexp.MustCompile(`task [^\n]*:([1-9][0-9]{0,8}) blocked for more than`)
)

type signal struct{ kind, device, actor string }

func (s signal) labels() []string { return []string{s.kind, s.device, s.actor} }

func classify(line string) signal {
	msg := strings.ToLower(line)
	var s signal
	switch {
	case strings.Contains(msg, "mlx5") && strings.Contains(msg, "create_mkey") && strings.Contains(msg, "timeout"):
		s.kind = "mkey_timeout"
	case strings.Contains(msg, "mlx5") && strings.Contains(msg, "create mkey failed"):
		s.kind = "mkey_failed"
	case strings.Contains(msg, "mlx5") && strings.Contains(msg, "command") && strings.Contains(msg, "timeout"):
		s.kind = "mlx5_command_timeout"
	case strings.Contains(msg, "blocked for more than") && hung.MatchString(msg):
		s.kind = "hung_task"
		s.actor = hung.FindStringSubmatch(msg)[1]
	case strings.Contains(msg, "out of memory: killed process") || strings.Contains(msg, "oom-kill:"):
		s.kind = "oom_kill"
	case strings.Contains(msg, "nvrm: xid"):
		s.kind = "gpu_xid"
	case strings.Contains(msg, "aer:") && strings.Contains(msg, "uncorrected"):
		s.kind = "pcie_uncorrected"
	case strings.Contains(msg, "i/o error") && (strings.Contains(msg, "blk_") || strings.Contains(msg, "nvme")):
		s.kind = "block_io_error"
	default:
		return s
	}
	s.device = signalDevice.FindString(msg)
	if m := signalActor.FindStringSubmatch(msg); s.actor == "" && m != nil {
		s.actor = m[1]
	}
	return s
}

type runtimeRecorder struct {
	reader *common.GaugeVecMetricExporter
	gauge  *common.GaugeVecMetricExporter
	latest map[signal]int64
}

func newRuntimeRecorder() *runtimeRecorder {
	if os.Getenv("SICHEK_RUNTIME_EVIDENCE") != "1" {
		return nil
	}
	return &runtimeRecorder{
		reader: common.NewGaugeVecMetricExporter("sichek_runtime", nil),
		gauge:  common.NewGaugeVecMetricExporter("sichek_runtime", []string{"event", "device", "actor_id"}),
		latest: make(map[signal]int64),
	}
}

// Called serially by the reader. This is the local observation time, never
// the formatted kernel timestamp. Repeated entries may coalesce before scrape.
func (r *runtimeRecorder) observe(line string, now time.Time) {
	s := classify(line)
	if s.kind == "" {
		return
	}
	if _, ok := r.latest[s]; !ok && len(r.latest) >= maxSignals {
		var oldest signal
		for k, t := range r.latest {
			if oldest.kind == "" || t < r.latest[oldest] {
				oldest = k
			}
		}
		delete(r.latest, oldest)
		r.gauge.DeleteLabelValues(signalMetric, oldest.labels())
	}
	r.latest[s] = now.Unix()
	r.gauge.SetMetric(signalMetric, s.labels(), float64(now.Unix()))
}
