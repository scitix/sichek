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
	"bytes"
	"compress/gzip"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

type replayCommand struct {
	Argv   []string
	Stdout string
	Exit   int
	Err    error `json:"-"`
}

type replaySpec struct {
	Rails         int
	PhysicalPorts []int             `json:"physical_ports"`
	RDMAPorts     int               `json:"rdma_ports"`
	VFSlots       int               `json:"vf_slots"`
	SampleNetdev  string            `json:"sample_netdev"`
	NVLinkRate    float64           `json:"nvlink_rate"`
	GPUModel      string            `json:"gpu_model"`
	NetFiles      map[string]string `json:"net_files"`
	PCIFiles      map[string]string `json:"pci_files"`
	Symlinks      map[string]string
	Commands      map[string][]replayCommand
}

// Each expected command is matched by individual argv and must execute exactly
// once. The fake has no host fallback, even for an unrecognized executable.
type replayNode struct {
	sys, proc            string
	netplan, netplanRoot string
	spec                 replaySpec
	expected             map[string]replayCommand
	calls                map[string]int
	mu                   sync.Mutex
	links                []string
	devlinks             map[string]map[string]any
	hcas                 []string
}

func (r *replayNode) commands(group string, vars ...string) {
	replace := strings.NewReplacer(vars...)
	for _, cmd := range r.spec.Commands[group] {
		var argv []string
		for _, a := range cmd.Argv {
			argv = append(argv, replace.Replace(a))
		}
		cmd.Stdout = replace.Replace(cmd.Stdout)
		r.expected[strings.Join(argv, "\x00")] = cmd
	}
}

func (r *replayNode) run(ctx context.Context, name string, args ...string) ([]byte, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	key := strings.Join(append([]string{name}, args...), "\x00")
	r.mu.Lock()
	defer r.mu.Unlock()
	r.calls[key]++
	cmd, ok := r.expected[key]
	if !ok {
		return nil, fmt.Errorf("unregistered argv %q", key)
	}
	if cmd.Err != nil {
		return []byte(cmd.Stdout), cmd.Err
	}
	if cmd.Exit != 0 {
		return []byte(cmd.Stdout), fmt.Errorf("exit status %d", cmd.Exit)
	}
	return []byte(cmd.Stdout), nil
}

const replayBridge = "0000:00:01.0"

func (r *replayNode) pci(t *testing.T, bdf string) string {
	t.Helper()
	bus := filepath.Join(r.sys, "bus/pci/devices", bdf)
	if _, err := os.Stat(bus); err == nil {
		return bus
	}
	dir := filepath.Join(r.sys, "devices/pci0000:00", replayBridge)
	if bdf != replayBridge {
		dir = filepath.Join(dir, bdf)
	}
	for f, s := range r.spec.PCIFiles {
		rdmaFile(t, filepath.Join(dir, f), s)
	}
	rdmaLink(t, dir, bus)
	r.commands("pci", "@bdf@", bdf)
	return bus
}

func (r *replayNode) linksFor(t *testing.T, prefix string, params ...string) {
	t.Helper()
	replace := strings.NewReplacer(params...)
	for link, target := range r.spec.Symlinks {
		if strings.HasPrefix(link, prefix) {
			full := filepath.Join(r.sys, replace.Replace(link))
			parent, err := filepath.EvalSymlinks(filepath.Dir(full))
			require.NoError(t, err)
			rdmaLink(t, filepath.Join(r.sys, replace.Replace(target)), filepath.Join(parent, filepath.Base(full)))
		}
	}
}

func (r *replayNode) hca(t *testing.T, name, main string, count int) {
	t.Helper()
	real := filepath.Join(r.pci(t, main), "infiniband", name)
	rdmaFile(t, filepath.Join(real, "board_id"), "MT_synthetic")
	rdmaFile(t, filepath.Join(real, "fw_ver"), "1.0-replay")
	rdmaLink(t, real, filepath.Join(r.sys, "class/infiniband", name))
	r.linksFor(t, "class/infiniband/", "@main@", main, "@hca@", name)
	var mtus strings.Builder
	for port := 1; port <= count; port++ {
		dir := filepath.Join(real, "ports", strconv.Itoa(port))
		for f, s := range map[string]string{"link_layer": "Ethernet", "state": "4: ACTIVE", "phys_state": "5: LinkUp"} {
			rdmaFile(t, filepath.Join(dir, f), s)
		}
		require.NoError(t, os.MkdirAll(filepath.Join(dir, "gids"), 0755))
		fmt.Fprintf(&mtus, "    port: %d\n        active_mtu: 4096 (5)\n", port)
	}
	r.commands("hca", "@hca@", name, "@mtus@", mtus.String())
}

