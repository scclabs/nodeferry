# 设计稿：SSH 化的安装与生命周期管理

> **用途**：把执行机与节点两侧的安装、升级、卸载、体检、服务与日志都收进 `nodeferry` 一个二进制，
> 由执行机上的子命令远程完成；用户只提供 **kubeconfig** 与**节点清单**。
>
> **状态**：设计稿（已对齐；**P0 已收口，P1（`hub init`）、P2（`agent install`）、P3（`agent doctor` / `service`）、P4（`agent upgrade` / `agent uninstall`）、P5（`nodes --discover`）与 P6（清理 `deploy/`）已落地**，规格见本文，顺序与出口条件见[开发计划](dev-plan-by-boundary.md) §12）。
>
> **边界**：本设计与[去 SSH 方案](no-ssh-agent-gpu-batch.md)同向——**业务面只走 agent 的动作通道**；
> **SSH 是重新引入的、且只用于生命周期**：方案 §6 只在 **S1 阶段**保留过"执行机 → 节点"那一条，S3/U5 已把它
> 删除（`internal/sshx` 已删、全仓无 `crypto/ssh`）。本设计按[开发计划](dev-plan-by-boundary.md) §12 把它作为
> 独立的**生命周期管理通道**重新引入——只传二进制、只起服务、只看日志，不承载任何搬运动作。
> 契约：[动作白名单与参数/结果](../../contracts/contract-actions.md)、[身份与协议](../../contracts/contract-identity-protocol.md)、
> [命令行与退出码](../../contracts/contract-cli-errors.md)、[本机提交面](../../contracts/contract-submit.md)、[报告](../../contracts/contract-report.md)。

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
./nodeferry hub init --kubeconfig maas.yaml --kubeconfig mlops.yaml --listen 10.0.0.12  # 执行机：装好并起服务
nodeferry agent install --node cn-192-168-3-50                         # 节点：推送+入网+装服务+自检
nodeferry agent install --from-file gpu-nodes.txt                      # 一批
nodeferry nodes --discover --in maas --plain > gpu-nodes.txt           # 生成候选清单（只列没接入的）
nodeferry agent doctor    --node cn-192-168-3-50
nodeferry agent upgrade   --in maas
nodeferry agent uninstall --node cn-192-168-3-50
nodeferry service status|restart|logs --in maas
```

公共参数：`--dry-run`、`--report`、`--ssh-user`（默认 root）、`--ssh-port`（默认交给 `ssh` 自己决定，
即 22 或 `~/.ssh/config` 里的值）、`--ssh-key`（默认交给 `~/.ssh/config` 与 agent）。串行逐台，
一台失败不停，末尾汇总：成功 / 失败 / 连不上各几台，以及“名单改没改、hub 重启没重启”。

`--dry-run` 属于**计划型**命令（`hub init`、`agent install`、`agent upgrade`、`agent uninstall`、`agent doctor`）；
`service` 是行动命令（它一次只做一件事，且 `status` 本身就是只读的），没有 `--dry-run`。
`--from-file <清单>` 是批量目标的另一种给法，装机类命令（`agent install|doctor|upgrade|uninstall`）
都接受它；`service` 用 `--node` / `--in` 选机器，不接受清单文件——它是一次性的养护动作，不是批量部署。
给目标的三条路——`--node <地址|名字>`（可重复）、`--from-file <清单>`、`--in <集群>`——**不合并、不猜**：
同时给两个就报用法错（退出码 2），悄悄取并集会让"我只升级了 maas"变成"另外几台也被升了"。
谁有 `--in` 由契约定：`agent upgrade` 与 `service` 有（一个是整群换版本、一个是整群看状态）；
`agent install` / `agent doctor` / `agent uninstall` 只按 `--node` / `--from-file` 逐台点名——
批量装机由 `nodes --discover --plain` 生成清单喂 `--from-file`，而"整群卸载"不给 `--in` 是故意的：
一个集群名抹掉一批名单条目太容易手滑，逐台点名才对得起"退役是不可逆动作"。
`agent uninstall` 另有 `--keep-registry`（机器卸掉、名单先留着）。

`service` 管两种机器，`--node` 与 `--in` 二选一，选哪个决定走哪条传输：`--node <地址>` 是**节点**上的 agent
服务（经 SSH 调节点本机的 `agent service --local`）；`--in <集群>` 是该集群的**全部节点**（名单来自 hub 的在线
视图，逐个经 SSH——hub 连不上退 4，契约 §2）；两个都不给是**本机 hub 服务**（不经 SSH，直接
`systemctl` / `journalctl`）。

`status` 与 `restart` 的判据不同，这是有意为之：`status` 在**报告现状**（单元没在跑也是成功回答，
原文照打），`restart` 在**改变现状**（`systemctl restart` 返回 0 不等于服务好了，必须轮询到 active，
否则算失败并把日志尾巴带上）。

## 4 用户视角（你的场景）

```sh
tar xf nodeferry_<版本>_linux_amd64.tar.gz && cd nodeferry
./nodeferry hub init --kubeconfig maas.yaml --kubeconfig mlops.yaml --listen 10.0.0.12
nodeferry agent install --from-file gpu-nodes.txt      # maas 10 台 + mlops 1 台
```

## 5 输入

- **kubeconfig**（可多份）：自动得到集群名与控制面地址。
- **节点清单**：两个入口、同一格式（`nodes --plain` 输出，一行一台、可 `#` 注释）——人工文件，或
  `nodes --discover` 生成的候选。**候选 ≠ 名单**：常驻不参与迁移的节点不进预登记名单，装了 agent
  照旧在 `status` 里可见，只是永不进 `nodes --movable`。

