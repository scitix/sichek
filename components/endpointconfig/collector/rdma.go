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
	"net/netip"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"syscall"
)

type RDMADevice struct {
	ReadState
	RDMADev    string      `json:"rdma_dev"`
	BDF        string      `json:"bdf,omitempty"`
	VendorID   string      `json:"vendor_id,omitempty"`
	DeviceID   string      `json:"device_id,omitempty"`
	BoardID    string      `json:"board_id,omitempty"`
	Firmware   string      `json:"firmware,omitempty"`
	Function   string      `json:"function"`
	ParentBDF  string      `json:"parent_bdf,omitempty"`
	Ports      []RDMAPort  `json:"ports"`
	PCIe       *PCIeDevice `json:"pcie,omitempty"`
	ARFirmware *ARFirmware `json:"ar_firmware,omitempty"`
}

type RDMAPort struct {
	ReadState
	Port         int         `json:"port"`
	Netdev       string      `json:"netdev,omitempty"`
	NetdevBDF    string      `json:"netdev_bdf,omitempty"`
	Role         string      `json:"role"`
	LinkLayer    string      `json:"link_layer,omitempty"`
	State        string      `json:"state,omitempty"`
	PhysState    string      `json:"phys_state,omitempty"`
	PhysPortName string      `json:"phys_port_name,omitempty"`
	DevlinkBDF   string      `json:"devlink_bdf,omitempty"`
	DevlinkPort  *int        `json:"devlink_port,omitempty"`
	DevPort      *int        `json:"dev_port,omitempty"`
	MTU          *int        `json:"mtu_bytes,omitempty"`
	ActiveMTU    *int        `json:"active_mtu_bytes,omitempty"`
	GIDTable     GIDTable    `json:"gid_table"`
	PCIe         *PCIeDevice `json:"pcie,omitempty"`
	QoS          *QoS        `json:"qos,omitempty"`
	CC           *CC         `json:"cc,omitempty"`
	ARRuntime    *ARRuntime  `json:"ar_runtime,omitempty"`
}

var (
	rdmaPCIAddress      = regexp.MustCompile(`(?i)^[0-9a-f]{4}:[0-9a-f]{2}:[0-9a-f]{2}\.[0-7]$`)
	rdmaPhysicalName    = regexp.MustCompile(`^p[0-9]+(?:s[0-9]+)?$`)
	rdmaRepresentorName = regexp.MustCompile(`^(?:c[0-9]+)?pf[0-9]+(?:(?:vf|sf)[0-9]+)?$`)
)

// Auxiliary mlx5 devices may sit between the class device and its owning PCI function.
func rdmaPCIPath(path string) (string, error) {
	p, err := filepath.EvalSymlinks(path)
	if err != nil {
		return "", err
	}
	for p != filepath.Dir(p) {
		if rdmaPCIAddress.MatchString(filepath.Base(p)) {
			return p, nil
		}
		p = filepath.Dir(p)
	}
	return "", errors.New("no PCI ancestor")
}

func rdmaText(path string) (string, error) {
	b, err := os.ReadFile(path)
	if err != nil {
		return "", err
	}
	s := strings.TrimSpace(string(b))
	if s == "" {
		return "", errors.New("empty attribute")
	}
	return s, nil
}

func rdmaNumbers(dir string) ([]int, error) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil, err
	}
	nums := make([]int, 0, len(entries))
	for _, e := range entries {
		i, err := strconv.Atoi(e.Name())
		if err == nil && i >= 0 && strconv.Itoa(i) == e.Name() {
			nums = append(nums, i)
		}
	}
	sort.Ints(nums)
	return nums, nil
}

