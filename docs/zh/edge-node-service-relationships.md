# XConnect 边缘节点服务关系与运维参考

本文供运维人员和自动化代理理解边缘节点的进程、调用链、配置归属与核验方式。通用架构适用于启用相应组件的节点；节点状态是指定时间的观测快照，执行变更前应重新查询。服务存活只证明进程状态，不能代替客户端连通性或计费数据验收。

## 一张图理解调用关系

```mermaid
flowchart LR
  Client[客户端] --> Ingress[代理引擎 HAProxy 或 Fluxgate]
  Ingress -->|代理路由 XHTTP| Proxy[xconnect-proxy-xray.service]
  Ingress -->|Gateway 路由 启用时| Gateway[xconnect-gateway.service]
  Control[Accounts 控制面] -->|授权用户与节点配置| Agent[xconnect-edge-agent.service]
  Agent -->|同步代理用户和配置| Proxy
  Agent -.->|启用时 同步 Gateway 配置和状态| Gateway
  Proxy -->|内嵌指标与流量快照 按配置| Vector[vector.service]
  Metrics[xconnect-host-metrics.service] -->|主机与进程指标 按配置| Vector
  Vector -->|日志 指标及计费快照 按配置| Sinks[观测与计费接收端]
  Pull[ansible-pull.timer] -.->|周期执行 Playbooks| Ingress
  Pull -.-> Agent
  Pull -.-> Proxy
  Pull -.-> Metrics
  Pull -.-> Vector
  Pull -.->|Gateway 启用且身份校验通过时| Gateway
```

箭头标示配置或数据流，不表示 systemd 的 `Requires=` 关系。Agent 获取控制面授权后同步 Xray，代理数据面承载客户端流量；Gateway 是独立的可选数据面。Vector 的采集源和发送目标以该节点实际配置为准。

## 服务职责

| 服务 | 职责 | 关键关系 |
| --- | --- | --- |
| HAProxy 或 Fluxgate | 对外接入、TLS 和路由 | 每台节点选择一个启用的入口引擎。代理路径转给本地 Xray，Gateway 路径在启用时转给 Gateway。HAProxy 可以配置本地及远端后端并通过管理 socket 调整运行时权重。 |
| `xconnect-proxy-xray.service` | 统一 Xray 代理运行时，包含 XHTTP、TCP 与内嵌指标/快照能力 | 消费 Agent 同步的代理配置；统一服务使用一个进程，XHTTP 和 TCP 仍是两个传输能力。 |
| `xconnect-edge-agent.service` | 与 Accounts 控制面交互，报告节点状态并同步代理配置 | Agent ID 对应节点身份。Gateway profile 启用时还管理 Gateway 的配置或状态。 |
| `xconnect-gateway.service` | 可选 Gateway 数据面 | 本次节点使用的实际单元是 `xconnect-gateway-xray.service`，`xconnect-gateway.service` 可作为其 systemd 别名；另有 `xconnect-gateway-sync.timer` 周期同步。别名是否存在应现场检查。 |
| `xconnect-host-metrics.service` | 单进程采集主机和进程指标 | 向本机提供指标，Vector 按配置抓取。 |
| `vector.service` | 日志、指标和快照采集及转发 | 消费本机代理与主机指标；具体来源、认证和发送目标由实际 Vector 配置决定。 |
| `ansible-pull.timer` | 调度节点本地的周期收敛 | `ansible-pull.service` 取 Playbooks 和 GitOps 声明，执行统一入口。它不是业务流量的转发路径。 |

## 日本节点观测快照

以下数据来自 **2026-12-09 约 12:49，中国标准时间**的本次排查。IP、DNS、服务和权重均可能改变，以下不是实时状态或授权配置源。

| 节点 | 地址 | 入口引擎 | 统一代理、Edge Agent、Vector、主机指标 | Gateway |
| --- | --- | --- | --- | --- |
| jp01 `jp-xconnect-01.svc.plus` | `43.207.89.150` | HAProxy active | 均 active | 用户要求下线错误的 Gateway 实例。同步 timer 和数据面被 masked，专用 `xconzero0` 已移除。 |
| jp02 `jp-xconnect-02.svc.plus` | `3.113.5.51` | Fluxgate active | 均 active | 数据面和同步 timer active；当时状态文件的 Gateway ID 为 `jp-xconnect-gateway-01`，Agent profile 的 ID 为 `jp-xconnect-gateway-02`，存在错配。 |