### 5.1 `listen.address` 从哪来（P0 拍板，2026-11 修订）

**由人给，不推导**（原决定是"由 `hub init` 推导、绝不让人手填"，已按下述理由改）：执行机通常有多张网卡，
"节点能连到哪一张"只有人知道，而推错一次的代价（证书 SAN 写错 → 所有 agent 握手失败）远高于多敲一个 IP；
`hub init` 又是低频命令。规则：

1. 首次初始化**必须**给 `--listen <IP>`：没给且配置里也没有 → 用法错误（退出码 2），并打印挑 IP 的办法
   （执行机上 `ip route get <控制面 IP>` 的 `src`）；
2. 必须是具体 IP 字面量，且不是 `0.0.0.0` / `::` / 回环（[命令行契约](../../contracts/contract-cli-errors.md) §4 的老规矩）——
   判据只有一份实现（`rolecfg.Listen.Validate`），`hub init` 与 `config check` 共用；
3. 重跑（= 执行机升级）不给 `--listen` 时**沿用配置里已有的值**；给一个与已有值**不同**的值则拒绝并给出
   "真要搬 hub 该怎么做"的步骤——地址已经签进证书 SAN，改配置不改证书等于让所有节点连不上；
4. 写进 `nodeferry.yaml` 的 `listen.address`，并把它**原样打出来**（含"值从哪来"：`--listen` 还是沿用配置）。
   `ca init` 的服务端证书 SAN 取的就是这个值（另加本机主机名一个 SAN，方便在本机上用名字排障），所以顺序只能是先定 IP、再签证书。
5. 复用既有四件套时额外核对"证书 SAN 是否覆盖本次地址"（`identity.VerifyServerCoversHost`）：覆盖不到就报错。
   "配置说新地址、证书还是老地址"必须是**当场可见的错误**，而不是几天后"节点都连不上"的谜题。
### 5.2 候选清单从哪来（P0 拍板）

`nodes --discover --in <集群>` 的候选来自**集群 API 的 `Node` 列表**，不是 hub 的在线视图——没装 agent 的机器
在 hub 眼里根本不存在。逐条与在线视图按 IP / node 名对齐后按 `--plain` 输出（对齐不上的正是"还没装 agent"的候选）。
本命令**只读**：不改名单、不装东西；候选是否进预登记名单由 `agent install` 决定。

