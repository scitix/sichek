# 可选的节点故障证据采集

用于复盘 GPU 占用未释放、任务阻塞、RDMA 内存注册失败和同期内核异常。复用现有 NVML 计算进程列表、内核消息读取器和指标出口。默认关闭，不新增健康判据，不主动执行诊断命令。

## 试点开关

仅在有权采集这些元数据的主机上，将 `SICHEK_RUNTIME_EVIDENCE=1` 配给实际运行采集的 **SiCheck 守护进程**。确认进程使用主机 PID 命名空间、可读的主机 /proc，且已启用 NVIDIA metrics 和 dmesg。在使用主机 systemd 服务与 19092 代理容器的部署中，服务环境可通过独立 drop-in 配置。

```ini
[Service]
Environment=SICHEK_RUNTIME_EVIDENCE=1
```

该文件仅给出配置示例。按已有灰度流程使试点服务读到新环境，检查实际抓取的指标。仅设置代理容器环境不会改变守护进程。容器直接运行 daemon 时将变量配置到 daemon 容器。关闭时移除该变量并按相同流程重启试点服务，不更改原有抓取和告警配置。

## 指标语义

| 指标 | 含义 |
|---|---|
| sichek_nvidia_process_inventory_seconds | GPU 采集周期开始的 Unix 秒数。跨多次抓取可能重复。 |
| sichek_nvidia_process_inventory_count | NVML 返回的计算进程条目数。NVML 读取失败时不报，不能当成 0。 |
| sichek_nvidia_process_inventory_complete | 1 表示该帧枚举和线程状态读取完整，0 表示失败、权限不足、条目冲突或超出预算。归属、等待符号和进程显存各自可能缺失。 |
| sichek_nvidia_process_seen_seconds | 此计算进程的采样周期时间，使用 GPU UUID、PID 和进程启动时钟滴答区分。可选 Pod UID 和容器标识前 12 位。 |
| sichek_nvidia_process_used_bytes | 进程在该卡的显存字节数。无法获取时不报。 |
| sichek_nvidia_process_d_threads | 进程内处于不可中断睡眠的线程数。无法完整枚举时不报。 |
| sichek_nvidia_blocked_seen_seconds | D 状态线程的采样周期时间。包含 PID、TID 与各自启动标识和可读的等待符号。 |
| sichek_runtime_kernel_reader_active | 内核消息读取器成功定位到实时尾部后为 1，读取循环退出后为 0。未启动、未定位到尾部或未启用时可能无样本。 |
| sichek_runtime_kernel_event_seconds | 读取时间的 Unix 秒数。仅保留事件类型、设备与可提取的 PID 或 TID，匹配的原文不加入新指标。 |

内核事件白名单包含 mkey_timeout、mkey_failed、mlx5_command_timeout、hung_task、gpu_xid、oom_kill、pcie_uncorrected 和 block_io_error。保留最近 32 组类型、设备及进程标识组合。相同组合覆盖更新，抓取间可能合并或淘汰，不能据此统计完整事件总数或证明没有错误。重放旧日志时不生成新信号。

## 数据质量与范围

- 单卡至多 16 个计算进程。每个进程最多展示 4 个等待点，全节点单轮最多检查 4096 条线程记录，软时间预算 150 毫秒，不能中断正在进行的系统读取。不同周期不要将同 PID 直接当成同进程，重启前后应分开。
- 不扫描主机所有进程，不采集进程命令行、环境变量、文件描述符、内核栈或原始 cgroup 路径。新指标包含进程和 Pod 元数据，应核对监控访问范围、保留时长、标签基数和开启前后采集耗时。普通节点快照不序列化新增进程列表。
- 只有 NVML 可列出且 /proc 仍在的计算进程才可能观察到。进程消失、PID 命名空间不符、权限不足及采集器自身阻塞会造成缺测。等待符号仅提供方向，不能独立判定互斥锁死锁、具体驱动版本缺陷或硬件故障。
- 使用受控测试进程核对进程出现和退出前后的指标，检查旧 PID 不会跨帧保留。核实采集时间、内核读取器状态和真实监控标签。使用本地合成消息验证失败分支即可，不要在业务节点主动制造驱动超时。
