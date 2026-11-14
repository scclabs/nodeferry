# U1 契约：动作白名单与参数/结果

> 本文是 [开发计划](dev-plan-by-boundary.md) U1 的契约，**已冻结**（2026-11-13）。
> 冻结含义：U2 与 U3 据此各自开工，变更需同步改本文并通知双方（见 §6）。

## 0. 设计约束（先立规矩，再定结构）

| 约束 | 含义 |
|---|---|
| 参数是**固定结构体**，不是任意 shell | agent 不接受命令字符串；hub 无法让节点执行白名单外的动作 |
| 每个动作**幂等** | 重发只返回上次结果，不重复执行；这是"hub 超时后不盲目重发"的基础 |
| 判断只看**节点本地事实** | agent 不依赖 hub 记忆决定做什么；hub 重启后节点仍能做出正确判断 |
| 凭据**不常驻** | 明文只在内存或 `0600` 文件里，用毕即删。**唯一跨动作的凭据是 join token**，其合法存活区间是"随 `cutover` 下发 → `join` 成功"（见 §3）——这是为"窗口内只能向前"付的必要代价 |
| 结果**不含凭据** | 所有 result 不得回传 token；hub 日志也据此不可能泄漏 |

## 1. 报文外壳

```go
// Envelope 是 hub → agent 与 agent → hub 的共同外壳；Payload 按方向装 args 或 result。
type Envelope struct {
    ActionID string // 幂等键：同一 ActionID 重发只返回上次结果
    Action   Action // 白名单枚举：facts / prep / cutover / join / verify / reset
    Payload  []byte // 参数（hub→agent）或结果（agent→hub）结构体的 protobuf 序列化体
    Error    string // 本动作失败的原因（人类可读）；成功时为空，此时 Payload 才有结果
}

type Action string

const (
    ActionFacts   Action = "facts"
    ActionPrep    Action = "prep"
    ActionCutover Action = "cutover"
    ActionJoin    Action = "join"
    ActionVerify  Action = "verify"
    ActionReset   Action = "reset"
)
```

**线格式**：上线走 **gRPC + protobuf**；上面的 `Payload []byte` 就是该动作 args message 的 protobuf 序列化体，**不是 JSON 文本**（JSON 只用于本地配置与 `--report` 报告）。RPC 一览、`actionId` 幂等、版本协商与心跳见[身份与协议契约](contract-identity-protocol.md) §1 / §3。

**失败怎么表达**：`Error` 非空即该动作失败，此时 `Payload` 不带结果。之所以要有这个字段：动作走一条长连接上的双向流（`ActionChannel`），失败不能表现为断流——那会连带废掉该节点上后续所有动作；只用 gRPC 状态码表达失败也没有第二条路可走。

`Error` 与「通道已关闭」是两件事，不能互相顶替：前者说明节点侧**真的动过手**（可能已越过不可逆点），后者只说明**结果未知**（hub 只能记未知并对账，不盲目重发，见[身份与协议契约](contract-identity-protocol.md) §3.5）。`internal/contract` 里对应 `ActionFailedError` 与 `ErrChannelClosed`。

**注意 `hello` / `enroll` / `renew` 不在白名单内**：它们是入网动作，不产生破坏性副作用，走独立的 RPC，不占动作白名单（身份与入网校验见[身份与协议契约](contract-identity-protocol.md) §2）。

**结果结构体是权威签名**：`NodeChannel`（或等价抽象）由本契约的 `XxxArgs` / `XxxResult` 决定；[方案](no-ssh-agent-gpu-batch.md) §3.3 只解释来历，不构成第二份签名。

**Go 落点**：`proto/nodeferry/v1/actions.proto` 是唯一事实源，生成物在 `internal/wire`（入库；`make proto` 重新生成，CI 与构建都不需要 protoc）。本契约里的 Go 速记逐字实现在 `internal/contract`：`Envelope` 与 `XxxArgs` / `XxxResult` 在 `types.go`，与生成类型的双向搬运在 `convert.go`、节点事实的镜像在 `convert_facts.go`。两侧字段的对应由 `convert_parity_test.go` 的反射断言钉住（名字归一化后必须一一对应、类型必须相容）——只改一边就红，因此这里不存在第二份签名。