P5 落地时定下的四条判据：

- **`--in` 是必需的**：候选来自某个集群的 API，没有集群就无从发现；集群名先在本机配置上校验
  （打错名字却"发现 0 台"是最难查的错）。
- **对齐先按 IP、再按 node 名**：IP 更可靠（改机器名不该被当成新机器），名字是 API 侧的稳定标识；
  两个都试过还匹配不上，才允许得出唯一那个结论——"这台还没装"。在线但归属**别的集群**的机器单独
  一类（`归属别的集群`），它既不是候选也不能去装：那多半是搬迁未完成，得先弄清。
- **`--plain` 只打候选（未接入）**：它的用途就是直接喂 `agent install --from-file`；把已接入的也打进去，
  会让每次装机都得先人工挑一遍——而这份清单的全部价值就是"不用挑"。stdout 是干净的清单，汇总走 stderr。
- **它需要 hub**（要对齐在线视图，否则分不清"接没接入"）：hub 连不上退 4，而不是"把所有机器都报成候选"
  ——那个猜测会让人去重装已经在跑的机器。

## 6 机制（最小实现）

- **推送**：`scp` 执行机上正在运行的那一份二进制到节点临时路径 → `chmod 0755` → 节点算
  `sha256sum` 与执行机比对，一致才执行；两侧因此同源同版本。
- **落地**：SSH 只做“传文件 + 起一条命令”，写入统一由刚推过去的二进制在**节点本机**完成
  （`agent.yaml`、单元、起服务、自检）——`agent install --local` 就是这条“节点本机”入口，
  由执行机经 SSH 调用，凭据从 stdin 进来。
- **入网**：执行机登记该节点并在需要时签发一次性入网凭据，**经 stdin** 交给节点（不放 /tmp：
  `scp` 落不出 0600，明文凭据落在共享 /tmp 里等于泄露）；节点走现有 enrol 流程（CSR → hub 签发）。
  凭据已存在则沿用，不重发。
- **验收**：装完跑一次 `agent run --once` 作接入自检，但**只在服务没在跑时**跑：服务已在跑时
  再起一次会与它抢同一条会话；那种情况下改用“重启 + 探针”确认。
- **`agent doctor`**：只读体检——机器身份、目录规范与权限（0700/0755）、关键文件（**私钥与一次性入网
  凭据 0600，证书 0644**：证书本来就要分发，锁它只会得到一条永远修不掉的 FAIL）、
  配置校验、单元与服务状态、接入自检（`agent run --once`），FAIL 退 1。它**不推任何东西**：
  “这台机器还没装”本身就是一条结论（而不是工具故障）。服务已在跑时接入自检记 **skip**——
  体检不该扰动被测对象，而“没查”与“查过没问题”必须分得开。
- **服务与日志**：单元由二进制成文并安装；启停查与日志从执行机发起。节点上的服务动作经 SSH 调
  **节点本机的同一份二进制**（`agent service --local`），远程仍然只跑 nodeferry 自己的子命令。
- **幂等**：内容一致时明确写"已是最新（未改动）"。
- **卸载**：停服务、删单元、清 `~/.nodeferry`、撤销登记并重启一次 hub（`--keep-registry` 可留名单）。
  删完要**复核**目录与单元真的不在了；已经干净的机器不装作做了事，也不算失败（幂等）。
  退役不是一条命令：先 `agent uninstall` 卸干净、再用 `move` 把机器挪走——两步各自可查、可重跑。

### 6.1 组合与幂等（P0 拍板）

- **`hub init` 是组合命令，不是第二条实现**：它按 `config init` → 定 `listen.address` → `ca init` → 写配置 →
  **装二进制**（本机这一份，旧版留 `.bak`）→ 成文并安装单元 → 起服务 → 自检 的顺序，调用**同一份**代码
  （`internal/setup` / `internal/identity` / `internal/payload` / `internal/systemd` 各一处）。
  `config init` 与 `ca init` 保留为低层命令（"配置还在、只是要重来一步"的现场用得上），二者的关系写进契约。
