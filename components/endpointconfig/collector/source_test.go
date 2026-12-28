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
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func TestEndpointWireFormat(t *testing.T) {
	zero := 0
	raw, err := json.Marshal(GIDTable{ReadState: ReadState{Status: "ok"}, Slots: &zero, Entries: []GIDEntry{}})
	require.NoError(t, err)
	require.JSONEq(t, `{"status":"ok","slots":0,"entries":[]}`, string(raw))
}

func TestEndpointInfoJSONOmitsReadErrors(t *testing.T) {
	info := Info{
		RDMADevices: []RDMADevice{{RDMADev: "roce_r0", Ports: []RDMAPort{{
			Port: 1, ReadState: ReadState{Status: "partial", Reason: "not mapped"},
		}}}},
		ReadErrors: []ReadError{{Path: "rdma_devices.roce_r0.ports.1.netdev", Reason: "not mapped"}},
	}
	raw, err := info.JSON()
	require.NoError(t, err)
	require.NotContains(t, raw, `"read_errors"`)
	require.NotContains(t, raw, `"reason"`)
	require.Contains(t, raw, `"status":"partial"`)
}

func TestNetplanJSONShape(t *testing.T) {
	info := Info{Netplan: Netplan{
		ReadState: ReadState{Status: "ok", Reason: "internal"}, Source: "/etc/netplan",
		Devices: []NetplanDevice{{File: "roce.yaml", Device: "eth0", IgnoreCarrier: true}},
	}}
	raw, err := info.JSON()
	require.NoError(t, err)
	var value map[string]json.RawMessage
	require.NoError(t, json.Unmarshal([]byte(raw), &value))
	var netplan map[string]json.RawMessage
	require.NoError(t, json.Unmarshal(value["netplan"], &netplan))
	require.ElementsMatch(t, []string{"status", "source", "devices"}, mapKeys(netplan))
	require.NotContains(t, netplan, "reason")
}

func mapKeys(values map[string]json.RawMessage) []string {
	keys := make([]string, 0, len(values))
	for key := range values {
		keys = append(keys, key)
	}
	return keys
}

func TestEndpointCommandDeadline(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "query")
	require.NoError(t, os.WriteFile(path, []byte("#!/bin/sh\nsleep 30 &\necho $! > \"$1\"\nwait\n"), 0700))
	file := filepath.Join(dir, "pid")
	ctx, cancel := context.WithTimeout(context.Background(), 300*time.Millisecond)
	defer cancel()
	_, err := runCommand(ctx, path, file)
	require.ErrorIs(t, err, context.DeadlineExceeded)
	data, err := os.ReadFile(file)
	require.NoError(t, err)
	var pid int
	_, err = fmt.Sscan(string(data), &pid)
	require.NoError(t, err)
	t.Cleanup(func() { _ = syscall.Kill(pid, syscall.SIGKILL) })
	require.Eventually(t, func() bool {
		// A killed orphan can remain a zombie until the container's init reaps it.
		stat, err := os.ReadFile(fmt.Sprintf("/proc/%d/stat", pid))
		return errors.Is(err, os.ErrNotExist) || strings.Contains(string(stat), ") Z ")
	}, time.Second, 10*time.Millisecond)
}

func TestEndpointCommandArguments(t *testing.T) {
	out, err := runCommand(context.Background(), "printf", "%s", "one two;*")
	require.NoError(t, err)
	require.Equal(t, "one two;*", string(out))
}

func TestEndpointQueryExitsLeavingPipeOpen(t *testing.T) {
	pidFile := filepath.Join(t.TempDir(), "pid")
	_, err := runCommand(context.Background(), "sh", "-c", `sleep 30 & echo $! > "$1"`, "query", pidFile)
	require.Error(t, err)
	raw, err := os.ReadFile(pidFile)
	require.NoError(t, err)
	var pid int
	_, err = fmt.Sscan(string(raw), &pid)
	require.NoError(t, err)
	t.Cleanup(func() { _ = syscall.Kill(pid, syscall.SIGKILL) })
	require.Eventually(t, func() bool {
		stat, err := os.ReadFile(fmt.Sprintf("/proc/%d/stat", pid))
		return errors.Is(err, os.ErrNotExist) || strings.Contains(string(stat), ") Z ")
	}, time.Second, 10*time.Millisecond)
}

func TestEndpointCommandRejectsTruncatedOutput(t *testing.T) {
	out, err := runCommand(context.Background(), "head", "-c", "2097153", "/dev/zero")
	require.ErrorContains(t, err, "exceeds")
	require.Empty(t, out)
}

func TestNetplanGetDiagnostics(t *testing.T) {
	for _, tc := range []struct {
		name, stdout, stderr string
		rejected             bool
	}{
		{"warning", "Command failed: value in accepted config", "WARNING: fixture warning", false},
		{"zero exit rejection", "accepted output", "Command failed: invalid network", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			require.Equal(t, tc.rejected, netplanRejected([]byte(tc.stdout), []byte(tc.stderr), nil))
		})
	}
}
