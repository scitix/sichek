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
	"errors"
	"testing"

	"github.com/stretchr/testify/require"
)

const (
	gpuListQuery    = "nvidia-smi --query-gpu=index,uuid,name,pci.bus_id,driver_version --format=csv,noheader,nounits"
	fabricShowQuery = "systemctl show nvidia-fabricmanager.service --property=LoadState,UnitFileState,ActiveState,SubState"
)

func gpuFixture(t *testing.T, results map[string]endpointCommandResult) ([]GPU, Topology, FabricManager, []ReadError) {
	t.Helper()
	return readGPU(context.Background(), sources{sysRoot: t.TempDir(), procRoot: t.TempDir(), run: endpointCommandFixture(results)})
}

const topoMatrix = "   GPU0 GPU10 NIC10 CPU Affinity NUMA Affinity GPU NUMA ID\nGPU0 X NV18 PXB 0-55 0 N/A\nGPU10 NV18 X NODE 56-111 1 N/A\nNIC10 PXB NODE X\n\nLegend:\n  X = Self\n  NIC Legend:\n    NIC10: mlx5_17\n"
const bothGPUs = "10, GPU-b, NVIDIA B300, 00000000:AB:00.0, 580.1\n0, GPU-a, NVIDIA H20, 00000000:17:00.0, 580.1\n"
const fabricInactive = "LoadState=loaded\nUnitFileState=disabled\nActiveState=inactive\nSubState=dead\n"

func TestEndpointGPU(t *testing.T) {
	gpus, _, _, issues := gpuFixture(t, map[string]endpointCommandResult{
		gpuListQuery:         {output: bothGPUs},
		"nvidia-smi topo -m": {output: topoMatrix}, fabricShowQuery: {output: fabricInactive},
		"nvidia-smi nvlink -s": {output: "GPU 10: NVIDIA B300 (UUID: GPU-b)\n    Link 0: 53.125 GB/s\nGPU 0: NVIDIA H20 (UUID: GPU-a)\n    Link 11: <inactive>\n    Link 0: 26.562 GB/s\n"},
	})
	require.Empty(t, issues)
	require.Len(t, gpus, 2)
	require.Equal(t, "GPU-a", gpus[0].UUID)
	require.Equal(t, "0000:17:00.0", gpus[0].BDF)
	require.Equal(t, "0000:ab:00.0", gpus[1].BDF)
	require.Equal(t, "580.1", gpus[0].DriverVersion)
	require.Equal(t, "ok", gpus[0].NVLink.Status)
	require.Equal(t, 26.562, *gpus[0].NVLink.Links[0].SpeedGBps)
	require.Equal(t, 53.125, *gpus[1].NVLink.Links[0].SpeedGBps)
	link := gpus[0].NVLink.Links[1]
	require.Equal(t, 11, link.Link)
	require.Equal(t, "inactive", link.State)
	require.Nil(t, link.SpeedGBps)
}

func TestEndpointGPUNVLinkMissing(t *testing.T) {
	for _, tc := range []struct {
		name, raw, status string
		err               error
	}{
		{"active without speed", "GPU 0: NVIDIA H20 (UUID: GPU-a)\n Link 0: <active>\n", "partial", nil},
		{"wrong device", "GPU 0: NVIDIA H20 (UUID: GPU-other)\n Link 0: 99 GB/s\n", "unavailable", nil},
		{"unsupported", "GPU 0: NVIDIA H20 (UUID: GPU-a)\nNVLink is not supported on this device\n", "unsupported", nil},
		{"permission", "Insufficient Permissions", "unavailable", errors.New("permission denied")},
	} {
		t.Run(tc.name, func(t *testing.T) {
			gpus, _, _, issues := gpuFixture(t, map[string]endpointCommandResult{
				gpuListQuery: {output: "0, GPU-a, NVIDIA H20, 0000:17:00.0, 535.1"}, "nvidia-smi nvlink -s": {output: tc.raw, err: tc.err},
			})
			require.Equal(t, tc.status, gpus[0].NVLink.Status)
			if tc.status == "partial" {
				require.Equal(t, "active", gpus[0].NVLink.Links[0].State)
				require.Nil(t, gpus[0].NVLink.Links[0].SpeedGBps)
				require.NotEmpty(t, issues)
			} else {
				require.Empty(t, gpus[0].NVLink.Links)
			}
		})
	}
}

func TestEndpointGPUEnumeration(t *testing.T) {
	for _, tc := range []struct {
		name, output string
		err          error
		issue        bool
	}{
		{"empty", "No devices were found\n", nil, false},
		{"permission", "", errors.New("permission denied"), true},
		{"malformed", "index,uuid,name\n", nil, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			gpus, _, _, issues := gpuFixture(t, map[string]endpointCommandResult{gpuListQuery: {output: tc.output, err: tc.err}})
			require.Empty(t, gpus)
			var gpuIssue bool
			for _, e := range issues {
				if e.Path == "gpus" {
					gpuIssue = true
				}
			}
			require.Equal(t, tc.issue, gpuIssue)
		})
	}
}

