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
	"strings"
)

type Software struct {
	GPUDriverVersion string        `json:"gpu_driver_version,omitempty"`
	OFED             ReleaseString `json:"ofed"`
	DOCAHost         HostPackage   `json:"doca_host"`
	Modules          ModuleList    `json:"rdma_modules"`
}

type ReleaseString struct {
	ReadState
	Source string `json:"source"`
	Value  string `json:"value,omitempty"`
}

type HostPackage struct {
	ReadState
	Package string `json:"package,omitempty"`
	Version string `json:"version,omitempty"`
	Source  string `json:"source,omitempty"`
}

type ModuleList struct {
	ReadState
	Source string         `json:"source"`
	Items  []KernelModule `json:"items"`
}

type KernelModule struct {
	Name          string `json:"name"`
	Loaded        bool   `json:"loaded"`
	Version       string `json:"version,omitempty"`
	VersionSource string `json:"version_source,omitempty"`
}

// Keep individual failed fields alongside a summary for consumers of their group.
type fieldIssues []ReadError

func (issues *fieldIssues) add(path, reason string) {
	*issues = append(*issues, ReadError{Path: path, Reason: boundedReason(reason)})
}

func (issues fieldIssues) state(hasData bool) ReadState {
	if len(issues) == 0 {
		return ReadState{Status: "ok"}
	}
	status := "unavailable"
	if hasData {
		status = "partial"
	}
	return ReadState{Status: status, Reason: issues[0].Reason}
}

func readSoftware(ctx context.Context, src sources) (Software, []ReadError) {
	var sw Software
	var issues fieldIssues
	sw.OFED.Source = "ofed_info -s"
	data, err := src.run(ctx, "ofed_info", "-s")
	switch release := strings.TrimSpace(string(data)); {
	case err != nil:
		issues.add("software.ofed", err.Error())
	case release == "" || strings.ContainsAny(release, "\r\n"):
		issues.add("software.ofed", "expected an OFED release string")
	default:
		sw.OFED.Value = release
	}
	sw.OFED.ReadState = issues.state(sw.OFED.Value != "")

	sw.DOCAHost = readDOCAHost(ctx, src)
	if sw.DOCAHost.Status == "unavailable" {
		issues.add("software.doca_host", sw.DOCAHost.Reason)
	}
	var moduleIssues fieldIssues
	sw.Modules, moduleIssues = readLoadedModules(src)
	return sw, append(issues, moduleIssues...)
}

func readDOCAHost(ctx context.Context, src sources) HostPackage {
	var reasons []string
	for _, query := range []struct {
		name string
		args []string
	}{
		{"dpkg-query", []string{"-W", "-f=${db:Status-Status}\\t${binary:Package}\\t${Version}\\n", "doca-host"}},
		{"rpm", []string{"-q", "--qf", "%{NAME}\\t%{VERSION}-%{RELEASE}\\n", "doca-host"}},
	} {
		data, err := src.run(ctx, query.name, query.args...)
		if err != nil {
			reasons = append(reasons, query.name+": "+err.Error())
			continue
		}
		for _, line := range strings.Split(string(data), "\n") {
			fields := strings.Fields(line)
			if query.name == "dpkg-query" {
				if len(fields) != 3 || fields[0] != "installed" {
					continue
				}
				fields = fields[1:]
			}
			if len(fields) == 2 && strings.SplitN(fields[0], ":", 2)[0] == "doca-host" {
				return HostPackage{ReadState: ReadState{Status: "ok"}, Package: fields[0], Version: fields[1], Source: query.name}
			}
		}
		reasons = append(reasons, query.name+": installed doca-host package not reported")
	}
	return HostPackage{ReadState: ReadState{Status: "unavailable", Reason: boundedReason(strings.Join(reasons, ", "))}}
}

func readLoadedModules(src sources) (ModuleList, fieldIssues) {
	result := ModuleList{Source: "/proc/modules"}
	var issues fieldIssues
	data, err := os.ReadFile(filepath.Join(src.procRoot, "modules"))
	if err != nil {
		issues.add("software.rdma_modules", err.Error())
		result.ReadState = issues.state(false)
		return result, issues
	}
	loaded := map[string]bool{}
	for lineNumber, line := range strings.Split(string(data), "\n") {
		if fields := strings.Fields(line); len(fields) > 0 {
			if len(fields) < 6 {
				issues.add(fmt.Sprintf("software.rdma_modules.line[%d]", lineNumber+1), "malformed /proc/modules row")
				continue
			}
			loaded[fields[0]] = true
		}
	}
	inventoryComplete := len(issues) == 0
	for _, name := range []string{"ib_core", "ib_uverbs", "mlx5_core", "mlx5_ib", "rdma_cm", "rdma_ucm"} {
		if !inventoryComplete && !loaded[name] {
			continue
		}
		mod := KernelModule{Name: name, Loaded: loaded[name]}
		if mod.Loaded {
			versionFile := filepath.Join("module", name, "version")
			raw, err := os.ReadFile(filepath.Join(src.sysRoot, versionFile))
			if err == nil {
				mod.Version = strings.TrimSpace(string(raw))
				mod.VersionSource = "/sys/" + versionFile
			} else if !os.IsNotExist(err) {
				issues.add("software.rdma_modules."+name+".version", err.Error())
			}
		}
		result.Items = append(result.Items, mod)
	}
	result.ReadState = issues.state(len(result.Items) > 0)
	return result, issues
}
