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
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestEndpointMFTTargets(t *testing.T) {
	const pf, plane = "0000:19:00.0", "0000:19:00.1"
	src := sources{sysRoot: t.TempDir()}
	pfDir := fabricPCIFixture(t, src.sysRoot, pf)
	planeDir := fabricPCIFixture(t, src.sysRoot, plane)
	zero, one := 0, 1
	p0 := RDMAPort{Port: 18, Netdev: "eth_r0_p0", NetdevBDF: pf, Role: "physical", LinkLayer: "Ethernet", DevPort: &zero}
	p1 := RDMAPort{Port: 36, Netdev: "eth_r0_p1", NetdevBDF: plane, Role: "physical", LinkLayer: "Ethernet", DevlinkBDF: plane, DevlinkPort: &one}
	require.NoError(t, os.MkdirAll(filepath.Join(pfDir, "net", p0.Netdev), 0755))
	require.NoError(t, os.MkdirAll(filepath.Join(planeDir, "net", p1.Netdev), 0755))
	device := RDMADevice{BDF: pf, Function: "pf", Ports: []RDMAPort{p0, p1}}

	for _, p := range device.Ports {
		target := resolveMFTTarget(src, device, p)
		require.Equal(t, pf, target.MainBDF)
		require.Equal(t, p.NetdevBDF, target.PortBDF)
		require.Equal(t, 1, target.LocalPort)
		require.NotEmpty(t, target.Evidence)
		require.False(t, target.SharedBDF)
	}
	sibling := RDMADevice{BDF: plane, Function: "pf"}
	require.Equal(t, pf, resolveMFTMainBDF(src, sibling))
	fabricSysfile(t, filepath.Join(planeDir, "device"), "0xa2dc")
	require.Empty(t, resolveMFTMainBDF(src, sibling))

	// A nonzero dev_port is positive local-index evidence even when it is
	// the only visible interface on a function.
	lone := p1
	lone.DevPort = &one
	loneDev := device
	loneDev.Ports = []RDMAPort{lone}
	require.Equal(t, 2, resolveMFTTarget(src, loneDev, lone).LocalPort)

	// A single physical BF3 function may be identified without devlink by its
	// known physical netdev and the kernel's function-local port inventory.
	bf := device
	bf.Ports = []RDMAPort{p0}
	require.Equal(t, 1, resolveMFTTarget(src, bf, p0).LocalPort)

	p1.NetdevBDF = pf
	require.NoError(t, os.MkdirAll(filepath.Join(pfDir, "net", p1.Netdev), 0755))
	p1.DevlinkBDF = pf
	p0.DevlinkBDF = pf
	p0.DevlinkPort = &zero
	device.Ports = []RDMAPort{p0, p1}
	ambiguous := resolveMFTTarget(src, device, p1)
	require.Equal(t, 0, ambiguous.LocalPort)
	require.Equal(t, pf, ambiguous.PortBDF)
	require.True(t, ambiguous.SharedBDF)
	require.NotEmpty(t, ambiguous.Reason)
	p1.DevPort = &one
	device.Ports = []RDMAPort{p0, p1}
	resolved := resolveMFTTarget(src, device, p1)
	require.Equal(t, 2, resolved.LocalPort)
	require.Contains(t, resolved.Evidence, "dev_port")
	require.True(t, resolved.SharedBDF)
	global := 6
	p1.DevlinkPort = &global
	device.Ports = []RDMAPort{p0, p1}
	require.Zero(t, resolveMFTTarget(src, device, p1).LocalPort)
	// Neither a VF nor a representor owns the PF's hardware registers.
	for _, role := range []string{"vf", "representor", "unknown"} {
		p := p0
		p.Role = role
		require.Empty(t, resolveMFTTarget(src, device, p).PortBDF)
	}
	p := p0
	p.DevlinkBDF = plane
	require.Empty(t, resolveMFTTarget(src, device, p).PortBDF)
	device.Function = "vf"
	require.Empty(t, resolveMFTTarget(src, device, p0).PortBDF)
}

