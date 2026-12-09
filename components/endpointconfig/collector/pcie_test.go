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

const fabricPCICtl = `Capabilities: [60] Express (v2) Endpoint
        DevCap: MaxPayload 512 bytes
        DevCtl: CorrErr- NonFatalErr- FatalErr- UnsupReq-
                RlxdOrd+ ExtTag+ PhantFunc- AuxPwr- NoSnoop+ FLReset-
                MaxPayload 256 bytes, MaxReadReq 4096 bytes
        DevSta: CorrErr+
        DevCtl2: Completion Timeout: 50us to 50ms
`

func fabricSysfile(t *testing.T, path, value string) {
	t.Helper()
	require.NoError(t, os.MkdirAll(filepath.Dir(path), 0755))
	require.NoError(t, os.WriteFile(path, []byte(value+"\n"), 0644))
}

func fabricPCIFixture(t *testing.T, root, tree string) string {
	t.Helper()
	dir := filepath.Join(root, "devices", "pci0000:00", tree)
	for k, v := range map[string]string{"current_link_speed": "32.0 GT/s PCIe", "max_link_speed": "64.0 GT/s PCIe", "current_link_width": "16", "max_link_width": "32", "numa_node": "0", "vendor": "0x15b3", "device": "0x1023"} {
		fabricSysfile(t, filepath.Join(dir, k), v)
	}
	bus := filepath.Join(root, "bus/pci/devices")
	require.NoError(t, os.MkdirAll(bus, 0755))
	target, err := filepath.Rel(bus, dir)
	require.NoError(t, err)
	require.NoError(t, os.Symlink(target, filepath.Join(bus, filepath.Base(tree))))
	return dir
}

func TestEndpointPCIe(t *testing.T) {
	root := t.TempDir()
	ctx := context.Background()
	const a, b, c, d, e = "0000:00:01.0", "0000:10:00.0", "0000:16:00.0", "0000:17:00.0", "0000:20:00.0"
	fabricPCIFixture(t, root, a)
	bridge := fabricPCIFixture(t, root, filepath.Join(a, b))
	child := fabricPCIFixture(t, root, filepath.Join(a, b, c))
	fabricPCIFixture(t, root, filepath.Join(a, b, d))
	fabricPCIFixture(t, root, e)
	fabricSysfile(t, filepath.Join(bridge, "max_link_speed"), "16.0 GT/s PCIe")
	require.NoError(t, os.Remove(filepath.Join(child, "max_link_width")))
	queries := map[string]int{}
	run := func(_ context.Context, name string, args ...string) ([]byte, error) {
		require.Equal(t, "lspci", name)
		require.Len(t, args, 3)
		require.Equal(t, []string{"-Dvv", "-s"}, args[:2])
		bdf := args[2]
		queries[bdf]++
		raw := bdf + " Ethernet controller: Device\n" + fabricPCICtl
		switch bdf {
		case b:
			raw += "   ACSCtl: SrcValid- TransBlk- ReqRedir+ CmpltRedir- UpstreamFwd+ EgressCtrl- DirectTrans-\n"
		case c:
			raw += "   ACSCtl: SrcValid- TransBlk- ReqRedir- CmpltRedir- UpstreamFwd- EgressCtrl- DirectTrans-\n"
		case d:
			return []byte("permission denied"), errors.New("exit status 1")
		}
		return []byte(raw), nil
	}
	links, devs, issues := readPCIe(ctx, sources{sysRoot: root, run: run}, []string{d, c, e, c})
	require.Equal(t, map[string]int{a: 1, b: 1, c: 1, d: 1, e: 1}, queries)
	require.Len(t, links, 3)
	require.Equal(t, b, links[1].ParentBDF)
	require.Equal(t, c, links[1].ChildBDF)
	require.Equal(t, 32.0, *links[1].CurSpeedGTs)
	require.Equal(t, 16, *links[1].CurWidth)
	require.Equal(t, 16.0, *links[1].ParentMaxSpeedGTs)
	require.Equal(t, 64.0, *links[1].ChildMaxSpeedGTs)
	require.Nil(t, links[1].ChildMaxWidth)
	require.Equal(t, "partial", links[1].Status)
	require.Equal(t, true, links[1].ParentACS.Bits["ReqRedir"])
	require.Equal(t, false, links[1].ParentACS.Bits["SrcValid"])
	require.Equal(t, 0, *devs[e].NUMANode)
	require.Equal(t, 32.0, *devs[e].CurSpeedGTs)
	require.Equal(t, 256, *devs[c].DevCtl.MPSBytes)
	require.Equal(t, 4096, *devs[c].DevCtl.MRRSBytes)
	require.True(t, *devs[c].DevCtl.RelaxedOrdering)
	require.True(t, *devs[c].ACS.Reported)
	require.Len(t, devs[c].ACS.Bits, 7)
	for _, set := range devs[c].ACS.Bits {
		require.False(t, set)
	}
	require.False(t, *devs[e].ACS.Reported)
	require.Nil(t, devs[d].ACS.Reported)
	require.Equal(t, "unavailable", devs[d].ACS.Status)
	require.Equal(t, "unavailable", devs[d].DevCtl.Status)
	require.NotEmpty(t, issues)
	found := false
	for _, issue := range issues {
		if strings.Contains(issue.Path, c) && strings.Contains(issue.Path, "max_link_width") {
			found = true
		}
	}
	require.True(t, found)
}

