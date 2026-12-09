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
	"regexp"
	"sort"
	"strconv"
	"strings"
)

// Missing map entries and nil pointers are unobserved fields. DSCP, priority,
// buffer and ETS bandwidth zero are all configuration values in their own right.
type QoS struct {
	ReadState
	DCBXMode       string              `json:"dcbx_mode,omitempty"`
	Trust          string              `json:"trust,omitempty"`
	DSCPToPriority map[int]int         `json:"dscp_to_priority,omitempty"`
	PFC            map[int]QoSPriority `json:"pfc,omitempty"`
	TrafficClasses []TrafficClass      `json:"traffic_classes,omitempty"`
	Issues         []ReadError         `json:"-"`
}

type QoSPriority struct {
	Enabled *int `json:"enabled,omitempty"`
	Buffer  *int `json:"buffer,omitempty"`
}

type TrafficClass struct {
	TC               int    `json:"tc"`
	Priorities       []int  `json:"priorities"`
	TSA              string `json:"tsa,omitempty"`
	RateLimit        string `json:"ratelimit,omitempty"`
	BandwidthPercent *int   `json:"bw_pct,omitempty"`
}

func readQoS(ctx context.Context, src sources, netdev string) QoS {
	raw, err := src.run(ctx, "mlnx_qos", "-i", netdev)
	if err != nil {
		status, reason := "unavailable", boundedReason(err.Error())
		detail := strings.ToLower(string(raw))
		if strings.Contains(detail, "operation not supported") || strings.Contains(detail, "not supported by the device") {
			status, reason = "unsupported", "device does not support QoS query"
		}
		return QoS{ReadState: ReadState{Status: status, Reason: reason}, Issues: []ReadError{{Reason: reason}}}
	}
	return parseQoS(string(raw))
}

var (
	qosDSCPLine = regexp.MustCompile(`(?i)^prio:\s*([0-7])\s+dscp:\s*(.*)$`)
	qosTCLine   = regexp.MustCompile(`(?i)^tc:\s*([0-7])(?:\s+|$)(.*)$`)
)

type qosParser struct {
	q             QoS
	issues        fieldIssues
	dscpConflicts map[int]bool
	classes       map[int]*TrafficClass
	pfcHeader     []int
	priorityOwner map[int]int
}

func parseQoS(raw string) QoS {
	p := qosParser{dscpConflicts: map[int]bool{}, classes: map[int]*TrafficClass{}, priorityOwner: map[int]int{}}
	var current *TrafficClass
	pfc := false
	for _, line := range strings.Split(raw, "\n") {
		line = strings.TrimSpace(line)
		lower := strings.ToLower(line)
		switch {
		case strings.HasPrefix(lower, "dcbx mode:"):
			p.q.DCBXMode = strings.TrimSpace(line[len("dcbx mode:"):])
		case strings.HasPrefix(lower, "priority trust state:"):
			p.q.Trust = strings.TrimSpace(line[len("priority trust state:"):])
		case strings.HasPrefix(lower, "prio:"):
			p.dscpLine(line)
		case strings.HasPrefix(lower, "pfc configuration"):
			pfc = true
			current = nil
		case strings.HasPrefix(lower, "tc:"):
			pfc = false
			current = p.tcLine(line)
		case current != nil && strings.HasPrefix(lower, "priority:"):
			p.tcPriorities(current, line[len("priority:"):])
		case pfc:
			p.pfcLine(lower)
		}
	}
	p.finish()
	return p.q
}

// Read integer fields as decimal even when the utility pads them with zeroes.
func qosInt(s string, limit int) (int, bool) {
	n, err := strconv.Atoi(strings.TrimSpace(s))
	return n, err == nil && n >= 0 && n <= limit
}

func qosList(s string) []string {
	return strings.FieldsFunc(s, func(r rune) bool { return r == ',' || r == ' ' || r == '\t' })
}

func (p *qosParser) dscpLine(line string) {
	match := qosDSCPLine.FindStringSubmatch(line)
	if match == nil {
		p.issues.add("dscp_to_priority", "invalid DSCP mapping row")
		return
	}
	priority, _ := strconv.Atoi(match[1])
	if p.q.DSCPToPriority == nil {
		p.q.DSCPToPriority = make(map[int]int)
	}
	for _, token := range qosList(match[2]) {
		first, last, isRange := strings.Cut(token, "-")
		start, ok := qosInt(first, 63)
		end := start
		if ok && isRange {
			end, ok = qosInt(last, 63)
		}
		if !ok || end < start {
			p.issues.add("dscp_to_priority", "invalid DSCP value")
			continue
		}
		for n := start; n <= end; n++ {
			if p.dscpConflicts[n] {
				continue
			}
			if old, exists := p.q.DSCPToPriority[n]; exists && old != priority {
				delete(p.q.DSCPToPriority, n)
				p.dscpConflicts[n] = true
				p.issues.add("dscp_to_priority."+strconv.Itoa(n), "conflicting DSCP assignments")
			} else {
				p.q.DSCPToPriority[n] = priority
			}
		}
	}
}