## 2. 六个动作

> **白名单六个动作与流水线"4 个动作"的关系**：流水线的 4 个动作是 `prep` / `cutover` / `join` / `verify`；`facts` 是 A 段就绪核对与判定的**输入**（只读、任意时刻可重复），`reset` **不在批次流水线内**（用于节点下线或"变干净"）。计数口径见[方案](no-ssh-agent-gpu-batch.md) §3.4。

### 2.1 `facts` —— 采集节点事实（只读）

| | |
|---|---|
| 参数 | `FactsArgs{}`（无参数） |
| 结果 | `nodefacts.Facts`（现成的字段集，30+ 项：身份、运行时、CNI、网络、kubelet、GPU） |
| 副作用 | 无。**唯一允许在任意时刻重复执行的动作** |
| 幂等 | 天然 |

设计要点：`Facts` 是"节点是唯一事实源"的物理载体。**归属判定、preflight、幂等判断由 hub 拿这批字段在本地算**；agent 不报结论、只报事实——但 `cutover` 动手前的本地判据 agent 也要自己算一次，用的是**同一份纯函数**（见 §5 与[方案](no-ssh-agent-gpu-batch.md) §3.2 的本地门禁），不是"agent 不做判断"。

### 2.2 `prep` —— 节点侧准备（幂等，可重复）

| | |
|---|---|
| 参数 | `PrepArgs{ Runtime *RuntimeConfig }` |
| 结果 | `PrepResult{ Applied []string, Skipped []string, ContainerdRestarted bool }` |
| 副作用 | 写 `/etc/modules-load.d/`、sysctl、containerd 配置与 certs.d、nginx-proxy 清单；**重启 containerd** |
| 幂等 | 是——每一步先比对再写；内容一致则跳过并计入 `Skipped` |

**本动作会改节点**：写运行时与 containerd 配置、**重启 containerd**。它在流水线里属 A 段，但**不是只读动作**——只读的是 `facts` 与预渲染（见[方案](no-ssh-agent-gpu-batch.md) §3.4）；A 段写入拍的并发上限归 U2，不能按"只读、全并行"放行。
`Runtime` 的**来源是现取的**，不存在"副本"这个概念：hub 在 prep 前从**目标集群控制面的原始文件**读一次（只读 Pod：`hostPath: /` → `/host`、`nodeName` 钉住控制面、`--rm` 用完即删、镜像用节点已有的 `busybox`），随即随本动作下发给 agent，**不落盘、不保存、不刷新**。这样配置永远与目标集群当下一致，且没有任何东西需要人维护。

**取用粒度：每批次每个目标集群一次，批次内复用。** 一个批次迁移到同一套集群的 N 个节点，用的是**同一份** `config.toml` + `certs.d`（它们要加入同一套集群，运行时配置必须一致），因此只取一次、放 hub 内存、随各节点的 `prep` 下发。

| 粒度 | Pod 次数 | 评价 |
|---|---|---|
| 每节点 | N | 浪费：同一批次内配置本就相同，还把失败面放大 N 倍 |
| **每批次每目标** | **1** | **采用**——批次本身就是新鲜度的自然单位 |
| 跨批次缓存 | 1（长期） | 腐烂，等于又变回副本 |

**批次运行期间目标集群配置被改动**不予处理：那是应当避免的运维操作（不该与搬运同时进行），不为它增加机制。这条要写进 runbook，而不是写进代码。

```go
type RuntimeConfig struct {
    ConfigTOML []byte            // /etc/containerd/config.toml（现取）
    CertsD     map[string][]byte // 前缀 → hosts.toml（现取）
}
```

**下发时保留目标节点已有的 nvidia 段**（GPU Operator 注入的运行时与 `conf.d` imports）：目标控制面没有 GPU，其 `config.toml` 不含该段，整份覆盖会把 GPU 运行时抹掉。这是唯一需要合并逻辑的地方，且是必需的。

#### 2.0.1 决策拍：谁在什么时候调 Locate（2026-11-17 切片2）

