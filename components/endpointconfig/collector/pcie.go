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
	"sort"
	"strconv"
	"strings"
)

type PCIeDevCtl struct {
	ReadState
	MPSBytes        *int  `json:"mps_bytes,omitempty"`
	MRRSBytes       *int  `json:"mrrs_bytes,omitempty"`
	RelaxedOrdering *bool `json:"relaxed_ordering,omitempty"`
}

type PCIeACS struct {
	ReadState
	Reported *bool           `json:"reported,omitempty"`
	Bits     map[string]bool `json:"bits,omitempty"`
}

type PCIeDevice struct {
	ReadState
	BDF         string     `json:"bdf"`
	NUMANode    *int       `json:"numa_node,omitempty"`
	CurSpeedGTs *float64   `json:"current_speed_gts,omitempty"`
	CurWidth    *int       `json:"current_width,omitempty"`
	MaxSpeedGTs *float64   `json:"max_speed_gts,omitempty"`
	MaxWidth    *int       `json:"max_width,omitempty"`
	DevCtl      PCIeDevCtl `json:"devctl"`
	ACS         PCIeACS    `json:"acsctl"`
}

type PCIeLink struct {
	ReadState
	ParentBDF         string   `json:"parent_bdf"`
	ChildBDF          string   `json:"child_bdf"`
	CurSpeedGTs       *float64 `json:"current_speed_gts,omitempty"`
	CurWidth          *int     `json:"current_width,omitempty"`
	ParentMaxSpeedGTs *float64 `json:"parent_max_speed_gts,omitempty"`
	ChildMaxSpeedGTs  *float64 `json:"child_max_speed_gts,omitempty"`
	ParentMaxWidth    *int     `json:"parent_max_width,omitempty"`
	ChildMaxWidth     *int     `json:"child_max_width,omitempty"`
	ParentACS         PCIeACS  `json:"parent_acsctl"`
	ChildACS          PCIeACS  `json:"child_acsctl"`
}

var (
	fabricBDF = regexp.MustCompile(`^[0-9a-f]{4}:[0-9a-f]{2}:[0-9a-f]{2}\.[0-7]$`)
	pcieSpeed = regexp.MustCompile(`^([0-9]+(?:\.[0-9]+)?) GT/s(?: PCIe)?$`)
	pcieMPS   = regexp.MustCompile(`\bMaxPayload ([0-9]+) bytes\b`)
	pcieMRRS  = regexp.MustCompile(`\bMaxReadReq ([0-9]+) bytes\b`)
	pcieRO    = regexp.MustCompile(`\bRlxdOrd([+-])`)
	pcieFlag  = regexp.MustCompile(`\b([A-Za-z][A-Za-z0-9]*)([+-])`)
)

