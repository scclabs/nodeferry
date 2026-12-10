package hub

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/scclabs/nodeferry/internal/contract"
	"github.com/scclabs/nodeferry/internal/identity"
	"github.com/scclabs/nodeferry/internal/nodefacts"
	"github.com/scclabs/nodeferry/internal/version"
	"github.com/scclabs/nodeferry/internal/wire"
)

// Hello 处理连路上的第一次交互：版本协商 + 把会话记进在线视图（契约 §3.1）。
//
// 它同时是"这条连路上是谁"的声明点：证书身份与 Hello 里的 machine-id 必须一致，
// 否则拒绝——准入用的是证书，而后续所有判断（派发、对账）用的都是会话里的身份，
// 两者不一致就等于让证书身份形同虚设。
func (s *Server) Hello(ctx context.Context, req *wire.HelloRequest) (*wire.HelloResponse, error) {
	certID, ok := peerMachineID(ctx)
	if !ok {
		return nil, status.Error(codes.Unauthenticated, "Hello must use mTLS: this connection has no verifiable client identity")
	}
	reqID, err := identity.CanonicalMachineID(req.GetMachineId())
	if err != nil {
		return nil, status.Errorf(codes.InvalidArgument, "machine-id in Hello is invalid: %v", err)
	}
	if reqID != certID {
		return nil, status.Errorf(codes.PermissionDenied,
			"machine-id %s claimed in Hello does not match %s in the certificate: identity comes from the certificate, false claims are rejected", reqID, certID)
	}

	resp := s.negotiate(req)
	if !resp.GetAccepted() {
		s.log.Warn("rejected agent connection", "machineId", certID, "agentVersion", req.GetBinaryVersion(),
			"protocol", protocolText(req), "reason", resp.GetReason())
		return resp, nil
	}

	node, _ := s.cfg.Identity.CanAccept(certID)
	// 身份摘要只做记录，**不参与准入**：准入用的是证书里的 machine-id 与名单
	// （上面几步已经做完）。摘要是给人看的快照，让它可以影响准入等于给节点开了一条
	// "自己声明自己属于谁"的路。
	s.sessions.hello(certID, node.Name, peerAddr(ctx), req.GetBinaryVersion(), identityOf(req.GetIdentity()))
	s.log.Info("agent connected", "machineId", certID, "name", node.Name, "addr", peerAddr(ctx),
		"agentVersion", req.GetBinaryVersion(), "identity", identityLogText(req.GetIdentity()))
	return resp, nil
}

// identityOf 把线上的身份摘要换成内部类型。
//
// 缺失（老 agent）返回零值：CollectedAt 为零就是"没上报"的正标记，contract.DeriveMembership
// 据此给 unknown，而不是把它当成"一台什么都没有的新机器"。
func identityOf(in *wire.NodeIdentity) nodefacts.Identity {
	if in == nil {
		return nodefacts.Identity{}
	}
	return nodefacts.Identity{
		CollectedAt:     time.Unix(in.GetCollectedAtUnix(), 0),
		CAFingerprint:   in.GetCaFingerprint(),
		KubeletConf:     in.GetKubeletConf(),
		ClientCertCN:    in.GetClientCertCn(),
		KubeletActive:   in.GetKubeletActive(),
		ProxyUpstreams:  in.GetProxyUpstreams(),
		JoinSpecPresent: in.GetJoinSpecPresent(),
	}
}

// maxLogUpstreams 是日志里 upstreams 列表的上限（字节）：故障或恶意 agent 上报的长列表不许撑大日志行。
const maxLogUpstreams = 512

// identityLogText 把摘要压成一行日志（排障时要能一眼看出"它自报的是谁"）。
func identityLogText(in *wire.NodeIdentity) string {
	if in == nil {
		return "not reported"
	}
	return fmt.Sprintf("ca=%s kubeletConf=%t clientCert=%t upstreams=%s joinSpec=%t",
		shortFingerprint(in.GetCaFingerprint()), in.GetKubeletConf(), in.GetClientCertCn() != "",
		capLogList(in.GetProxyUpstreams(), maxLogUpstreams), in.GetJoinSpecPresent())
}