- **重跑 = 复用，不是重建**：`hub init` 重跑**永不重建 CA**（`internal/identity/ca.go` 的 `O_EXCL` 就是为这件事设的
  护栏：换 CA 会让所有已签发的 agent 证书立刻失效），只补齐缺的文书；内容一致时写"已是最新（未改动）"，
  单元一致时不重启服务。`--dry-run` 只打印将要发生的变化，不写任何文件。

### 6.2 登记名单怎么生效（P0 拍板）

- **hub 没有配置热重载**（`hub serve` 启动时读一次 `rolecfg.LoadHub`，全仓无 reload 路径）：写进
  `identity.enrolled` 的 `machine-id` 必须让 hub **重新读一次配置**才算数。
- 所以 `agent install` 的时序是**先弄清楚是谁、再登记、最后入网**，四轮：① 逐台推二进制、校验 sha256，
  并让节点报出自己的 `machine-id`（不知道是谁就无法登记，“先登记”在物理上做不到）；② 把这批
  `machine-id` **一次性**写进名单 → 重启一次 hub；③ 逐台取/签一次性凭据；④ 逐台把凭据经 stdin 交给
  节点本机完成安装与入网。**一批一次重启，不是一台一次**（restart 会断掉所有在连的 agent，
  它们按退避重连）。单台安装同理。
- 名单写进去了就不会回滚——它只表示“允许入网”，多一条不会触发任何动作，而回滚只会让下次重跑再写一遍。
  重启失败分两种：`systemctl restart` 本身失败 = 本次失败（**退 1**）；重启命令成功但提交面没回来 =
  **连不上 hub（退 4）**——那时节点侧什么都还没开始装，先看 hub。

### 6.3 升级与回滚（P0 拍板）

推送的**永远是执行机上正在运行的那一份**（`os.Executable`）：

1. `scp` 到节点临时路径；2. 节点侧算 sha256 与执行机比对；3. 一致才原子替换（`rename`）；
4. 旧二进制备份成 `nodeferry.bak`（与 `hub init` / `agent upgrade` 同一约定）；5. 重启服务并等它变成 active。

任一步失败都停在原地并退 1。**不自动回滚**：`nodeferry.bak` 是回滚点，回滚是人的决定，报告的留痕里要写清
"备份在哪"。

P4 落地时把两处判据收紧/改写了，都是为了同一个目标——**升级不该比它要修的问题更危险**：

- **执行升级的是推上去的那份新二进制**（`<临时路径> agent upgrade --local`），不是节点上那份旧的：
  升级逻辑属于要装上去的那个版本；让旧版本解释新动作，等于要求每台旧机器预知未来。
- **第 5 步的验收是"服务重新变成 active"，不是再跑一次 `agent run --once`**：升级完成后服务本来就在跑，
  再拨一次会与它抢同一条会话（与 §6.2 的接入自检同一条理由）；而且升级**不碰 hub**（machine-id 没变、
  名单不用改），因此 hub 挂着的时候也该能升级。要看"接入还好不好"就用 `agent doctor`。
- **内容一致时什么都不做**：`payload.Install` 先比 sha256，一致就不换 inode、不重启服务——
  重跑一次升级最常见的原因就是"我不确定它升没升"，此时重启是纯粹的扰动。
- **没装的机器直接拒绝**（退 1）：对一台全新机器做"升级"会悄悄变成没有凭据的安装，那不是升级的含义。

### 6.4 体检与服务（P3 落地）

**体检（`agent doctor`）只读**，这是它的定义而不是一个选项：不推文件、不改配置、不重启服务。
由此派生两条容易做错、因此写进设计的判据：