func readPCIe(ctx context.Context, src sources, bdfs []string) ([]PCIeLink, map[string]PCIeDevice, []ReadError) {
	devices := make(map[string]PCIeDevice)
	var issues fieldIssues
	type edge struct{ parent, child string }
	edges := make(map[edge]struct{})
	seen := make(map[string]bool)
	markUnavailable := func(bdf, suffix, reason string) {
		state := ReadState{Status: "unavailable", Reason: boundedReason(reason)}
		devices[bdf] = PCIeDevice{BDF: bdf, ReadState: state, DevCtl: PCIeDevCtl{ReadState: state}, ACS: PCIeACS{ReadState: state}}
		issues.add("pcie."+bdf+suffix, reason)
	}
	sample := func(path string, isVF bool) {
		bdf := filepath.Base(path)
		if _, ok := devices[bdf]; ok {
			return
		}
		if err := ctx.Err(); err != nil {
			markUnavailable(bdf, "", err.Error())
			return
		}
		dev, errs := readPCIeDevice(ctx, src, bdf, path, isVF)
		devices[bdf] = dev
		issues = append(issues, errs...)
	}
	for _, endpoint := range bdfs {
		endpoint = strings.ToLower(endpoint)
		if seen[endpoint] || endpoint == "" {
			continue
		}
		seen[endpoint] = true
		if !fabricBDF.MatchString(endpoint) {
			issues.add("pcie_links", "invalid PCI BDF "+endpoint)
			continue
		}
		if err := ctx.Err(); err != nil {
			if _, observed := devices[endpoint]; !observed {
				markUnavailable(endpoint, "", err.Error())
			}
			continue
		}
		dir := filepath.Join(src.sysRoot, "bus/pci/devices", endpoint)
		real, err := filepath.EvalSymlinks(dir)
		if err != nil || filepath.Base(real) != endpoint {
			reason := "PCI path does not resolve to requested endpoint"
			if err != nil {
				reason = err.Error()
			}
			markUnavailable(endpoint, ".path", reason)
			continue
		}
		// A VF has its own PCI configuration space and NUMA identity, but
		// shares the PF's physical link. Follow physfn before creating edges.
		linkPath := filepath.Join(real, "physfn")
		if _, statErr := os.Lstat(linkPath); !os.IsNotExist(statErr) {
			sample(real, statErr == nil)
			pf, pfErr := filepath.EvalSymlinks(linkPath)
			if pfErr != nil || !fabricBDF.MatchString(filepath.Base(pf)) || pf == real {
				reason := "could not resolve VF physical function"
				if pfErr != nil {
					reason = boundedReason(pfErr.Error())
				}
				issues.add("pcie."+endpoint+".physfn", reason)
				dev := devices[endpoint]
				if dev.Status == "ok" {
					dev.ReadState = ReadState{Status: "partial", Reason: reason}
					devices[endpoint] = dev
				}
				continue
			}
			real = pf
		}
		// Walk contiguous PCI ancestors. Paths above the host bridge can include
		// platform devices and are outside this endpoint's PCI hierarchy.
		child := ""
		for path := real; fabricBDF.MatchString(filepath.Base(path)); path = filepath.Dir(path) {
			bdf := filepath.Base(path)
			sample(path, false)
			if child != "" {
				edges[edge{bdf, child}] = struct{}{}
			}
			child = bdf
		}
	}
	links := make([]PCIeLink, 0, len(edges))
	for e := range edges {
		p, c := devices[e.parent], devices[e.child]
		l := PCIeLink{ParentBDF: e.parent, ChildBDF: e.child, CurSpeedGTs: c.CurSpeedGTs, CurWidth: c.CurWidth, ParentMaxSpeedGTs: p.MaxSpeedGTs, ChildMaxSpeedGTs: c.MaxSpeedGTs, ParentMaxWidth: p.MaxWidth, ChildMaxWidth: c.MaxWidth, ParentACS: p.ACS, ChildACS: c.ACS}
		if l.CurSpeedGTs == nil {
			l.CurSpeedGTs = p.CurSpeedGTs
		}
		if l.CurWidth == nil {
			l.CurWidth = p.CurWidth
		}
		l.Status = "ok"
		if l.CurSpeedGTs == nil || l.CurWidth == nil || l.ParentMaxSpeedGTs == nil || l.ChildMaxSpeedGTs == nil || l.ParentMaxWidth == nil || l.ChildMaxWidth == nil || p.ACS.Status != "ok" || c.ACS.Status != "ok" {
			l.ReadState = ReadState{Status: "partial", Reason: "missing PCI link attributes or ACS controls"}
		}
		links = append(links, l)
	}
	sort.Slice(links, func(i, j int) bool {
		if links[i].ParentBDF != links[j].ParentBDF {
			return links[i].ParentBDF < links[j].ParentBDF
		}
		return links[i].ChildBDF < links[j].ChildBDF
	})
	return links, devices, issues
}

func readPCIeDevice(ctx context.Context, src sources, bdf, path string, isVF bool) (PCIeDevice, []ReadError) {
	var issues fieldIssues
	base := "pcie." + bdf + "."
	read := func(key string) string {
		// VFs share the PF link. Some drivers expose valid link capabilities
		// alongside absent attributes or Unknown/0 placeholders on the VF.
		optionalVFLink := isVF && strings.Contains(key, "_link_")
		raw, err := os.ReadFile(filepath.Join(path, key))
		if err != nil {
			if optionalVFLink && os.IsNotExist(err) {
				return ""
			}
			issues.add(base+key, err.Error())
			return ""
		}
		s := strings.TrimSpace(string(raw))
		if optionalVFLink && (s == "Unknown" || s == "0") {
			return ""
		}
		if s == "" {
			issues.add(base+key, "empty PCI attribute")
		}
		return s
	}
	integer := func(key string, minimum int) *int {
		s := read(key)
		if s == "" {
			return nil
		}
		v, err := strconv.Atoi(s)
		if err != nil || v < minimum {
			issues.add(base+key, "invalid PCI integer: "+s)
			return nil
		}
		return &v
	}
	speed := func(key string) *float64 {
		s := read(key)
		if s == "" {
			return nil
		}
		m := pcieSpeed.FindStringSubmatch(s)
		if m != nil {
			if v, err := strconv.ParseFloat(m[1], 64); err == nil && v > 0 {
				return &v
			}
		}
		issues.add(base+key, "invalid PCI speed: "+s)
		return nil
	}
	dev := PCIeDevice{BDF: bdf, NUMANode: integer("numa_node", -1), CurSpeedGTs: speed("current_link_speed"), CurWidth: integer("current_link_width", 1), MaxSpeedGTs: speed("max_link_speed"), MaxWidth: integer("max_link_width", 1)}
	var errs []ReadError
	raw, err := src.run(ctx, "lspci", "-Dvv", "-s", bdf)
	dev.DevCtl, dev.ACS, errs = parsePCIeControls(bdf, string(raw), err)
	issues = append(issues, errs...)
	dev.ReadState = issues.state(dev.NUMANode != nil || dev.CurSpeedGTs != nil || dev.CurWidth != nil || dev.MaxSpeedGTs != nil || dev.MaxWidth != nil || dev.DevCtl.MPSBytes != nil || dev.ACS.Reported != nil)
	return dev, issues
}