`Locate` 有三个调用点，判据只有一份：

| 调用点 | 时机 | 拿它做什么 |
|---|---|---|
| hub 的**决策拍**（`internal/hub/decide.go`） | 一台机器进入窗口**之前** | 决定这台要不要往前、动作序列要不要裁剪（详见 [提交契约](contract-submit.md) §3.3.1） |
| agent 的**动手前**（`internal/agent`） | 每个动作真正执行前 | 决定"该往哪走"：结论与 hub 不一致时以节点现场为准（hub 的那一拍可能已经过时几十秒） |
| `verify` | 验收时 | 只核对"是不是目标集群的完整成员"，不做任何写操作 |

hub 那一拍的作用不是"替 agent 决定"，而是**在开窗口之前就把不该搬的机器摘出来**：窗口一旦打开就没有回退，能提前发现的事必须在窗口外发现。

### 2.1.1 hub 侧装出来的具体值（2026-11-17 切片2）

六个动作的装配落在 `internal/hub/args.go`（纯函数）、`args_cluster.go`（注册表 + 凭据）、
`runtimeconfig.go`（现取运行时配置）。**装配不出来就返回错误、不派发**：发一个空参数会让
节点回一句"参数类型不对"，把 hub 的能力缺口伪装成节点的拒绝。

| 动作 | hub 装出来的值 | 判据/来源 |
|---|---|---|
| `facts` | `FactsArgs{}` | 无参数 |
| `prep` | `PrepArgs{Runtime}` | 现取目标集群控制面（只读 Pod，见 §2.2）；每批次每集群一次，批次内复用。取不到**且控制面本来就什么都没有**才算 `Runtime = nil`；否则这一台失败 |
| `cutover` | `CutoverArgs{To, OldCP, Join}` | `To` 来自注册表（含 `ControlPlanes` 全量：只给一个入口会让节点只认一台控制面）；`OldCP` = 源集群 `apiServer`（源集群不在注册表里时给空串——门禁把"拿不到"当作不阻断的形态偏离）；`Join.URL` = `<目标 apiServer>:6443`（kubeadm 的端点写法：它自己会补 `https://`，带 scheme 会被判 `too many colons in address`） |
| `join` | `JoinArgs{Spec}` | **这一台真的会跑 `cutover` 时留空**（凭据已在节点本地 `join-spec.json`，少传一次少一次泄露机会）；否则（批次里没有 `cutover`，**或决策拍把它裁掉了**）hub 现场补发一张。裁剪是逐台的："批次里有 cutover"不等于"这一台会跑 cutover"，裁掉它的那一方必须把凭据补上（真机 2026-11-14：reset 过的节点代理仍指向目标 → 决策拍裁掉 cutover → join 报"没收到过 cutover 下发的凭据"）|

**`join` 的幂等判据是"身份齐了"，不是"kubelet.conf 在了"**：kubeadm 先写 `kubelet.conf`、再启动 kubelet 自举拿 `/var/lib/kubelet/pki/kubelet-client-current.pem`。两步之间失败时节点上留着 `kubelet.conf` 而没有客户端证书——kubelet 每次启动都失败，而只看 `kubelet.conf` 的判据会让下一次 `join` 跳过 kubeadm，重试永远补不上那半程（真机 2026-11-14：cn-54 的 kubelet `NRestarts=75`，重跑 `move` 也修不好）。因此半程状态一律**重跑 kubeadm**（预检参数里本来就忽略 `FileAvailable--etc-kubernetes-kubelet.conf`）。