- **"还没装"是一条结论，不是工具故障**：单元不存在、二进制不在、凭据缺失都记 FAIL 并退 1——
  运维要的是"这台得去装"，而不是一句"命令失败了"；
- **"没查"不能记成"没问题"**：服务已经在跑时**不跑**接入自检（再拨一次会与在跑的 agent 抢同一条
  会话），这一项记 **skip**。检查项三态 `done / failed / skipped`，报告里原样保留。

**服务动作分报告现状与改变现状两类**，退出码跟着类别走：

- `status`：`systemctl status` 对没在跑的单元退 3（那一段输出正是要看的）、对不存在的单元退 4
  （"这台还没装"）——前者不算失败，原文照打，并在头上写清 `active / enabled`；
- `restart`：`systemctl restart` 返回 0 **不等于**服务好了（它只是提交了一次重启），必须轮询到
  `active` 才算成功；没起来就把 `journalctl` 的尾巴带上一起报，退 1。

**日志是交付物**：`logs` 的原文不做加工、直接给人（`--lines` 只对 `logs` 有意义，给了别的动作算用法错）。


只执行白名单动作（装/升/卸/服务/入网），不接受任意远程命令。
每次操作留"谁、何时、对哪台、做了什么、结果"，进 `--report`；沿用运维现有 key，不新建信任体系。

### 7.1 SSH 通道怎么实现（P0 拍板）

**调系统 `ssh` / `scp`，不引入 Go 侧 SSH 库**：本设计的前提就是"沿用运维现有 key"，而 key、`~/.ssh/config`、
agent、`known_hosts`、跳板机全在系统 ssh 手上；换成 `golang.org/x/crypto/ssh` 就得把这些重实现一遍，
与"不新建信任体系"直接冲突（全仓现在也没有这个依赖）。

- 固定选项：`-o BatchMode=yes`（远程没有 TTY，密码提示会挂住——必须失败得干脆）、
  `-o StrictHostKeyChecking=accept-new`（首次记住，key 变了立刻拒绝；不静默接受换过的 key）；
- `--ssh-user`（默认 root）/ `--ssh-port` / `--ssh-key` 转成 `-l` / `-p` / `-i`，其余交给 `~/.ssh/config`；
- 远程命令**只由白名单子命令拼成**（`nodeferry agent …` 的固定形态 + 已校验的参数），不接受任意远程命令。
  迄今为止的全部远程形态只有这几条（白名单是**关闭**的集合，新形态必须先进设计稿）：
  install：`scp <本机二进制> → <节点临时路径>`、`chmod 0755 <临时路径>`、`sha256sum <临时路径>`、
  `<临时路径> agent install --local [--dry-run]`（凭据走 stdin）、`rm -f <临时路径>`；
  doctor：`<节点上的二进制> agent doctor --local`（只读，不推任何东西）；
  upgrade：`scp <本机二进制> → <节点临时路径>`、`chmod 0755 <临时路径>`、`sha256sum <临时路径>`、
  `<临时路径> agent upgrade --local`、`rm -f <临时路径>`（与 install 同一组形态，只是换了个子命令）；
  uninstall：`<节点上的二进制> agent install --local --dry-run`（只读探测）与
  `<节点上的二进制> agent uninstall --local`——卸载**不推任何东西**，因为要删的正是节点上那份二进制；
  service：`<节点上的二进制> agent service --local --action status|restart|logs [--lines N]`——
  节点上的 `systemctl` / `journalctl` 只由这一条子命令在**节点本机**调起，执行机不拼裸系统命令；
  主机名/用户名/端口/路径都在拼 argv 之前校验（以 `-` 开头、带空白、端口越界一律拒绝），
  并用 `--` 把参数与选项隔开。
