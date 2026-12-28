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
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func TestEndpointRoundReplacesInventory(t *testing.T) {
	root := t.TempDir()
	const a, b, z = "0000:10:00.0", "0000:20:00.0", "0000:30:00.0"
	// Deliberately create devices and ports out of order. On the next round
	// device z disappears, and the inventory command reverses its surviving rows.
	for _, row := range []struct {
		bdf, name string
		port      int
	}{{z, "rail_z", 1}, {b, "rail_b", 1}, {a, "rail_a", 14}, {a, "rail_a", 2}} {
		rdmaFixture(t, root, row.bdf, row.name, "", "", row.port, "InfiniBand")
	}
	const rowA = "7, GPU-a, NVIDIA B300, 0000:40:00.0, 580.1"
	const rowB = "2, GPU-b, NVIDIA B300, 0000:50:00.0, 580.1"
	const rowZ = "3, GPU-z, NVIDIA B300, 0000:60:00.0, 580.1"
	inventory := strings.Join([]string{rowZ, rowA, rowB}, "\n")
	c := Collector{budget: time.Second, src: sources{sysRoot: root, procRoot: root, run: func(_ context.Context, command string, args ...string) ([]byte, error) {
		switch command + " " + strings.Join(args, " ") {
		case gpuListQuery:
			return []byte(inventory), nil
		case "rdma link show":
			return []byte(""), nil
		case "devlink -j port show":
			return []byte(`{"port":{}}`), nil
		}
		return nil, errors.New("fixture tool unavailable")
	}}}
	first, err := c.Collect(context.Background())
	require.NoError(t, err)
	require.Len(t, first.GPUs, 3)
	require.Len(t, first.RDMADevices, 3)
	require.Equal(t, []string{"GPU-a", "GPU-b", "GPU-z"}, []string{first.GPUs[0].UUID, first.GPUs[1].UUID, first.GPUs[2].UUID})
	require.Equal(t, []string{"rail_a", "rail_b", "rail_z"}, []string{first.RDMADevices[0].RDMADev, first.RDMADevices[1].RDMADev, first.RDMADevices[2].RDMADev})
	require.Len(t, first.RDMADevices[0].Ports, 2)
	require.Equal(t, []int{2, 14}, []int{first.RDMADevices[0].Ports[0].Port, first.RDMADevices[0].Ports[1].Port})
	before, err := first.JSON()
	require.NoError(t, err)

	require.NoError(t, os.Remove(filepath.Join(root, "class/infiniband/rail_z")))
	inventory = strings.Join([]string{rowB, rowA}, "\n")
	second, err := c.Collect(context.Background())
	require.NoError(t, err)
	require.Len(t, second.GPUs, 2)
	require.Len(t, second.RDMADevices, 2)
	require.Equal(t, []string{"GPU-a", "GPU-b"}, []string{second.GPUs[0].UUID, second.GPUs[1].UUID})
	require.Equal(t, []string{"rail_a", "rail_b"}, []string{second.RDMADevices[0].RDMADev, second.RDMADevices[1].RDMADev})
	require.Equal(t, []int{2, 14}, []int{second.RDMADevices[0].Ports[0].Port, second.RDMADevices[0].Ports[1].Port})
	fresh, err := second.JSON()
	require.NoError(t, err)
	for _, removed := range []string{"GPU-z", "rail_z", z, "0000:60:00.0"} {
		require.NotContains(t, fresh, removed)
	}
	after, err := first.JSON()
	require.NoError(t, err)
	require.Equal(t, before, after)
}

func TestEndpointRoundMidCollectionDeadline(t *testing.T) {
	root := t.TempDir()
	const first, second = "0000:17:00.0", "0000:ab:00.0"
	fabricPCIFixture(t, root, first)
	fabricPCIFixture(t, root, second)
	require.NoError(t, os.MkdirAll(filepath.Join(root, "class/infiniband"), 0755))
	var queries []string
	src := sources{sysRoot: root, procRoot: root, run: func(ctx context.Context, name string, args ...string) ([]byte, error) {
		key := name + " " + strings.Join(args, " ")
		switch key {
		case gpuListQuery:
			return []byte(bothGPUs), nil
		case "nvidia-smi nvlink -s":
			return []byte("GPU 0: NVIDIA H20 (UUID: GPU-a)\n Link 0: 26.562 GB/s\nGPU 10: NVIDIA B300 (UUID: GPU-b)\n Link 0: 53.125 GB/s"), nil
		case "ofed_info -s":
			return []byte("MLNX_OFED_LINUX-24.10"), nil
		case fabricShowQuery:
			return []byte(fabricInactive), nil
		}
		if name == "lspci" {
			queries = append(queries, key)
			<-ctx.Done()
			return nil, ctx.Err()
		}
		return nil, errors.New("fixture tool unavailable")
	}}
	c := Collector{src: src, budget: 250 * time.Millisecond}
	info, err := c.Collect(context.Background())
	require.NoError(t, err)
	require.Equal(t, []string{"lspci -Dvv -s " + first}, queries)
	require.Len(t, info.GPUs, 2)
	require.Equal(t, "MLNX_OFED_LINUX-24.10", info.Software.OFED.Value)
	require.Equal(t, "580.1", info.Software.GPUDriverVersion)
	require.Equal(t, 26.562, *info.GPUs[0].NVLink.Links[0].SpeedGBps)
	require.Equal(t, "partial", info.GPUs[0].PCIe.Status)
	require.Equal(t, 32.0, *info.GPUs[0].PCIe.CurSpeedGTs)
	require.Equal(t, "unavailable", info.GPUs[0].PCIe.DevCtl.Status)
	require.Equal(t, "unavailable", info.GPUs[1].PCIe.Status)
	require.Nil(t, info.GPUs[1].PCIe.CurSpeedGTs)
	require.Contains(t, info.ReadErrors, ReadError{Path: "pcie." + second, Reason: context.DeadlineExceeded.Error()})
	require.Contains(t, info.ReadErrors, ReadError{Path: "endpoint_config", Reason: context.DeadlineExceeded.Error()})
}
