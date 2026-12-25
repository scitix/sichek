package dmesg

import (
	"fmt"
	"github.com/prometheus/client_golang/prometheus"
	"strings"
	"testing"
	"time"
)

func TestRuntimeSignals(t *testing.T) {
	tests := map[string]signal{
		"[Sun Sep  7 13:00:25 2025] mlx5_core 0000:1a:00.0: wait_func:1185:(pid 12356): CREATE_MKEY(0x200) canceled on out of queue timeout.": {"mkey_timeout", "0000:1a:00.0", "12356"},
		"infiniband mlx5_2: reg_create:1404:(pid 12356): create mkey failed":                                                                  {"mkey_failed", "mlx5_2", "12356"},
		"mlx5_core 0000:91:00.0: command 42 timeout":                                                                                          {"mlx5_command_timeout", "0000:91:00.0", ""},
		"INFO: task reader:129 blocked for more than 120 seconds.":                                                                            {"hung_task", "", "129"},
		"Memory cgroup out of memory: Killed process 458 (secret)":                                                                            {"oom_kill", "", "458"},
		"NVRM: Xid (PCI:0000:81:00): 43, pid=2345, name=secret":                                                                               {"gpu_xid", "0000:81:00", "2345"},
		"pci 0000:17:00.0: AER: Uncorrected (Fatal) error":                                                                                    {"pcie_uncorrected", "0000:17:00.0", ""},
		"blk_update_request: I/O error, dev nvme1n1, sector 123":                                                                              {"block_io_error", "", ""},
		"mlx5_7: CREATE_MKEY done":                                                                                                            {},
		"some process has pid 2345":                                                                                                           {},
		"pci 0000:17:00.0: AER: Corrected error":                                                                                              {},
	}
	for line, want := range tests {
		if got := classify(line); got != want {
			t.Errorf("%q: %+v, want %+v", line, got, want)
		}
	}
}

func TestRuntimeRecorderOptInAndBound(t *testing.T) {
	t.Setenv("SICHEK_RUNTIME_EVIDENCE", "")
	if newRuntimeRecorder() != nil {
		t.Fatal("default should be off")
	}
	t.Setenv("SICHEK_RUNTIME_EVIDENCE", "1")
	reg := prometheus.NewRegistry()
	old := prometheus.DefaultRegisterer
	prometheus.DefaultRegisterer = reg
	t.Cleanup(func() { prometheus.DefaultRegisterer = old })
	r := newRuntimeRecorder()
	for i := 1; i <= maxSignals+2; i++ {
		r.observe(fmt.Sprintf("infiniband mlx5_2: (pid %d): create mkey failed", i), time.Unix(int64(i), 0))
	}
	r.observe("infiniband mlx5_2: (pid 3): create mkey failed", time.Unix(100, 0))
	rows, err := reg.Gather()
	if err != nil || len(rows) != 1 || rows[0].GetName() != "sichek_runtime_kernel_event_seconds" || len(rows[0].Metric) != maxSignals || r.latest[signal{"mkey_failed", "mlx5_2", "3"}] != 100 {
		t.Fatal(rows, err)
	}
}

// Simulate both live records and a seek failure without opening /dev/kmsg.
type seekReader struct {
	*strings.Reader
	fail bool
}

func (r seekReader) Seek(int64, int) (int64, error) {
	if r.fail {
		return 0, fmt.Errorf("tail unavailable")
	}
	return 0, nil
}

func TestRuntimeLiveTailOnly(t *testing.T) {
	t.Setenv("SICHEK_RUNTIME_EVIDENCE", "1")
	for _, test := range []struct {
		skip int64
		fail bool
		want bool
	}{{0, false, false}, {100, true, false}, {100, false, true}} {
		func() {
			registry := prometheus.NewRegistry()
			original := prometheus.DefaultRegisterer
			prometheus.DefaultRegisterer = registry
			defer func() { prometheus.DefaultRegisterer = original }()
			input := seekReader{strings.NewReader("1,2,100,-;infiniband mlx5_2: (pid 101): create mkey failed\n1,3,102,-;end\n"), test.fail}
			reader, _ := NewKmsgReader(input, test.skip)
			done := make(chan struct{})
			reader.Start(func(line string) {
				if strings.HasSuffix(line, "end") {
					close(done)
				}
			})
			select {
			case <-done:
			case <-time.After(time.Second):
				t.Fatal("standard reader callback missing")
			}
			families, err := registry.Gather()
			if err != nil || (len(families) == 2) != test.want {
				t.Fatalf("events=%v, test=%v", families, test)
			}
		}()
	}
}