**明文凭据在节点上有两个落点，都要清**：`<ToolsDir>/join-spec.json`（cutover/hub 写下去的窗口凭据，join 成功后删）与 `/etc/kubernetes/bootstrap-kubelet.conf`（**kubeadm 自己**写的临时引导 kubeconfig，只在 join **成功**时才被它删掉）。后者是 2026-11-14 §8 带外恢复 drill 撞出来的：一次在 `kubelet-start` 阶段失败的 join 会在节点上留下那份文件——它是明文 token，且会让下一次 join 在 preflight 直接失败（`FileAvailable--etc-kubernetes-bootstrap-kubelet.conf already exists`），"重跑同一条命令是安全的"这条承诺对 join 就失效了。因此 `join` 在跑 `kubeadm` 之前与收尾时都清一次它，删不掉就报出来（不静默留一份明文凭据）。
| `verify` | `VerifyArgs{Expect, PullImages:false}` | `Expect.CAFingerprint` = 目标集群注册表指纹；`Expect.APIServer` 恒为 `localhost:6443`（节点本地入口，下发控制面 IP 会假失败） |
| `reset` | `ResetArgs{}`（空 = 按节点本地事实全清） | hub 不替调用方填目标集合，并留一条 Warn：`reset` 不在默认流水线内 |

**窗口凭据的寿命**：签发于装配 `cutover`（或单独 `join`）的那一刻，**批次结束前回收**（删 `kube-system/bootstrap-token-<id>`）。回收失败只记 Warn 且按残留留痕——批次结论由节点的动作决定，不该被清理失败翻成失败。

### 2.2.1 引导 token：由 hub 用集群 API 现场签发（2026-11-17）

旧路径是 SSH 到控制面跑 `kubeadm token create --print-join-command`。新路径**不再 SSH**：
hub 直接写一条 `bootstrap.kubernetes.io/token` Secret（`kube-system/bootstrap-token-<id>`，
`usage-bootstrap-authentication` / `usage-bootstrap-signing` / `auth-extra-groups=system:bootstrappers:kubeadm:default-node-token`），
kube-apiserver 自己认它。三条理由：

1. **边界**：一张必须 SSH 才能签发的凭据会让"删掉 SSH 全链"永远做不到（[计划](dev-plan-by-boundary.md) §2 的边界表）。
2. **存活范围**：token 的有效期取 **2 小时**（不是 kubeadm 默认的 24 小时）——它唯一用途是让本次批次在窗口内加入，
   窗口本身只有几分钟；批次结束后 hub **主动删掉**它（删失败只记 Warn 并留痕，不改批次结果）。
3. **不落日志**：`JoinSpec` 的 token 只出现在下发给节点的那一份参数里；日志/审计里打印的是 `joinSpecSummary`
   （`url` / `caCertHash` / `serverOverride` / `token=<已隐去>`），**结构体刻意不实现 `String()`**。

`--discovery-token-ca-cert-hash` 的值不出集群 API 取，而是由注册表里的 `caFingerprint` 直接换算：
它按定义就是"CA 公钥 SPKI 的 sha256"，与识别集群身份用的是同一个值（见 `nodefacts.KubeadmJoinTokenHashFromPEM` 的真机核对记录）。
少读一次集群，就少一次"读到的与判据用的不是同一个东西"的机会；形态（64 位小写 hex）在装配时就校验。

## 2.3 `cutover` —— 打开不可逆窗口（破坏性）

| | |
|---|---|
| 参数 | `CutoverArgs{ To TargetRef, OldCP string, Join *JoinSpec }` |
| 结果 | `CutoverResult{ OldIdentityRemoved bool, ProxyRepointed bool }` |
| 副作用 | 停 kubelet → 销毁旧身份 → 代理指向目标（**agent 侧闭环，不依赖 hub 在窗口内可用**）；hub 在**确认 kubelet 已停之后**删源集群的 Node / CiliumNode / CSR，这一步**可补做**（见下） |
| 幂等 | **方向性幂等**，见下 |

`JoinSpec` 随本动作一起下发，是把"窗口内只能向前"落到契约上的关键（理由见 §3）。

`TargetRef.ControlPlanes` 是目标集群**全部**控制面地址，agent 用它渲染节点本地 nginx 代理的 upstream（渲染前排序，保证同一批节点写出同一份内容）。**为什么不能只给单个 `APIServer`**：本地代理就是节点的 API 入口，只写一个控制面等于把它变成单点——那个控制面挂掉时节点失去 API 连接，而这发生在不可逆窗口里。`ControlPlanes` 为空是退化情形（只有一个入口），agent 回落到 `APIServer`。

**hub 与 agent 的职责在此动作上分开**：

