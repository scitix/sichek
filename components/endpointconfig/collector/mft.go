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
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
)

type CCSlot struct {
	ReadState
	Value *uint64 `json:"value,omitempty"`
}

type CC struct {
	ReadState
	BDF       string         `json:"bdf,omitempty"`
	LocalPort int            `json:"local_port,omitempty"`
	Evidence  string         `json:"address_evidence,omitempty"`
	Slots     map[int]CCSlot `json:"slots,omitempty"`
	Issues    []ReadError    `json:"-"`
}

type ARFirmware struct {
	ReadState
	BDF      string      `json:"bdf,omitempty"`
	Default  *uint64     `json:"default,omitempty"`
	Current  *uint64     `json:"current,omitempty"`
	NextBoot *uint64     `json:"next_boot,omitempty"`
	Issues   []ReadError `json:"-"`
}

type ARRuntime struct {
	ReadState
	BDF          string      `json:"bdf,omitempty"`
	Scope        string      `json:"scope,omitempty"`
	FieldSelect  *uint64     `json:"adaptive_routing_forced_en_field_select,omitempty"`
	ForcedEnable *uint64     `json:"adaptive_routing_forced_en,omitempty"`
	Issues       []ReadError `json:"-"`
}

type mftTarget struct {
	MainBDF, PortBDF string
	LocalPort        int
	Evidence, Reason string
	SharedBDF        bool
}

// Only use function zero of an observed NVIDIA networking PCI device. A
// numbered PF can share the firmware query if the sibling's PCI identity and
// parent directory match. A VF's physfn is inventory, not a firmware target.
func resolveMFTMainBDF(src sources, device RDMADevice) string {
	if device.Function != "pf" || !fabricBDF.MatchString(device.BDF) {
		return ""
	}
	dir := filepath.Join(src.sysRoot, "bus/pci/devices", device.BDF)
	if !mftPhysicalFunction(dir) {
		return ""
	}
	if strings.HasSuffix(device.BDF, ".0") {
		return device.BDF
	}
	mainBDF := device.BDF[:len(device.BDF)-1] + "0"
	mainDir := filepath.Join(src.sysRoot, "bus/pci/devices", mainBDF)
	if !mftPhysicalFunction(mainDir) {
		return ""
	}
	a, errA := filepath.EvalSymlinks(dir)
	b, errB := filepath.EvalSymlinks(mainDir)
	if errA != nil || errB != nil || filepath.Dir(a) != filepath.Dir(b) {
		return ""
	}
	id, errA := rdmaText(filepath.Join(a, "device"))
	mainID, errB := rdmaText(filepath.Join(b, "device"))
	if errA != nil || errB != nil || id != mainID {
		return ""
	}
	return mainBDF
}

func mftPhysicalFunction(dir string) bool {
	vendor, err := rdmaText(filepath.Join(dir, "vendor"))
	if err != nil || !strings.EqualFold(vendor, "0x15b3") {
		return false
	}
	_, err = os.Lstat(filepath.Join(dir, "physfn"))
	return os.IsNotExist(err)
}