func TestEndpointMFTValues(t *testing.T) {
	const bdf = "0000:65:01.0"
	prefix := "mlxreg -d " + bdf + " --get --op cmd_type=3 --reg_name PPCC --indexes local_port=1,pnat=0,lp_msb=0,algo_slot="
	fwQuery := "mlxconfig -d " + bdf + " -e q ROCE_ADAPTIVE_ROUTING_EN"
	rtQuery := "mlxreg -d " + bdf + " --get --reg_name ROCE_ACCL"
	for _, pair := range [][]uint64{{1, 0}, {0, 1}} {
		t.Run(fmt.Sprint(pair), func(t *testing.T) {
			replies := map[string]string{
				prefix + "15,algo_param_index=0": fmt.Sprintf("other_value | 7\n value | 0x%08x\n", pair[0]),
				prefix + "0,algo_param_index=0":  fmt.Sprintf("value[31:0] : 0x%x (%d)\n", pair[1], pair[1]),
				fwQuery:                          "Configurations:           Default         Current      Next Boot\n ROCE_ADAPTIVE_ROUTING_EN  True(1)         False(0)     True(1)\n",
				rtQuery:                          "ROCE_ACCL\n adaptive_routing_forced_en_field_select | 0x00000001\n adaptive_routing_forced_en | 0x00000000\n",
			}
			src := sources{run: func(_ context.Context, name string, args ...string) ([]byte, error) {
				key := name + " " + strings.Join(args, " ")
				raw, ok := replies[key]
				require.True(t, ok, "unexpected command %q", key)
				delete(replies, key)
				return []byte(raw), nil
			}}
			cc := readCC(context.Background(), src, bdf, 1)
			require.Equal(t, "ok", cc.Status)
			require.Equal(t, bdf, cc.BDF)
			require.Equal(t, 1, cc.LocalPort)
			require.Equal(t, pair[0], *cc.Slots[15].Value)
			require.Equal(t, pair[1], *cc.Slots[0].Value)
			fw := readARFirmware(context.Background(), src, bdf)
			require.Equal(t, "ok", fw.Status)
			require.Equal(t, uint64(1), *fw.Default)
			require.Equal(t, uint64(0), *fw.Current)
			require.Equal(t, uint64(1), *fw.NextBoot)
			rt := readARRuntime(context.Background(), src, bdf)
			require.Equal(t, "ok", rt.Status)
			require.Equal(t, uint64(1), *rt.FieldSelect)
			require.Equal(t, uint64(0), *rt.ForcedEnable)
			require.Equal(t, "pci_function", rt.Scope)
			require.Empty(t, replies)
		})
	}
}

func TestEndpointMFTFailures(t *testing.T) {
	const bdf = "0000:65:01.0"
	run := func(_ context.Context, name string, args ...string) ([]byte, error) {
		cmd := strings.Join(args, " ")
		switch {
		case strings.Contains(cmd, "algo_slot=15,"):
			return []byte("-E- Register is not supported by the device"), errors.New("exit status 1")
		case strings.Contains(cmd, "algo_slot=0,"):
			return []byte("value | 0x00000001"), nil
		case name == "mlxconfig":
			return []byte("Configurations:            Next Boot\n ROCE_ADAPTIVE_ROUTING_EN   False(0)\n"), nil
		default:
			return []byte("adaptive_routing_forced_en_field_select | 0x1"), nil
		}
	}
	src := sources{run: run}
	cc := readCC(context.Background(), src, bdf, 1)
	require.Equal(t, "partial", cc.Status)
	require.Equal(t, "unsupported", cc.Slots[15].Status)
	require.Nil(t, cc.Slots[15].Value)
	require.Equal(t, uint64(1), *cc.Slots[0].Value)
	require.Len(t, cc.Issues, 1)
	fw := readARFirmware(context.Background(), src, bdf)
	require.Equal(t, "partial", fw.Status)
	require.Nil(t, fw.Current)
	require.Nil(t, fw.Default)
	require.Equal(t, uint64(0), *fw.NextBoot)
	require.Len(t, fw.Issues, 2)
	rt := readARRuntime(context.Background(), src, bdf)
	require.Equal(t, "partial", rt.Status)
	require.Nil(t, rt.ForcedEnable)
	require.Len(t, rt.Issues, 1)
	for _, tc := range []struct {
		raw, status string
		err         error
	}{
		{"ROCE_ACCL register not supported", "unsupported", errors.New("exit status 1")},
		{"access denied", "unavailable", errors.New("permission denied")},
		{"", "unavailable", context.DeadlineExceeded},
		{"garbage", "unavailable", nil},
	} {
		src.run = func(context.Context, string, ...string) ([]byte, error) { return []byte(tc.raw), tc.err }
		rt := readARRuntime(context.Background(), src, bdf)
		require.Equal(t, tc.status, rt.Status)
		require.NotEmpty(t, rt.Reason)
		require.Nil(t, rt.ForcedEnable)
	}
}

func TestEndpointMFTUnsupportedFirmware(t *testing.T) {
	for _, tc := range []struct{ raw, status string }{
		{"-E- The Device doesn't support ROCE_ADAPTIVE_ROUTING_EN", "unsupported"},
		{"-E- The Device does not support ROCE_ADAPTIVE_ROUTING_EN", "unsupported"},
		{"-E- The Device does not support --unknown CLI option", "unavailable"},
		{"-E- The Device does not support SOME_UNRELATED_PARAMETER", "unavailable"},
	} {
		src := sources{run: func(context.Context, string, ...string) ([]byte, error) {
			return []byte(tc.raw), errors.New("exit status 1")
		}}
		fw := readARFirmware(context.Background(), src, "0000:65:01.0")
		require.Equal(t, tc.status, fw.Status, tc.raw)
		require.NotEmpty(t, fw.Reason)
		require.Nil(t, fw.Current)
	}
}
