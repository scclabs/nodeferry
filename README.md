# nodeferry

在**相互独立**（各自独立 CA 与 Pod CIDR）的 Kubernetes 集群之间摆渡同一批物理 GPU 计算节点：
只替换节点上的集群身份，**不重装** kubelet / containerd / CNI，也不重建镜像缓存，实测一台 **30–40 秒**。

重装一台机器要几十分钟并丢失本地镜像；而节点上的"集群身份"只有几处（`kubelet.conf`、
`ssl/ca.crt`、kubelet 客户端证书、nginx-proxy 的 upstream），按正确顺序换掉再 `kubeadm join`
即可。身份清单、判据与设计依据见 [docs/design.md](docs/design.md)。

## 它做了什么

| 命令 | 作用 |
| --- | --- |
| `audit` | 只读巡检：注册表漂移、CA 轮换、证书到期、代理指错集群、节点双归属、控制面凭据残留、磁盘堆积 |
| `move` | 把节点搬到指定集群（源集群自动判定；7 步状态机，可续跑） |
| `registry list\|validate` | 查看 / 校验集群注册表（集群身份的唯一来源） |
| `ssh scan` | 记录主机密钥（严格校验模型下的首次信任），`--clusters` 可一次覆盖全集群 |

## 安装

```bash
make build          # 本机 → bin/nodeferry
make build-linux    # 交叉编译 linux/amd64 与 arm64（部署到控制面）
make install        # 安装到 /usr/local/bin
```

也可以直接取现成的二进制：在 [Releases](../../releases) 里下载 `nodeferry-linux-amd64` 与
`nodeferry-linux-amd64.sha256`，`sha256sum -c nodeferry-linux-amd64.sha256` 校验后再用。

工具链版本以 `go.mod` 为准（当前 `go1.27.3`）。若在受限环境（无法写全局 GOPATH），
先 `source ./.goenv` 把缓存放到项目内。

## 快速开始

```bash
cp examples/nodeferry.yaml nodeferry.yaml     # 按实际环境修改集群与路径
$EDITOR nodeferry.yaml

nodeferry registry validate                    # 配置与注册表校验
nodeferry ssh scan --clusters --yes            # 信任全部控制面与计算节点（首次）
nodeferry ssh check 192.168.3.21 192.168.3.54  # 验证严格主机密钥 + 认证
nodeferry ssh scan <host> --yes --replace      # 主机重装、密钥变更后更新
nodeferry audit                                # 只读巡检（存在 FAIL 时退出码 1）

nodeferry move --node 192.168.3.54 --to maas --plan                  # 零副作用预检（源集群自动判定）
nodeferry move --node 192.168.3.54 --from mlops --to maas --plan     # 显式锁定源集群（可选断言）
nodeferry move --node 192.168.3.54 --from mlops --to maas            # 真实执行
nodeferry move status --node 192.168.3.54      # 只读现状：属于谁 / 落地是否完好 / 从哪来
nodeferry move --node 192.168.3.54 --to maas   # 中断后：重跑同一条命令就是续跑（幂等）
nodeferry move --node 192.168.3.54 --to mlops              # 撤销：反向再搬一次
```

## 只有一条编排命令：`move`

用户只需说清“把哪台机器搬到哪个集群”，**不需要先判断它算平移还是接入**。
节点当前是什么状态由工具自动判定（读节点上的 CA 指纹、`kubelet.conf` 是否存在，与注册表比对），
三种结果对应三条路径、同一个命令：

| 判定结果 | 路径 | 步骤 |
| --- | --- | --- |
| 已是目标集群的成员 | **只做验收** | `verify`（纯只读：重跑一遍就是一次体检） |
| 节点属于某套已注册集群 | **有源** | `preflight → target-prep → source-cleanup → detach → render-proxy → join → verify` |
| 节点不属于任何集群 | **无源** | `preflight → target-prep → node-reset(需要时才动作) → render-proxy → join → verify` |

- 三条路径共用同一套 token 准备、代理渲染、`kubeadm join` 与验收实现；
- 节点上存在“不属于目标集群”的**完整**旧身份时默认**拒绝**（那正是会串集群的情形），确认要复用加 `--reset`；
  只有 CA 而没有 `kubelet.conf` 的半成品（上一次 join 没做完）会被自动清理后重做，不需要额外参数；
- `--from` 是**可选断言**：写了就要求与判定结果一致，不一致直接拒绝（防复制粘贴时敲错源集群）。

无源路径覆盖的场景：新节点上线或重装后接入（不跑 ansible、不用 kubespray 的 scale.yml）；
节点被别人从源集群摘了、或源集群已下线/不可达；`move` 中途失败后节点已 detach 成孤儿。
**撤销一次搬迁就是反向再搬一次**（不需要先判断自己卡在哪一步）：节点上还有旧身份就正常
摘除后接入，已 detach 成孤儿就走无源路径——两种都能回到原集群。

