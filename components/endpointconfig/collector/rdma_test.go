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
	"strconv"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

func rdmaFile(t *testing.T, path, data string) {
	t.Helper()
	require.NoError(t, os.MkdirAll(filepath.Dir(path), 0755))
	require.NoError(t, os.WriteFile(path, []byte(data), 0644))
}

func rdmaLink(t *testing.T, target, link string) {
	t.Helper()
	require.NoError(t, os.MkdirAll(filepath.Dir(link), 0755))
	rel, err := filepath.Rel(filepath.Dir(link), target)
	require.NoError(t, err)
	require.NoError(t, os.Symlink(rel, link))
}

func TestGIDTable(t *testing.T) {
	dir := t.TempDir()
	tab, errs := readGIDTable(context.Background(), dir)
	require.Equal(t, "unavailable", tab.Status)
	require.Nil(t, tab.Slots)
	require.NotEmpty(t, errs)
	require.NoError(t, os.Mkdir(filepath.Join(dir, "gids"), 0755))
	tab, errs = readGIDTable(context.Background(), dir)
	require.Empty(t, errs)
	require.Equal(t, 0, *tab.Slots)
	require.Equal(t, []GIDEntry{}, tab.Entries)
	for i := 0; i < 255; i++ {
		rdmaFile(t, filepath.Join(dir, "gids", strconv.Itoa(i)), "0000:0000:0000:0000:0000:0000:0000:0000")
	}
	for _, i := range []string{"3", "248"} {
		rdmaFile(t, filepath.Join(dir, "gids", i), "::ffff:192.0.2.10")
		rdmaFile(t, filepath.Join(dir, "gid_attrs/types", i), "RoCE v2")
		rdmaFile(t, filepath.Join(dir, "gid_attrs/ndevs", i), "v_r0_0")
	}
	tab, errs = readGIDTable(context.Background(), dir)
	require.Empty(t, errs)
	require.Equal(t, 255, *tab.Slots)
	require.Equal(t, []GIDEntry{{Index: 3, GID: "::ffff:192.0.2.10", Type: "RoCE v2", Netdev: "v_r0_0"}, {Index: 248, GID: "::ffff:192.0.2.10", Type: "RoCE v2", Netdev: "v_r0_0"}}, tab.Entries)
	require.NoError(t, os.Remove(filepath.Join(dir, "gid_attrs/types/248")))
	rdmaFile(t, filepath.Join(dir, "gids/239"), "not a gid")
	tab, errs = readGIDTable(context.Background(), dir)
	require.Equal(t, "partial", tab.Status)
	require.Len(t, errs, 2)
	require.Contains(t, fmt.Sprint(errs), "248")
	require.Equal(t, "v_r0_0", tab.Entries[1].Netdev)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	_, errs = readGIDTable(ctx, dir)
	require.Contains(t, fmt.Sprint(errs), "canceled")
}

// Populate realistic class symlinks and separate PCI owners for the HCA and netdev.
func rdmaFixture(t *testing.T, root, bdf, hca, netBDF, netdev string, port int, layer string) {
	pci := filepath.Join(root, "devices/pci0000:00", bdf)
	for path, data := range map[string]string{"vendor": "0x15b3", "device": "0x1023", "infiniband/" + hca + "/board_id": "MT_000001", "infiniband/" + hca + "/fw_ver": "1.2.3"} {
		rdmaFile(t, filepath.Join(pci, path), data)
	}
	dev := filepath.Join(pci, "infiniband", hca)
	if _, err := os.Lstat(filepath.Join(root, "class/infiniband", hca)); os.IsNotExist(err) {
		rdmaLink(t, dev, filepath.Join(root, "class/infiniband", hca))
		rdmaLink(t, pci, filepath.Join(dev, "device"))
	}
	if _, err := os.Lstat(filepath.Join(root, "bus/pci/devices", bdf)); os.IsNotExist(err) {
		rdmaLink(t, pci, filepath.Join(root, "bus/pci/devices", bdf))
	}
	pdir := filepath.Join(dev, "ports", strconv.Itoa(port))
	for path, data := range map[string]string{"link_layer": layer, "state": "4: ACTIVE", "phys_state": "5: LinkUp"} {
		rdmaFile(t, filepath.Join(pdir, path), data)
	}
	require.NoError(t, os.MkdirAll(filepath.Join(pdir, "gids"), 0755))
	if netdev == "" {
		return
	}
	owner := filepath.Join(root, "devices/pci0000:00", netBDF)
	if _, err := os.Lstat(filepath.Join(root, "bus/pci/devices", netBDF)); os.IsNotExist(err) {
		rdmaLink(t, owner, filepath.Join(root, "bus/pci/devices", netBDF))
	}
	nd := filepath.Join(owner, "net", netdev)
	rdmaFile(t, filepath.Join(nd, "mtu"), "9050")
	rdmaFile(t, filepath.Join(nd, "dev_port"), "0")
	rdmaLink(t, owner, filepath.Join(nd, "device"))
	rdmaLink(t, nd, filepath.Join(root, "class/net", netdev))
}