- hub 做**集群侧**的事：删源集群的 Node / CiliumNode / CSR（用 API，与节点身份无关）；
- agent 做**节点侧**的事：停 kubelet、销毁旧身份、改代理指向。

顺序约束（不可调换）：必须先停 kubelet 并确认真停了，hub 才删源记录。kubelet 还在跑时删掉的记录会被它自己注册回来。**hub 侧删记录不阻塞 agent 的后续步骤**：hub 崩在窗口内时，agent 照常走完 `cutover`，hub 重连后按 agent 上报的进度补删——孤儿记录的清理时机归 U2 的断连对账。

**落进展（2026-11-14，真机验收后补）**：上面这条"hub 删源集群记录"此前**只在契约里、没有实现**
（`cluster.Client` 的 `DeleteNode`/`DeleteCiliumNode`/`DeleteCSR` 全是死代码，零调用点）。真机上
的后果是：搬走的三台在源集群里留着 `Unknown` 墓碑十多个小时，每条下面还挂着 4 个 DaemonSet Pod
与 1 个 owner 为 Node 的镜像 Pod（只在对象被删时才清理），搬回去时还会撞上 `kubeadm join` 的
`already exists`。现在落在 `internal/hub/nodeprune.go`，判据是**读出来的、不记账**：

- **源侧**（cutover 动作成功后立刻做，删的顺序与理由见下）：先读源集群里这个名字的 `Node` 对象，
  **只有 `status.nodeInfo.machineID` == 本机 machine-id 才**删它，然后跟着删 `CiliumNode` 与
  这台机器的 CSR。同名但不是本机 → 一个都不碰，只记 Warn。
  CSR 的判据是**请求体里的 Subject CN**（`system:node:<名字>` + `O=system:nodes`），
  **不是** `spec.username`：真机实测（2026-11-14，kubeadm/kubespray 1.36）kubelet 自举那几条
  CSR 的 username 是 `system:bootstrap:<tokenID>`，而且请求体是 **PEM** 不是 DER——按 username
  过滤等于一条都不删（一个静默的 no-op）。
- **目标侧**（`join` 的参数装配阶段，派发之前）：目标集群里同名对象若是**本机自己的旧登记**
  （machineID 相等）→ 删（否则 kubeadm 在 `kubelet-start` 相直接拒绝）；若是**别人且还在跑**
  （machineID 不同 + `Ready`）→ **拒绝并说清**，这是唯一真正需要人的情形（两台机器不能共用一个
  节点名，人只能改名或换机）；若是**别人且已经不在跑** → 不碰（kubeadm 只拦 `Ready`，挡不住这次
  join，而删别人的登记是别人的事）。
- **全是尽力而为**：判据读不到、清理失败都只记 Warn，**不改变这一台的结论**——不可逆点已经过了，
  为了"顺带做的清理"去拦住一次必须做完的 join，代价比留一条旧对象大得多。唯一的例外是"自己的旧
  登记仍是 `Ready` 却删不掉"：这时 kubeadm 一定会拒绝，所以在派发前停下并说清（节点本地凭据还在，
  修好重跑即可接上）。
- 出口：`--keep-source-node` 关掉源侧清理（默认是清）。

**幂等与安全**：删三个对象都是幂等的（不存在视为成功）；判据只信机器 identity（machine-id），
不信时间戳——`cutover` 之后源集群那条对象在几十秒内看着仍是 `Ready`，按心跳判会把"本机自己刚
摘掉的身份"看成别人的活机器。

**方向性幂等**：agent 用本地事实判断"走到哪了"，而不是看"有没有做过"：

| 本地事实 | 判定 | 动作 |
|---|---|---|
| 有旧集群身份、kubelet 在跑 | 窗口未打开 | 执行完整 cutover |
| 无旧身份、代理仍指旧集群 | 半途（已销毁身份） | 只补做代理改指 |
| 无旧身份、代理已指目标 | 已完成 | 直接返回成功，不重复动作 |

**绝不能把"旧身份不存在"当成错误**——那正是本动作的正常出口。

### 2.4 `join` —— 加入目标集群（破坏性，关上窗口）