**前提条件**：`move` 要求**两个集群的控制面都健康**（源侧与目标侧各查一次 CA 指纹与
apiserver `/readyz`），目标侧有问题就直接拒绝执行——先修集群，不要抱"反正能在节点上回滚"的
侥幸去动一台机器。因此节点上**不留任何副本**：摘除就是删除旧身份文件（没有快照、没有归档，
也不需要 `snapshotDir` 之类的配置）。A→B 与 B→A 是同一种操作——撤销就是把命令反向再跑一次。
裸机（只有 OS + IP）的先决准备见
`docs/runbook.md` §3.6。
## 平移的 7 个步骤（有源路径）

![工作原理：身份平移的 7 个步骤](docs/how-it-works.svg)

`preflight → target-prep → source-cleanup → detach → render-proxy → join → verify`

**顺序即安全**：token 与按需推送的配置等"稍后必需的东西"全部在破坏性动作之前准备好，
因此中途失败不会把节点留在"既回不去也进不来"的状态。

**无状态、幂等**：工具不写任何台账，`resume` 这类"读状态接着跑"的机制因此也不存在——
判定每次都按节点现状重新选路，已经做完的步骤不会被重复破坏。中断在任何一步，
**重跑同一条命令就是续跑**；要撤销就反向再搬一次。每一步都是 **Pre（门禁）→ Do（动作）→ Ver（验收）**，
任一步不过就停下并打印可以直接照抄的下一步命令。

保留的观察入口只有两个，都不写状态：`move status --node <ip>` 报告**一台**节点的现状，
`audit` 做**整个注册表**的规则化巡检。

## 配置

优先级：**命令行参数 > `NODEFERRY_*` 环境变量 > 配置文件 > 内置默认值**。
配置文件搜索顺序：`--config` > `$NODEFERRY_CONFIG` > `./nodeferry.yaml` > `/etc/nodeferry/config.yaml`。

完整示例见 [`examples/nodeferry.yaml`](examples/nodeferry.yaml)。集群注册表是所有集群身份的唯一来源，
禁止在代码或脚本里硬编码集群名与 IP：

```yaml
clusters:
  - name: maas
    apiServer: 192.168.3.21                      # 主控制面：取 CA、签发 token 都走它
    controlPlanes: [192.168.3.21, 192.168.3.22, 192.168.3.23]   # 节点 nginx-proxy 的 upstream
    caFingerprint: cfb35f3c…36675                # 公钥 DER 的 sha256（64 位小写十六进制）
```

常用环境变量：`NODEFERRY_CONFIG`、`NODEFERRY_SSH_USER`、`NODEFERRY_SSH_IDENTITY`、
`NODEFERRY_SSH_KNOWN_HOSTS`、`NODEFERRY_SSH_CONCURRENCY`、`NODEFERRY_LOG_LEVEL`、`NODEFERRY_TOOLS_DIR`。

## 安全模型

- **严格主机密钥校验默认开启**：未知主机直接拒绝连接，并提示 `nodeferry ssh scan`；
  只有显式 `--insecure-host-key` 才关闭，且会打印显著警告。
- **token 不进命令行、不进日志**：以 0600 写在控制面，临时下发到节点 0600，`join` 步骤后立即删除；
  任何状态都不落盘，日志里只出现 CA hash。
- **CA 必须对得上**：每次动作前用注册表里的 CA 指纹核对"我连的是不是目标集群"，
  并校验 `kubeadm` 给出的 `--discovery-token-ca-cert-hash` 属于目标集群 CA。
- **取不到值 = 失败**：所有比较都要求两侧非空且格式合法，杜绝"空值比较通过"的假绿灯。

## 退出码

| 码 | 含义 |
| --- | --- |
| 0 | 成功 |
| 1 | 业务失败：巡检有 FAIL、门禁未通过、`move` 任一步失败、`move status` 发现异常 |
| 2 | 用法错误：参数/标志写错、配置文件非法 |

日志走 stderr，报告走 stdout：`audit --format json --quiet` 可以直接喂给告警系统。

## 开发

```bash
make ci        # 格式检查 + go vet + go test -race + 构建（与 CI 完全一致）
make help      # 查看全部目标
```

版本号唯一事实源是仓库根的 `VERSION` 文件（格式固定 `x.y.z`，`v` 前缀只属于 git tag），
`make build` 校验格式后注入二进制。发版：开新周期先把 `VERSION` 提到要发的号 → 把 CHANGELOG 的
`[Unreleased]` 改成 `[x.y.z] - 日期` 并新开一个空的 `[Unreleased]`，提交 → `make tag` →
`git push origin v<x.y.z>`；推送标签后 `release` 工作流会校验"标签 == `VERSION`"、构建
linux/amd64（附 sha256）并自动创建 Release。规则与不变量见 [CHANGELOG.md](CHANGELOG.md)。

分层、目录结构与后续阶段计划见 [docs/design.md](docs/design.md)。使用前提与判据命令见
[docs/requirements.md](docs/requirements.md)；支持的集群形态与组件版本见 [docs/compatibility.md](docs/compatibility.md)。

## 真机验证

在 maas / mlops 两套真实集群上做过：只读巡检对拍、跨集群平移往返、二进制就地部署、接入预检。
数字与结论见 [`docs/verification.md`](docs/verification.md)。

## 许可证

[Apache-2.0](LICENSE)