func readGIDTable(ctx context.Context, portDir string) (GIDTable, []ReadError) {
	var tab GIDTable
	var issues fieldIssues
	if err := ctx.Err(); err != nil {
		issues.add("gid_table", err.Error())
		tab.ReadState = issues.state(false)
		return tab, issues
	}
	indices, err := rdmaNumbers(filepath.Join(portDir, "gids"))
	if err != nil {
		issues.add("gid_table", err.Error())
		tab.ReadState = issues.state(false)
		return tab, issues
	}
	count := len(indices)
	tab.Slots = &count
	tab.Entries = []GIDEntry{}
	for _, index := range indices {
		if err := ctx.Err(); err != nil {
			issues.add("gid_table", err.Error())
			break
		}
		i := strconv.Itoa(index)
		prefix := "gid_table.entries." + i
		raw, err := rdmaText(filepath.Join(portDir, "gids", i))
		if err != nil {
			issues.add(prefix+".gid", err.Error())
			continue
		}
		addr, err := netip.ParseAddr(raw)
		if err != nil || !addr.Is6() || addr.Zone() != "" {
			issues.add(prefix+".gid", "invalid IPv6 GID")
			continue
		}
		if addr.IsUnspecified() {
			continue
		}
		e := GIDEntry{Index: index, GID: addr.String()}
		e.Type, err = rdmaText(filepath.Join(portDir, "gid_attrs/types", i))
		if err != nil {
			issues.add(prefix+".type", err.Error())
		}
		e.Netdev, err = rdmaText(filepath.Join(portDir, "gid_attrs/ndevs", i))
		if err != nil {
			issues.add(prefix+".netdev", err.Error())
		}
		tab.Entries = append(tab.Entries, e)
	}
	tab.ReadState = issues.state(true)
	return tab, issues
}

type rdmaPortID struct {
	device string
	port   int
}

type rdmaLinkInfo struct {
	Netdev  string `json:"netdev"`
	Flavour string `json:"flavour"`
	Port    *int   `json:"port"`
	bdf     string
}

func rdmaMappings(ctx context.Context, src sources) (map[rdmaPortID]string, map[string]rdmaLinkInfo, fieldIssues) {
	names := map[rdmaPortID]string{}
	var issues fieldIssues
	raw, err := src.run(ctx, "rdma", "link", "show")
	if err != nil {
		issues.add("rdma_devices.rdma_link", err.Error())
	} else {
		for _, line := range strings.Split(string(raw), "\n") {
			f := strings.Fields(line)
			if len(f) < 2 || f[0] != "link" {
				continue
			}
			h, port, ok := strings.Cut(f[1], "/")
			n, err := strconv.Atoi(port)
			if !ok || err != nil || n < 1 {
				continue
			}
			for j := 2; j+1 < len(f); j++ {
				if f[j] == "netdev" && filepath.IsLocal(f[j+1]) && filepath.Base(f[j+1]) == f[j+1] && f[j+1] != "." {
					names[rdmaPortID{h, n}] = f[j+1]
					break
				}
			}
		}
	}
	links := map[string]rdmaLinkInfo{}
	if ctx.Err() != nil {
		return names, links, issues
	}
	raw, err = src.run(ctx, "devlink", "-j", "port", "show")
	var parsed struct {
		Ports map[string]rdmaLinkInfo `json:"port"`
	}
	// devlink is optional: sysfs may already supply all required identity evidence.
	if err == nil && json.Unmarshal(raw, &parsed) == nil {
		for handle, l := range parsed.Ports {
			parts := strings.Split(handle, "/")
			if l.Netdev == "" || len(parts) != 3 || parts[0] != "pci" || !rdmaPCIAddress.MatchString(parts[1]) {
				continue
			}
			l.bdf = strings.ToLower(parts[1])
			if _, duplicate := links[l.Netdev]; duplicate {
				l = rdmaLinkInfo{}
			}
			links[l.Netdev] = l
		}
	}
	return names, links, issues
}

func readRDMA(ctx context.Context, src sources) ([]RDMADevice, []ReadError) {
	var issues fieldIssues
	devices := []RDMADevice{}
	root := filepath.Join(src.sysRoot, "class/infiniband")
	entries, err := os.ReadDir(root)
	if err != nil {
		issues.add("rdma_devices", err.Error())
		return devices, issues
	}
	if len(entries) == 0 {
		return devices, nil
	}
	names, links, mapIssues := rdmaMappings(ctx, src)
	issues = append(issues, mapIssues...)
	for _, entry := range entries {
		if err := ctx.Err(); err != nil {
			issues.add("rdma_devices."+entry.Name(), err.Error())
			devices = append(devices, RDMADevice{ReadState: ReadState{Status: "unavailable", Reason: err.Error()}, RDMADev: entry.Name(), Function: "unknown"})
			continue
		}
		dev, errs := readRDMADevice(ctx, src, root, entry.Name(), names, links)
		issues = append(issues, errs...)
		devices = append(devices, dev)
	}
	return devices, issues
}

func rdmaAttribute(path, key string, issues *fieldIssues) string {
	value, err := rdmaText(path)
	if err != nil {
		issues.add(key, err.Error())
	}
	return value
}