| | |
|---|---|
| 参数 | `JoinArgs{ Spec JoinSpec }` |
| 结果 | `JoinResult{ KubeletConfGenerated bool, NodeRegistered bool }` |
| 副作用 | `kubeadm join`、重启 kubelet、必要时改写 `kubelet.conf` 的 server |
| 幂等 | 是——**先判是否已是目标集群完整成员**，是则跳过 |

```go
type JoinSpec struct {
    URL          string // <控制面IP>:6443（kubeadm 端点写法，不带宽 scheme）
    Token        string // 明文，仅本动作生命周期内存在
    CACertHash   string // sha256:…（离线由注册表 CA 指纹算得）
    ServerOverride string // kubespray worker 约定：localhost:6443；空则不改写
    CACertPEM    string // 目标集群 CA 证书（公开材料）：证书目录偏离时的自愈材料，见 §2.4.1
}
```

`Token` 不得出现在 `JoinResult`、日志、错误信息中（日志里只打 `joinSpecSummary`）。

### 2.4.1 为什么 `JoinSpec` 里要带一份 CA 证书

`CAFingerprint` 之外再带一份 **PEM**，只为一件事：**证书目录偏离时的自愈**。

kubespray 的形态约定是 `/etc/kubernetes/pki` **软链到** `/etc/kubernetes/ssl`（`requirements.md` §形态），
于是 `kubeadm` 写 `pki/ca.crt` 就等于写 kubelet 实际读的 `ssl/ca.crt`，节点上"谁写、谁读"天然一致。
一旦那个软链被换成一个**真目录**（不在本工具职责内，但现场确实会有人留下这种形状），两个路径就是
两个不同的文件：`cutover` 删掉 `ssl/ca.crt` 之后 `kubeadm` 把 CA 落到 `pki/ca.crt`，kubelet 读
`ssl/ca.crt` 读不到，进程直接退出（`failed to run Kubelet: open /etc/kubernetes/ssl/ca.crt: no such
file or directory`），而 `kubeadm` 只在 **4 分钟后**报一句 `kubelet-wait-bootstrap` 超时——一句看
不出病因的话（真机 2026-11-14，`.54`）。

所以：**hub 下发 CA，agent 在判据成立时落盘**。两边各有一条判据，方向相反：

| 谁 | 判据 | 不成立时 |
|---|---|---|
| hub（装配 `JoinSpec` 时） | 拿到的 CA 与注册表 CA 指纹**一致** | 读不出来/对不上 → **拒绝整批**（登记凭据与注册表打架，窗口还没开，此时停下最便宜）；没有 CA（旧 hub）→ 只留痕（`caCertPem=无`）并继续 |
| agent（跑 `kubeadm` 之前） | `ssl/ca.crt` **不在**、且 `ssl` 与 `pki` 解析到**不同**实体、且这份 CA 与本次 `CACertHash` 一致 | 任一不成立 → 什么都不做 |

agent 的判据只落在"证书目录偏离"这一种形态上，因此**正常节点一个字节都不动**：那份文件由 `kubeadm`
自己下载并做 token 哈希校验，别抢它的活。偏离的节点上则没有别的出路——无论如何 `kubeadm` 都写不到
kubelet 读的那个路径。落盘这件事会写进 kubeadm 的日志（`# nodeferry: …` 一行），失败时它就在错误
携带的日志尾部里，排障的人第一眼就能看到"CA 是补过的"。

`CACertPEM` 是公开材料（证书，不是私钥），但同样**不进日志**：`joinSpecSummary` 只报它有多大。

### 2.5 `verify` —— 验收（只读，允许异步）

| | |
|---|---|
| 参数 | `VerifyArgs{ Expect VerifyExpect; PullImages bool }`（`PullImages` 默认 `false`） |
| 结果 | `VerifyResult{ Checks []CheckResult }` |
| 副作用 | 无（`PULL_IMAGES` 类可选动作默认关闭） |
| 幂等 | 天然 |

`VerifyExpect` 由 hub 给出**期望值**（目标集群 CA 指纹、期望的 API 入口），agent 只负责比对并报结论，不做"该不该通过"的决策。

