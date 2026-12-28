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
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

func netplanFixtureSource(t *testing.T, files map[string]string, runOutput commandOutputFunc) sources {
	t.Helper()
	dir := t.TempDir()
	for name, content := range files {
		require.NoError(t, os.WriteFile(filepath.Join(dir, name), []byte(content), 0600))
	}
	return sources{netplanDir: dir, runOutput: runOutput}
}

func TestCollectNetplanMergesAndSortsDevices(t *testing.T) {
	var stagedRoot string
	src := netplanFixtureSource(t, map[string]string{
		"00-ignored.yml": "network: {ethernets: {ignored: {ignore-carrier: true}}}",
		".hidden.yaml":   "network: {ethernets: {hidden: {ignore-carrier: true}}}",
		"10-first.yaml":  "network:\n  version: 2\n  ethernets:\n    eth8:\n      ignore-carrier: no\n    eth7: {}\n",
		"20-second.yaml": "network:\n  ethernets:\n    eth8:\n      mtu: 9000\n    eth7:\n      ignore-carrier: YES\n",
	}, func(_ context.Context, name string, args ...string) ([]byte, []byte, error) {
		require.Equal(t, "netplan", name)
		require.Equal(t, []string{"get", "--root-dir"}, args[:2])
		stagedRoot = args[2]
		info, err := os.Stat(filepath.Join(stagedRoot, "etc/netplan/10-first.yaml"))
		require.NoError(t, err)
		require.Equal(t, os.FileMode(0600), info.Mode().Perm())
		return nil, []byte("WARNING: fixture"), nil
	})
	got, issues := collectNetplan(context.Background(), src)
	require.Empty(t, issues)
	require.Equal(t, "ok", got.Status)
	require.Equal(t, "/etc/netplan", got.Source)
	require.Equal(t, []NetplanDevice{
		{File: "20-second.yaml", Device: "eth7", IgnoreCarrier: true},
		{File: "20-second.yaml", Device: "eth8", IgnoreCarrier: false},
	}, got.Devices)
	require.NotEmpty(t, stagedRoot)
}

func TestCollectNetplanAliasesAndMergeKey(t *testing.T) {
	files := map[string]string{
		"10-alias.yaml": "network: &network\n  version: 2\n  ethernets: &devices\n    eth2: {ignore-carrier: on}\nnetwork:\n  ethernets: *devices\n",
		"20-merge.yaml": "defaults: &defaults\n  ignore-carrier: true\nnetwork:\n  ethernets:\n    eth3:\n      <<: *defaults\n",
	}
	src := netplanFixtureSource(t, files, func(context.Context, string, ...string) ([]byte, []byte, error) {
		return nil, []byte("Command failed: merge keys are not supported"), nil
	})
	got, issues := collectNetplan(context.Background(), src)
	require.Equal(t, "partial", got.Status)
	require.Equal(t, []NetplanDevice{{File: "10-alias.yaml", Device: "eth2", IgnoreCarrier: true}, {File: "20-merge.yaml", Device: "eth3", IgnoreCarrier: false}}, got.Devices)
	require.NotEmpty(t, issues)
}

func TestCollectNetplanRejectsAliasOutsideNetworkEthernets(t *testing.T) {
	src := netplanFixtureSource(t, map[string]string{"01-alias.yaml": "shared: &shared\n  eth0: {}\nnetwork:\n  bonds: *shared\n  ethernets: *shared\n"}, func(context.Context, string, ...string) ([]byte, []byte, error) {
		return nil, nil, nil
	})
	got, issues := collectNetplan(context.Background(), src)
	require.Equal(t, "unavailable", got.Status)
	require.Empty(t, got.Devices)
	require.NotEmpty(t, issues)
}

func TestCollectNetplanRejectsInvalidValuesAndCapsIssues(t *testing.T) {
	var body strings.Builder
	body.WriteString("network:\n  ethernets:\n")
	for i := 0; i < netplanMaxErr+20; i++ {
		body.WriteString("    eth" + strings.Repeat("x", i%3) + string(rune('a'+i%26)) + ": {ignore-carrier: 1}\n")
	}
	src := netplanFixtureSource(t, map[string]string{"01.yaml": body.String()}, func(context.Context, string, ...string) ([]byte, []byte, error) {
		return nil, nil, nil
	})
	got, issues := collectNetplan(context.Background(), src)
	require.Equal(t, "partial", got.Status)
	require.Len(t, issues, netplanMaxErr)
	for _, device := range got.Devices {
		require.False(t, device.IgnoreCarrier)
	}
}

func TestCollectNetplanCommandStatuses(t *testing.T) {
	for _, tc := range []struct {
		name, stderr string
		err          error
		status       string
	}{
		{"warning accepted", "WARNING: accepted", nil, "ok"},
		{"command failed marker", "Command failed: invalid", nil, "partial"},
		{"nonzero exit", "", exec.Command("false").Run(), "partial"},
		{"command unavailable", "", errors.New("netplan missing"), "unavailable"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			src := netplanFixtureSource(t, map[string]string{"01.yaml": "network: {version: 2, ethernets: {eth0: {}}}"}, func(context.Context, string, ...string) ([]byte, []byte, error) {
				return nil, []byte(tc.stderr), tc.err
			})
			got, _ := collectNetplan(context.Background(), src)
			require.Equal(t, tc.status, got.Status)
		})
	}
}

func TestCollectNetplanRejectsWithoutDevicesAsUnavailable(t *testing.T) {
	src := netplanFixtureSource(t, map[string]string{"01.yaml": "network: {zzz: true}"}, func(context.Context, string, ...string) ([]byte, []byte, error) {
		return nil, []byte("Command failed: unknown key 'zzz'"), nil
	})
	got, _ := collectNetplan(context.Background(), src)
	require.Equal(t, "unavailable", got.Status)
	require.Empty(t, got.Devices)
}

func TestCollectNetplanHandlesCyclicYAMLAlias(t *testing.T) {
	src := netplanFixtureSource(t, map[string]string{"01.yaml": "a: &a {b: *a}\nnetwork: {ethernets: {eth0: {}}}\n"}, func(context.Context, string, ...string) ([]byte, []byte, error) {
		return nil, nil, nil
	})
	got, _ := collectNetplan(context.Background(), src)
	require.Equal(t, "ok", got.Status)
	require.Equal(t, "eth0", got.Devices[0].Device)
}

func TestCollectNetplanTreatsDanglingSymlinkAsRejected(t *testing.T) {
	dir := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(dir, "10.yaml"), []byte("network: {ethernets: {eth0: {}}}"), 0600))
	require.NoError(t, os.Symlink("missing.yaml", filepath.Join(dir, "20.yaml")))
	src := sources{netplanDir: dir, netplanRoot: t.TempDir(), runOutput: func(context.Context, string, ...string) ([]byte, []byte, error) {
		return nil, nil, nil
	}}
	got, _ := collectNetplan(context.Background(), src)
	require.Equal(t, "partial", got.Status)
	require.Equal(t, "eth0", got.Devices[0].Device)
}
