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
	"encoding/csv"
	"fmt"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"
)

type GPU struct {
	ReadState
	Index         *int        `json:"index,omitempty"`
	UUID          string      `json:"uuid,omitempty"`
	Name          string      `json:"name,omitempty"`
	BDF           string      `json:"bdf,omitempty"`
	DriverVersion string      `json:"driver_version,omitempty"`
	NVLink        NVLinkGroup `json:"nvlink"`
	PCIe          *PCIeDevice `json:"pcie,omitempty"`
}

type NVLinkGroup struct {
	ReadState
	Links []NVLink `json:"links"`
}

type NVLink struct {
	Link      int      `json:"link"`
	State     string   `json:"state,omitempty"`
	SpeedGBps *float64 `json:"speed_GBps,omitempty"`
}

type Topology struct {
	ReadState
	Distances []TopoDistance    `json:"distances"`
	NICLegend map[string]string `json:"nic_legend"`
}

type TopoDistance struct {
	From     string `json:"from"`
	To       string `json:"to"`
	Distance string `json:"distance"`
}

type FabricManager struct {
	ReadState
	LoadState     string `json:"load_state,omitempty"`
	UnitFileState string `json:"unit_file_state,omitempty"`
	ActiveState   string `json:"active_state,omitempty"`
	SubState      string `json:"sub_state,omitempty"`
}

var (
	topoSGR         = regexp.MustCompile(`\x1b\[[0-9;]*m`)
	gpuBusID        = regexp.MustCompile(`(?i)^(?:0000)?([0-9a-f]{4}:[0-9a-f]{2}:[0-9a-f]{2}\.[0-7])$`)
	topoDevice      = regexp.MustCompile(`^(?:GPU|NIC)[0-9]+$`)
	topoDistance    = regexp.MustCompile(`^[A-Z]+[0-9]*$`)
	nvGPUHeader     = regexp.MustCompile(`^GPU\s+([0-9]+):`)
	nvGPUUUID       = regexp.MustCompile(`\(UUID:\s*([^()[:space:]]+)\)`)
	nvLinkLine      = regexp.MustCompile(`^Link\s+([0-9]+)\s*:\s*(.*)$`)
	nvReportedSpeed = regexp.MustCompile(`^([0-9]+(?:\.[0-9]+)?)\s+GB/s$`)
)

func readGPU(ctx context.Context, src sources) ([]GPU, Topology, FabricManager, []ReadError) {
	gpus, issues := gpuInventory(ctx, src)
	var topo Topology
	if len(gpus) == 0 && len(issues) == 0 {
		topo.ReadState = ReadState{Status: "unsupported", Reason: "no GPUs visible"}
	} else {
		data, err := src.run(ctx, "nvidia-smi", "topo", "-m")
		var topoIssues fieldIssues
		topo, topoIssues = gpuTopology(string(data), err, gpus, len(issues) == 0)
		issues = append(issues, topoIssues...)
	}
	if len(gpus) > 0 {
		data, err := src.run(ctx, "nvidia-smi", "nvlink", "-s")
		issues = append(issues, gpuNVLinks(gpus, string(data), err)...)
	}
	fm, fmIssues := readFabricManager(ctx, src)
	return gpus, topo, fm, append(issues, fmIssues...)
}

func gpuInventory(ctx context.Context, src sources) ([]GPU, fieldIssues) {
	data, err := src.run(ctx, "nvidia-smi", "--query-gpu=index,uuid,name,pci.bus_id,driver_version", "--format=csv,noheader,nounits")
	gpus := []GPU{}
	var issues fieldIssues
	raw := strings.TrimSpace(string(data))
	if raw == "No devices were found" {
		return gpus, issues
	}
	if err != nil {
		issues.add("gpus", err.Error())
	}
	for i, line := range strings.Split(raw, "\n") {
		if strings.TrimSpace(line) == "" {
			continue
		}
		reader := csv.NewReader(strings.NewReader(line))
		reader.TrimLeadingSpace = true
		row, err := reader.Read()
		if err != nil || len(row) != 5 {
			issues.add("gpus", fmt.Sprintf("invalid GPU inventory row %d", i+1))
			continue
		}
		for k, field := range row {
			field = strings.TrimSpace(field)
			switch strings.ToUpper(field) {
			case "N/A", "[N/A]", "NOT SUPPORTED", "[NOT SUPPORTED]", "[UNKNOWN ERROR]":
				field = ""
			}
			row[k] = field
		}
		g := GPU{UUID: row[1], Name: row[2], DriverVersion: row[4]}
		path := fmt.Sprintf("gpus[row %d]", i+1)
		if g.UUID != "" {
			path = "gpus[" + g.UUID + "]"
		}
		var missing fieldIssues
		if index, err := strconv.Atoi(row[0]); err == nil && index >= 0 {
			g.Index = &index
		} else {
			missing.add(path+".index", "invalid GPU index")
		}
		if id := gpuBusID.FindStringSubmatch(row[3]); id != nil {
			g.BDF = strings.ToLower(id[1])
		} else {
			missing.add(path+".bdf", "invalid PCI bus ID")
		}
		if g.UUID == "" {
			missing.add(path+".uuid", "UUID not reported")
		}
		if g.Name == "" {
			missing.add(path+".name", "name not reported")
		}
		if g.DriverVersion == "" {
			missing.add(path+".driver_version", "driver version not reported")
		}
		g.ReadState = missing.state(len(missing) < 5)
		issues = append(issues, missing...)
		gpus = append(gpus, g)
	}
	sort.SliceStable(gpus, func(i, j int) bool {
		if gpus[i].UUID == gpus[j].UUID {
			return gpus[i].BDF < gpus[j].BDF
		}
		return gpus[i].UUID < gpus[j].UUID
	})
	return gpus, issues
}

