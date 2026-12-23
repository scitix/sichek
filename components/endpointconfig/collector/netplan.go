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
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"

	"gopkg.in/yaml.v3"
)

const (
	netplanSource = "/etc/netplan"
	netplanLimit  = 1 << 20
	netplanMaxErr = 256
)

type Netplan struct {
	ReadState
	Source  string          `json:"source"`
	Devices []NetplanDevice `json:"devices"`
}

type NetplanDevice struct {
	File          string `json:"file"`
	Device        string `json:"device"`
	IgnoreCarrier bool   `json:"ignore_carrier"`
}

type netplanFile struct {
	name string
	raw  []byte
	mode os.FileMode
	link string
}

type netplanCollector struct {
	ctx         context.Context
	src         sources
	issues      []ReadError
	devices     map[string]NetplanDevice
	files       []netplanFile
	rejected    bool
	unavailable bool
}

func netplanRejected(stdout, stderr []byte, err error) bool {
	if err != nil {
		var execErr *exec.ExitError
		return errors.As(err, &execErr)
	}
	return strings.Contains(string(stderr), "Command failed:")
}

func collectNetplan(ctx context.Context, src sources) (Netplan, []ReadError) {
	result := Netplan{ReadState: ReadState{Status: "unavailable"}, Source: netplanSource, Devices: []NetplanDevice{}}
	if src.netplanDir == "" {
		return result, nil
	}
	c := &netplanCollector{ctx: ctx, src: src, devices: map[string]NetplanDevice{}}
	entries, err := os.ReadDir(src.netplanDir)
	if err != nil {
		c.addIssue(src.netplanDir, err.Error())
		result.ReadState = ReadState{Status: "unavailable"}
		return result, c.issues
	}
	sort.Slice(entries, func(i, j int) bool { return entries[i].Name() < entries[j].Name() })
	for _, entry := range entries {
		if strings.HasPrefix(entry.Name(), ".") || !strings.HasSuffix(entry.Name(), ".yaml") {
			continue
		}
		c.readEntry(entry)
	}
	result.Devices = c.sortedDevices()
	if err := c.validate(); err != nil {
		c.unavailable = true
		c.addIssue(src.netplanDir, err.Error())
		result.ReadState = ReadState{Status: "unavailable"}
		return result, c.issues
	}
	if c.unavailable {
		result.ReadState = ReadState{Status: "unavailable"}
	} else if c.rejected || len(c.issues) != 0 {
		status := "unavailable"
		if len(c.devices) != 0 {
			status = "partial"
		}
		result.ReadState = ReadState{Status: status}
	} else {
		result.ReadState = ReadState{Status: "ok"}
	}
	return result, c.issues
}

func (c *netplanCollector) readEntry(entry os.DirEntry) {
	name := entry.Name()
	path := filepath.Join(c.src.netplanDir, name)
	info, err := os.Stat(path)
	file := netplanFile{name: name}
	if err != nil {
		c.rejected = true
		c.addIssue(path, err.Error())
		if link, linkErr := os.Readlink(path); linkErr == nil {
			file.link = link
			c.files = append(c.files, file)
		} else {
			c.unavailable = true
		}
		return
	}
	if !info.Mode().IsRegular() {
		c.rejected = true
		c.addIssue(path, "netplan yaml entry is not a regular file")
		file.mode = info.Mode()
		c.files = append(c.files, file)
		return
	}
	if info.Size() > netplanLimit {
		c.rejected = true
		c.addIssue(path, fmt.Sprintf("file exceeds %d bytes", netplanLimit))
		return
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		c.rejected = true
		c.unavailable = true
		c.addIssue(path, err.Error())
		return
	}
	file.raw, file.mode = raw, info.Mode()
	c.files = append(c.files, file)
	c.parseFile(name, raw)
}

func (c *netplanCollector) parseFile(name string, raw []byte) {
	decoder := yaml.NewDecoder(strings.NewReader(string(raw)))
	var document yaml.Node
	if err := decoder.Decode(&document); err != nil && !errors.Is(err, io.EOF) {
		c.rejected = true
		c.addIssue(name, err.Error())
		return
	}
	if len(document.Content) == 0 {
		return
	}
	root := document.Content[0]
	if hasMergeKey(root) {
		c.rejected = true
		c.addIssue(name, "yaml merge key << is not accepted by netplan")
	}
	root = resolveYAML(root)
	if root.Kind != yaml.MappingNode {
		c.rejected = true
		c.addIssue(name, "top-level YAML value is not a mapping")
		return
	}
	var networks []*yaml.Node
	for i := 0; i+1 < len(root.Content); i += 2 {
		key, value := root.Content[i], root.Content[i+1]
		if key.Value != "network" {
			continue
		}
		network := resolveYAML(value)
		if network.Kind != yaml.MappingNode {
			c.rejected = true
			c.addIssue(name, "network is not a mapping")
			continue
		}
		networks = append(networks, network)
	}
	allowedEthernets := map[*yaml.Node]bool{}
	for _, network := range networks {
		for i := 0; i+1 < len(network.Content); i += 2 {
			if network.Content[i].Value != "ethernets" {
				continue
			}
			value := network.Content[i+1]
			if value.Kind != yaml.AliasNode {
				resolved := resolveYAML(value)
				if resolved.Kind == yaml.MappingNode {
					allowedEthernets[resolved] = true
				}
			}
		}
	}
	for _, network := range networks {
		for i := 0; i+1 < len(network.Content); i += 2 {
			if network.Content[i].Value != "ethernets" {
				continue
			}
			resolved := resolveYAML(network.Content[i+1])
			if allowedEthernets[resolved] {
				c.parseEthernets(name, resolved)
				continue
			}
			c.rejected = true
			c.addIssue(name, "ethernets alias does not target a network ethernets value")
		}
	}
}