// A DevCtl stanza has a heading and indented continuation lines. A later
// heading (including DevCtl2) ends it. DevCap advertises a different MPS.
func pciStanza(raw, key string) (string, bool) {
	var lines []string
	active := false
	for _, line := range strings.Split(raw, "\n") {
		line = strings.TrimSpace(line)
		if strings.HasPrefix(line, key+":") {
			active = true
			lines = append(lines, strings.TrimPrefix(line, key+":"))
			continue
		}
		if active {
			if line == "" || strings.Contains(line, ":") {
				break
			}
			lines = append(lines, line)
		}
	}
	return strings.Join(lines, " "), active
}

func parsePCIeControls(bdf, raw string, runErr error) (PCIeDevCtl, PCIeACS, []ReadError) {
	var ctl PCIeDevCtl
	var acs PCIeACS
	var issues fieldIssues
	base := "pcie." + bdf + "."
	// lspci can exit successfully for no matching device or denied access.
	header := strings.Fields(raw)
	if runErr != nil || len(header) < 2 || !strings.EqualFold(header[0], bdf) {
		reason := "lspci returned no matching device"
		if runErr != nil {
			reason = runErr.Error()
		}
		issues.add(base+"lspci", reason)
		ctl.ReadState = issues.state(false)
		acs.ReadState = ctl.ReadState
		return ctl, acs, issues
	}
	body, _ := pciStanza(raw, "DevCtl")
	reason := "field missing from lspci DevCtl"
	if strings.Contains(strings.ToLower(raw), "access denied") {
		reason = "PCI configuration access denied"
	}
	size := func(re *regexp.Regexp, field string) *int {
		if m := re.FindStringSubmatch(body); m != nil {
			if v, err := strconv.Atoi(m[1]); err == nil && v > 0 {
				return &v
			}
		}
		issues.add(base+"devctl."+field, reason)
		return nil
	}
	ctl.MPSBytes = size(pcieMPS, "mps_bytes")
	ctl.MRRSBytes = size(pcieMRRS, "mrrs_bytes")
	if m := pcieRO.FindStringSubmatch(body); m != nil {
		v := m[1] == "+"
		ctl.RelaxedOrdering = &v
	} else {
		issues.add(base+"devctl.relaxed_ordering", reason)
	}
	ctl.ReadState = issues.state(ctl.MPSBytes != nil || ctl.MRRSBytes != nil || ctl.RelaxedOrdering != nil)
	acsBody, reported := pciStanza(raw, "ACSCtl")
	var acsIssues fieldIssues
	switch {
	case reported:
		acs.Reported = &reported
		acs.Bits = make(map[string]bool)
		for _, m := range pcieFlag.FindAllStringSubmatch(acsBody, -1) {
			acs.Bits[m[1]] = m[2] == "+"
		}
		for _, name := range []string{"SrcValid", "TransBlk", "ReqRedir", "CmpltRedir", "UpstreamFwd", "EgressCtrl", "DirectTrans"} {
			if _, ok := acs.Bits[name]; !ok {
				acsIssues.add(base+"acsctl."+name, fmt.Sprintf("ACSCtl did not report %s", name))
			}
		}
	case strings.Contains(strings.ToLower(raw), "access denied"):
		acsIssues.add(base+"acsctl", "PCI configuration access denied")
	case !strings.Contains(raw, "\n") || strings.TrimSpace(strings.SplitN(raw, "\n", 2)[1]) == "":
		acsIssues.add(base+"acsctl", "missing verbose PCI configuration")
	default:
		acs.Reported = &reported
	}
	acs.ReadState = acsIssues.state(acs.Reported != nil)
	return ctl, acs, append(issues, acsIssues...)
}
