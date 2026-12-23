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
package service

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
	"time"

	ec "github.com/scitix/sichek/components/endpointconfig/collector"
	"github.com/stretchr/testify/require"
)

func TestEndpointSchedule(t *testing.T) {
	now := time.Now()
	require.Zero(t, nextEndpointDelay(now, time.Time{}))
	require.Zero(t, nextEndpointDelay(now, now.Add(time.Hour)))
	require.Zero(t, nextEndpointDelay(now, now.Add(-2*time.Hour)))
	require.Equal(t, 45*time.Minute, nextEndpointDelay(now, now.Add(-15*time.Minute)))
	require.Equal(t, now.Add(time.Hour), nextEndpointStart(now, now.Add(time.Minute), time.Hour))
	require.Equal(t, now.Add(4*time.Hour), nextEndpointStart(now, now.Add(3*time.Hour), time.Hour))
	require.Equal(t, now.Add(4*time.Hour), nextEndpointStart(now, now.Add(3*time.Hour+10*time.Minute), time.Hour))
}

func TestEndpointRestore(t *testing.T) {
	now := time.Now().UTC()
	path := filepath.Join(t.TempDir(), "snapshot.json")
	for _, tc := range []struct {
		name, node, boot string
		stamp            time.Time
		valid            bool
	}{
		{"matching", "node", "boot", now, true}, {"stale", "node", "boot", now.Add(-2 * time.Hour), true},
		{"other node", "different", "boot", now, false}, {"reboot", "node", "old", now, false},
		{"missing boot", "node", "", now, false}, {"future", "node", "boot", now.Add(time.Hour), false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			sample := endpointSample(tc.stamp, "fixture")
			sample.BootID, sample.RDMADevices = tc.boot, []ec.RDMADevice{}
			raw, err := json.Marshal(map[string]any{"node": tc.node, "components": map[string]any{"endpoint_config": sample,
				"other": "old"}})
			require.NoError(t, err)
			require.NoError(t, os.WriteFile(path, raw, 0600))
			info, stale := restoreEndpoint(path, "node", "boot", now)
			require.Equal(t, !tc.valid, stale)
			if tc.valid {
				require.NotNil(t, info)
				require.True(t, info.CollectedAt.Equal(tc.stamp))
			} else {
				require.Nil(t, info)
			}
		})
	}
	for _, raw := range []string{"{", `{"node":"node","components":{}}`, `{"node":"node","components":{"endpoint_config":{"boot_id":"boot","collected_at":"2020-01-01T00:00:00Z"}}}`} {
		require.NoError(t, os.WriteFile(path, []byte(raw), 0600))
		info, _ := restoreEndpoint(path, "node", "boot", now)
		require.Nil(t, info)
	}
	t.Run("missing required reading groups", func(t *testing.T) {
		invalid := &ec.Info{BootID: "boot", CollectedAt: now, RDMADevices: []ec.RDMADevice{}, GPUs: []ec.GPU{}, PCIeLinks: []ec.PCIeLink{}}
		raw, err := json.Marshal(map[string]any{"node": "node", "components": map[string]any{"endpoint_config": invalid}})
		require.NoError(t, err)
		require.NoError(t, os.WriteFile(path, raw, 0600))
		info, stale := restoreEndpoint(path, "node", "boot", now)
		require.Nil(t, info)
		require.True(t, stale)
	})
	t.Run("invalid netplan status", func(t *testing.T) {
		invalid := endpointSample(now, "fixture")
		invalid.Netplan.Status = "unknown"
		raw, err := json.Marshal(map[string]any{"node": "node", "components": map[string]any{"endpoint_config": invalid}})
		require.NoError(t, err)
		require.NoError(t, os.WriteFile(path, raw, 0600))
		info, stale := restoreEndpoint(path, "node", "boot", now)
		require.Nil(t, info)
		require.True(t, stale)
	})
}

func TestEndpointShutdown(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	entered := make(chan struct{})
	published := 0
	r := endpointConfigRunner{interval: time.Hour, collect: func(c context.Context) (*ec.Info, error) {
		close(entered)
		<-c.Done()
		return &ec.Info{}, nil
	}, publish: func(*ec.Info) { published++ }}
	r.start(ctx)
	<-entered
	cancel()
	r.wait()
	require.Zero(t, published)
}
