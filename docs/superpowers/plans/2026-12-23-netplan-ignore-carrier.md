# Netplan ignore-carrier Snapshot Implementation Plan

> **For agentic workers:** REQUIRED SUB-SKILL: Use superpowers:subagent-driven-development (recommended) or superpowers:executing-plans (recommended) to implement this plan task-by-task. Steps use checkbox (`- [ ]`) syntax for tracking.

**Goal:** Add a read-only `/etc/netplan/*.yaml` snapshot section that reports effective `ignore-carrier` values and rejects snapshots when the node's installed netplan rejects the complete configuration.

**Architecture:** Parse selected files with `yaml.v3` for device inventory and run `netplan get --root-dir` against a mode-0600 temporary root for version-native validation. Add a separated stdout/stderr command path only for this check, then integrate the resulting `Netplan` value into endpoint collection and restore gating.

**Tech Stack:** Go, `gopkg.in/yaml.v3`, existing command runner, testify table tests.

---

### Task 1: Add separated netplan command diagnostics

**Files:**
- Modify: `components/endpointconfig/collector/source.go`
- Test: `components/endpointconfig/collector/source_test.go`

- [ ] Define a command result helper that captures stdout and stderr separately, keeps the existing five-second timeout, process-group cancellation, and 2 MiB output cap.
- [ ] Write tests for a warning on stderr and a `Command failed:` rejection marker on stderr, with stdout containing the same text proving stdout is ignored.
- [ ] Run the focused source tests and verify the new diagnostic tests fail before implementation.
- [ ] Implement the separated runner and retain `runCommand` as a merged-output wrapper for existing callers.
- [ ] Run `go test -mod=vendor ./components/endpointconfig/collector -run 'TestNetplan|TestEndpointCommand' -count=1`.

### Task 2: Implement netplan file discovery, YAML extraction, and validation

**Files:**
- Create: `components/endpointconfig/collector/netplan.go`
- Test: `components/endpointconfig/collector/netplan_test.go`

- [ ] Define `Netplan`, `NetplanDevice`, and an internal source hook for separate command output.
- [ ] Write table-driven tests for `/etc/netplan` selection, 1 MiB limits, filename and key-level merge, duplicate keys, YAML 1.1 booleans, aliases across network blocks, merge-key rejection, malformed values, and device sorting.
- [ ] Run the focused netplan tests and verify they fail for missing implementation.
- [ ] Implement deterministic directory scanning, bounded YAML decoding, alias-aware traversal, key-level merge, and bounded `ReadErrors`.
- [ ] Write and run tests for `netplan get --root-dir` argv construction, mode-0600 temporary files, non-zero exit rejection, `Command failed:` stderr rejection despite zero exit, warning acceptance, and unavailable command errors.
- [ ] Implement temporary-root staging and netplan status mapping without running `generate` or `apply`.
- [ ] Run `go test -mod=vendor ./components/endpointconfig/collector -run 'TestNetplan' -count=1`.

### Task 3: Integrate the snapshot field and restore gate

**Files:**
- Modify: `components/endpointconfig/collector/info.go`
- Modify: `components/endpointconfig/collector/collector.go`
- Modify: `service/endpoint_config.go`
- Test: `components/endpointconfig/collector/source_test.go`
- Test: `service/endpoint_config_test.go`

- [ ] Add a failing JSON test proving netplan emits exactly `status`, `source`, and `devices`, with no `reason` or `read_errors`.
- [ ] Add `Netplan` to `Info` and invoke collection while preserving existing read-error sorting and cancellation behavior.
- [ ] Add restore tests proving missing netplan and invalid netplan status are stale, while a valid non-nil devices slice restores.
- [ ] Add restore gate validation for netplan devices and status.
- [ ] Run collector and service focused tests.

### Task 4: Update replay fixtures and documentation

**Files:**
- Modify: `components/endpointconfig/collector/replay_test.go`
- Modify: `components/endpointconfig/collector/testdata/bf3.json`
- Modify: `components/endpointconfig/collector/testdata/cx8.json`
- Modify: `docs/configuration.md`

- [ ] Add fixture netplan files and register the exact `netplan get --root-dir` command in replay specs.
- [ ] Assert replay snapshots include sorted devices and the expected false default.
- [ ] Document the netplan field, `/etc/netplan/*.yaml` scope, status semantics, and read-only validation command.
- [ ] Run replay tests and inspect JSON output for the forbidden keys.

### Task 5: Verify the full deliverable

**Files:**
- Modify: all files above only.

- [ ] Run `gofmt -w` on changed Go files.
- [ ] Run `go test -mod=vendor ./components/endpointconfig/... ./service/ -count=1`.
- [ ] Run `go vet ./components/endpointconfig/... ./service/`.
- [ ] Run `go build ./...`.
- [ ] Run `gofmt -l components/endpointconfig service` and record any pre-existing unrelated output separately.
- [ ] Review `git diff --check`, `git status`, and the final JSON shape before reporting completion.