func (c *netplanCollector) parseEthernets(name string, ethernets *yaml.Node) {
	for i := 0; i+1 < len(ethernets.Content); i += 2 {
		key, value := ethernets.Content[i], resolveYAML(ethernets.Content[i+1])
		if key.Kind != yaml.ScalarNode {
			c.rejected = true
			c.addIssue(name, "ethernet device key is not scalar")
			continue
		}
		device := NetplanDevice{File: name, Device: key.Value}
		if value.Kind != yaml.MappingNode {
			c.rejected = true
			c.addIssue(name+":"+device.Device, "ethernet device is not a mapping")
			continue
		}
		if existing, ok := c.devices[device.Device]; ok {
			device.IgnoreCarrier = existing.IgnoreCarrier
		}
		for j := 0; j+1 < len(value.Content); j += 2 {
			if value.Content[j].Value != "ignore-carrier" {
				continue
			}
			parsed, ok := parseNetplanBool(resolveYAML(value.Content[j+1]))
			if !ok {
				c.rejected = true
				c.addIssue(name+":"+device.Device, "ignore-carrier must be a YAML 1.1 boolean scalar")
				continue
			}
			device.IgnoreCarrier = parsed
		}
		c.devices[device.Device] = device
	}
}

func parseNetplanBool(node *yaml.Node) (bool, bool) {
	if node.Kind != yaml.ScalarNode {
		return false, false
	}
	switch strings.ToLower(node.Value) {
	case "true", "yes", "y", "on":
		return true, true
	case "false", "no", "n", "off":
		return false, true
	default:
		return false, false
	}
}

func resolveYAML(node *yaml.Node) *yaml.Node {
	seen := map[*yaml.Node]bool{}
	for node != nil && node.Kind == yaml.AliasNode && node.Alias != nil {
		if seen[node] {
			return node
		}
		seen[node] = true
		node = node.Alias
	}
	return node
}

func hasMergeKey(node *yaml.Node) bool {
	return hasMergeKeySeen(node, map[*yaml.Node]bool{})
}

func hasMergeKeySeen(node *yaml.Node, seen map[*yaml.Node]bool) bool {
	if node == nil {
		return false
	}
	if seen[node] {
		return false
	}
	seen[node] = true
	if node.Kind == yaml.MappingNode {
		for i := 0; i < len(node.Content); i += 2 {
			if node.Content[i].Value == "<<" {
				return true
			}
		}
	}
	for _, child := range node.Content {
		if hasMergeKeySeen(child, seen) {
			return true
		}
	}
	if node.Alias != nil {
		return hasMergeKeySeen(node.Alias, seen)
	}
	return false
}

func (c *netplanCollector) sortedDevices() []NetplanDevice {
	devices := make([]NetplanDevice, 0, len(c.devices))
	for _, device := range c.devices {
		devices = append(devices, device)
	}
	sort.Slice(devices, func(i, j int) bool { return devices[i].Device < devices[j].Device })
	return devices
}

func (c *netplanCollector) addIssue(path, reason string) {
	if len(c.issues) >= netplanMaxErr {
		return
	}
	c.issues = append(c.issues, ReadError{Path: path, Reason: boundedReason(reason)})
}

func (c *netplanCollector) validate() error {
	root := c.src.netplanRoot
	if root == "" {
		var err error
		root, err = os.MkdirTemp("", "sichek-netplan-")
		if err != nil {
			return err
		}
		defer os.RemoveAll(root)
	} else if err := os.RemoveAll(root); err != nil {
		return err
	}
	dir := filepath.Join(root, "etc", "netplan")
	if err := os.MkdirAll(dir, 0700); err != nil {
		return err
	}
	for _, file := range c.files {
		dest := filepath.Join(dir, file.name)
		if file.raw != nil {
			if err := os.WriteFile(dest, file.raw, 0600); err != nil {
				return err
			}
			continue
		}
		if file.link != "" {
			if err := os.Symlink(file.link, dest); err != nil {
				return err
			}
			continue
		}
		if file.mode.IsDir() {
			if err := os.Mkdir(dest, 0700); err != nil {
				return err
			}
		}
	}
	runOutput := c.src.runOutput
	if runOutput == nil && c.src.run != nil {
		runOutput = func(ctx context.Context, name string, args ...string) ([]byte, []byte, error) {
			stdout, err := c.src.run(ctx, name, args...)
			return stdout, nil, err
		}
	}
	if runOutput == nil {
		runOutput = runCommandOutput
	}
	stdout, stderr, err := runOutput(c.ctx, "netplan", "get", "--root-dir", root)
	if err != nil {
		var notFound *exec.Error
		if errors.As(err, &notFound) || errors.Is(err, context.DeadlineExceeded) {
			return err
		}
		var exitErr *exec.ExitError
		if errors.As(err, &exitErr) {
			c.rejected = true
			c.addIssue(netplanSource, "netplan get rejected configuration: "+boundedReason(string(stderr)))
			return nil
		}
		return err
	}
	if netplanRejected(stdout, stderr, nil) {
		c.rejected = true
		c.addIssue(netplanSource, "netplan get rejected configuration: "+boundedReason(string(stderr)))
	}
	return nil
}