func gpuTopology(raw string, cmdErr error, inventory []GPU, inventoryComplete bool) (Topology, fieldIssues) {
	result := Topology{Distances: []TopoDistance{}, NICLegend: map[string]string{}}
	var issues fieldIssues
	if cmdErr != nil {
		issues.add("topology", cmdErr.Error())
	}
	var header []string
	seenRow := map[string]bool{}
	inMatrix, inNICLegend := true, false
	// Some drivers underline the header even when stdout is a pipe.
	for _, line := range strings.Split(topoSGR.ReplaceAllString(raw, ""), "\n") {
		fields := strings.Fields(line)
		if len(fields) == 0 {
			continue
		}
		switch strings.TrimSpace(line) {
		case "NIC Legend:":
			inMatrix, inNICLegend = false, true
			continue
		case "Legend:":
			inMatrix, inNICLegend = false, false
			continue
		}
		if inNICLegend {
			label := strings.TrimSuffix(fields[0], ":")
			if len(fields) == 2 && strings.HasPrefix(label, "NIC") && topoDevice.MatchString(label) {
				result.NICLegend[label] = fields[1]
			}
			continue
		}
		if !inMatrix || !topoDevice.MatchString(fields[0]) {
			continue
		}
		if len(header) == 0 {
			for _, label := range fields {
				if !topoDevice.MatchString(label) {
					break
				}
				header = append(header, label)
			}
			continue
		}
		from := fields[0]
		if !strings.HasPrefix(from, "GPU") {
			continue
		}
		seenRow[from] = true
		for i, to := range header {
			if i+1 >= len(fields) || !topoDistance.MatchString(fields[i+1]) {
				issues.add("topology."+from+"."+to, "matrix distance not reported")
				continue
			}
			result.Distances = append(result.Distances, TopoDistance{From: from, To: to, Distance: fields[i+1]})
		}
	}
	if len(header) == 0 && cmdErr == nil {
		issues.add("topology", "matrix header not reported")
	}
	for _, label := range header {
		if strings.HasPrefix(label, "NIC") && result.NICLegend[label] == "" {
			issues.add("topology.nic_legend."+label, "RDMA device not reported")
		}
	}
	if len(header) > 0 {
		issues = append(issues, topologyGPUIssues(inventory, inventoryComplete, header, seenRow)...)
	}
	sort.Slice(result.Distances, func(i, j int) bool {
		a, b := result.Distances[i], result.Distances[j]
		if a.From != b.From {
			return a.From < b.From
		}
		return a.To < b.To
	})
	result.ReadState = issues.state(len(result.Distances) > 0 || len(result.NICLegend) > 0)
	return result, issues
}

// Enumeration and topology are separate NVIDIA queries. A hot removal can
// produce a well-formed matrix that describes only part of the inventory.
func topologyGPUIssues(inventory []GPU, inventoryComplete bool, header []string, rows map[string]bool) fieldIssues {
	known, columns := map[string]bool{}, map[string]bool{}
	var labels []string
	for _, g := range inventory {
		if g.Index != nil {
			label := "GPU" + strconv.Itoa(*g.Index)
			known[label] = true
			labels = append(labels, label)
		}
	}
	for _, label := range header {
		if strings.HasPrefix(label, "GPU") {
			columns[label] = true
			labels = append(labels, label)
		}
	}
	for label := range rows {
		labels = append(labels, label)
	}
	slices.Sort(labels)
	var issues fieldIssues
	for _, label := range slices.Compact(labels) {
		path := "topology." + label
		if inventoryComplete && !known[label] {
			issues.add(path, "matrix GPU missing from inventory")
		}
		if known[label] && !columns[label] {
			issues.add(path+".column", "inventory GPU missing from matrix header")
		}
		if !rows[label] {
			issues.add(path+".row", "matrix row not reported")
		}
	}
	return issues
}