func readRDMADevice(ctx context.Context, src sources, root, hca string, names map[rdmaPortID]string, links map[string]rdmaLinkInfo) (RDMADevice, fieldIssues) {
	d := RDMADevice{RDMADev: hca, Function: "unknown"}
	dir := filepath.Join(root, hca)
	key := "rdma_devices." + hca + "."
	var issues fieldIssues
	pci, err := rdmaPCIPath(filepath.Join(dir, "device"))
	if err != nil {
		issues.add(key+"bdf", err.Error())
	} else {
		d.BDF = strings.ToLower(filepath.Base(pci))
		d.VendorID = rdmaAttribute(filepath.Join(pci, "vendor"), key+"vendor_id", &issues)
		d.DeviceID = rdmaAttribute(filepath.Join(pci, "device"), key+"device_id", &issues)
		pf := filepath.Join(pci, "physfn")
		switch _, err := os.Lstat(pf); {
		case err == nil:
			d.Function = "vf"
			owner, err := rdmaPCIPath(pf)
			if err != nil {
				issues.add(key+"parent_bdf", err.Error())
			} else {
				d.ParentBDF = strings.ToLower(filepath.Base(owner))
			}
		case os.IsNotExist(err) && d.VendorID != "":
			d.Function = "pf"
		default:
			issues.add(key+"function", "could not verify PCI function ownership")
		}
	}
	d.BoardID = rdmaAttribute(filepath.Join(dir, "board_id"), key+"board_id", &issues)
	d.Firmware = rdmaAttribute(filepath.Join(dir, "fw_ver"), key+"firmware", &issues)
	ports, err := rdmaNumbers(filepath.Join(dir, "ports"))
	if err != nil {
		issues.add(key+"ports", err.Error())
	} else {
		d.Ports = []RDMAPort{}
	}
	d.ReadState = issues.state(true)
	verbsMTU := sync.OnceValues(func() (map[int]int, error) { return readVerbsMTUs(ctx, src, hca) })
	for _, n := range ports {
		netdev := names[rdmaPortID{hca, n}]
		if err := ctx.Err(); err != nil {
			missing := ReadState{Status: "unavailable", Reason: err.Error()}
			d.Ports = append(d.Ports, RDMAPort{ReadState: missing, Port: n, Netdev: netdev, Role: "unknown", GIDTable: GIDTable{ReadState: missing}})
			issues.add(key+"ports."+strconv.Itoa(n), err.Error())
			continue
		}
		p, errs := readRDMAPort(ctx, src, &d, n, len(ports), dir, netdev, links[netdev], verbsMTU)
		for _, e := range errs {
			issues.add(key+"ports."+strconv.Itoa(n)+"."+e.Path, e.Reason)
		}
		d.Ports = append(d.Ports, p)
	}
	return d, issues
}

func readRDMAPort(ctx context.Context, src sources, d *RDMADevice, n, count int, hcaDir, netdev string, link rdmaLinkInfo, verbsMTU func() (map[int]int, error)) (RDMAPort, fieldIssues) {
	p := RDMAPort{Port: n, Netdev: netdev, Role: "unknown"}
	dir := filepath.Join(hcaDir, "ports", strconv.Itoa(n))
	var issues fieldIssues
	p.LinkLayer = rdmaAttribute(filepath.Join(dir, "link_layer"), "link_layer", &issues)
	p.State = rdmaAttribute(filepath.Join(dir, "state"), "state", &issues)
	p.PhysState = rdmaAttribute(filepath.Join(dir, "phys_state"), "phys_state", &issues)
	if netdev != "" {
		netDir := filepath.Join(src.sysRoot, "class/net", netdev)
		pci, err := rdmaPCIPath(filepath.Join(netDir, "device"))
		if err != nil {
			issues.add("netdev_bdf", err.Error())
		} else {
			p.NetdevBDF = strings.ToLower(filepath.Base(pci))
		}
		p.PhysPortName, _ = rdmaText(filepath.Join(netDir, "phys_port_name"))
		if s, err := rdmaText(filepath.Join(netDir, "dev_port")); err == nil {
			i, err := strconv.Atoi(s)
			if err == nil && i >= 0 {
				p.DevPort = &i
			}
		}
		p.DevlinkBDF = link.bdf
		p.DevlinkPort = link.Port
		s, err := rdmaText(filepath.Join(netDir, "mtu"))
		if err != nil {
			issues.add("mtu_bytes", err.Error())
		} else if mtu, err := strconv.Atoi(s); err == nil && mtu > 0 {
			p.MTU = &mtu
		} else {
			issues.add("mtu_bytes", "invalid MTU")
		}
		p.Role = rdmaRole(d, &p, count, link, pci, netDir)
	} else if d.Function == "vf" {
		p.Role = "vf"
	} else if strings.EqualFold(p.LinkLayer, "Ethernet") {
		issues.add("netdev", "RDMA port has no visible netdev mapping")
	}
	if p.Role == "unknown" && netdev != "" {
		issues.add("role", "physical or virtual port role could not be established")
	}
	// Some kernels provide this attribute directly. ibv_devinfo reports the byte value before its enum.
	mtu, err := readRDMAActiveMTU(dir, n, verbsMTU)
	if err != nil {
		issues.add("active_mtu_bytes", err.Error())
	}
	p.ActiveMTU = mtu
	p.ReadState = issues.state(true)
	table, gidIssues := readGIDTable(ctx, dir)
	p.GIDTable = table
	return p, append(issues, gidIssues...)
}

