# Configuration System Overview

This document describes the configuration system used in this project, which is designed to support modular health checking, extensibility across hardware components, and environment-aware fallback mechanisms.

---

## Configuration Types

There are **three types** of configuration files in this system:

| Type            | Purpose                                                      | Maintained By    |
| --------------- | ------------------------------------------------------------ | ---------------- |
| **User Config** | Controls runtime behavior (intervals, metrics, toggles)      | End users        |
| **Spec Config** | Describes hardware-specific characteristics (e.g., HCA, GPU) | End users & Developers |
| **Event Rules** | Defines rules for abnormal event detection (logs & metrics)  | End users & Developers |

---

## 1. User Configuration

Defines runtime control for each component or module.

### Example (`user_config.yaml`)

```yaml
cpu:
  query_interval: 10s
  cache_size: 1024
  enable_metrics: true
```


### Load Priority

1. user-specified file
2. Production default: `/var/sicheck/config/default_user_config.yaml`
3. Dev default: 
  - for production env: `/var/sichek/config/xx-component/default_user_config.yaml`
  - for development env: based on `runtime.Caller` → `path-to-sichek/component/config/default_user_config.yaml`

### Example Loader

```go
err := LoadUserConfig(configFilePath, &cfg)
```

---

## 2. Spec Configuration

Spec files define expected hardware layouts and characteristics. Each component (e.g., HCA, GPU) has a dedicated Spec module that:

- Loads hardware specifications (spec) from:

  - User-provided YAML files (`tryLoadFromFile(file string) error`)

  - Production default locations (`tryLoadFromDefault() error`)

  - Developer config directories (`tryLoadFromDevConfig() error`)
    - for production env: `/var/sichek/config/xx-component/*_spec.yaml`
    - for development env: based on `runtime.Caller` → `path-to-sichek/component/config/*_spec.yaml`

  - Remote URL fallback (e.g., when spec for a specific board ID is missing, load from SICHEK_SPEC_URL)

- Filters the loaded specs to include only those applicable to the local host hardware


### Spec Loading Framework

Each component defines a `Spec` module responsible for loading and filtering relevant spec entries based on the **local host hardware**.

#### Spec Load Flow (Fallback Strategy)
The spec loading process follows a multi-stage fallback strategy:

1. **User-provided YAML file**: If a spec file path is explicitly provided, attempt to parse and load it.

2. **Production default spec**: If no file is provided or the previous step fails, load from a default production path (e.g., `/var/sichek/config/default_spec.yaml`).

3. **Developer config directory**: 
  - If running in a production environment, scan a predefined config directory for `_spec.yaml` files(e.g., `/var/sichek/config/xx-component/*_spec.yaml`).
  - If running in a development environment, scan a predefined config directory for `_spec.yaml` files(e.g., `path-to-sichek/component/xx=component/config/*_spec.yaml`).

4. **Remote URL fallback for missing hardware specs**: If the local hardware (e.g., a specific HCA board ID) is not found in the current spec set, attempt to load it from a remote URL (specified by SICHEK_SPEC_URL environment variable) by fetching a YAML file for that specific ID.

#### Local Filtering

After loading the complete set of available specs, the system calls `FilterSpecForLocalHost`(...) to:

