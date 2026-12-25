package process

import (
	"github.com/NVIDIA/go-nvml/pkg/nvml"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func put(t *testing.T, path, text string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(text), 0600); err != nil {
		t.Fatal(err)
	}
}

func statLine(state, tick string) string {
	return "12 (hidden ) words)) " + state + strings.Repeat(" 0", 18) + " " + tick + " 27\n"
}

func TestObserveOwnershipAndWait(t *testing.T) {
	root := t.TempDir()
	p := filepath.Join(root, "12")
	put(t, p+"/stat", statLine("S", "400"))
	put(t, p+"/cgroup", "0::/kubepods.slice/kubepods-burstable-pod12345678_abcd_1111_2222_123412341234.slice/cri-containerd-"+strings.Repeat("a", 64)+".scope\n")
	put(t, p+"/task/12/stat", statLine("R", "400"))
	put(t, p+"/task/14/stat", statLine("D", "404"))
	put(t, p+"/task/14/wchan", "ib_umem_stop_invalidation_notifier\n")
	rows, ok := NewBudget().Observe(root, []nvml.ProcessInfo{{Pid: 12, UsedGpuMemory: 65536}})
	if !ok || len(rows) != 1 {
		t.Fatalf("missing rows: %v %v", ok, rows)
	}
	got := rows[0]
	if got.PodUID != "12345678-abcd-1111-2222-123412341234" || got.Container != strings.Repeat("a", 12) ||
		got.PID != "12" || got.Start != "400" || got.Memory == nil || *got.Memory != 65536 || got.Blocked != 1 ||
		len(got.Waits) != 1 || got.Waits[0] != (Wait{"14", "404", "ib_umem_stop_invalidation_notifier"}) {
		t.Fatal(got)
	}
	put(t, p+"/task/14/wchan", "unexpected content\nprivate")
	rows, ok = NewBudget().Observe(root, []nvml.ProcessInfo{{Pid: 12, UsedGpuMemory: ^uint64(0)}})
	if !ok || rows[0].Memory != nil || rows[0].Waits[0].Channel != "" {
		t.Fatal(rows)
	}
}

func TestObservePartialOrReusedProcess(t *testing.T) {
	root := t.TempDir()
	put(t, root+"/3/stat", statLine("D", "220"))
	rows, ok := NewBudget().Observe(root, []nvml.ProcessInfo{{Pid: 3}, {Pid: 5}})
	if ok || len(rows) != 1 || rows[0].Complete {
		t.Fatal(rows)
	}
	put(t, root+"/3/task/3/stat", statLine("R", "220"))
	put(t, root+"/3/task/4/stat", statLine("D", "230"))
	b := &Budget{remaining: 1, deadline: time.Now().Add(time.Second)}
	rows, ok = b.Observe(root, []nvml.ProcessInfo{{Pid: 3}})
	if ok || rows[0].Complete {
		t.Fatal("incomplete list reported complete")
	}
	for _, ps := range [][]nvml.ProcessInfo{{{Pid: 3}, {Pid: 3}}, {{Pid: 0}}, {{Pid: 4}}} {
		if _, ok := NewBudget().Observe(root, ps); ok {
			t.Fatal("ambiguous, disappeared or missing PID")
		}
	}
	if rows, ok = NewBudget().Observe(root, nil); !ok || len(rows) != 0 {
		t.Fatal("empty NVML list")
	}
}
