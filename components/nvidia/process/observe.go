// Package process observes only the compute PIDs already returned by NVML.
// The opt-in path requires a host PID namespace. No command lines or arguments leave the node.
package process

import (
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/NVIDIA/go-nvml/pkg/nvml"
)

const (
	maxProcesses = 16   // per card
	maxWaits     = 4    // examples per process
	maxThreads   = 4096 // across one node observation
)

var (
	podPattern       = regexp.MustCompile(`(?:^|[-/])pod([0-9a-f]{8}[-_][0-9a-f]{4}[-_][0-9a-f]{4}[-_][0-9a-f]{4}[-_][0-9a-f]{12})(?:[/.]|$)`)
	containerPattern = regexp.MustCompile(`(?:^|[-/])([0-9a-f]{64})(?:[/.]|$)`)
	waitPattern      = regexp.MustCompile(`^[A-Za-z_][a-zA-Z0-9_.]{0,79}$`)
)

type Wait struct {
	TID, Start, Channel string
}

type Observation struct {
	PID, Start, PodUID, Container string
	Memory                        *uint64
	Blocked                       int
	Waits                         []Wait
	Complete                      bool
}

type Budget struct {
	remaining int
	deadline  time.Time
}

func NewBudget() *Budget {
	return &Budget{remaining: maxThreads, deadline: time.Now().Add(150 * time.Millisecond)}
}

func read(path string) string {
	f, err := os.Open(path)
	if err != nil {
		return ""
	}
	defer f.Close()
	raw, err := io.ReadAll(io.LimitReader(f, 8192))
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(raw))
}

// stat field 2 can contain spaces and parentheses. Use the process start tick
// (field 22) to avoid joining a recycled PID across two samples.
func stat(dir string) (string, string) {
	raw := read(filepath.Join(dir, "stat"))
	i := strings.LastIndexByte(raw, ')')
	if i < 0 {
		return "", ""
	}
	fields := strings.Fields(raw[i+1:])
	if len(fields) < 20 {
		return "", ""
	}
	if _, err := strconv.ParseUint(fields[19], 10, 64); err != nil {
		return "", ""
	}
	return fields[0], fields[19]
}

func ownership(dir string) (pod, container string) {
	for _, line := range strings.Split(read(filepath.Join(dir, "cgroup")), "\n") {
		parts := strings.SplitN(line, ":", 3)
		if len(parts) != 3 {
			continue
		}
		if m := podPattern.FindStringSubmatch(parts[2]); m != nil {
			pod = strings.ReplaceAll(m[1], "_", "-")
		}
		if m := containerPattern.FindStringSubmatch(parts[2]); m != nil {
			container = m[1][:12]
		}
	}
	return
}

func (b *Budget) inspect(dir string, p *Observation) {
	p.PodUID, p.Container = ownership(dir)
	f, err := os.Open(filepath.Join(dir, "task"))
	if err != nil {
		return
	}
	defer f.Close()
	names, err := f.Readdirnames(b.remaining + 1)
	if err != nil && err != io.EOF || len(names) == 0 {
		return
	}
	p.Complete = true
	for _, tid := range names {
		if b.remaining == 0 || time.Now().After(b.deadline) {
			p.Complete = false
			return
		}
		b.remaining--
		thread := filepath.Join(dir, "task", tid)
		state, start := stat(thread)
		if start == "" {
			p.Complete = false
			continue
		}
		if state != "D" {
			continue
		}
		p.Blocked++
		if len(p.Waits) == maxWaits {
			continue
		}
		channel := read(filepath.Join(thread, "wchan"))
		if !waitPattern.MatchString(channel) {
			channel = ""
		}
		if s, t := stat(thread); t != start || s != "D" {
			p.Complete = false
			continue
		}
		p.Waits = append(p.Waits, Wait{tid, start, channel})
	}
}

func (b *Budget) Observe(root string, processes []nvml.ProcessInfo) ([]Observation, bool) {
	var result []Observation
	complete := true
	seen := make(map[uint32]bool)
	for i, p := range processes {
		if i >= maxProcesses || b.remaining <= 0 || time.Now().After(b.deadline) {
			return result, false
		}
		// Ambiguous PID ownership (e.g. multiple GPU instances) cannot be summed.
		if p.Pid == 0 || seen[p.Pid] {
			complete = false
			continue
		}
		seen[p.Pid] = true
		dir := filepath.Join(root, fmt.Sprint(p.Pid))
		_, start := stat(dir)
		if start == "" {
			complete = false
			continue
		}
		item := Observation{PID: fmt.Sprint(p.Pid), Start: start}
		if p.UsedGpuMemory != ^uint64(0) {
			m := p.UsedGpuMemory
			item.Memory = &m
		}
		b.inspect(dir, &item)
		if _, end := stat(dir); end != start {
			complete = false
			continue
		}
		result = append(result, item)
		complete = complete && item.Complete
	}
	return result, complete
}
