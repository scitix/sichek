# Netplan ignore-carrier Snapshot Design

## Goal

Add a `netplan` section to the endpoint configuration snapshot that reports the effective `ignore-carrier` value for each device declared under `/etc/netplan/*.yaml`, while leaving checkers, annotations, and metrics unchanged.

## Scope and data model

The collector reads only the host process's `/etc/netplan` directory. It selects non-hidden `*.yaml` entries that are regular files or symlinks to regular files. It ignores `.yml`, hidden entries, and directories. A selected file larger than 1 MiB contributes a bounded read issue and is excluded from the parsed input.

The new JSON shape is:

```json
"netplan": {
  "status": "ok",
  "source": "/etc/netplan",
  "devices": [
    {"file": "roce.yaml", "device": "eth0", "ignore_carrier": false}
  ]
}
```

`devices` is sorted by device name. If a device is defined more than once, its fields are merged by YAML key and the `file` is the last file that defined the device. A missing `ignore-carrier` key is false. The object has no `reason` field. Internal diagnostic details go through the existing `Info.ReadErrors` field and remain omitted from JSON.

## Validation and status

Each selected YAML file is parsed with `yaml.v3` for the device inventory and merged in filename order. Scalar boolean text is accepted case-insensitively for YAML 1.1 words `true`, `yes`, `y`, `on`, `false`, `no`, `n`, and `off`. Other values or malformed shapes add bounded read issues and do not create an effective device value.

The complete selected configuration is copied with mode `0600` into a temporary root under `etc/netplan`, then checked with:

```text
netplan get --root-dir <temporary-root>
```

The collector never calls `netplan generate` or `netplan apply`. A non-zero exit code or stderr containing `Command failed:` means netplan rejected the configuration. Non-empty stderr without that marker is accepted as a warning. The command uses the existing five-second command runner and is registered in replay fixtures.

- `ok` means all selected files were read and `netplan get` accepted the complete configuration.
- `partial` means the configuration was rejected, while some device data was still parsed.
- `unavailable` means the directory, file reads, temporary-root setup, or netplan command could not be used. Parsed devices are retained when available.

The collector caps generated read issues so pathological YAML cannot grow the snapshot without bound.

## Integration

`Info` gains a `Netplan Netplan` field and `Collect` invokes the new collector. `restoreEndpoint` requires a non-nil `Netplan.Devices` slice and validates the netplan status alongside existing read states. Snapshots missing this field are treated as legacy and are not restored.

Replay fixtures create `/etc/netplan` data and register the exact `netplan get --root-dir` invocation. Configuration documentation describes the field and its read-only validation behavior.

## Tests

Table-driven tests cover file selection, size limits, filename and key-level merging, duplicate keys, YAML 1.1 boolean words, aliases including aliases across `network` blocks, merge-key rejection, malformed and unknown structures, bounded issue counts, command return-code and stderr interpretation, status values, device sorting, JSON omission of `reason`, collection integration, and restore gating.
