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
	"compress/gzip"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	ec "github.com/scitix/sichek/components/endpointconfig/collector"
	"github.com/stretchr/testify/require"
)

func endpointSample(stamp time.Time, device string) *ec.Info {
	ok := ec.ReadState{Status: "ok"}
	return &ec.Info{
		CollectedAt: stamp.UTC(), BootID: ec.BootID(), GPUs: []ec.GPU{}, PCIeLinks: []ec.PCIeLink{},
		RDMADevices: []ec.RDMADevice{{RDMADev: device, ReadState: ok}},
		Topology:    ec.Topology{ReadState: ok}, FabricManager: ec.FabricManager{ReadState: ec.ReadState{Status: "unsupported"}},
		Netplan: ec.Netplan{ReadState: ok, Source: "/etc/netplan", Devices: []ec.NetplanDevice{}},
		Software: ec.Software{OFED: ec.ReleaseString{ReadState: ec.ReadState{Status: "unavailable"}},
			DOCAHost: ec.HostPackage{ReadState: ok}, Modules: ec.ModuleList{ReadState: ec.ReadState{Status: "partial"}}},
	}
}

type deliveredSnapshot struct {
	Node       string    `json:"node"`
	Timestamp  time.Time `json:"timestamp"`
	Components struct {
		Endpoint *ec.Info `json:"endpoint_config"`
		CPU      MockInfo `json:"cpu"`
	} `json:"components"`
	Issues *nodeAnnotation `json:"issues"`
}

func TestEndpointSnapshotDelivery(t *testing.T) {
	packets := make(chan deliveredSnapshot, 1)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Content-Encoding") != "gzip" {
			http.Error(w, "expected gzip", http.StatusBadRequest)
			return
		}
		gz, err := gzip.NewReader(r.Body)
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		defer gz.Close()
		var snap deliveredSnapshot
		if err := json.NewDecoder(gz).Decode(&snap); err != nil || snap.Node != r.Header.Get("X-Sichek-Node") {
			http.Error(w, "invalid snapshot or node header", http.StatusBadRequest)
			return
		}
		packets <- snap
	}))
	defer server.Close()

	t.Setenv("NODE_NAME", "first-node")
	m := newTestSnapshotMgr(t)
	t.Setenv("NODE_NAME", "second-node")
	other := newTestSnapshotMgr(t)
	require.Equal(t, ResolveNodeName(), other.data.Node)
	latest := map[string]deliveredSnapshot{}
	upload := func(m *SnapshotManager) deliveredSnapshot {
		t.Helper()
		r := NewReporter(ReporterConfig{Endpoint: server.URL, Timeout: time.Second, Gzip: true}, m.path, m.data.Node)
		require.NoError(t, r.pushOnce(context.Background()))
		snap := <-packets
		latest[snap.Node] = snap
		return snap
	}

	a := endpointSample(time.Now().Add(-time.Hour), "old-card")
	b := endpointSample(time.Now(), "replacement-card")
	issues := &nodeAnnotation{CPU: map[string][]*annotation{"warning": {{ErrorName: "existing"}}}}
	m.SetIssues(issues)
	m.Update(ec.ComponentName, a)
	first := upload(m)
	require.Equal(t, a, first.Components.Endpoint)
	other.Update(ec.ComponentName, a)
	upload(other)
	m.Update("cpu", &MockInfo{Value: "changed"})
	second := upload(m)
	require.Equal(t, a, second.Components.Endpoint)
	require.True(t, second.Timestamp.After(first.Timestamp))
	require.Equal(t, "changed", second.Components.CPU.Value)
	m.Update(ec.ComponentName, b)
	third := upload(m)
	require.Equal(t, b, third.Components.Endpoint)
	require.Equal(t, issues, third.Issues)
	require.Equal(t, "changed", third.Components.CPU.Value)
	require.Len(t, latest, 2)
	require.Equal(t, a, latest["second-node"].Components.Endpoint)
	require.Equal(t, b, latest[m.data.Node].Components.Endpoint)
}

func TestEndpointAtomicReplacement(t *testing.T) {
	m := newTestSnapshotMgr(t)
	a := endpointSample(time.Now().Add(-time.Hour), "A")
	b := endpointSample(time.Now(), "B")
	m.Update(ec.ComponentName, a)
	started := make(chan struct{})
	done := make(chan struct{})
	errs := make(chan error, 1)
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		for first := true; ; first = false {
			raw, err := os.ReadFile(m.path)
			var s deliveredSnapshot
			if err == nil {
				err = json.Unmarshal(raw, &s)
			}
			if err == nil {
				v := s.Components.Endpoint
				if v == nil || len(v.RDMADevices) != 1 ||
					!(v.CollectedAt.Equal(a.CollectedAt) && v.RDMADevices[0].RDMADev == "A" ||
						v.CollectedAt.Equal(b.CollectedAt) && v.RDMADevices[0].RDMADev == "B") {
					err = fmt.Errorf("inconsistent endpoint_config in %s", raw)
				}
			}
			if first {
				close(started)
			}
			if err != nil {
				errs <- err
				return
			}
			select {
			case <-done:
				return
			default:
			}
		}
	}()
	<-started
	for i := 0; i < 16; i++ {
		m.Update(ec.ComponentName, b)
		m.Update(ec.ComponentName, a)
	}
	close(done)
	wg.Wait()
	close(errs)
	for err := range errs {
		require.NoError(t, err)
	}
}

