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
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func TestEndpointRound(t *testing.T) {
	root := t.TempDir()
	require.NoError(t, os.MkdirAll(filepath.Join(root, "class/infiniband"), 0755))
	src := sources{sysRoot: root, procRoot: root, run: func(ctx context.Context, command string, args ...string) ([]byte, error) {
		return nil, errors.New("tool unavailable")
	}}
	c := Collector{src: src, budget: time.Second}
	info, err := c.Collect(context.Background())
	require.NoError(t, err)
	require.NotNil(t, info.RDMADevices)
	require.Empty(t, info.RDMADevices)
	require.NotEmpty(t, info.ReadErrors)
	require.False(t, info.CollectedAt.IsZero())
	require.NotEmpty(t, info.Topology.Status)
	require.NoError(t, os.Remove(filepath.Join(root, "class/infiniband")))
	second, err := c.Collect(context.Background())
	require.NoError(t, err)
	require.NotEqual(t, info, second)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	cancelled, err := c.Collect(ctx)
	require.ErrorIs(t, err, context.Canceled)
	require.Nil(t, cancelled)
}

func TestEndpointRoundDeadlineKeepsResults(t *testing.T) {
	root := t.TempDir()
	src := sources{sysRoot: root, procRoot: root, run: func(ctx context.Context, _ string, _ ...string) ([]byte, error) { <-ctx.Done(); return nil, ctx.Err() }}
	c := Collector{src: src, budget: 20 * time.Millisecond}
	info, err := c.Collect(context.Background())
	require.NoError(t, err)
	require.NotNil(t, info)
	require.Contains(t, fmt.Sprint(info.ReadErrors), "deadline")
}

func TestEndpointRoundPhysicalDeviceConcurrency(t *testing.T) {
	var mu sync.Mutex
	active, peak := 0, 0
	visits := map[int]int{}
	runDeviceGroups([][]int{{1, 2}, {3}, {4, 5}, {6}}, func(group []int) {
		mu.Lock()
		active++
		if active > peak {
			peak = active
		}
		mu.Unlock()
		for _, dev := range group {
			mu.Lock()
			visits[dev]++
			mu.Unlock()
			time.Sleep(time.Millisecond)
		}
		mu.Lock()
		active--
		mu.Unlock()
	})
	require.LessOrEqual(t, peak, 2)
	require.Equal(t, map[int]int{1: 1, 2: 1, 3: 1, 4: 1, 5: 1, 6: 1}, visits)
}

func TestEndpointRoundMissingNetdev(t *testing.T) {
	const pf = "0000:19:00.0"
	root := t.TempDir()
	fabricPCIFixture(t, root, pf)
	info := Info{RDMADevices: []RDMADevice{{RDMADev: "r0", BDF: pf, Function: "pf",
		Ports: []RDMAPort{{Port: 1, Role: "unknown", LinkLayer: "Ethernet"}}}}}
	src := sources{sysRoot: root, run: func(_ context.Context, name string, _ ...string) ([]byte, error) {
		if name != "mlxconfig" {
			return nil, fmt.Errorf("unexpected command %s", name)
		}
		return []byte("Configurations: Default Current Next Boot\nROCE_ADAPTIVE_ROUTING_EN True(1) False(0) True(1)"), nil
	}}
	info.collectSettings(context.Background(), src)
	d := info.RDMADevices[0]
	require.NotNil(t, d.ARFirmware)
	require.Equal(t, "ok", d.ARFirmware.Status)
	p := d.Ports[0]
	require.Equal(t, "unavailable", p.QoS.Status)
	require.Equal(t, "unavailable", p.CC.Status)
	require.Equal(t, "unavailable", p.ARRuntime.Status)
}