func (r *replayNode) netdev(t *testing.T, hca string, port int, bdf, name, role string, index int) {
	t.Helper()
	real := filepath.Join(r.pci(t, bdf), "net", name)
	for f, s := range r.spec.NetFiles {
		rdmaFile(t, filepath.Join(real, f), s)
	}
	rdmaLink(t, real, filepath.Join(r.sys, "class/net", name))
	r.linksFor(t, "class/net/", "@netdev@", name, "@bdf@", bdf)
	r.links = append(r.links, fmt.Sprintf("link %s/%d state ACTIVE physical_state LINK_UP netdev %s", hca, port, name))
	switch role {
	case "physical":
		rdmaFile(t, filepath.Join(real, "phys_port_name"), fmt.Sprintf("p%d", index))
		r.devlinks[fmt.Sprintf("pci/%s/%d", bdf, 65535+index)] = map[string]any{"flavour": "physical", "netdev": name, "port": index}
		r.commands("physical", "@netdev@", name, "@bdf@", bdf)
	case "representor":
		rdmaFile(t, filepath.Join(real, "phys_port_name"), "pf0vf0")
	}
}

func (r *replayNode) gids(t *testing.T, hca, netdev string, slots int) {
	t.Helper()
	dir := filepath.Join(r.sys, "class/infiniband", hca, "ports/1")
	for i := 0; i < slots; i++ {
		rdmaFile(t, filepath.Join(dir, "gids", strconv.Itoa(i)), "::")
	}
	for _, g := range []struct{ index, gid, typ string }{{"0", "fe80::1", "IB/RoCE v1"}, {strconv.Itoa(slots - 1), "::ffff:192.0.2.10", "RoCE v2"}} {
		rdmaFile(t, filepath.Join(dir, "gids", g.index), g.gid)
		rdmaFile(t, filepath.Join(dir, "gid_attrs/types", g.index), g.typ)
		rdmaFile(t, filepath.Join(dir, "gid_attrs/ndevs", g.index), netdev)
	}
}

func (r *replayNode) rail(t *testing.T, rail int) {
	t.Helper()
	cx := r.spec.VFSlots > 0
	stem := fmt.Sprintf("0000:%02x:01.", 0x65+rail)
	hca := fmt.Sprintf("mlx5_%d", rail+1)
	if cx {
		stem = fmt.Sprintf("0000:%02x:00.", 0x19+rail)
		hca = fmt.Sprintf("roce_r%d", rail)
	}
	main := stem + "0"
	r.hcas = append(r.hcas, hca)
	r.hca(t, hca, main, r.spec.RDMAPorts)
	r.commands("pf", "@bdf@", main)
	mapped := map[int]bool{}
	for plane, port := range r.spec.PhysicalPorts {
		netdev := fmt.Sprintf("eth%d", rail+1)
		if cx {
			netdev = fmt.Sprintf("eth_r%d_p%d", rail, plane)
		}
		r.netdev(t, hca, port, stem+strconv.Itoa(plane), netdev, "physical", plane)
		mapped[port] = true
		if !cx {
			r.gids(t, hca, netdev, 4)
		}
	}
	if !cx {
		return
	}
	r.netdev(t, hca, 1, main, fmt.Sprintf("rep_r%d", rail), "representor", 0)
	for port := 2; port <= r.spec.RDMAPorts; port++ {
		if !mapped[port] {
			r.links = append(r.links, fmt.Sprintf("link %s/%d state DOWN physical_state DISABLED", hca, port))
		}
	}
	vf := fmt.Sprintf("roce_vf_r%d_0", rail)
	netdev := fmt.Sprintf("v_r%d_0", rail)
	r.hca(t, vf, stem+"4", 1)
	rdmaLink(t, filepath.Join(r.sys, "bus/pci/devices", main), filepath.Join(r.sys, "bus/pci/devices", stem+"4", "physfn"))
	r.netdev(t, vf, 1, stem+"4", netdev, "vf", 0)
	r.gids(t, vf, netdev, r.spec.VFSlots)
}