func resolveMFTTarget(src sources, d RDMADevice, p RDMAPort) mftTarget {
	t := mftTarget{MainBDF: resolveMFTMainBDF(src, d)}
	if d.Function != "pf" || p.Role != "physical" || !strings.EqualFold(p.LinkLayer, "Ethernet") {
		t.Reason = "register requires a physical Ethernet PF port"
		return t
	}
	if !fabricBDF.MatchString(p.NetdevBDF) || p.Netdev == "" || (p.DevlinkBDF != "" && p.DevlinkBDF != p.NetdevBDF) {
		t.Reason = "physical netdev PCI owner is unresolved"
		return t
	}
	dir := filepath.Join(src.sysRoot, "bus/pci/devices", p.NetdevBDF)
	if !mftPhysicalFunction(dir) {
		t.Reason = "physical netdev PCI function could not be verified"
		return t
	}
	t.PortBDF = p.NetdevBDF
	// Auxiliary netdevs are not always direct PCI children. Their explicit
	// dev_port remains usable if independently corroborated by devlink.
	localDevs, err := os.ReadDir(filepath.Join(dir, "net"))
	roles := make(map[string]string)
	for _, peer := range d.Ports {
		if peer.NetdevBDF == p.NetdevBDF {
			roles[peer.Netdev] = peer.Role
			if peer.Netdev != p.Netdev && peer.Role == "physical" {
				t.SharedBDF = true
			}
		}
	}
	onlyPhysical := err == nil && !t.SharedBDF
	foundNetdev := false
	for _, entry := range localDevs {
		if entry.Name() == p.Netdev {
			foundNetdev = true
			continue
		}
		switch roles[entry.Name()] {
		case "representor", "vf":
		default:
			onlyPhysical = false
		}
	}
	singleIndex := p.DevPort != nil && *p.DevPort == 0
	if p.DevPort == nil {
		singleIndex = p.DevlinkBDF == p.NetdevBDF && p.DevlinkPort != nil
	}
	switch {
	case onlyPhysical && foundNetdev && singleIndex:
		// Switch-global devlink port numbers can differ across PFs on one
		// rail. A verified single-port function has register local_port=1.
		t.LocalPort = 1
		t.Evidence = "single physical netdev on verified PCI function"
	case p.DevPort != nil && p.DevlinkPort != nil && p.DevlinkBDF == p.NetdevBDF && *p.DevPort == *p.DevlinkPort && *p.DevPort >= 0 && *p.DevPort < 255:
		for _, peer := range d.Ports {
			if peer.Netdev != p.Netdev && peer.NetdevBDF == p.NetdevBDF && peer.Role == "physical" && peer.DevPort != nil && *peer.DevPort == *p.DevPort {
				t.Reason = "duplicate function-local physical port index"
				return t
			}
		}
		t.LocalPort = *p.DevPort + 1
		t.Evidence = "matching PCI function, dev_port and devlink physical port"
	default:
		t.Reason = "PPCC local_port is unresolved for this PCI function"
	}
	return t
}

var (
	mftNumber           = regexp.MustCompile(`^(?:[A-Za-z_]+\()?((?:0[xX][a-fA-F0-9]+)|[0-9]+)\)?$`)
	mftRegisterLine     = regexp.MustCompile(`^([a-zA-Z0-9_]+)(?:\[[0-9]+:[0-9]+\])?\s*(?:[|:=])\s*(\S+)(?:\s+\([^)]+\))?\s*$`)
	mftFWColumns        = regexp.MustCompile(`\b(?:Default|Current|Next Boot)\b`)
	mftDeviceCapability = regexp.MustCompile(`(?i)\bdoes(?: not|n't) support\s+(?:the )?(?:(?:register|field|parameter|configuration) )?['"]?([a-z0-9_]+)\b`)
	mftUnsupported      = regexp.MustCompile(`(?i)(?:reg(?:ister)?|field|parameter|configuration|device|ROCE_ADAPTIVE_ROUTING_EN|ROCE_ACCL|PPCC)[^\n]{0,96}?(?:not supported|unsupported)|(?:not supported|unsupported) (?:register|field|parameter|configuration|by (?:the |this )?device)`)
)

func mftValue(s string) *uint64 {
	match := mftNumber.FindStringSubmatch(s)
	if match == nil {
		return nil
	}
	base := 10
	v := match[1]
	if strings.HasPrefix(strings.ToLower(v), "0x") {
		base = 16
		v = v[2:]
	}
	result, err := strconv.ParseUint(v, base, 64)
	if err != nil {
		return nil
	}
	return &result
}

func mftRegisterValues(raw string) map[string]*uint64 {
	values := make(map[string]*uint64)
	for _, line := range strings.Split(raw, "\n") {
		fields := mftRegisterLine.FindStringSubmatch(strings.TrimSpace(line))
		if fields != nil {
			values[fields[1]] = mftValue(fields[2])
		}
	}
	return values
}

func mftReadFailure(raw []byte, err error, capability string) ReadState {
	unsupported := func(line string) bool {
		if m := mftDeviceCapability.FindStringSubmatch(line); m != nil {
			return strings.EqualFold(m[1], capability)
		}
		return mftUnsupported.MatchString(line)
	}
	detail := ""
	if err != nil {
		detail = boundedReason(err.Error())
	}
	observed := string(raw)
	for _, line := range strings.Split(observed, "\n") {
		if unsupported(line) {
			return ReadState{Status: "unsupported", Reason: boundedReason(line)}
		}
	}
	if err != nil {
		if unsupported(detail) {
			return ReadState{Status: "unsupported", Reason: detail}
		}
		return ReadState{Status: "unavailable", Reason: detail}
	}
	return ReadState{}
}