jp01 的 HAProxy `be_xray_xhttp` 当时包含本地 Xray 和 jp02 两个后端，运行时权重均为 100；jp02 后端健康检查为 UP，本地后端显示 `no check`。权重是调度参数，不等同于实际字节流量各占 50%。运行时 socket 调权和持久配置要分别核验，reload 可能恢复配置文件中的权重。

Gateway 的身份、网络和凭据属于控制面及节点状态的一致性问题。jp01 保留了已下线实例的状态材料，不能据此认为 jp02 的错配已修复，也不应复制或删除凭据来猜测修复。`/root/init.sh` 的部署命令曾包含 `--with-xconnect-gateway`，重新执行前须核对当前期望状态及 masked 单元。

## 定时收敛的实际范围

Playbooks 的 `pull_convergence.yml` 依次拉取 GitOps 声明、收敛 Flux 控制器限制，并在观测收敛之前恢复已启用的代理 Xray、Edge Agent 和唯一入口引擎。观测入口负责主机指标、Vector 及相关采集配置；随后再次检查边缘服务并在 Gateway 启用时校验 Gateway state 与 Agent profile 身份。

- 服务恢复只启动已经启用的单元。入口引擎选择不唯一、必需单元未启用或 Gateway 状态不一致时，会报告失败。
- masked 或 disabled 的 Gateway 不会因为恢复步骤被启动。状态与 Agent ID 不一致时不会自动恢复 Gateway。jp02 在上述快照中的统一 pull 因该检查失败，但此前的代理及观测步骤已执行。
- Vector 以统一代理单元的实际状态判断代理采集，避免把 Gateway 的 Xray 进程误认成代理。
- 这些步骤尚未完整声明和重建每节点的代理引擎路由、HAProxy 后端权重、Gateway 身份及所有配置。要实现配置持续对齐，需要完整的权威节点声明、对应 Role 和独立的运行验收。

实现与变更记录见 [Playbooks 统一收敛入口](https://github.com/ai-workspace-infra/playbooks/blob/main/pull_convergence.yml)、[服务恢复 PR #1088](https://github.com/ai-workspace-infra/playbooks/pull/1088)、[Gateway 身份门禁 PR #1089](https://github.com/ai-workspace-infra/playbooks/pull/1089) 和 [代理优先收敛 PR #1090](https://github.com/ai-workspace-infra/playbooks/pull/1090)。

## 只读核验

在目标节点上以具备适当只读权限的审计身份执行。以下命令只用于检查，不输出 Gateway state、配置文件或日志中的凭据。

```sh
hostname -f
systemctl is-active haproxy fluxgate xconnect-proxy-xray xconnect-edge-agent vector xconnect-host-metrics
systemctl is-active xconnect-gateway-xray xconnect-gateway-sync.timer
systemctl is-enabled xconnect-gateway-xray xconnect-gateway-sync.timer ansible-pull.timer
systemctl status ansible-pull.service --no-pager
systemctl list-timers --all --no-pager
```

HAProxy 的管理 socket 是特权接口，应仅由授权的管理身份读取或调权。需要确认 Gateway 身份时，在受控环境中仅输出 `gateway_id` 和 `network_id`，与 Agent profile 和控制面登记核对，不输出完整 state；state 中可能含注册凭据和私钥。最后应分别验证客户端代理访问、启用的 Gateway 连接，以及观测和计费接收端的数据新鲜度。

## 权限与运行身份

系统管理、业务和审计身份应分离。2026-12-09 快照中两台统一代理 Xray 使用 `xray` 用户，Edge Agent、Vector 和主机指标服务的 systemd 用户为 root，jp02 Gateway 也以 root 运行。这是现场状态，不代表三权分立或 rootless 验收通过。业务用户权限、审计用户的允许与拒绝能力应分别实测，并按服务渐进收敛。