func gpuNVLinks(gpus []GPU, raw string, cmdErr error) fieldIssues {
	// Prefer UUID if the utility prints it. Index-only headers exist on older drivers.
	byUUID, byIndex := map[string]int{}, map[int]int{}
	for i, g := range gpus {
		if g.UUID != "" {
			byUUID[g.UUID] = i
		}
		if g.Index != nil {
			byIndex[*g.Index] = i
		}
	}
	sections := make(map[int][]string)
	var current int
	var matched, sawHeader bool
	for _, line := range strings.Split(raw, "\n") {
		line = strings.TrimSpace(line)
		if header := nvGPUHeader.FindStringSubmatch(line); header != nil {
			sawHeader = true
			if uuid := nvGPUUUID.FindStringSubmatch(line); uuid != nil {
				current, matched = byUUID[uuid[1]]
			} else {
				index, err := strconv.Atoi(header[1])
				current, matched = byIndex[index]
				matched = matched && err == nil
			}
			continue
		}
		if matched && line != "" {
			sections[current] = append(sections[current], line)
		}
	}
	var issues fieldIssues
	for i := range gpus {
		lines := sections[i]
		if !sawHeader && len(gpus) == 1 && nvUnsupportedMessage(raw) {
			lines = []string{strings.TrimSpace(raw)}
		}
		path := fmt.Sprintf("gpus[%d].nvlink", i)
		if gpus[i].UUID != "" {
			path = "gpus[" + gpus[i].UUID + "].nvlink"
		}
		group, failures := parseNVLinks(lines, path, cmdErr)
		gpus[i].NVLink = group
		issues = append(issues, failures...)
	}
	return issues
}

func nvUnsupportedMessage(line string) bool {
	line = strings.ToLower(strings.TrimSpace(line))
	return line == "not supported" || strings.Contains(line, "nvlink is not supported") ||
		strings.Contains(line, "nvlink not supported") || strings.Contains(line, "nvlink information: not supported")
}

func parseNVLinks(lines []string, path string, cmdErr error) (NVLinkGroup, fieldIssues) {
	result := NVLinkGroup{}
	var issues fieldIssues
	unsupported := false
	for _, line := range lines {
		match := nvLinkLine.FindStringSubmatch(line)
		if match == nil && nvUnsupportedMessage(line) {
			unsupported = true
			continue
		}
		if match == nil {
			if strings.HasPrefix(line, "Link ") {
				issues.add(path, "invalid NVLink row")
			}
			continue
		}
		number, err := strconv.Atoi(match[1])
		if err != nil {
			issues.add(path, "invalid link number")
			continue
		}
		link := NVLink{Link: number}
		linkPath := fmt.Sprintf("%s.links[%d]", path, number)
		if speed := nvReportedSpeed.FindStringSubmatch(match[2]); speed != nil {
			value, err := strconv.ParseFloat(speed[1], 64)
			if err == nil {
				link.SpeedGBps, link.State = &value, "active"
			} else {
				issues.add(linkPath+".speed_GBps", "invalid reported speed")
			}
		} else {
			state := strings.ToLower(strings.Trim(strings.TrimSpace(match[2]), "<>"))
			switch state {
			case "inactive", "disabled", "sleep", "off":
				link.State = state
			case "active":
				link.State = state
				issues.add(linkPath+".speed_GBps", "active link speed not reported")
			case "not supported", "unsupported":
				link.State = "unsupported"
				unsupported = true
				issues.add(linkPath, "link not supported")
			default:
				issues.add(linkPath, "link state and speed not reported")
			}
		}
		result.Links = append(result.Links, link)
	}
	if unsupported && len(result.Links) == 0 {
		result.ReadState = ReadState{Status: "unsupported", Reason: "NVLink not supported"}
		return result, nil
	}
	if unsupported {
		issues.add(path, "some links reported as unsupported")
	}
	if cmdErr != nil {
		issues.add(path, cmdErr.Error())
	}
	if len(result.Links) == 0 && len(issues) == 0 {
		issues.add(path, "no NVLink status reported for this GPU")
	}
	sort.Slice(result.Links, func(i, j int) bool { return result.Links[i].Link < result.Links[j].Link })
	result.ReadState = issues.state(len(result.Links) != 0)
	return result, issues
}

func readFabricManager(ctx context.Context, src sources) (FabricManager, fieldIssues) {
	data, err := src.run(ctx, "systemctl", "show", "nvidia-fabricmanager.service", "--property=LoadState,UnitFileState,ActiveState,SubState")
	var result FabricManager
	var issues fieldIssues
	for _, line := range strings.Split(string(data), "\n") {
		key, value, ok := strings.Cut(strings.TrimSpace(line), "=")
		if !ok {
			continue
		}
		switch key {
		case "LoadState":
			result.LoadState = value
		case "UnitFileState":
			result.UnitFileState = value
		case "ActiveState":
			result.ActiveState = value
		case "SubState":
			result.SubState = value
		}
	}
	if result.LoadState == "not-found" {
		result.ReadState = ReadState{Status: "unsupported", Reason: "nvidia-fabricmanager.service not installed"}
		return result, nil
	}
	if err != nil {
		issues.add("fabric_manager", err.Error())
	}
	complete := 0
	for _, field := range []struct{ name, value string }{
		{"load_state", result.LoadState}, {"unit_file_state", result.UnitFileState},
		{"active_state", result.ActiveState}, {"sub_state", result.SubState},
	} {
		if field.value != "" {
			complete++
		} else {
			issues.add("fabric_manager."+field.name, "property not reported")
		}
	}
	result.ReadState = issues.state(complete > 0)
	return result, issues
}