func TestEndpointTopology(t *testing.T) {
	for _, tc := range []struct{ name, raw, status, nic string }{
		{"legend", topoMatrix, "ok", "mlx5_17"},
		{"underlined header", "\t\x1b[4mGPU0\tGPU10\tNIC10\tCPU Affinity\x1b[0m\nGPU0\t X \tNV18\tPXB\nGPU10\tNV18\t X \tNODE\nNIC Legend:\n NIC10: mlx5_17\n", "ok", "mlx5_17"},
		{"no legend", "GPU0 NIC10 CPU Affinity\nGPU0 X PXB 0-55\nNIC10 PXB X\n", "partial", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, topo, _, issues := gpuFixture(t, map[string]endpointCommandResult{gpuListQuery: {output: bothGPUs}, "nvidia-smi topo -m": {output: tc.raw}})
			require.Equal(t, tc.status, topo.Status)
			require.Equal(t, tc.nic, topo.NICLegend["NIC10"])
			require.Contains(t, topo.Distances, TopoDistance{From: "GPU0", To: "NIC10", Distance: "PXB"})
			if tc.status == "partial" {
				require.NotEmpty(t, issues)
			} else {
				require.Contains(t, topo.Distances, TopoDistance{From: "GPU0", To: "GPU10", Distance: "NV18"})
			}
		})
	}
}

func TestEndpointTopologyInventoryMismatch(t *testing.T) {
	for _, tc := range []struct {
		name, matrix string
		want         []ReadError
	}{
		{"GPU disappeared", "GPU0\nGPU0 X\n", []ReadError{
			{"topology.GPU10.column", "inventory GPU missing from matrix header"},
			{"topology.GPU10.row", "matrix row not reported"},
		}},
		{"GPU column missing", "GPU0\nGPU0 X\nGPU10 PIX\n", []ReadError{
			{"topology.GPU10.column", "inventory GPU missing from matrix header"},
		}},
		{"GPU row missing", "GPU0 GPU10\nGPU0 X PIX\n", []ReadError{
			{"topology.GPU10.row", "matrix row not reported"},
		}},
		{"GPU appeared", "GPU0 GPU10 GPU7\nGPU0 X PIX SYS\nGPU10 PIX X SYS\nGPU7 SYS SYS X\n", []ReadError{
			{"topology.GPU7", "matrix GPU missing from inventory"},
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, topo, _, issues := gpuFixture(t, map[string]endpointCommandResult{
				gpuListQuery: {output: bothGPUs}, "nvidia-smi topo -m": {output: tc.matrix},
			})
			require.Equal(t, "partial", topo.Status)
			require.Contains(t, topo.Distances, TopoDistance{From: "GPU0", To: "GPU0", Distance: "X"})
			for _, issue := range tc.want {
				require.Contains(t, issues, issue)
			}
		})
	}
}

func TestEndpointFabricManager(t *testing.T) {
	for _, tc := range []struct {
		name, out, status, active, enable string
		err                               error
	}{
		{"disabled", fabricInactive, "ok", "inactive", "disabled", nil},
		{"enabled", "LoadState=loaded\nUnitFileState=enabled\nActiveState=active\nSubState=running\n", "ok", "active", "enabled", nil},
		{"unit missing", "LoadState=not-found\nUnitFileState=\nActiveState=inactive\nSubState=dead\n", "unsupported", "inactive", "", errors.New("exit status 4")},
		{"missing property", "LoadState=loaded\nActiveState=active\nSubState=running\n", "partial", "active", "", nil},
		{"bus missing", "", "unavailable", "", "", errors.New("system bus unavailable")},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, _, fm, _ := gpuFixture(t, map[string]endpointCommandResult{fabricShowQuery: {output: tc.out, err: tc.err}})
			require.Equal(t, tc.status, fm.Status)
			require.Equal(t, tc.active, fm.ActiveState)
			require.Equal(t, tc.enable, fm.UnitFileState)
		})
	}
}

func TestEndpointGPUHeaderlessLink(t *testing.T) {
	gpus, _, _, _ := gpuFixture(t, map[string]endpointCommandResult{
		gpuListQuery: {output: bothGPUs}, "nvidia-smi nvlink -s": {output: "Link 0: 53.125 GB/s"},
	})
	require.Len(t, gpus, 2)
	for _, g := range gpus {
		require.Equal(t, "unavailable", g.NVLink.Status)
		require.Empty(t, g.NVLink.Links)
	}
}

func TestEndpointGPUUnsupportedLinkRow(t *testing.T) {
	gpus, _, _, issues := gpuFixture(t, map[string]endpointCommandResult{
		gpuListQuery: {output: bothGPUs}, "nvidia-smi nvlink -s": {output: "GPU 0: NVIDIA H20 (UUID: GPU-a)\nLink 0: 26.562 GB/s\nLink 3: <not supported>"},
	})
	require.Equal(t, "partial", gpus[0].NVLink.Status)
	require.Len(t, gpus[0].NVLink.Links, 2)
	require.Equal(t, NVLink{Link: 3, State: "unsupported"}, gpus[0].NVLink.Links[1])
	require.Contains(t, issues, ReadError{Path: "gpus[GPU-a].nvlink.links[3]", Reason: "link not supported"})
}
