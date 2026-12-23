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

	"github.com/stretchr/testify/require"
)

type endpointCommandResult struct {
	output string
	err    error
}

func endpointCommandFixture(results map[string]endpointCommandResult) commandFunc {
	return func(ctx context.Context, name string, args ...string) ([]byte, error) {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		key := strings.Join(append([]string{name}, args...), " ")
		r, ok := results[key]
		if !ok {
			return nil, errors.New("unavailable: " + key)
		}
		return []byte(r.output), r.err
	}
}

const (
	docaDebQuery = "dpkg-query -W -f=${db:Status-Status}\\t${binary:Package}\\t${Version}\\n doca-host"
	docaRPMQuery = "rpm -q --qf %{NAME}\\t%{VERSION}-%{RELEASE}\\n doca-host"
)

func TestEndpointSoftware(t *testing.T) {
	for _, tc := range []struct {
		name, deb, rpm, version, source string
	}{
		{"debian", "installed\tdoca-host\t2.9.2-1\n", "", "2.9.2-1", "dpkg-query"},
		{"rpm", "config-files\tdoca-host\t2.9.2-1\n", "doca-host\t3.0.0-2.el9\n", "3.0.0-2.el9", "rpm"},
		{"no release package", "config-files\tdoca-host\t2.9.2-1\n", "", "", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			src := sources{procRoot: t.TempDir(), sysRoot: t.TempDir(), run: endpointCommandFixture(map[string]endpointCommandResult{
				docaDebQuery: {output: tc.deb}, docaRPMQuery: {output: tc.rpm}, "ofed_info -s": {output: "OFED-internal-24.10-1.2.3:\n"},
			})}
			require.NoError(t, os.WriteFile(filepath.Join(src.procRoot, "modules"), []byte("mlx5_core 123 2 mlx5_ib, Live 0x0\nrdma_cm_vendor 123 0 - Live 0x0\n"), 0600))
			dir := filepath.Join(src.sysRoot, "module", "mlx5_core")
			require.NoError(t, os.MkdirAll(dir, 0700))
			require.NoError(t, os.WriteFile(filepath.Join(dir, "version"), []byte("24.10.7\n"), 0600))
			sw, issues := readSoftware(context.Background(), src)
			require.Equal(t, "ok", sw.OFED.Status)
			require.Equal(t, "OFED-internal-24.10-1.2.3:", sw.OFED.Value)
			require.Equal(t, "ok", sw.Modules.Status)
			require.Len(t, sw.Modules.Items, 6)
			for _, mod := range sw.Modules.Items {
				require.Equal(t, mod.Name == "mlx5_core", mod.Loaded)
				if mod.Loaded {
					require.Equal(t, "24.10.7", mod.Version)
					require.Equal(t, "/sys/module/mlx5_core/version", mod.VersionSource)
				}
			}
			require.Equal(t, tc.version, sw.DOCAHost.Version)
			require.Equal(t, tc.source, sw.DOCAHost.Source)
			if tc.version == "" {
				require.Equal(t, "unavailable", sw.DOCAHost.Status)
				require.NotEmpty(t, issues)
			} else {
				require.Equal(t, "ok", sw.DOCAHost.Status)
				require.Equal(t, "doca-host", sw.DOCAHost.Package)
				require.Empty(t, issues)
			}
		})
	}
	t.Run("procfs missing", func(t *testing.T) {
		sw, issues := readSoftware(context.Background(), sources{procRoot: t.TempDir(), sysRoot: t.TempDir(), run: endpointCommandFixture(nil)})
		require.Equal(t, "unavailable", sw.Modules.Status)
		require.Nil(t, sw.Modules.Items)
		require.NotEmpty(t, issues)
	})
}

func TestEndpointSoftwareTruncatedModuleInventory(t *testing.T) {
	src := sources{procRoot: t.TempDir(), sysRoot: t.TempDir(), run: endpointCommandFixture(nil)}
	require.NoError(t, os.WriteFile(filepath.Join(src.procRoot, "modules"), []byte("mlx5_core 3056 0 - Live 0xff\ntruncated"), 0600))
	sw, issues := readSoftware(context.Background(), src)
	require.Equal(t, "partial", sw.Modules.Status)
	require.Len(t, sw.Modules.Items, 1)
	require.True(t, sw.Modules.Items[0].Loaded)
	require.Equal(t, "mlx5_core", sw.Modules.Items[0].Name)
	require.NotEmpty(t, issues)
}