func TestRDMAInventory(t *testing.T) {
	for _, ports := range [][]int{{18, 36, 54, 72}, {3, 6, 9, 12}} {
		t.Run(fmt.Sprint(ports), func(t *testing.T) {
			root := t.TempDir()
			var links, devlinks []string
			add := func(bdf, hca, nb, n string, p int, l string) {
				rdmaFixture(t, root, bdf, hca, nb, n, p, l)
				links = append(links, fmt.Sprintf("link %s/%d state ACTIVE physical_state LINK_UP netdev %s", hca, p, n))
			}
			pf := "0000:19:00.0"
			for i, p := range ports {
				nb := fmt.Sprintf("0000:19:00.%d", i)
				n := fmt.Sprintf("eth_r0_p%d", i)
				add(pf, "rail", nb, n, p, "Ethernet")
				devlinks = append(devlinks, fmt.Sprintf(`"pci/%s/65535":{"netdev":"%s","flavour":"physical","port":%d}`, nb, n, i))
			}
			add(pf, "rail", pf, "rep", 1, "Ethernet")
			rdmaFile(t, filepath.Join(root, "class/net/rep/phys_port_name"), "pf0vf3")
			add(pf, "rail", pf, "opaque", 2, "Ethernet")
			add("0000:21:00.0", "bf", "0000:21:00.0", "eth1", 1, "Ethernet")
			add("0000:22:00.0", "ib", "", "", 1, "InfiniBand")
			vf := "0000:19:00.4"
			add(vf, "vf", vf, "v_r0_0", 1, "Ethernet")
			add(pf, "alias", vf, "alt_vf", 1, "Ethernet")
			rdmaFile(t, filepath.Join(root, "class/net/alt_vf/phys_port_name"), "p1")
			// A stale switch view must not relabel a confirmed representor as a physical port.
			add(pf, "conflict", pf, "rep_conflict", 1, "Ethernet")
			rdmaFile(t, filepath.Join(root, "class/net/rep_conflict/phys_port_name"), "pf0vf7")
			devlinks = append(devlinks, `"pci/0000:19:00.0/111":{"netdev":"rep_conflict","flavour":"physical","port":7}`)
			rdmaLink(t, filepath.Join(root, "bus/pci/devices", pf), filepath.Join(root, "bus/pci/devices", vf, "physfn"))
			rdmaFixture(t, root, "0000:23:00.0", "gone", "0000:23:00.0", "ghost", 1, "Ethernet")
			links = append(links, "link gone/1 state DOWN physical_state DISABLED netdev ghost")
			require.NoError(t, os.Remove(filepath.Join(root, "class/net/ghost/device")))
			src := sources{sysRoot: root, run: func(ctx context.Context, name string, args ...string) ([]byte, error) {
				switch name + " " + strings.Join(args, " ") {
				case "devlink -j port show":
					return []byte(`{"port":{` + strings.Join(devlinks, ",") + `}}`), nil
				case "rdma link show":
					return []byte(strings.Join(links, "\n")), nil
				}
				if name == "ibv_devinfo" && len(args) == 2 && args[0] == "-d" {
					var raw strings.Builder
					for _, n := range append([]int{1, 2}, ports...) {
						fmt.Fprintf(&raw, "port: %d\n active_mtu: 4096 (5)\n", n)
					}
					return []byte(raw.String()), nil
				}
				return nil, fmt.Errorf("unexpected %s %v", name, args)
			}}
			devices, errs := readRDMA(context.Background(), src)
			require.NotEmpty(t, errs, "hot removal and unknown role")
			ds := map[string]RDMADevice{}
			for _, d := range devices {
				ds[d.RDMADev] = d
			}
			require.Equal(t, "vf", ds["vf"].Function)
			require.Equal(t, pf, ds["vf"].ParentBDF)
			require.Equal(t, "vf", ds["vf"].Ports[0].Role)
			require.Equal(t, "vf", ds["alias"].Ports[0].Role)
			require.Equal(t, "unknown", ds["conflict"].Ports[0].Role)
			require.Equal(t, "physical", ds["bf"].Ports[0].Role)
			require.Equal(t, "InfiniBand", ds["ib"].Ports[0].LinkLayer)
			require.Equal(t, "unknown", ds["gone"].Ports[0].Role)
			rail := ds["rail"]
			require.Equal(t, pf, rail.BDF)
			require.Equal(t, "pf", rail.Function)
			require.Equal(t, "0x15b3", rail.VendorID)
			require.Equal(t, "0x1023", rail.DeviceID)
			require.Equal(t, "MT_000001", rail.BoardID)
			require.Equal(t, "1.2.3", rail.Firmware)
			require.Equal(t, "representor", rail.Ports[0].Role)
			require.Equal(t, "unknown", rail.Ports[1].Role)
			for i, p := range rail.Ports[2:] {
				require.Equal(t, ports[i], p.Port)
				require.Equal(t, fmt.Sprintf("eth_r0_p%d", i), p.Netdev)
				require.Equal(t, fmt.Sprintf("0000:19:00.%d", i), p.NetdevBDF)
				require.Equal(t, "physical", p.Role)
				require.Equal(t, p.NetdevBDF, p.DevlinkBDF)
				require.Equal(t, i, *p.DevlinkPort)
				require.Equal(t, 0, *p.DevPort)
				require.Equal(t, 9050, *p.MTU)
				require.Equal(t, 4096, *p.ActiveMTU)
				require.Equal(t, "ok", p.GIDTable.Status)
			}
		})
	}
	src := sources{sysRoot: t.TempDir(), run: func(context.Context, string, ...string) ([]byte, error) { return nil, errors.New("missing") }}
	_, errs := readRDMA(context.Background(), src)
	require.NotEmpty(t, errs)
	require.NoError(t, os.MkdirAll(filepath.Join(src.sysRoot, "class/infiniband"), 0755))
	ds, errs := readRDMA(context.Background(), src)
	require.Empty(t, errs)
	require.Equal(t, []RDMADevice{}, ds)
}