func readRDMAActiveMTU(dir string, port int, verbsMTU func() (map[int]int, error)) (*int, error) {
	if s, err := rdmaText(filepath.Join(dir, "active_mtu")); err == nil {
		if v := parseRDMAActiveMTU(s); v != nil {
			return v, nil
		}
	}
	mtus, err := verbsMTU()
	if err != nil {
		return nil, err
	}
	if mtu, ok := mtus[port]; ok {
		return &mtu, nil
	}
	return nil, errors.New("active MTU missing from this port's ibv_devinfo section")
}

// One verbs query returns all ports for the HCA, including logical ports without a netdev.
func readVerbsMTUs(ctx context.Context, src sources, hca string) (map[int]int, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	raw, err := src.run(ctx, "ibv_devinfo", "-d", hca)
	if err != nil {
		return nil, err
	}
	values := map[int]int{}
	port := 0
	for _, line := range strings.Split(string(raw), "\n") {
		name, value, ok := strings.Cut(strings.TrimSpace(line), ":")
		if !ok {
			continue
		}
		switch name {
		case "port":
			port, _ = strconv.Atoi(strings.TrimSpace(value))
		case "active_mtu":
			if mtu := parseRDMAActiveMTU(value); mtu != nil && port > 0 {
				values[port] = *mtu
			}
		}
	}
	return values, nil
}

func parseRDMAActiveMTU(value string) *int {
	f := strings.Fields(value)
	if len(f) == 0 {
		return nil
	}
	n, err := strconv.Atoi(f[0])
	if err != nil {
		return nil
	}
	switch n {
	case 256, 512, 1024, 2048, 4096:
		return &n
	}
	return nil
}

func rdmaRole(d *RDMADevice, p *RDMAPort, count int, link rdmaLinkInfo, pci, netDir string) string {
	if d.Function == "vf" {
		return "vf"
	}
	if p.NetdevBDF == "" || d.Function != "pf" {
		return "unknown"
	}
	if _, err := os.Lstat(filepath.Join(pci, "physfn")); err == nil {
		return "vf"
	} else if !os.IsNotExist(err) {
		return "unknown"
	}
	representorName := rdmaRepresentorName.MatchString(p.PhysPortName)
	physicalName := rdmaPhysicalName.MatchString(p.PhysPortName)
	switch link.Flavour {
	case "pcivf", "pcipf", "pcisf":
		if physicalName {
			return "unknown"
		}
		return "representor"
	case "physical":
		if representorName {
			return "unknown"
		}
		return "physical"
	case "":
	default:
		return "unknown"
	}
	switch {
	case representorName:
		return "representor"
	case physicalName:
		return "physical"
	case p.PhysPortName != "":
		return "unknown"
	}
	// Legacy PFs often expose no devlink switch or port name. Require a unique
	// PCI-owned netdev, a single RDMA port and the same PCI owner for both.
	if count == 1 && d.BDF == p.NetdevBDF && p.DevPort != nil && *p.DevPort == 0 {
		switchID, err := os.ReadFile(filepath.Join(netDir, "phys_switch_id"))
		if err != nil && !os.IsNotExist(err) && !errors.Is(err, syscall.EOPNOTSUPP) {
			return "unknown"
		}
		if strings.TrimSpace(string(switchID)) == "" {
			nets, err := os.ReadDir(filepath.Join(pci, "net"))
			if err == nil && len(nets) == 1 && nets[0].Name() == p.Netdev {
				return "physical"
			}
		}
	}
	return "unknown"
}