- **连不上节点与节点上执行失败分开记**：前者没碰过机器（重跑即可）→ 退 5；后者可能已经动过节点 → 退 1（见 §9）。
- **执行机只认 stdout**：节点本机形态把数据（`key=value` / JSON）放 stdout、人读文本放 stderr，因此
  SSH 会话的返回值**只取 stdout**（stderr 只在失败时拼进错误里）。真机 2026-11-15 踩过：两条流一合并，
  `agent upgrade --from-file` 把节点侧的 `[skip] …` 计划行当成"二进制版本不一致"，五台机器全报失败，
  而节点其实一个字节都没动。
- **`--in <集群>` 的目标取主机部分**：在线视图里的 `Address` 是 hub 看到的**对端地址**
  （`192.168.3.50:57300`，端口是 agent 拨号时的临时端口），拿它当 SSH 目标会得到
  `dest open "57300:/tmp/…": No such file or directory`；只取主机，没有 Address 时退回名字。

### 7.2 留痕先冻进报告契约（P0 拍板）

`--report` 的字段**先冻进[报告契约](../../contracts/contract-report.md) §4 再写实现**——字段漂移是静默的，而 `docscheck`
只核对 `internal/cli/report.go` 一处，另起文件不会被拦。生命周期操作一律记 `operations[]`：
`target` / `machineId` / `action` / `result` / `changed`（幂等判据：`false` = 已是最新、未改动）/ `reason` /
`startedAt` / `finishedAt` / `operator` / `backup`（回滚点在哪）/ `steps`（本次实际跑到的步骤）。

## 8 复用

CA 与证书、enrol 流程、业务面动作通道与批次护栏、`nodes` 的名单判据、release 的 sha256；
带外收尾仍走已有的 `agent recover`（hub 不可达时在节点本地执行）。

## 9 退出码

沿用既有的 0/1/2/4，并**新增 5**（既有码的数值与含义不动——只增不改，见[命令行契约](../../contracts/contract-cli-errors.md) §1）：

| 码 | 用在生命周期命令上的含义 |
|---|---|
| 0 | 全部成功（含"已是最新、未改动"） |
| 1 | 真实失败：任一台在节点上执行失败（明细在 report） |
| 2 | 用法错：清单格式错、集群名不存在、`--listen` 非法 |
| 4 | 连不上 hub（提交面不可达） |
| 5 | **连不上节点（SSH 不可达）**：这台机器没有被碰过，重跑即可 |

`hub init` 用 0 / 1 / 2 / 4（本机命令，不产生 3，也没有 SSH）。

## 10 实现顺序（一期）

> 顺序与每阶段的**出口条件**以[开发计划](dev-plan-by-boundary.md) §12 为准（那里是唯一的计划来源）；下面是摘要。

| # | 内容 | 出口条件（摘要） |
|---|---|---|
| 1 | `hub init`（登记集群 → 定 `listen.address` → CA → 配置 → 单元 → 起服务 → 自检） | 全新执行机一条命令起好服务；重跑不重建 CA、报"已是最新"；`make ci` |
| 2 | `agent install`（`--dry-run`、幂等、末尾接入自检；`agent doctor` 属于 P3） | 一台全新节点零手工装完并接入；同一条命令重跑不改动、不重启 hub；`make ci` |
| 3 | `agent doctor`、`service status\|restart\|logs` | 每台 FAIL 0；状态 / 日志 / 重启从执行机一条命令拿到（本机 hub 不经 SSH，节点经 SSH）；`make ci` |
| 4 | `agent upgrade`、`agent uninstall` | 升级后两侧同源同版本、服务重新 active 且留有 `.bak`（内容一致时不动不重启）；卸载后目录、单元与名单清理干净（`--keep-registry` 除外）；`make ci` |
| 5 | `nodes --discover` + `--from-file` | 候选清单能直接喂 `agent install --from-file`；`make ci` |
| 6 | 清理 `deploy/` 脚本与模板，更新 README 与契约 | 安装与生命周期只剩二进制一条路径（`deploy/` 已删，systemd 单元由 `internal/systemd` 成文；`install.sh` 已移除，安装只剩二进制直接落盘），README 与 `docs/runbook.md` 无过期指引；`make ci` |
