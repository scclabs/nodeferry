package contract

// 本文件是**节点面**（hub ↔ agent 的 gRPC）在传输层上的显式上限：一条消息最多多大。
//
// 为什么要有它：gRPC 的默认接收上限是 4 MiB，而"默认值"不表达任何意图——既不说明谁量过
// 合法载荷，也不说明超了该发生什么。审计要的是"这个数是我们选的"，不是"库的默认恰好够用"。
// 因此这个值由 hub 服务端（MaxRecvMsgSize / MaxSendMsgSize）与 agent 客户端
// （MaxCallRecvMsgSize / MaxCallSendMsgSize）**引用同一个常量**，两侧不可能漂移。
//
// 取值依据（proto.Size() 实测，用真实 wire 类型构造"最大合法形态"）：
//
//	消息                                             实测大小
//	hub → agent  prep 参数（RuntimeConfig）           6.1 KiB（真实形态）/ 110 KiB（放大形态）
//	agent → hub  facts 结果                           0.6 KiB（满字段样本）/ 6.2 KiB（放大形态）
//	agent → hub  ReportState（进度补报，带结果）       37 KiB（放大：6 条都带 facts 结果）
//	agent → hub  Enroll / Renew（CSR 与证书链 PEM）    ≤ 2.8 KiB
//	agent → hub  Hello（含身份摘要）                   ≤ 0.9 KiB
//
// 放大形态的取法：prep 的 config.toml 取 64 KiB（控制面上常见的 containerd 配置量级是几 KiB，
// 这里按 64 KiB 压测）+ 50 个 certs.d 前缀各约 1 KiB（实际通常 1–3 个）；facts 取 40 个 sysctl、
// 80 个 CNI 插件、80 个 device socket、64 个代理 upstream（实际各项都是个位到十几个）。
//
// 因此 1 MiB 比实测最大合法载荷（110 KiB）大约 9 倍，也远低于 gRPC 的 4 MiB 默认值——
// 它是一条**真正收紧过、仍留足余量**的线：合法流量不会因此失败，而一条异常/恶意的大消息
// 在解析与分配内存之前就被拒（对端收到 ResourceExhausted）。
//
// 注意适用范围：这是**节点面**的数。本机提交面（unix socket，`Status` / `Watch`）的载荷
// 结构完全不同（一个批次可达数千节点的进度与结果），不引用这个常量，也不共用这个数。
const MaxNodeMessageBytes = 1 << 20 // 1 MiB