func TestRDMAInventoryInterruptedDiscovery(t *testing.T) {
	root := t.TempDir()
	rdmaFixture(t, root, "0000:19:00.0", "early", "0000:19:00.0", "net0", 1, "Ethernet")
	rdmaFixture(t, root, "0000:20:00.0", "late", "0000:20:00.0", "net1", 1, "Ethernet")
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	src := sources{sysRoot: root, run: func(_ context.Context, name string, args ...string) ([]byte, error) {
		switch name {
		case "rdma":
			return []byte("link early/1 state ACTIVE netdev net0\nlink late/1 state ACTIVE netdev net1"), nil
		case "devlink":
			return nil, errors.New("not installed")
		case "ibv_devinfo":
			cancel()
			return nil, context.Canceled
		}
		return nil, errors.New("unexpected command")
	}}
	ds, errs := readRDMA(ctx, src)
	require.Contains(t, fmt.Sprint(errs), "canceled")
	require.Len(t, ds, 2)
	require.Equal(t, "unavailable", ds[1].Status)
	require.Equal(t, "late", ds[1].RDMADev)
	require.Nil(t, ds[1].Ports)
}

func TestRDMAInventoryBatchMTU(t *testing.T) {
	root := t.TempDir()
	const bdf = "0000:19:00.0"
	var links []string
	for _, n := range []int{3, 6, 9, 12} {
		rdmaFixture(t, root, bdf, "rail", bdf, "", n, "InfiniBand")
		links = append(links, fmt.Sprintf("link rail/%d state ACTIVE", n))
	}
	dir := filepath.Join(root, "class/infiniband/rail/ports")
	rdmaFile(t, filepath.Join(dir, "9/active_mtu"), "4096")
	count := 0
	src := sources{sysRoot: root, run: func(_ context.Context, name string, args ...string) ([]byte, error) {
		switch name {
		case "rdma":
			return []byte(strings.Join(links, "\n")), nil
		case "devlink":
			return []byte("{}"), nil
		case "ibv_devinfo":
			count++
			require.Equal(t, []string{"-d", "rail"}, args)
			return []byte("port: 9\n active_mtu: 1024 (3)\n port: 6\n active_mtu: 512 (2)\n port: 3\n active_mtu: 2048 (4)\n"), nil
		}
		return nil, errors.New("unexpected query")
	}}
	ds, errs := readRDMA(context.Background(), src)
	require.Len(t, ds, 1)
	require.Equal(t, 1, count)
	for i, mtu := range []int{2048, 512, 4096} {
		require.Equal(t, mtu, *ds[0].Ports[i].ActiveMTU)
	}
	require.Nil(t, ds[0].Ports[3].ActiveMTU)
	require.Contains(t, fmt.Sprint(errs), "ports.12.active_mtu_bytes")
	for _, n := range []int{3, 6, 12} {
		rdmaFile(t, filepath.Join(dir, strconv.Itoa(n), "active_mtu"), "1024")
	}
	_, errs = readRDMA(context.Background(), src)
	require.Empty(t, errs)
	require.Equal(t, 1, count, "skip ibv_devinfo when sysfs supplies every MTU")
}