func newReplayNode(t *testing.T, model string) *replayNode {
	t.Helper()
	r := &replayNode{sys: t.TempDir(), proc: t.TempDir(), netplan: t.TempDir(), netplanRoot: t.TempDir(), expected: map[string]replayCommand{}, calls: map[string]int{}, devlinks: map[string]map[string]any{}}
	data, err := os.ReadFile(filepath.Join("testdata", model+".json"))
	require.NoError(t, err)
	require.NoError(t, json.Unmarshal(data, &r.spec))
	rdmaFile(t, filepath.Join(r.proc, "modules"), "mlx5_core 1 0 - Live 0x0\nmlx5_ib 1 0 - Live 0x0\n")
	rdmaFile(t, filepath.Join(r.proc, "sys/kernel/random/boot_id"), "synthetic-boot")
	r.pci(t, replayBridge)
	for rail := 0; rail < r.spec.Rails; rail++ {
		r.rail(t, rail)
	}
	var inventory, nvlinks, topo strings.Builder
	var labels []string
	for gpu := 0; gpu < 8; gpu++ {
		label := fmt.Sprintf("GPU%d", gpu)
		labels = append(labels, label)
		bdf := fmt.Sprintf("0000:%02x:00.0", 0x91+gpu)
		rdmaFile(t, filepath.Join(r.pci(t, bdf), "vendor"), "0x10de")
		fmt.Fprintf(&inventory, "%d, GPU-fixture-%d, NVIDIA %s, %s, 580.1\n", gpu, gpu, r.spec.GPUModel, bdf)
		fmt.Fprintf(&nvlinks, "GPU %d: NVIDIA %s (UUID: GPU-fixture-%d)\n", gpu, r.spec.GPUModel, gpu)
		for link := 0; link < 18; link++ {
			fmt.Fprintf(&nvlinks, "    Link %d: %g GB/s\n", link, r.spec.NVLinkRate)
		}
	}
	for i := range r.hcas {
		labels = append(labels, fmt.Sprintf("NIC%d", i))
	}
	fmt.Fprintln(&topo, strings.Join(labels, " ")+" CPU Affinity NUMA Affinity GPU NUMA ID")
	for _, row := range labels {
		fmt.Fprint(&topo, row)
		for _, col := range labels {
			distance := "PXB"
			if row == col {
				distance = "X"
			} else if strings.HasPrefix(row, "GPU") && strings.HasPrefix(col, "GPU") {
				distance = "NV18"
			}
			fmt.Fprint(&topo, " ", distance)
		}
		topo.WriteString("\n")
	}
	topo.WriteString("NIC Legend:\n")
	for i, hca := range r.hcas {
		fmt.Fprintf(&topo, " NIC%d: %s\n", i, hca)
	}
	devlinks, err := json.Marshal(map[string]any{"port": r.devlinks})
	require.NoError(t, err)
	r.commands("host", "@gpu_list@", inventory.String(), "@nvlinks@", nvlinks.String(), "@topo@", topo.String(), "@links@", strings.Join(r.links, "\n"), "@devlinks@", string(devlinks))
	netplanFile := "network:\n  version: 2\n  ethernets:\n    " + r.spec.SampleNetdev + ": {}\n"
	require.NoError(t, os.WriteFile(filepath.Join(r.netplan, "01-replay.yaml"), []byte(netplanFile), 0600))
	argv := []string{"netplan", "get", "--root-dir", r.netplanRoot}
	r.expected[strings.Join(argv, "\x00")] = replayCommand{}
	return r
}