`VerifyExpect.APIServer` 指的是**节点本地 API 入口**，不是目标控制面地址：kubespray worker 的 `kubelet.conf` 里写的是 `localhost:6443`（本地 nginx-proxy），verify 拿它比对 `kubelet.conf` 的 `server:`，也拿它探 `/healthz`。所以 hub 必须下发 `localhost:6443` 这个值——**下发控制面 IP 会得到假失败**（而且探控制面 IP 还绕过了本地代理，验不到代理是否真的指对了）。同理 `JoinSpec.ServerOverride` 也必须由 hub 显式下发：**空 = 不改写 `kubelet.conf` 的 server**（旧流程是写死传 `localhost:6443` 的，agent 不替 hub 猜）。

`PullImages` 是这条"只读"规则上唯一的例外，所以默认关闭：开了它，verify 会先拉镜像再报结论（镜像在窗口内可能拉不到）。字段真的在 `actions.proto` 的 `VerifyArgs` 里，不是文档里的口头约定。

**`/healthz` 那一条探针带有限等待**（默认 30 秒、每 2 秒重探一次，只读）：`verify` 紧跟在 `join` 后面跑，而节点上的本机代理（kubespray 的 nginx-proxy）与 kubelet 都是刚被重启的，入口要过几秒才 listen。真机 2026-11-14 一次 `move` 就撞在这个竞态上：`join` 与 `verify` 同一秒跑，`curl` 退出 7 被判成"不可达"，一分钟后再探是 `ok`。等待是**有界**的——预算用完仍然不通就是真的不通，结论里会写明等了多久。

### 2.6 `reset` —— 清理节点身份（破坏性）

| | |
|---|---|
| 参数 | `ResetArgs{ Targets []string }`（哪些集群身份要清） |
| 结果 | `ResetResult{ Removed []string, Remaining []string }` |
| 副作用 | `kubeadm reset`、清 CNI/运行时残留 |
| 幂等 | 是——已是干净的则直接返回 |

与 `cutover` 的分界：**`cutover` 是"离开旧集群去新的"，`reset` 是"变干净"**。两者有部分重叠操作（都清身份），但出口状态不同，且 `reset` 不与某个目标集群绑定（例如节点要下线）。

## 3. 为什么 `JoinSpec` 随 `cutover` 下发

这是本契约里最重要的一个决定，理由链：

1. 窗口一开，节点**只能向前**——回退需要重建已删除的身份，代价更高；
2. 因此 join 需要的一切**必须在窗口内已在本机**，否则节点崩溃后 hub 联系不上，节点就卡死；
3. 但明文 token 又不能长期驻留；
4. 所以：**hub 在 cutover 时带上 token，agent 在动作收尾时写入本地状态文件（0600），join 成功后立即删除**。

净效果：凭据的存活范围是"窗口内 + 本地 0600 文件"，而不是"全程"或"永不落地"。这与旧实现（token 落在控制面 0600 文件里、由节点 SSH 去取）相比，**少一跳、少一个宿主**。

## 4. 拍板结论（已定）

| # | 决定 |
|---|---|
| 1 | `prep` **下发 containerd 配置**，但内容是**每次从目标控制面现取的原始文件**（不建副本、不存快照、无刷新命令） |
| 2 | `reset` 与 `cutover` **保持两个动作**（出口状态不同："去新的" vs "变干净"） |
| 3 | 节点侧判据**两边都调、代码只有一份**（见 §5） |
| 4 | `facts` **全量返回**（一次取回，避免多轮往返） |

## 5. 判据归属：一份纯函数，两个进程调用

`cutover` 的三个判断（有旧身份吗 / kubelet 在跑吗 / 代理指哪）**hub 与 agent 都要做**：

| 进程 | 何时判 | 决定什么 |
|---|---|---|
| hub | 下发动作之前 | 该不该开窗口（集群级决策，需要注册表与两集群视图） |
| agent | 收到动作、动手之前 | 该往哪走（hub 窗口内失联时的保障） |

两边的答案必须永远一致，因此判据实现为**纯函数**放在共享层，双方调用同一份代码：

