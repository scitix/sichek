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
package service

import (
	"context"
	"encoding/json"
	"os"
	"regexp"
	"sync"
	"time"

	endpoint "github.com/scitix/sichek/components/endpointconfig/collector"
	"github.com/sirupsen/logrus"
)

// The reporter sends the on-disk bytes. Wait for a normal snapshot write if
// the restored endpoint section still contains legacy diagnostic fields.
var legacyEndpointDetails = regexp.MustCompile(`"(?:read_errors|reason)"\s*:`)

// Only the hourly observation survives a process restart. The manager starts
// with fresh issues and independent component state just as on a cold boot.
// The second result flags a disk file that is unsafe for the initial upload.
func restoreEndpoint(path, node, boot string, now time.Time) (*endpoint.Info, bool) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil, false
	}
	var envelope struct {
		Node       string `json:"node"`
		Components struct {
			Endpoint json.RawMessage `json:"endpoint_config"`
		} `json:"components"`
	}
	if err := json.Unmarshal(raw, &envelope); err != nil {
		return nil, true
	}
	section := envelope.Components.Endpoint
	if len(section) == 0 {
		return nil, false
	}
	var v *endpoint.Info
	if err := json.Unmarshal(section, &v); err != nil {
		return nil, true
	}
	if v == nil {
		return nil, false
	}
	if node == "" || boot == "" || envelope.Node != node || v.BootID != boot || v.CollectedAt.IsZero() || v.CollectedAt.After(now) {
		return nil, true
	}
	// Arrays are mandatory in this version, including on a node with zero devices.
	if v.RDMADevices == nil || v.PCIeLinks == nil || v.GPUs == nil || v.Netplan.Devices == nil {
		return nil, true
	}
	for _, status := range []string{v.Topology.Status, v.FabricManager.Status,
		v.Software.OFED.Status, v.Software.DOCAHost.Status, v.Software.Modules.Status, v.Netplan.Status} {
		switch status {
		case "ok", "partial", "unsupported", "unavailable":
		default:
			return nil, true
		}
	}
	return v, legacyEndpointDetails.Match(section)
}

func nextEndpointDelay(now, last time.Time) time.Duration {
	age := now.Sub(last)
	if last.IsZero() || age < 0 || age >= time.Hour {
		return 0
	}
	return time.Hour - age
}

// Advance past missed starts, including a boundary coinciding with completion.
func nextEndpointStart(previous, now time.Time, interval time.Duration) time.Time {
	next := previous.Add(interval)
	if !next.After(now) {
		next = next.Add((now.Sub(next)/interval + 1) * interval)
	}
	return next
}

type endpointConfigRunner struct {
	interval time.Duration
	last     time.Time
	collect  func(context.Context) (*endpoint.Info, error)
	publish  func(*endpoint.Info)
	mu       sync.Mutex
	done     chan struct{}
}

func newEndpointConfigRunner(s *SnapshotManager) *endpointConfigRunner {
	if s == nil || !s.enabled {
		return nil
	}
	r := &endpointConfigRunner{
		interval: time.Hour,
		collect:  endpoint.NewCollector().Collect,
		publish:  func(i *endpoint.Info) { s.Update(endpoint.ComponentName, i) },
	}
	if info, ok := s.data.Components[endpoint.ComponentName].(*endpoint.Info); ok {
		r.last = info.CollectedAt
	}
	return r
}

func (r *endpointConfigRunner) start(ctx context.Context) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.done != nil || ctx.Err() != nil {
		return
	}
	r.done = make(chan struct{})
	go func() { defer close(r.done); r.run(ctx) }()
}

func (r *endpointConfigRunner) wait() {
	r.mu.Lock()
	done := r.done
	r.mu.Unlock()
	if done != nil {
		<-done
	}
}

func (r *endpointConfigRunner) run(ctx context.Context) {
	now := time.Now()
	due := now.Add(nextEndpointDelay(now, r.last))
	for ctx.Err() == nil {
		timer := time.NewTimer(time.Until(due))
		select {
		case <-ctx.Done():
			timer.Stop()
			return
		case <-timer.C:
		}
		if ctx.Err() != nil {
			return
		}
		info, err := r.collect(ctx)
		if ctx.Err() != nil {
			return
		}
		if err != nil {
			logrus.WithError(err).Warn("endpoint configuration collection failed")
		} else if info != nil {
			r.publish(info)
		}
		// Schedule on the original hourly cadence; a suspended host never runs a backlog.
		due = nextEndpointStart(due, time.Now(), r.interval)
	}
}
