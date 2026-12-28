/*
Copyright 2024 The Scitix Authors.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

	http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/
package collector

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/scitix/sichek/components/common"
)

const ComponentName = "endpoint_config"

type Info struct {
	CollectedAt   time.Time     `json:"collected_at"`
	BootID        string        `json:"boot_id,omitempty"`
	Software      Software      `json:"software"`
	RDMADevices   []RDMADevice  `json:"rdma_devices"`
	PCIeLinks     []PCIeLink    `json:"pcie_links"`
	GPUs          []GPU         `json:"gpus"`
	Topology      Topology      `json:"topology"`
	FabricManager FabricManager `json:"fabric_manager"`
	Netplan       Netplan       `json:"netplan"`
	ReadErrors    []ReadError   `json:"-"`
}

var _ common.Info = (*Info)(nil)

func (i *Info) JSON() (string, error) { b, err := json.Marshal(i); return string(b), err }

type Collector struct {
	src    sources
	budget time.Duration
}

func NewCollector() *Collector { return &Collector{src: hostSources(), budget: 5 * time.Minute} }

func BootID() string { return readBootID("/proc") }
func readBootID(procRoot string) string {
	b, err := os.ReadFile(filepath.Join(procRoot, "sys/kernel/random/boot_id"))
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(b))
}

// Collect returns one independent sample. Shutdown discards unfinished work;
// the sample's own deadline preserves the fields already read.
func (c *Collector) Collect(parent context.Context) (*Info, error) {
	if err := parent.Err(); err != nil {
		return nil, err
	}
	ctx, cancel := context.WithTimeout(parent, c.budget)
	defer cancel()
	info := &Info{BootID: readBootID(c.src.procRoot)}
	var issues []ReadError
	info.GPUs, info.Topology, info.FabricManager, issues = readGPU(ctx, c.src)
	info.ReadErrors = append(info.ReadErrors, issues...)
	info.RDMADevices, issues = readRDMA(ctx, c.src)
	info.ReadErrors = append(info.ReadErrors, issues...)
	info.Software, issues = readSoftware(ctx, c.src)
	info.ReadErrors = append(info.ReadErrors, issues...)
	info.Netplan, issues = collectNetplan(ctx, c.src)
	info.ReadErrors = append(info.ReadErrors, issues...)
	for _, g := range info.GPUs {
		if g.DriverVersion != "" {
			info.Software.GPUDriverVersion = g.DriverVersion
			break
		}
	}
	info.collectPCIe(ctx, c.src)
	info.collectSettings(ctx, c.src)
	if err := parent.Err(); err != nil {
		return nil, err
	}
	if ctx.Err() != nil {
		info.ReadErrors = append(info.ReadErrors, ReadError{"endpoint_config", ctx.Err().Error()})
	}
	if info.RDMADevices == nil {
		info.RDMADevices = []RDMADevice{}
	}
	if info.PCIeLinks == nil {
		info.PCIeLinks = []PCIeLink{}
	}
	if info.GPUs == nil {
		info.GPUs = []GPU{}
	}
	sort.Slice(info.ReadErrors, func(i, j int) bool {
		a, b := info.ReadErrors[i], info.ReadErrors[j]
		if a.Path == b.Path {
			return a.Reason < b.Reason
		}
		return a.Path < b.Path
	})
	info.CollectedAt = time.Now().UTC()
	return info, nil
}

func (info *Info) collectPCIe(ctx context.Context, src sources) {
	var bdfs []string
	for _, g := range info.GPUs {
		if g.BDF != "" {
			bdfs = append(bdfs, g.BDF)
		}
	}
	for _, d := range info.RDMADevices {
		if d.BDF != "" {
			bdfs = append(bdfs, d.BDF)
		}
		for _, p := range d.Ports {
			if p.Role == "physical" && p.NetdevBDF != "" {
				bdfs = append(bdfs, p.NetdevBDF)
			}
		}
	}
	links, devices, errs := readPCIe(ctx, src, bdfs)
	info.PCIeLinks = links
	info.ReadErrors = append(info.ReadErrors, errs...)
	for i := range info.GPUs {
		g := &info.GPUs[i]
		if p, ok := devices[g.BDF]; ok {
			g.PCIe = &p
		}
	}
	for i := range info.RDMADevices {
		d := &info.RDMADevices[i]
		if p, ok := devices[d.BDF]; ok {
			d.PCIe = &p
		}
		for j := range d.Ports {
			port := &d.Ports[j]
			if port.Role == "physical" && port.NetdevBDF != d.BDF {
				if p, ok := devices[port.NetdevBDF]; ok {
					port.PCIe = &p
				}
			}
		}
	}
}

// Collect Mellanox settings serially per physical card, with at most two cards
// querying hardware at once. Group sibling functions even when a main function
// cannot be authoritatively selected for firmware queries.
func (info *Info) collectSettings(ctx context.Context, src sources) {
	byCard := map[string][]int{}
	for i, d := range info.RDMADevices {
		key := d.BDF
		if d.ParentBDF != "" {
			key = d.ParentBDF
		}
		if main := resolveMFTMainBDF(src, d); main != "" {
			key = main
		}
		key, _, _ = strings.Cut(key, ".")
		byCard[key] = append(byCard[key], i)
	}
	groups := make([][]int, 0, len(byCard))
	for _, indices := range byCard {
		groups = append(groups, indices)
	}
	var mu sync.Mutex
	runDeviceGroups(groups, func(indices []int) {
		issues := info.collectCardSettings(ctx, src, indices)
		mu.Lock()
		info.ReadErrors = append(info.ReadErrors, issues...)
		mu.Unlock()
	})
}

func runDeviceGroups(groups [][]int, visit func([]int)) {
	var wg sync.WaitGroup
	jobs := make(chan []int)
	for i := 0; i < min(2, len(groups)); i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for g := range jobs {
				visit(g)
			}
		}()
	}
	for _, g := range groups {
		jobs <- g
	}
	close(jobs)
	wg.Wait()
}

func (info *Info) collectCardSettings(ctx context.Context, src sources, indices []int) []ReadError {
	var issues []ReadError
	qos := map[string]*QoS{}
	firmware := map[string]*ARFirmware{}
	cc := map[string]*CC{}
	runtime := map[string]*ARRuntime{}
	for _, i := range indices {
		d := &info.RDMADevices[i]
		base := "rdma_devices." + d.RDMADev
		for j := range d.Ports {
			p := &d.Ports[j]
			ethernet := strings.EqualFold(p.LinkLayer, "Ethernet")
			if ethernet && d.Function == "pf" && d.ARFirmware == nil {
				main := resolveMFTMainBDF(src, *d)
				if main == "" {
					d.ARFirmware = &ARFirmware{ReadState: ReadState{Status: "unavailable", Reason: "primary PCI function unresolved"}}
				} else {
					d.ARFirmware = cachedObservation(firmware, main, func() ARFirmware { return readARFirmware(ctx, src, main) })
				}
				issues = groupIssues(issues, base+".ar_firmware", d.ARFirmware.ReadState, d.ARFirmware.Issues)
			}
			if p.Role == "representor" || p.Role == "vf" || strings.EqualFold(p.LinkLayer, "InfiniBand") {
				continue
			}
			path := fmt.Sprintf("%s.ports.%d.", base, p.Port)
			if p.Role != "physical" || p.Netdev == "" || !ethernet {
				missing := ReadState{Status: "unavailable", Reason: "physical Ethernet port mapping unavailable"}
				if ctx.Err() != nil {
					missing.Reason = ctx.Err().Error()
				}
				p.QoS = &QoS{ReadState: missing}
				p.CC = &CC{ReadState: missing}
				p.ARRuntime = &ARRuntime{ReadState: missing}
				issues = append(issues, ReadError{path + "settings", missing.Reason})
				continue
			}
			p.QoS = cachedObservation(qos, p.Netdev, func() QoS { return readQoS(ctx, src, p.Netdev) })
			issues = groupIssues(issues, path+"qos", p.QoS.ReadState, p.QoS.Issues)
			target := resolveMFTTarget(src, *d, *p)
			if target.PortBDF != "" {
				p.ARRuntime = cachedObservation(runtime, target.PortBDF, func() ARRuntime { return readARRuntime(ctx, src, target.PortBDF) })
			} else {
				p.ARRuntime = &ARRuntime{ReadState: ReadState{Status: "unavailable", Reason: target.Reason}}
			}
			issues = groupIssues(issues, path+"ar_runtime", p.ARRuntime.ReadState, p.ARRuntime.Issues)
			if target.PortBDF != "" && target.LocalPort > 0 {
				key := fmt.Sprintf("%s/%d", target.PortBDF, target.LocalPort)
				value := *cachedObservation(cc, key, func() CC { return readCC(ctx, src, target.PortBDF, target.LocalPort) })
				value.Evidence = target.Evidence
				p.CC = &value
			} else {
				p.CC = &CC{BDF: target.PortBDF, ReadState: ReadState{Status: "unavailable", Reason: target.Reason}}
			}
			issues = groupIssues(issues, path+"cc", p.CC.ReadState, p.CC.Issues)
		}
	}
	return issues
}

// A card's workers own their caches, so reads of a shared target need no locks.
func cachedObservation[V any](cache map[string]*V, key string, read func() V) *V {
	if value, ok := cache[key]; ok {
		return value
	}
	value := read()
	cache[key] = &value
	return &value
}

func groupIssues(dest []ReadError, path string, state ReadState, details []ReadError) []ReadError {
	if len(details) == 0 && (state.Status == "partial" || state.Status == "unavailable") {
		return append(dest, ReadError{path, boundedReason(state.Reason)})
	}
	for _, detail := range details {
		key := path
		if detail.Path != "" {
			key += "." + detail.Path
		}
		dest = append(dest, ReadError{key, boundedReason(detail.Reason)})
	}
	return dest
}