func TestEndpointPCIeUnreadableCapabilities(t *testing.T) {
	root := t.TempDir()
	const bdf = "0000:20:00.0"
	fabricPCIFixture(t, root, bdf)
	for _, tc := range []struct{ name, raw string }{
		{"no device", ""},
		{"restricted", bdf + " Ethernet controller: Adapter\n\tCapabilities: <access denied>\n"},
		{"malformed", "unrelated console message\n"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, devs, issues := readPCIe(context.Background(), sources{sysRoot: root, run: func(context.Context, string, ...string) ([]byte, error) { return []byte(tc.raw), nil }}, []string{bdf})
			require.NotEmpty(t, issues)
			require.Equal(t, "unavailable", devs[bdf].ACS.Status)
			require.Nil(t, devs[bdf].ACS.Reported)
			require.Nil(t, devs[bdf].DevCtl.MPSBytes)
		})
	}
}

func TestEndpointPCIeDeadline(t *testing.T) {
	root := t.TempDir()
	const first, last = "0000:19:00.0", "0000:65:01.0"
	fabricPCIFixture(t, root, first)
	fabricPCIFixture(t, root, last)
	// An expired round must still publish the per-endpoint status for every
	// already-enumerated address and avoid hardware commands.
	ctx, cancel := context.WithDeadline(context.Background(), time.Now().Add(-time.Second))
	defer cancel()
	calls := 0
	src := sources{sysRoot: root, run: func(context.Context, string, ...string) ([]byte, error) {
		calls++
		return nil, errors.New("unreachable")
	}}
	_, devs, issues := readPCIe(ctx, src, []string{first, last, last})
	require.Zero(t, calls)
	for _, bdf := range []string{first, last} {
		dev, ok := devs[bdf]
		require.True(t, ok, bdf)
		require.Equal(t, "unavailable", dev.Status)
		require.Equal(t, context.DeadlineExceeded.Error(), dev.Reason)
		require.Equal(t, dev.ReadState, dev.DevCtl.ReadState)
		require.Equal(t, dev.ReadState, dev.ACS.ReadState)
		require.Contains(t, issues, ReadError{Path: "pcie." + bdf, Reason: context.DeadlineExceeded.Error()})
	}

	// Keep completed data if the deadline arrives between endpoints.
	active, stop := context.WithCancel(context.Background())
	defer stop()
	src.run = func(context.Context, string, ...string) ([]byte, error) {
		calls++
		stop()
		return []byte(first + " Ethernet controller: Device\n" + fabricPCICtl), nil
	}
	_, devs, issues = readPCIe(active, src, []string{first, last})
	require.Equal(t, 1, calls)
	require.Equal(t, "ok", devs[first].Status)
	require.Equal(t, context.Canceled.Error(), devs[last].Reason)
	require.Contains(t, issues, ReadError{Path: "pcie." + last, Reason: context.Canceled.Error()})
}

