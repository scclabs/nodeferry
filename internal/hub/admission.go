package hub

import (
	"context"
	"crypto/x509"
	"net"

	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials"
	"google.golang.org/grpc/peer"
	"google.golang.org/grpc/status"

	"github.com/scclabs/nodeferry/internal/identity"
)

// enrollFullMethod 是入网 RPC 的全名。
//
// 用方法名而不是"某个 handler 内部自己判断"，是因为放行规则必须在**所有 RPC 之前**
// 统一生效：漏一个 RPC 就等于在入网口上开了一道门（契约 §2.2 第 2 条）。
const enrollFullMethod = "/nodeferry.v1.NodeAgent/Enroll"

// peerCert 取出这条连接上**已通过链校验**的客户端证书。
//
// 关键在"已校验"：`VerifiedChains` 为空表示这张证书没有被任何受信 CA 签过，或者
// 对端根本没出示证书（入网首跳）。两种情况的处置完全不同，所以本函数返回的是
// (证书, 是否有已校验链) 这个二元组，而不是"尽力猜一张证书"。
func peerCert(ctx context.Context) (*x509.Certificate, bool) {
	p, ok := peer.FromContext(ctx)
	if !ok || p.AuthInfo == nil {
		return nil, false
	}
	tlsInfo, ok := p.AuthInfo.(credentials.TLSInfo)
	if !ok {
		return nil, false
	}
	chains := tlsInfo.State.VerifiedChains
	if len(chains) == 0 || len(chains[0]) == 0 {
		return nil, false
	}
	return chains[0][0], true
}

// peerMachineID 取这条连接的身份（证书 SAN 里的 machine-id）。
//
// 证书合法但 SAN 里没有 machine-id 时返回 false：那种证书不构成本系统的身份，
// 不能"退一步用 CN 或对端地址顶上"（契约 §2.1 的唯一口径是 SAN 里的 URI）。
func peerMachineID(ctx context.Context) (string, bool) {
	cert, ok := peerCert(ctx)
	if !ok {
		return "", false
	}
	id, err := identity.MachineIDFromCert(cert)
	if err != nil {
		return "", false
	}
	return id, true
}

// peerAddr 取对端地址（用于在线视图与日志）。
func peerAddr(ctx context.Context) string {
	p, ok := peer.FromContext(ctx)
	if !ok || p.Addr == nil {
		return ""
	}
	return p.Addr.String()
}

// peerIP 取对端 IP（网段门禁与"防串台"用）。
func peerIP(ctx context.Context) net.IP {
	addr := peerAddr(ctx)
	if addr == "" {
		return nil
	}
	host, _, err := net.SplitHostPort(addr)
	if err != nil {
		return nil
	}
	return net.ParseIP(host)
}

// admitUnary / admitStream 把准入判据套在每个 RPC 上。
//
// 为什么用拦截器而不是在每个 handler 里各写一遍：准入是"要么全过、要么全拒"的横切
// 规则，写在 handler 里就会随新增 RPC 而漏（而漏掉的那一个通常正是最不该漏的那个）。
func (s *Server) admitUnary(ctx context.Context, req any, info *grpc.UnaryServerInfo, handler grpc.UnaryHandler) (any, error) {
	if err := s.admit(ctx, info.FullMethod); err != nil {
		return nil, err
	}
	return handler(ctx, req)
}

func (s *Server) admitStream(srv any, ss grpc.ServerStream, info *grpc.StreamServerInfo, handler grpc.StreamHandler) error {
	if err := s.admit(ss.Context(), info.FullMethod); err != nil {
		return err
	}
	return handler(srv, ss)
}

// admit 是连接准入的唯一判据（契约 §2.1 第二处校验）。
//
// 两条规则：
//
//   - **只有 Enroll 允许没有已校验链**。除它以外的 RPC 在这条路径上一律拒绝：
//     入网首跳的 agent 手里还没有证书，它能做的事只有"凭 token 换证书"这一件。
//   - 其余 RPC 必须带**已校验链**，其 SAN 里的 machine-id 还要在预登记名单内、
//     不在拒绝名单内（`Identity.CanAccept`，拒绝优先）。
func (s *Server) admit(ctx context.Context, fullMethod string) error {
	cert, verified := peerCert(ctx)

	if fullMethod == enrollFullMethod {
		if verified {
			return status.Error(codes.FailedPrecondition,
				"这条连接已经带着一张受信的客户端证书：Enroll 只在**还没有身份**时用（契约 §2.2 第 2 条）。"+
					"若证书快到期或需要换密钥，走 Renew；若本机证书还在却想重新入网，先删掉本地 pki 下的证书与私钥再启动")
		}
		return nil
	}

	if !verified {
		return status.Errorf(codes.Unauthenticated,
			"%s：这条连接没有可校验的客户端身份（没有证书，或证书不由本 hub 的 CA 签发）。"+
				"未入网的 agent 只能调 Enroll；已入网的 agent 请检查 agent.yaml 里的 pki.cert/pki.key 与 trustAnchor.caCert 是否成对且未过期",
			fullMethod)
	}

	machineID, err := identity.MachineIDFromCert(cert)
	if err != nil {
		// 证书链合法但 SAN 里没有我们的身份 URI：它可能是"同一个 CA 签的别的东西"，
		// 也可能是一张手工签错的证书。两种情况都不该进任何动作。
		return status.Errorf(codes.PermissionDenied,
			"%s：对端证书里没有 nodeferry 的身份（SAN 里缺少 URI:nodeferry://node/<machine-id>）：%v", fullMethod, err)
	}
	node, ok := s.cfg.Identity.CanAccept(machineID)
	if !ok {
		return status.Errorf(codes.PermissionDenied,
			"%s：machine-id %s 未通过准入（不在 identity.enrolled 名单内，或已被 identity.revoked 拦下）。"+
				"名单在 nodeferry.yaml 里：先登记这台机器，或在拒绝名单里核对是否是退役节点", fullMethod, machineID)
	}
	s.log.Debug("admission passed", "method", fullMethod, "machineId", machineID, "name", node.Name)
	return nil
}