func (r *replayNode) collect(t *testing.T) *Info {
	t.Helper()
	c := Collector{src: sources{
		sysRoot: r.sys, procRoot: r.proc, netplanDir: r.netplan, netplanRoot: r.netplanRoot, run: r.run,
		runOutput: func(ctx context.Context, name string, args ...string) ([]byte, []byte, error) {
			stdout, err := r.run(ctx, name, args...)
			return stdout, nil, err
		},
	}, budget: time.Minute}
	start := time.Now()
	info, err := c.Collect(context.Background())
	elapsed := time.Since(start)
	require.NoError(t, err)
	for argv := range r.expected {
		require.Equal(t, 1, r.calls[argv], "query count for %q", strings.Split(argv, "\x00"))
	}
	for argv := range r.calls {
		require.Contains(t, r.expected, argv, "unexpected argv")
	}
	for n := 0; n < 2; n++ {
		_, err := info.JSON()
		require.NoError(t, err)
	}
	for argv, n := range r.calls {
		require.Equal(t, 1, n, "repeated execution %q", argv)
	}
	require.Equal(t, "ok", info.Software.DOCAHost.Status)
	require.Equal(t, "ok", info.Topology.Status)
	require.Equal(t, "ok", info.FabricManager.Status)
	require.Equal(t, "ok", info.Netplan.Status)
	require.Len(t, info.Netplan.Devices, 1)
	require.False(t, info.Netplan.Devices[0].IgnoreCarrier)
	require.Greater(t, len(info.PCIeLinks), 8)
	require.Len(t, info.GPUs, 8)
	require.Len(t, info.GPUs[0].NVLink.Links, 18)
	require.Equal(t, r.spec.NVLinkRate, *info.GPUs[0].NVLink.Links[0].SpeedGBps)
	// An explicitly synthetic envelope contains other populated inventory groups.
	// Device identities and measurements in these groups are derived from this replay.
	var gpuRows, nicRows []map[string]any
	for _, g := range info.GPUs {
		gpuRows = append(gpuRows, map[string]any{"uuid": g.UUID, "name": g.Name, "bdf": g.BDF})
	}
	for _, d := range info.RDMADevices {
		nicRows = append(nicRows, map[string]any{"ib_dev": d.RDMADev, "bdf": d.BDF, "fw_ver": d.Firmware})
	}
	components := map[string]any{"endpoint_config": info, "nvidia": map[string]any{"gpus": gpuRows}, "infiniband": map[string]any{"ib_hardware_info": nicRows}, "cpu": map[string]any{"num_cpu": 192}, "memory": map[string]any{"total_bytes": 1 << 40}}
	raw, err := json.MarshalIndent(map[string]any{"node": "synthetic-replay", "timestamp": info.CollectedAt, "components": components, "issues": map[string]any{}}, "", "  ")
	require.NoError(t, err)
	var compressed bytes.Buffer
	z := gzip.NewWriter(&compressed)
	_, err = z.Write(raw)
	require.NoError(t, err)
	require.NoError(t, z.Close())
	t.Logf("synthetic %s snapshot bytes=%d gzip_bytes=%d read_only_commands=%d replay_collect=%s", r.spec.GPUModel, len(raw), compressed.Len(), len(r.calls), elapsed)
	require.Less(t, len(raw), 10<<20)
	require.Less(t, compressed.Len(), 10<<20)
	return info
}

func TestEndpointReplayBF3(t *testing.T) {
	r := newReplayNode(t, "bf3")
	info := r.collect(t)
	require.Empty(t, info.ReadErrors)
	require.Len(t, info.RDMADevices, 4)
	d := info.RDMADevices[0]
	require.Equal(t, "mlx5_1", d.RDMADev)
	p := d.Ports[0]
	require.Equal(t, "eth1", p.Netdev)
	require.Equal(t, "0000:65:01.0", p.NetdevBDF)
	require.Equal(t, 4200, *p.MTU)
	require.Equal(t, 4096, *p.ActiveMTU)
	require.Len(t, p.GIDTable.Entries, 2)
	for _, e := range p.GIDTable.Entries {
		require.Equal(t, "eth1", e.Netdev)
	}
	require.Equal(t, "ok", p.QoS.Status)
	require.Equal(t, 5, p.QoS.DSCPToPriority[59])
	require.Equal(t, 50, *p.QoS.TrafficClasses[5].BandwidthPercent)
	require.Equal(t, 1, *p.QoS.PFC[5].Enabled)
	require.Equal(t, uint64(1), *p.CC.Slots[15].Value)
	require.Equal(t, uint64(0), *p.CC.Slots[0].Value)
	require.Equal(t, uint64(0), *p.ARRuntime.ForcedEnable)
	require.Equal(t, "ok", d.ARFirmware.Status)
}