// capLogList 用 "," 拼接列表；超过 limit 字节时截断，并以 …(+N more) 标明未显示的元素个数。
// 截断可能切开多字节字符：残缺字节不是合法 UTF-8，needsQuoting 对它不触发引号转义，因此原样写出；
// 它不含换行，行结构仍不被破坏。
func capLogList(items []string, limit int) string {
	joined := strings.Join(items, ",")
	if len(joined) <= limit {
		return joined
	}
	shown := strings.TrimSuffix(joined[:limit], ",")
	return fmt.Sprintf("%s…(+%d more)", shown, len(items)-(strings.Count(shown, ",")+1))
}

// shortFingerprint 把长指纹截短，便于日志里人眼核对（空值原样返回）。
func shortFingerprint(fp string) string {
	if len(fp) <= 12 {
		return fp
	}
	return fp[:12] + "…"
}

// protocolText 把 Hello 里的协议两段拼回 "major.minor"（日志与提示用）。
//
// proto 把协议拆成两个 uint32 而不是一个字符串：这样"版本号不是字符串"在类型上就成立，
// 解析失败这条路根本不存在。这里只在**展示**时拼回文本。
func protocolText(req *wire.HelloRequest) string {
	return version.ProtocolVersion{Major: int(req.GetProtocolMajor()), Minor: int(req.GetProtocolMinor())}.String()
}

// negotiate 是版本协商的唯一实现（契约 §3.1）。
//
// 三条判据，方向各不相同，别合并成一条：
//
//   - **协议 major 必须相等**：major 变了意味着信封语义变了，任何一方都不该猜。
//   - **agent 低于 hub 的最低支持版本 → 拒绝并回报最低版本**：让运维一眼看出该升到哪个版本。
//   - **agent 高于 hub → 也拒绝**：新 agent 可能带着 hub 不认识的字段与语义来，
//     而 hub 是决策方——用旧判断处理新语义，比连不上更危险。
func (s *Server) negotiate(req *wire.HelloRequest) *wire.HelloResponse {
	minVersion, err := s.cfg.EffectiveMinAgentVersion(version.Version)
	if err != nil {
		// 配置校验会先拦下这种写法；能走到这里说明配置是绕过校验塞进来的。
		// 拒绝连接并说明原因，比"用一段猜出来的最低版本"放行安全。
		return &wire.HelloResponse{
			HubBinaryVersion: version.Version,
			Reason:           "hub's own minimum agent version config is unavailable: " + err.Error(),
		}
	}
	hubProto := version.CurrentProtocol()
	resp := &wire.HelloResponse{
		MinSupportedBinaryVersion: minVersion,
		HubBinaryVersion:          version.Version,
		HubProtocolMajor:          uint32(hubProto.Major),
		HubProtocolMinor:          uint32(hubProto.Minor),
	}

	peerProto := version.ProtocolVersion{Major: int(req.GetProtocolMajor()), Minor: int(req.GetProtocolMinor())}
	if !peerProto.Compatible(hubProto) {
		resp.Reason = "protocol major mismatch (agent=" + peerProto.String() + ", hub=" + hubProto.String() +
			"): a change in major means the envelope semantics changed; neither side should guess its way forward"
		return resp
	}
	agentVersion := req.GetBinaryVersion()
	cmp, err := version.Compare(agentVersion, minVersion)
	if err != nil {
		resp.Reason = "cannot parse agent version (" + agentVersion + "): " + err.Error()
		return resp
	}
	if cmp < 0 {
		resp.Reason = "agent version " + agentVersion + " is below the hub's minimum supported version " + minVersion
		return resp
	}
	if cmp, err := version.Compare(agentVersion, version.Version); err == nil && cmp > 0 {
		resp.Reason = "agent version " + agentVersion + " is above hub version " + version.Version +
			": a newer agent may carry semantics the hub does not understand; upgrade the hub before the agent"
		return resp
	}
	resp.Accepted = true
	return resp
}