func TestEndpointManagerRestart(t *testing.T) {
	t.Setenv("NODE_NAME", "persistent-gpu-node")
	m := newTestSnapshotMgr(t)
	sample := endpointSample(time.Now().Add(-time.Minute), "fixture")
	require.NotEmpty(t, sample.BootID)
	m.Update(ec.ComponentName, sample)
	m.Update("old", &MockInfo{Value: "old"})
	m.SetIssues(&nodeAnnotation{})
	restarted, err := NewSnapshotManager(filepath.Join(filepath.Dir(m.path), "config.yaml"))
	require.NoError(t, err)
	require.Nil(t, restarted.firstFreshWrite)
	r := newEndpointConfigRunner(restarted)
	require.NotNil(t, r)
	require.Equal(t, sample.CollectedAt, r.last)
	restarted.Update("cpu", &MockInfo{Value: "new"})
	raw, err := os.ReadFile(m.path)
	require.NoError(t, err)
	var s deliveredSnapshot
	require.NoError(t, json.Unmarshal(raw, &s))
	require.Equal(t, sample, s.Components.Endpoint)
	require.Equal(t, "new", s.Components.CPU.Value)
	require.Nil(t, s.Issues)
	require.NotContains(t, string(raw), "\"old\"")
	require.Nil(t, newEndpointConfigRunner(nil))
	require.Nil(t, newEndpointConfigRunner(&SnapshotManager{enabled: false}))
}

func TestEndpointRebootBeforeInitialUpload(t *testing.T) {
	m := newTestSnapshotMgr(t)
	stale := endpointSample(time.Now(), "stale")
	stale.BootID = "previous-boot"
	m.Update(ec.ComponentName, stale)
	restarted, err := NewSnapshotManager(filepath.Join(filepath.Dir(m.path), "config.yaml"))
	require.NoError(t, err)
	waitForWrite := restarted.firstFreshWrite
	require.NotNil(t, waitForWrite)
	select {
	case <-waitForWrite:
		t.Fatal("stale file already released for upload")
	default:
	}
	restarted.Update("cpu", &MockInfo{Value: "fresh"})
	select {
	case <-waitForWrite:
	case <-time.After(time.Second):
		t.Fatal("reporter blocked after fresh write")
	}
	raw, err := os.ReadFile(m.path)
	require.NoError(t, err)
	var s deliveredSnapshot
	require.NoError(t, json.Unmarshal(raw, &s))
	require.Nil(t, s.Components.Endpoint)
	require.Equal(t, "fresh", s.Components.CPU.Value)
}

func TestEndpointLegacyReadDetailsOnRestart(t *testing.T) {
	for _, tc := range []struct{ field, value string }{
		{"read_errors", `[{"path":"p","reason":"absent"}]`},
		{"rdma_devices", `[{"rdma_dev":"mlx5_0","status":"partial","reason":"absent"}]`},
	} {
		t.Run(tc.field, func(t *testing.T) {
			m := newTestSnapshotMgr(t)
			sample := endpointSample(time.Now().Add(-time.Minute), "mlx5_0")
			raw, err := json.Marshal(sample)
			require.NoError(t, err)
			var fields map[string]json.RawMessage
			require.NoError(t, json.Unmarshal(raw, &fields))
			fields[tc.field] = json.RawMessage(tc.value)
			raw, err = json.Marshal(map[string]any{"node": m.data.Node, "components": map[string]any{"endpoint_config": fields}})
			require.NoError(t, err)
			require.NoError(t, os.WriteFile(m.path, raw, 0600))
			restarted, err := NewSnapshotManager(filepath.Join(filepath.Dir(m.path), "config.yaml"))
			require.NoError(t, err)
			require.Equal(t, sample.CollectedAt, newEndpointConfigRunner(restarted).last)
			ready := restarted.firstFreshWrite
			require.NotNil(t, ready)
			restarted.Update("cpu", &MockInfo{Value: "fresh"})
			select {
			case <-ready:
			default:
				t.Fatal("first upload still waiting after rewrite")
			}
			raw, err = os.ReadFile(m.path)
			require.NoError(t, err)
			require.NotContains(t, string(raw), `"read_errors"`)
			require.NotContains(t, string(raw), `"reason"`)
			require.Contains(t, string(raw), "mlx5_0")
		})
	}
}