func TestEndpointReplayCX8(t *testing.T) {
	r := newReplayNode(t, "cx8")
	info := r.collect(t)
	require.Len(t, info.RDMADevices, 16)
	var physical, reps, vfs int
	for _, d := range info.RDMADevices {
		if d.Function == "vf" {
			vfs++
			require.Nil(t, d.ARFirmware)
			p := d.Ports[0]
			require.Equal(t, "vf", p.Role)
			require.Equal(t, 255, *p.GIDTable.Slots)
			require.Nil(t, p.CC)
			require.Nil(t, p.QoS)
			if d.RDMADev == "roce_vf_r0_0" {
				require.Equal(t, "0000:19:00.0", d.ParentBDF)
				require.Len(t, p.GIDTable.Entries, 2)
				require.Equal(t, "IB/RoCE v1", p.GIDTable.Entries[0].Type)
				require.Equal(t, "RoCE v2", p.GIDTable.Entries[1].Type)
				require.Equal(t, "v_r0_0", p.GIDTable.Entries[1].Netdev)
			}
			continue
		}
		require.Len(t, d.Ports, 72)
		require.Equal(t, d.BDF, d.ARFirmware.BDF)
		for _, p := range d.Ports {
			switch p.Role {
			case "physical":
				physical++
				require.Equal(t, p.NetdevBDF, p.CC.BDF)
				require.Equal(t, 1, p.CC.LocalPort)
				require.Equal(t, "ok", p.GIDTable.Status)
				require.Equal(t, 0, *p.GIDTable.Slots)
				require.Equal(t, []GIDEntry{}, p.GIDTable.Entries)
				if p.Netdev == r.spec.SampleNetdev {
					require.Equal(t, 18, p.Port)
					require.Equal(t, 9050, *p.MTU)
					require.Equal(t, 4096, *p.ActiveMTU)
					require.Equal(t, "ok", p.QoS.Status)
					require.Equal(t, "vendor", p.QoS.TrafficClasses[5].TSA)
					for i := 40; i <= 47; i++ {
						require.Equal(t, 5, p.QoS.DSCPToPriority[i])
					}
					require.Equal(t, uint64(0), *p.CC.Slots[15].Value)
					require.Equal(t, uint64(1), *p.CC.Slots[0].Value)
					require.Equal(t, uint64(1), *p.ARRuntime.ForcedEnable)
				}
			case "representor":
				reps++
				require.Nil(t, p.QoS)
				require.Nil(t, p.CC)
			}
		}
	}
	require.Equal(t, 32, physical)
	require.Equal(t, 8, reps)
	require.Equal(t, 8, vfs)
}

func TestEndpointReplayFailures(t *testing.T) {
	r := newReplayNode(t, "cx8")
	inject := func(result replayCommand, argv ...string) {
		key := strings.Join(argv, "\x00")
		require.Contains(t, r.expected, key)
		r.expected[key] = result
	}
	inject(replayCommand{Err: errors.New("executable not found")}, "mlnx_qos", "-i", "eth_r0_p0")
	inject(replayCommand{Stdout: "Register not supported by device", Exit: 1}, "mlxreg", "-d", "0000:19:00.0", "--get", "--reg_name", "ROCE_ACCL")
	inject(replayCommand{Err: errors.New("permission denied")}, "mlxconfig", "-d", "0000:19:00.0", "-e", "q", "ROCE_ADAPTIVE_ROUTING_EN")
	inject(replayCommand{Err: context.DeadlineExceeded}, "mlxreg", "-d", "0000:19:00.0", "--get", "--op", "cmd_type=3", "--reg_name", "PPCC", "--indexes", "local_port=1,pnat=0,lp_msb=0,algo_slot=15,algo_param_index=0")
	info := r.collect(t)
	d := info.RDMADevices[0]
	require.Equal(t, "roce_r0", d.RDMADev)
	require.Equal(t, "unavailable", d.ARFirmware.Status)
	require.Contains(t, d.ARFirmware.Reason, "permission denied")
	p := d.Ports[17]
	require.Equal(t, "eth_r0_p0", p.Netdev)
	require.Equal(t, "unavailable", p.QoS.Status)
	require.Contains(t, p.QoS.Reason, "executable not found")
	require.Equal(t, "unsupported", p.ARRuntime.Status)
	require.Equal(t, "partial", p.CC.Status)
	require.Contains(t, p.CC.Slots[15].Reason, "deadline")
	require.Nil(t, p.CC.Slots[15].Value)
	require.Equal(t, uint64(1), *p.CC.Slots[0].Value)
	require.Equal(t, "ok", p.GIDTable.Status)
	require.Equal(t, 0, *p.GIDTable.Slots)
	require.Equal(t, "ok", d.Ports[35].QoS.Status)
}