func TestEndpointPCIeVFLinksUsePhysicalFunction(t *testing.T) {
	root := t.TempDir()
	const bridge, pf, vf = "0000:00:01.0", "0000:22:00.0", "0000:22:00.4"
	fabricPCIFixture(t, root, bridge)
	pdir := fabricPCIFixture(t, root, filepath.Join(bridge, pf))
	vdir := fabricPCIFixture(t, root, filepath.Join(bridge, vf))
	require.NoError(t, os.Symlink("../"+pf, filepath.Join(vdir, "physfn")))
	fabricSysfile(t, filepath.Join(vdir, "current_link_speed"), "Unknown")
	fabricSysfile(t, filepath.Join(vdir, "current_link_width"), "0")
	fabricSysfile(t, filepath.Join(vdir, "max_link_width"), "16")
	fabricSysfile(t, filepath.Join(vdir, "numa_node"), "3")
	fabricSysfile(t, filepath.Join(pdir, "numa_node"), "1")
	for _, endpoints := range [][]string{{vf}, {vf, pf}, {pf, vf}} {
		queries := map[string]int{}
		src := sources{sysRoot: root, run: func(_ context.Context, name string, args ...string) ([]byte, error) {
			require.Equal(t, "lspci", name)
			bdf := args[2]
			queries[bdf]++
			raw := fabricPCICtl
			if bdf == vf {
				raw = strings.Replace(raw, "MaxPayload 256 bytes", "MaxPayload 128 bytes", 1)
			}
			return []byte(bdf + " Ethernet controller\n" + raw), nil
		}}
		links, devs, errs := readPCIe(context.Background(), src, endpoints)
		require.Empty(t, errs)
		require.Len(t, links, 1)
		require.Equal(t, bridge, links[0].ParentBDF)
		require.Equal(t, pf, links[0].ChildBDF)
		require.Equal(t, 32.0, *links[0].CurSpeedGTs)
		require.Equal(t, 16, *links[0].CurWidth)
		require.Equal(t, map[string]int{bridge: 1, pf: 1, vf: 1}, queries)
		require.Equal(t, "ok", devs[vf].Status)
		require.Nil(t, devs[vf].CurSpeedGTs)
		require.Nil(t, devs[vf].CurWidth)
		require.NotNil(t, devs[vf].MaxSpeedGTs)
		require.Equal(t, 64.0, *devs[vf].MaxSpeedGTs)
		require.NotNil(t, devs[vf].MaxWidth)
		require.Equal(t, 16, *devs[vf].MaxWidth)
		require.Equal(t, 3, *devs[vf].NUMANode)
		require.Equal(t, 128, *devs[vf].DevCtl.MPSBytes)
		require.Equal(t, 1, *devs[pf].NUMANode)
		require.Equal(t, 256, *devs[pf].DevCtl.MPSBytes)
	}
}

func TestEndpointPCIeUnknownSpeedOnPhysicalLink(t *testing.T) {
	root := t.TempDir()
	const bridge, pf = "0000:00:01.0", "0000:19:00.0"
	fabricPCIFixture(t, root, bridge)
	dir := fabricPCIFixture(t, root, filepath.Join(bridge, pf))
	fabricSysfile(t, filepath.Join(dir, "current_link_speed"), "Unknown")
	src := sources{sysRoot: root, run: func(_ context.Context, _ string, args ...string) ([]byte, error) {
		return []byte(args[2] + " Ethernet controller\n" + fabricPCICtl), nil
	}}
	links, devices, issues := readPCIe(context.Background(), src, []string{pf})
	require.Contains(t, issues, ReadError{Path: "pcie." + pf + ".current_link_speed", Reason: "invalid PCI speed: Unknown"})
	require.Equal(t, "partial", devices[pf].Status)
	require.Len(t, links, 1)
	require.Nil(t, devices[pf].CurSpeedGTs)
	require.Equal(t, 32.0, *links[0].CurSpeedGTs) // The upstream bridge reports the speed.
}

func TestEndpointPCIePartialACS(t *testing.T) {
	const bdf = "0000:20:00.0"
	const bits = "SrcValid+ TransBlk- ReqRedir- CmpltRedir+ UpstreamFwd- EgressCtrl- DirectTrans-"
	for _, flag := range strings.Fields(bits) {
		t.Run(flag, func(t *testing.T) {
			missing := strings.TrimRight(flag, "+-")
			raw := bdf + " Ethernet controller: Adapter\n" + fabricPCICtl + "ACSCtl: " + strings.Replace(bits, flag, "", 1) + "\n"
			_, acs, issues := parsePCIeControls(bdf, raw, nil)
			require.Equal(t, "partial", acs.Status)
			require.True(t, *acs.Reported)
			require.Len(t, acs.Bits, 6)
			require.NotContains(t, acs.Bits, missing)
			require.Contains(t, issues, ReadError{Path: "pcie." + bdf + ".acsctl." + missing, Reason: "ACSCtl did not report " + missing})
		})
	}
}