func readCC(ctx context.Context, src sources, bdf string, localPort int) CC {
	cc := CC{BDF: bdf, LocalPort: localPort}
	if !fabricBDF.MatchString(bdf) || localPort < 1 || localPort > 255 {
		cc.ReadState = ReadState{Status: "unavailable", Reason: "invalid PPCC hardware address"}
		return cc
	}
	cc.Slots = make(map[int]CCSlot, 2)
	var issues fieldIssues
	unsupported := 0
	for _, id := range []int{15, 0} {
		index := fmt.Sprintf("local_port=%d,pnat=0,lp_msb=0,algo_slot=%d,algo_param_index=0", localPort, id)
		raw, err := src.run(ctx, "mlxreg", "-d", bdf, "--get", "--op", "cmd_type=3", "--reg_name", "PPCC", "--indexes", index)
		slot := CCSlot{ReadState: mftReadFailure(raw, err, "PPCC")}
		if slot.Status == "" {
			slot.Value = mftRegisterValues(string(raw))["value"]
			if slot.Value == nil {
				slot.ReadState = ReadState{Status: "unavailable", Reason: "missing or invalid PPCC value"}
			} else {
				slot.Status = "ok"
			}
		}
		cc.Slots[id] = slot
		if slot.Status != "ok" {
			issues.add(fmt.Sprintf("slots.%d", id), slot.Reason)
		}
		if slot.Status == "unsupported" {
			unsupported++
		}
	}
	cc.Issues = issues
	cc.ReadState = issues.state(len(issues) < len(cc.Slots))
	if unsupported == len(cc.Slots) {
		cc.Status = "unsupported"
	}
	return cc
}

func readARRuntime(ctx context.Context, src sources, bdf string) ARRuntime {
	rt := ARRuntime{BDF: bdf, Scope: "pci_function"}
	if !fabricBDF.MatchString(bdf) {
		rt.ReadState = ReadState{Status: "unavailable", Reason: "invalid ROCE_ACCL address"}
		return rt
	}
	raw, err := src.run(ctx, "mlxreg", "-d", bdf, "--get", "--reg_name", "ROCE_ACCL")
	rt.ReadState = mftReadFailure(raw, err, "ROCE_ACCL")
	if rt.Status != "" {
		return rt
	}
	values := mftRegisterValues(string(raw))
	const selectKey = "adaptive_routing_forced_en_field_select"
	const enKey = "adaptive_routing_forced_en"
	rt.FieldSelect = values[selectKey]
	rt.ForcedEnable = values[enKey]
	var issues fieldIssues
	for _, key := range []string{selectKey, enKey} {
		if values[key] == nil {
			issues.add(key, "missing or invalid "+key)
		}
	}
	rt.Issues = issues
	rt.ReadState = issues.state(rt.FieldSelect != nil || rt.ForcedEnable != nil)
	return rt
}

func readARFirmware(ctx context.Context, src sources, bdf string) ARFirmware {
	fw := ARFirmware{BDF: bdf}
	if !fabricBDF.MatchString(bdf) {
		fw.ReadState = ReadState{Status: "unavailable", Reason: "invalid firmware PCI address"}
		return fw
	}
	const key = "ROCE_ADAPTIVE_ROUTING_EN"
	raw, err := src.run(ctx, "mlxconfig", "-d", bdf, "-e", "q", key)
	fw.ReadState = mftReadFailure(raw, err, key)
	if fw.Status != "" {
		return fw
	}
	var header []string
	values := make(map[string]*uint64)
	for _, line := range strings.Split(string(raw), "\n") {
		if strings.Contains(line, "Configurations:") {
			header = mftFWColumns.FindAllString(line, -1)
			continue
		}
		cells := strings.Fields(strings.TrimSpace(strings.TrimLeft(strings.TrimSpace(line), "*")))
		if len(cells) < 2 || cells[0] != key {
			continue
		}
		// Missing or extra cells make positions ambiguous. Named headers
		// also support firmware that only exposes the Next Boot column.
		if len(cells)-1 == len(header) {
			for i, col := range header {
				values[col] = mftValue(cells[i+1])
			}
		}
		break
	}
	fw.Default, fw.Current, fw.NextBoot = values["Default"], values["Current"], values["Next Boot"]
	var issues fieldIssues
	for _, col := range []string{"Default", "Current", "Next Boot"} {
		if values[col] == nil {
			issues.add(strings.ReplaceAll(strings.ToLower(col), " ", "_"), "missing or invalid "+col+" firmware value")
		}
	}
	fw.Issues = issues
	fw.ReadState = issues.state(fw.Default != nil || fw.Current != nil || fw.NextBoot != nil)
	return fw
}