- Detect locally installed hardware (e.g., via /sys/class/infiniband/*/board_id)

- Retain only the relevant specs based on the hardware's unique identifiers (e.g., board IDs)

- Attempt to auto-fill missing entries from remote URL (specified by SICHEK_SPEC_URL)

This ensures that each node only loads specs that are directly applicable to its own devices.


---

## 3. Event Rules Configuration

This config defines how to detect abnormal events using either:

* **Log matching**
* **Metric combinations**
* (Future: state transitions, tracing anomalies)

We call these **event rules** (instead of just log rules) for generality.

### Example (`event_rules.yaml`)

```yaml
cpu:  
  event_checkers:
    kernel_panic:
      name: "kernel_panic"
      description: "kernel panic are alerted"
      log_file: "/var/log/syslog"
      regexp: "kernel panic"
      level: critical
      suggestion: "restart node"
    cpu_overheating:
      name: "cpu_overheating"
      description: "CPU Core temperature is above threshold, cpu clock is throttled"
      log_file: "/var/log/syslog"
      regexp: "temperature above threshold"
      level: warning
      suggestion: ""
    cpu_lockup:
      name: "cpu_lockup"
      description: "CPU lockup occurs indicating the CPU cannot execute scheduled tasks due to software or hardware issues"
      log_file: "/var/log/syslog"
      regexp: "(soft lockup)|(hard LOCKUP)"
      level: warning
      suggestion: ""
```

### Load Priority

1. Production default: `/var/sicheck/config/<component>/default_event_rules.yaml`
2. Dev fallback: based on `runtime.Caller` → `<repo>/<component>/config/default_event_rules.yaml`

### Example Loader

```go
err := LoadDefaultEventRules(&rules, "cpu")
```

---

## Directory Structure
### For production environment
```
/var/sichek/
├── config/
│   └── default_user_config.yaml        # global default user config
│   └── default_spec.yaml               # global default specification
│   ├── nvidia/
│   │   ├── *_spec.yaml                  # GPU hardware spec
│   └── hca/
│   |   ├── *_spec.yaml                  # HCA hardware spec
│   └── hang/
│       └── event_rules.yaml             # Event rules for GPU hang detection
```

### For development environment
```
project-root/
├── config/
│   └── user_config.yaml                     # Runtime control (global)
├── components/
│   ├── nvidia/
│   │   └── config/
│   │       ├── *_spec.yaml                  # GPU hardware spec
│   └── hca/
│   |   └── config/
│   |       ├── *_spec.yaml                  # HCA hardware spec
│   └── hang/
│       └── config/
│           └── event_rules.yaml             # Event rules for GPU hang detection
```

---

## 端侧配置小时快照

开启 `snapshot.enable` 后，daemon 首次启动时采集节点端侧配置，此后每小时采集一次。默认文件为 `/var/sichek/data/snapshot.json`，可用 `snapshot.path` 修改。每台节点保留一份最新快照。若已开启 reporter，中心端也按节点覆盖。观察时间请读 `components.endpoint_config.collected_at`（UTC），其他组件写盘或 reporter 重传都不会刷新这个时间。

同一台节点、同一次系统启动内重启 daemon 时会恢复上次样本，满一小时立即刷新。旧格式快照或首次采集完成前可能没有该字段。关停时放弃未完成的采集。

```bash
jq '.components.endpoint_config | {collected_at, devices: [.rdma_devices[]?.rdma_dev]}' /var/sichek/data/snapshot.json
```

`rdma_devices[].ports[]` 按实际 RDMA 端口号记录 netdev、MTU、GID 和物理以太网口的 QoS、CC、AR。例如，CX8 的物理平面可以报告 `gid_table.status == "ok"`、`slots == 0`，有地址的 VF 通过自己的 GID 表和 `parent_bdf` 关联到 PF。BF3 单口设备的网口 MTU 与 RDMA active MTU 也分开记录。

`netplan` 记录宿主机 `/etc/netplan/*.yaml` 中 `network.ethernets` 设备的 `ignore_carrier` 生效值。缺少该键时为 `false`，设备按名称排序，设备重复定义时保留最后定义它的文件。采集器把选中的文件放入临时根目录后运行只读的 `netplan get --root-dir` 做整份配置校验，不会运行 `netplan generate` 或 `netplan apply`。`status` 为 `ok` 表示配置被节点上的 netplan 接受，`partial` 表示配置被拒但仍解析到设备，`unavailable` 表示目录、文件或 netplan 命令不可用。

字段组状态 `ok` 表示读取成功，`partial` 表示部分字段可用，`unsupported` 表示设备明确报告不支持，`unavailable` 表示本轮未取得数据。采集结果只写入快照，无需配置 checker 或告警阈值。