// Heartbeat 收一次心跳，只刷新在线视图。
//
// 心跳不携带任何"要做什么"的信息：动作与状态各走各的（`ActionChannel` / `ReportState`）。
// 把进度塞进心跳会让"离线"与"动作卡住"无法区分。
func (s *Server) Heartbeat(ctx context.Context, req *wire.HeartbeatRequest) (*wire.HeartbeatResponse, error) {
	certID, ok := peerMachineID(ctx)
	if !ok {
		return nil, status.Error(codes.Unauthenticated, "Heartbeat must use mTLS")
	}
	// 请求体里的 machine-id 与证书不一致时按证书处理并留痕：心跳只回答"谁还活着"，
	// 为它拒整条连接反而会掩盖真正的入网/权限问题。
	if reqID, err := identity.CanonicalMachineID(req.GetMachineId()); err != nil || reqID != certID {
		s.log.Warn("heartbeat machine-id does not match certificate", "certMachineId", certID, "declared", req.GetMachineId())
	}
	if !s.sessions.heartbeat(certID) {
		// 会话不在视图里通常是两种情况：hub 刚重启（心跳比 Hello 先到），
		// 或这条连接已被重连替换。proto 的心跳响应里没有"请你补报"这种字段，
		// 因此这里只留痕——agent 的 Hello 与 ReportState 是独立调用，各自会到。
		s.log.Debug("heartbeat from unknown session", "machineId", certID, "addr", peerAddr(ctx))
	}
	return &wire.HeartbeatResponse{HubBinaryVersion: version.Version}, nil
}

// ReportState 收下 agent 重连后补报的本地进度（契约 §3.5）。
//
// 除了存进在线视图，它还**对账批次进度**（切片2 的断连对账，见 reconcile.go）：
// hub 记 unknown 的动作、以及两侧记录不一致的动作，都以节点补报为准并留痕。
// 存之前先做**取值校验**（contract.DecodeStates）：非法状态字一律拒绝，
// 不猜成 pending——状态字是 hub 后续判断的输入，"猜"会把不确定性变成错误决策。
func (s *Server) ReportState(ctx context.Context, req *wire.ReportStateRequest) (*wire.ReportStateResponse, error) {
	certID, ok := peerMachineID(ctx)
	if !ok {
		return nil, status.Error(codes.Unauthenticated, "ReportState must use mTLS")
	}
	states, err := contract.DecodeStates(req.GetStates())
	if err != nil {
		return nil, status.Errorf(codes.InvalidArgument, "reported local progress has an invalid value: %v", err)
	}
	if !s.sessions.setReported(certID, states) {
		return nil, status.Errorf(codes.FailedPrecondition,
			"this agent (machine-id %s) is not in the hub's online view yet: call Hello before reporting progress (the view is empty after a hub restart)", certID)
	}
	// 对账：把补报当成"这台机器自己动没动手"的权威，覆盖 hub 记的 unknown
	//（断连时唯一能拿到的真相，见 reconcile.go）。
	updated, mismatched, orphan := s.batches.reconcile(certID, states)
	// 断连补删：补报里若 cutover 成功而源集群登记还在，补上正常路径漏掉的删除。
	s.pruneOrphansAfterReconcile(ctx, certID, states)
	if mismatched > 0 {
		// 两侧都是终态而不一致：以节点为准，但这是一条必须被看到的线索
		//（重放、或是两侧对动作归属的理解不同）。
		s.log.Warn("progress report disagrees with hub records: overwritten by node state",
			"machineId", certID, "mismatched", mismatched, "updated", updated, "orphan", orphan)
	}
	s.log.Info("received local progress report", "machineId", certID, "actions", len(states),
		"reconciled", updated, "mismatched", mismatched, "orphan", orphan)
	return &wire.ReportStateResponse{Accepted: true}, nil
}

