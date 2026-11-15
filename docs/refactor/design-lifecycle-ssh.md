# 设计稿：SSH 化的安装与生命周期管理

> **用途**：把执行机与节点两侧的安装、升级、卸载、体检、服务与日志都收进 `nodeferry` 一个二进制，
> 由执行机上的子命令远程完成；用户只提供 **kubeconfig** 与**节点清单**。
>
> **状态**：设计稿（已对齐，待实现）。范围与顺序见 §10。
>
> **边界**：本设计与[去 SSH 方案](no-ssh-agent-gpu-batch.md)同向——**业务面只走 agent 的动作通道**，
> 该方案里保留的那条 SSH（执行机 → 节点）正是本设计的**生命周期管理**通道。
> 契约：[动作白名单与参数/结果](contract-actions.md)、[身份与协议](contract-identity-protocol.md)、
> [命令行与退出码](contract-cli-errors.md)、[本机提交面](contract-submit.md)、[报告](contract-report.md)。

## 1 最终形态

`nodeferry` 一个二进制同时管执行机与节点两侧：安装、升级、卸载、体检、服务与日志，全部由执行机上的
子命令远程完成；节点侧不需要任何手工步骤，也不手写配置。用户只提供两样输入——**kubeconfig** 与
**节点清单**。

三组命令：`hub …` 把执行机装好起好，`agent …` 管节点的装/升/卸/体检，`service …` 管服务与日志。

## 2 两条通道

| 通道 | 管什么 |
|---|---|
| **业务面**（agent 的 mTLS 动作通道） | 集群里的活：迁移、facts、就绪核对、批次 |
| **生命周期管理**（SSH，沿用运维现有 key） | nodeferry 自己：传/换二进制、装启停服务、看日志、驱动入网与撤离 |

**业务面只走 agent 的动作通道，与 SSH 无关。**

## 3 命令面（全在执行机执行）

```sh
./nodeferry hub init --kubeconfig maas.yaml --kubeconfig mlops.yaml   # 执行机：装好并起服务
nodeferry agent install --node cn-192-168-3-50                         # 节点：推送+入网+装服务+自检
nodeferry agent install --from-file gpu-nodes.txt                      # 一批
nodeferry nodes --discover --in maas > gpu-nodes.txt                   # 生成候选清单
nodeferry agent doctor    --node cn-192-168-3-50
nodeferry agent upgrade   --in maas
nodeferry agent uninstall --node cn-192-168-3-50
nodeferry service status|restart|logs --in maas
```

公共参数：`--dry-run`、`--report`、`--ssh-user`（默认 root）、`--ssh-port`（默认 22）。
串行逐台，一台失败不停，末尾汇总。

## 4 用户视角（你的场景）

```sh
tar xf nodeferry_0.8.0_linux_amd64.tar.gz && cd nodeferry
./nodeferry hub init --kubeconfig maas.yaml --kubeconfig mlops.yaml
nodeferry agent install --from-file gpu-nodes.txt      # maas 10 台 + mlops 1 台
```

## 5 输入

- **kubeconfig**（可多份）：自动得到集群名与控制面地址。
- **节点清单**：两个入口、同一格式（`nodes --plain` 输出，一行一台、可 `#` 注释）——人工文件，或
  `nodes --discover` 生成的候选。**候选 ≠ 名单**：常驻不参与迁移的节点不进预登记名单，装了 agent
  照旧在 `status` 里可见，只是永不进 `nodes --movable`。

## 6 机制（最小实现）

- **推送**：`scp` 执行机上正在运行的那一份二进制，节点校验 sha256 后安装；两侧因此同源同版本。
- **落地**：SSH 只做"传文件 + 起一条命令"，写入统一由刚推过去的二进制在**节点本机**完成
  （`agent.yaml`、单元、起服务、自检）。
- **入网**：执行机登记该节点并生成一次性入网码，经 SSH 交给节点；节点走现有 enrol 流程（CSR → hub 签发）。
- **`agent doctor`**：只读体检——目录规范与权限、关键文件（0600）、配置校验、接入自检
  （`agent run --once`）、单元与服务状态，FAIL 退 1。装完自动跑一次作验收，也是排障第一站。
- **服务与日志**：单元由二进制成文并安装；启停查与日志从执行机发起。
- **幂等**：内容一致时明确写"已是最新（未改动）"。
- **卸载**：停服务、删单元、清 `~/.nodeferry`、撤销登记（`--keep-registry` 可留）。

## 7 安全与留痕

只执行白名单动作（装/升/卸/服务/入网），不接受任意远程命令；沿用运维 key，不新建信任体系；
每次操作留"谁、何时、对哪台、做了什么、结果"，进 `--report`。

## 8 复用

CA 与证书、enrol 流程、业务面动作通道与批次护栏、`nodes` 的名单判据、release 的 sha256；
带外收尾仍走已有的 `agent recover`（hub 不可达时在节点本地执行）。

## 9 退出码

沿用 0/1/2/4：任一台失败 → 1（明细在 report）；清单格式错、集群名不存在 → 2；hub 不可达 → 4。

## 10 实现顺序（一期）

1. `hub init`（CA、配置、单元、起服务、登记集群）
2. `agent install`（`--dry-run`、幂等、末尾 doctor）
3. `agent doctor`、`service status|restart|logs`
4. `agent upgrade`、`agent uninstall`
5. `nodes --discover` + `--from-file`
6. 清理 `deploy/` 下的脚本与模板，更新 README 与契约