```go
// 纯函数：不含 IO、不读文件、不发请求。
func Locate(facts nodefacts.Facts, reg *registry.Registry, to registry.Cluster) LocateResult

type LocateResult struct {
    Path       Path   // 节点当前处于哪个状态
    NextAction Action // 该做什么
    Reason     string // 为什么（进日志）
}
```

**窗口凭据例外（两个方向）**：`Facts.JoinSpecPresent` 是"窗口还能不能接着往前走"的另一半条件——代理指向目标只说明窗口开过，不说明凭据还在。

- 已是目标集群完整成员、但本地还留着 `join-spec.json`：仍给 `NextAction = join`。这时的 `join` 只做收尾（`kubeadm` 不跑、集群身份不动），而收尾里有**删本地凭据**这一步——`join` 一旦被裁掉，那份明文 token 就再没有机会被清掉。
- 没有集群身份、代理已指向目标、**但本地没有凭据**：给 `NextAction = cutover`（重开窗口拿凭据），不能只说"接着做完 join"——`join` 的凭据正是 `cutover` 写下去的那一份，它不在就无从下手（真机 2026-11-14：`reset` 过的节点代理仍指向目标，决策拍裁掉 `cutover`，整条流水线停在"没收到过 cutover 下发的凭据"）。

**"完整成员"要含客户端证书（2026-11-14 补）**：`verify-only` 的判据原是
`KubeletConf && CA 指纹一致`，而 `kubelet.conf` 只是**指针**——它指向的
`/var/lib/kubelet/pki/kubelet-client-current.pem` 才是身份本身。真机上 `kubeadm` 起 `kubelet`
失败时正好留下"有 `kubelet.conf`、没有客户端证书、kubelet 一直重启"这种半途身份，旧判据把它
认成完整成员 → 决策拍裁掉 `join`、只剩只读验收 → 验收只会失败，节点停在半途**没有任何动作能
修回来**（`join` 自己的幂等判据一直要求两样齐，两边判据必须落在同一个量上）。现在判据是
`ClientCertCN != "" || KubeletState == "active"`：留一个"kubelet 在跑"的出口，是因为
`kubelet` 能起来就说明它已经加载成功了一份客户端身份——一条**读不到**的判据不该升级成
"给一台健康机器开窗口"（`cutover` 是破坏性的），两类误判的代价不对称。

**落地**：`internal/contract/locate.go`（纯函数；表驱动用例穷举全部状态）。状态枚举共四个：`source` / `no-source` / `verify-only` / `ambiguous`——最后一个是「不能自动判定」（带着完整集群身份但 CA 不在注册表里，或注册表里两套集群共用 CA），此时 `NextAction` 为空，hub 必须按跳过处理并留痕，不许猜一条路走。新增状态时按 §6 第 4 条同时更新 hub 与 agent 的处理分支。

**为什么不能各写一份**：同一问题的两份实现必然漂移，本仓库已发生过——同一身份判据现在散在 `nodefacts/facts.go`（采集）、`move/gates.go`（判定）、`nodeferry-node-join.sh` 的 `chk_identity()`（bash）三处，其中 bash 与 Go 已漂移过（`secondhop_test.go` 就是为钉这类漂移而存在的）。C/S 之后 hub 与 agent 是两个可独立升级的进程，各写一份就只能靠人记。

**为什么不能只在一边**：只在 hub → 窗口内失联时节点无法自决（正是 D3 要消灭的情形）；只在 agent → hub 无法决定该不该开窗口。

**纯函数是硬要求**：agent 崩溃重启后要用**当下采到的事实**重新判一次（不能依赖缓存）；且纯函数可在 U1 阶段用表驱动测试穷举全部状态，不需要任何节点或集群。

## 6. 冻结后的变更规则

1. 六个动作的参数/结果结构体：字段增删改需双方确认
2. 幂等语义（§2 各表）：改变需同步改 U2 与 U3 的实现与测试
3. 凭据生命周期（§3）：任何放松都需重新评估"窗口内只能向前"
4. `Locate` 的状态枚举（§5）：新增状态需同时更新 hub 与 agent 的处理分支