// ReportIdentity 收一次**会话中途**的身份重新声明（契约 §3.2 的补充）。
//
// 它存在的唯一理由：身份会在动作里被改写（cutover 清身份、join 装新身份、reset 清场），而 Hello
// 只在连接建立时报一次——一条常驻连接可以跨越很多次搬运，于是 hub 手里的归属会停在搬之前
// （真机 2026-11-15：刚搬走的机器在 status/nodes 里仍显示旧集群，冷却判据因此没有输入、
// 可迁移还被判成"是"）。靠断开重连能让 Hello 重报，但那条路会把动作流一起废掉——搬运中途断流
// 会让后续动作发不下去。这条 RPC 只更新视图里的那一格，不碰连接。
//
// 采纳与否按采集时刻**单调**决定（见 sessions.updateIdentity）：乱序/重试送来的旧摘要会被拒，
// 并如实回给节点（accepted=false），让"我这次声明到底生效没有"在节点日志里就能读出来。
func (s *Server) ReportIdentity(ctx context.Context, req *wire.IdentityReport) (*wire.IdentityReportResponse, error) {
	certID, ok := peerMachineID(ctx)
	if !ok {
		return nil, status.Error(codes.Unauthenticated, "ReportIdentity must use mTLS: this connection has no verifiable client identity")
	}
	// 与 Hello 同一条纪律：身份以证书为准，请求体里的 machine-id 只做一致性核对。
	if reqID, err := identity.CanonicalMachineID(req.GetMachineId()); err != nil {
		return nil, status.Errorf(codes.InvalidArgument, "machine-id in ReportIdentity is invalid: %v", err)
	} else if reqID != certID {
		return nil, status.Errorf(codes.PermissionDenied,
			"machine-id %s claimed by ReportIdentity does not match %s in the certificate: identity comes from the certificate, false claims are rejected", reqID, certID)
	}
	id := identityOf(req.GetIdentity())
	if !id.HasCollectedAt() {
		// 没带采集时刻不是"这台没有身份"，而是"这次声明没有内容"：把它当成没有身份，
		// 会把一台正常机器在视图里抹成未接入——那是另一类谎言。
		return nil, status.Error(codes.InvalidArgument,
			"ReportIdentity digest has no collection timestamp (collected_at_unix = 0): this claim has no content and is not treated as 'no identity'")
	}
	accepted := s.sessions.updateIdentity(certID, id)
	// 被拒（送上来的比手里的旧）也要留痕：它说明上报方手里那份已经过期。
	s.log.Info("received identity re-declaration", "machineId", certID, "accepted", accepted,
		"collectedAtUnix", id.CollectedAt.Unix(), "identity", identityLogText(req.GetIdentity()))
	return &wire.IdentityReportResponse{Accepted: accepted}, nil
}

// ActionChannel 是动作下发与回执的唯一通道（契约 §1、§2）。
//
// 这条流是**长连接**：agent 一上线就建立，直到进程退出或网络断开。hub 在派发时
// 从在线视图里取它，因此这里要做三件事：挂上视图、跑唯一的读循环、断开时摘下来。
//
// "唯一的读循环"是硬约束：`contract.GRPCChannel.Run` 退出前不许有人再读这条流，
// 否则回执会被读到一半、对不上号。因此 attach 失败（已有流）时直接拒绝第二条流，
// 而不是"再开一个通道"。
func (s *Server) ActionChannel(stream wire.NodeAgent_ActionChannelServer) error {
	ctx := stream.Context()
	machineID, ok := peerMachineID(ctx)
	if !ok {
		return status.Error(codes.Unauthenticated, "ActionChannel must use mTLS")
	}
	// batchID 先留空：agent 常驻，而批次是**事后**才有的（见 contract.GRPCChannel.SetBatchID）。
	ch := contract.NewGRPCChannel(stream, "")
	if !s.sessions.attachChannel(machineID, ch) {
		return status.Errorf(codes.AlreadyExists,
			"machine-id %s already has an action stream: only one per connection (two readers would make receipt ownership a matter of luck)", machineID)
	}
	defer s.sessions.detachChannel(machineID, ch)

	s.log.Info("action stream established", "machineId", machineID, "addr", peerAddr(ctx))
	err := ch.Run(ctx)
	if n := ch.Unmatched(); n > 0 {
		// 对不上号的回执意味着"hub 这边没有等这个 actionId 的人"——批次被取消、
		// 或 hub 重启过。丢了是**安全**的（节点有本地事实、幂等键在节点上），
		// 但必须留痕：否则将来"动作发下去了却没有结果"会无从查起。
		s.log.Warn("dropped action receipts with no matching action", "machineId", machineID, "count", n)
	}
	if err != nil && !errors.Is(err, context.Canceled) && !errors.Is(err, contract.ErrChannelClosed) {
		s.log.Warn("action stream ended abnormally", "machineId", machineID, "err", err)
		return err
	}
	s.log.Info("action stream ended", "machineId", machineID)
	return nil
}