func (p *qosParser) pfcLine(line string) {
	f := strings.Fields(line)
	if len(f) == 0 {
		return
	}
	row := strings.TrimSuffix(f[0], ":")
	switch row {
	case "priority":
		seen := map[int]bool{}
		p.pfcHeader = nil
		for _, token := range f[1:] {
			priority, ok := qosInt(token, 7)
			if !ok || seen[priority] {
				p.issues.add("pfc", "invalid or repeated PFC priority column")
				p.pfcHeader = append(p.pfcHeader, -1)
			} else {
				p.pfcHeader = append(p.pfcHeader, priority)
				seen[priority] = true
			}
		}
	case "enabled", "buffer":
		if len(f)-1 != len(p.pfcHeader) {
			p.issues.add("pfc."+row, "PFC row length differs from its header")
		}
		for i, token := range f[1:] {
			if i >= len(p.pfcHeader) {
				break
			}
			prio := p.pfcHeader[i]
			if prio < 0 {
				continue
			}
			limit := 7
			if row == "enabled" {
				limit = 1
			}
			v, ok := qosInt(token, limit)
			if !ok {
				p.issues.add("pfc."+strconv.Itoa(prio)+"."+row, "invalid PFC value")
				continue
			}
			if p.q.PFC == nil {
				p.q.PFC = make(map[int]QoSPriority)
			}
			item := p.q.PFC[prio]
			if row == "enabled" {
				item.Enabled = &v
			} else {
				item.Buffer = &v
			}
			p.q.PFC[prio] = item
		}
	}
}

func (p *qosParser) tcLine(line string) *TrafficClass {
	m := qosTCLine.FindStringSubmatch(line)
	if m == nil {
		p.issues.add("traffic_classes", "invalid traffic class header")
		return nil
	}
	id, _ := strconv.Atoi(m[1])
	if _, ok := p.classes[id]; ok {
		p.issues.add("traffic_classes."+m[1], "duplicate traffic class header")
		return nil
	}
	tc := &TrafficClass{TC: id, Priorities: []int{}}
	p.classes[id] = tc
	for _, part := range strings.Split(m[2], ",") {
		name, value, ok := strings.Cut(strings.TrimSpace(part), ":")
		if !ok {
			continue
		}
		value = strings.TrimSpace(value)
		switch strings.ToLower(name) {
		case "ratelimit":
			tc.RateLimit = value
		case "tsa":
			tc.TSA = value
		case "bw":
			if n, ok := qosInt(strings.TrimSuffix(value, "%"), 100); ok {
				tc.BandwidthPercent = &n
			} else {
				p.issues.add("traffic_classes."+m[1]+".bw_pct", "invalid bandwidth percentage")
			}
		}
	}
	return tc
}

func (p *qosParser) tcPriorities(tc *TrafficClass, list string) {
	for _, token := range qosList(list) {
		n, ok := qosInt(token, 7)
		if !ok {
			p.issues.add("traffic_classes."+strconv.Itoa(tc.TC)+".priorities", "invalid priority")
			continue
		}
		if owner, seen := p.priorityOwner[n]; seen {
			if owner != tc.TC {
				p.issues.add("traffic_classes."+strconv.Itoa(tc.TC)+".priorities", "priority assigned to multiple traffic classes")
			}
			continue
		}
		p.priorityOwner[n] = tc.TC
		tc.Priorities = append(tc.Priorities, n)
	}
}

func (p *qosParser) finish() {
	if p.q.DCBXMode == "" {
		p.issues.add("dcbx_mode", "DCBX mode missing")
	}
	if p.q.Trust == "" {
		p.issues.add("trust", "priority trust state missing")
	}
	if len(p.q.DSCPToPriority) != 64 {
		p.issues.add("dscp_to_priority", "incomplete DSCP table")
	}
	if len(p.q.PFC) == 0 {
		p.issues.add("pfc", "PFC table missing")
	} else {
		for n := 0; n < 8; n++ {
			item := p.q.PFC[n]
			key := "pfc." + strconv.Itoa(n) + "."
			if item.Enabled == nil {
				p.issues.add(key+"enabled", "missing PFC enabled value")
			}
			if item.Buffer == nil {
				p.issues.add(key+"buffer", "missing PFC buffer value")
			}
		}
	}
	if len(p.priorityOwner) != 8 {
		p.issues.add("traffic_classes", "incomplete priority to TC mapping")
	}
	for n := 0; n < 8; n++ {
		tc := p.classes[n]
		if tc == nil {
			continue
		}
		key := "traffic_classes." + strconv.Itoa(n) + "."
		if tc.TSA == "" {
			p.issues.add(key+"tsa", "TSA missing")
		}
		if tc.RateLimit == "" {
			p.issues.add(key+"ratelimit", "rate limit missing")
		}
		if strings.EqualFold(tc.TSA, "ets") && tc.BandwidthPercent == nil {
			p.issues.add(key+"bw_pct", "ETS bandwidth missing")
		}
		sort.Ints(tc.Priorities)
		p.q.TrafficClasses = append(p.q.TrafficClasses, *tc)
	}
	p.q.ReadState = p.issues.state(p.q.DCBXMode != "" || p.q.Trust != "" || len(p.q.DSCPToPriority) > 0 || len(p.q.PFC) > 0 || len(p.classes) > 0)
	p.q.Issues = p.issues
}
