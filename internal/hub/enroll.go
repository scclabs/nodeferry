package hub

import (
	"context"
	"crypto/sha256"
	"crypto/x509"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/scclabs/nodeferry/internal/identity"
	"github.com/scclabs/nodeferry/internal/wire"
)

// ClientCertValidity 是签发给 agent 的客户端证书有效期。
//
// 1 年（8760h）与 kubeadm 叶子证书对齐（契约 §2.2 第 3 条）：不是"随手挑的时长"，
// 而是让节点上的两套证书寿命一致——否则 agent 证书先过期会让一台**集群侧完全正常**
// 的节点突然失去被下发的资格，而那种故障看起来像网络问题。
const ClientCertValidity = 8760 * time.Hour

// tokenStore 是 hub 侧的入网凭据台账：**它就是那批投放给节点的 token 文件本身**。
//
// 为什么不另立一份账：每台机器一枚 token，投出去的副本与 hub 手上的原件是同一份内容
// （identity.TokenFile）。再记一份"我发过哪些 token"就等于给同一件事两个事实源，
// 而它们一定会漂移（换了 CA、改了地址、重发过一枚）。这里按 machine-id 找原件，
// 找不到就是"这台机器没人给它发过凭据"。
//
// 唯一必须留在内存里的是**归属关系**（token ID → machine-id）：它只拦一种情形——同一枚
// token 出现在两台机器的原件里。正常情况下不会发生（ID 随机，每台机器各自生成），只可能是
// 有人手工复制了原件。它**不是一次性保护**：同一台机器可以反复使用它（见 Verify）。
// 丢了会怎样：hub 重启后，被复制出去的那一份对另一台机器重新可用。这不构成攻击路径：
// Verify 要求 token 与被声称的 machine-id 自己的原件一致，拿到 A 的 token 无法让 B 通过校验。
type tokenStore struct {
	dir string

	mu       sync.Mutex
	consumed map[string]string // token ID → machine-id（先到先得）
}

func newTokenStore(dir string) *tokenStore {
	return &tokenStore{dir: dir, consumed: make(map[string]string)}
}

// Path 返回某台机器的入网凭据原件路径。
func (t *tokenStore) Path(machineID string) (string, error) {
	id, err := identity.CanonicalMachineID(machineID)
	if err != nil {
		return "", err
	}
	return filepath.Join(t.dir, id+".yaml"), nil
}

// Verify 校验一次入网请求带的 token。
//
// 判据四条：原件在、内容能解析、token 与原件逐字节一致（常量时间比较）、
// 这枚 token 没被**另一台**机器用掉。同机重复使用是允许的——那正是契约 §2.4
// 要求的"重新入网与首次入网同一条路径"（重装、丢私钥时凭据来源必须可重复获取）。
func (t *tokenStore) Verify(machineID, tokenStr string) error {
	path, err := t.Path(machineID)
	if err != nil {
		return err
	}
	tf, err := identity.LoadTokenFile(path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return fmt.Errorf("this machine has no unused enrollment credential (%s not found): first run `nodeferry hub token issue --machine-id %s` on the hub, "+
				"deliver the generated %s to the node (cloud-init / platform metadata), or check whether the machine-id was written for a different machine", path, machineID, path)
		}
		return err
	}
	want, err := identity.ParseToken(tf.Token)
	if err != nil {
		return fmt.Errorf("the token in the enrollment credential file %s is invalid: %w", path, err)
	}
	got, err := identity.ParseToken(tokenStr)
	if err != nil {
		// 不把解析细节回给对端也能排障：错误文本里只有格式问题，没有凭据内容。
		return fmt.Errorf("the token format in the request is invalid: %w", err)
	}
	if !want.Equal(got) {
		return fmt.Errorf("token does not match this machine's enrollment credential: check whether the %s delivered to the node is this one", path)
	}

	t.mu.Lock()
	defer t.mu.Unlock()
	if owner, used := t.consumed[want.ID]; used && owner != machineID {
		return fmt.Errorf("this credential was already used by another machine (%s): each machine gets one; reissue one for %s (`nodeferry hub token issue`)",
			owner, machineID)
	}
	t.consumed[want.ID] = machineID
	return nil
}

// Issue 为某台机器生成一枚入网凭据并落到 hub 侧的原件目录。
//
// 文件内容就是节点要收到的那一份（identity.TokenFile）：hub 地址、token、hub CA
// 证书与指纹。因此"投放"这一步不需要第二个工具——把这份文件放到节点上即可。
func (t *tokenStore) Issue(machineID, hubAddr string, caPEM []byte, caFingerprint string, force bool) (identity.TokenFile, string, error) {
	path, err := t.Path(machineID)
	if err != nil {
		return identity.TokenFile{}, "", err
	}
	id, _ := identity.CanonicalMachineID(machineID)
	if !force {
		if _, err := os.Stat(path); err == nil {
			return identity.TokenFile{}, path, fmt.Errorf("enrollment credential %s already exists: it may already be delivered to a node, and overwriting it would invalidate the copy on that node. "+
				"To replace it deliberately, add --force (and deliver the new one afterwards)", path)
		} else if !errors.Is(err, os.ErrNotExist) {
			return identity.TokenFile{}, path, fmt.Errorf("check whether %s exists failed: %w", path, err)
		}
	}
	tok, err := identity.NewToken()
	if err != nil {
		return identity.TokenFile{}, path, err
	}
	tf := identity.TokenFile{
		Hub:           hubAddr,
		Token:         tok.String(),
		CACertPEM:     string(caPEM),
		CAFingerprint: caFingerprint,
		MachineID:     id,
	}
	if err := tf.Validate(); err != nil {
		// 自己刚拼的东西校验不过 = 编程错误（例如 CA 证书为空），必须当场炸，
		// 不能把一份不可用的凭据投出去再让节点报"信任锚为空"。
		return identity.TokenFile{}, path, fmt.Errorf("the generated enrollment credential is itself invalid: %w", err)
	}
	if err := tf.Save(path); err != nil {
		return identity.TokenFile{}, path, err
	}
	return tf, path, nil
}

// Issued 返回 hub 侧已有原件的 machine-id 列表（供 `hub token list` 之类的排障）。
func (t *tokenStore) Issued() ([]string, error) {
	entries, err := os.ReadDir(t.dir)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, nil
		}
		return nil, fmt.Errorf("read enrollment credential directory %s failed: %w", t.dir, err)
	}
	var out []string
	for _, e := range entries {
		name := e.Name()
		if e.IsDir() || !strings.HasSuffix(name, ".yaml") {
			continue
		}
		out = append(out, strings.TrimSuffix(name, ".yaml"))
	}
	sort.Strings(out)
	return out, nil
}

// issuance 是一次已签发证书的记录。
//
// 它只活在内存里，用途有两个：同一 CSR 的重放要回报**同一张**证书（契约 §2.2 第 4 条、
// §2.3 的幂等），以及告诉调用方"这台机器此前已经有身份了"（already_enrolled）。
// 丢了会怎样：重放会签出一张新证书（同密钥、同 SAN，功能等价），already_enrolled 变 false。
// 两者都不影响正确性，因此它不需要落盘。
type issuance struct {
	certPEM  []byte
	notAfter time.Time
	pubFP    string
}

type issuances struct {
	mu        sync.Mutex
	byMachine map[string]issuance
}

func newIssuances() *issuances { return &issuances{byMachine: make(map[string]issuance)} }

// replay 返回与给定公钥匹配的那次签发（同一 CSR 的重放）。
func (i *issuances) replay(machineID, pubFP string) (issuance, bool) {
	i.mu.Lock()
	defer i.mu.Unlock()
	rec, ok := i.byMachine[machineID]
	if !ok || rec.pubFP != pubFP {
		return issuance{}, false
	}
	return rec, true
}

// seen 报告这台机器此前有没有签发记录（用于 already_enrolled）。
func (i *issuances) seen(machineID string) bool {
	i.mu.Lock()
	defer i.mu.Unlock()
	_, ok := i.byMachine[machineID]
	return ok
}

func (i *issuances) record(machineID string, rec issuance) {
	i.mu.Lock()
	defer i.mu.Unlock()
	i.byMachine[machineID] = rec
}

// IssueEnrollmentToken 为某台机器签发一枚入网凭据（CLI `hub token issue` 的实现）。
//
// 两道前提检查都发生在这里，而不是等 agent 来入网时才报错：先要这台机器在预登记
// 名单里（否则签出来的凭据一定会被准入拦下），且 hub 自己得先有 CA。
func (s *Server) IssueEnrollmentToken(machineID string, force bool) (identity.TokenFile, string, error) {
	id, err := identity.CanonicalMachineID(machineID)
	if err != nil {
		return identity.TokenFile{}, "", fmt.Errorf("invalid machine-id: %w", err)
	}
	node, ok := s.policy().identity.CanAccept(id)
	if !ok {
		return identity.TokenFile{}, "", fmt.Errorf("machine-id %s is not admitted (not in identity.enrolled, or blocked by identity.revoked): "+
			"first register it in identity.enrolled in nodeferry.yaml, then issue the credential; otherwise the credential will be refused on the node too", id)
	}
	fp, err := identity.Fingerprint(s.caPEM)
	if err != nil {
		return identity.TokenFile{}, "", fmt.Errorf("compute hub CA fingerprint failed: %w", err)
	}
	tf, path, err := s.tokens.Issue(id, s.cfg.Listen.Addr(), s.caPEM, fp, force)
	if err != nil {
		return identity.TokenFile{}, path, err
	}
	s.log.Info("enrollment credential issued", "machineId", id, "name", node.Name, "path", path)
	return tf, path, nil
}

// EnrollmentTokens 列出已经签出凭据的 machine-id（CLI `hub token list` 用）。
//
// 只列 machine-id、不回 token 本身：token 是凭据，它的唯一合法去向是 0600 的原件文件
// 与投放给节点的那份副本，从不经过 stdout（stdout 会进日志、进工单、进聊天记录）。
func (s *Server) EnrollmentTokens() ([]string, error) { return s.tokens.Issued() }

// EnsureEnrollmentToken 保证某台机器有一枚可用的入网凭据，并返回原件路径（幂等）。
//
// 与 IssueEnrollmentToken 的差别只在“已存在时怎么办”：`hub token issue` 是人工操作，
// 已存在就报错让人决定（覆盖会让节点上那份作废）；`agent install` 是批量、可重跑的，
// 它要的是“把该有的凭据备好”——已存在就沿用（那枚 token 本来就是给这台机器的，
// 同机重复使用是允许的，见 tokenStore.Verify）。
//
// 原件存在但读不出来（内容坏了、权限不对）时报错而不是重签：凭据是安全物件，
// 静默覆盖会把“有人在动 hub 上的凭据目录”这件事盖掉。
func (s *Server) EnsureEnrollmentToken(machineID string) (identity.TokenFile, string, error) {
	id, err := identity.CanonicalMachineID(machineID)
	if err != nil {
		return identity.TokenFile{}, "", fmt.Errorf("invalid machine-id: %w", err)
	}
	path, err := s.tokens.Path(id)
	if err != nil {
		return identity.TokenFile{}, "", err
	}
	switch tf, err := identity.LoadTokenFile(path); {
	case err == nil:
		return tf, path, nil
	case errors.Is(err, os.ErrNotExist):
		return s.IssueEnrollmentToken(id, false)
	default:
		return identity.TokenFile{}, path, fmt.Errorf("read existing enrollment credential %s failed: %w", path, err)
	}
}

// Enroll 处理首次入网（契约 §2.2）。
//
// 校验顺序刻意与契约一致，且**每一条失败都给出可照做的下一步**——入网失败是
// "500 台节点第一次上线"时最常遇到的错误，错误文本就是运维文档。
func (s *Server) Enroll(ctx context.Context, req *wire.EnrollRequest) (*wire.EnrollResponse, error) {
	machineID, err := identity.CanonicalMachineID(req.GetMachineId())
	if err != nil {
		return nil, status.Errorf(codes.InvalidArgument, "invalid machine-id in the enrollment request: %v", err)
	}
	node, ok := s.policy().identity.CanAccept(machineID)
	if !ok {
		return nil, status.Errorf(codes.PermissionDenied,
			"machine-id %s is not admitted (not in identity.enrolled, or blocked by identity.revoked): this is the first step of enrollment, "+
				"an unregistered machine gets no certificate", machineID)
	}
	if err := s.checkPeerSegment(ctx, "enroll", machineID); err != nil {
		return nil, err
	}
	if err := s.tokens.Verify(machineID, req.GetToken()); err != nil {
		return nil, status.Errorf(codes.Unauthenticated, "enrollment credential check failed: %v", err)
	}
	pubFP, err := csrPublicKeyFingerprint(req.GetCsrPem())
	if err != nil {
		return nil, status.Errorf(codes.InvalidArgument, "the CSR in the enrollment request is unusable: %v", err)
	}
	if err := csrIdentityMatches(req.GetCsrPem(), machineID); err != nil {
		return nil, status.Errorf(codes.PermissionDenied, "%v", err)
	}

	// 重放：同一台机器、同一把公钥再来一次 → 回报**同一张**证书，不重新签发。
	if rec, ok := s.issued.replay(machineID, pubFP); ok {
		s.log.Info("enrollment replay: reporting previously issued certificate", "machineId", machineID, "name", node.Name)
		return enrollResponse(rec, s.caPEM, true), nil
	}
	prior := s.issued.seen(machineID)

	certPEM, notAfter, err := s.signClientCSR(req.GetCsrPem())
	if err != nil {
		return nil, status.Errorf(codes.Internal, "issue client certificate failed: %v", err)
	}
	s.issued.record(machineID, issuance{certPEM: certPEM, notAfter: notAfter, pubFP: pubFP})
	s.log.Info("agent client certificate issued", "machineId", machineID, "name", node.Name,
		"addr", peerAddr(ctx), "alreadyEnrolled", prior, "notAfter", notAfter.UTC().Format(time.RFC3339))
	return enrollResponse(issuance{certPEM: certPEM, notAfter: notAfter, pubFP: pubFP}, s.caPEM, prior), nil
}

// Renew 处理续期（契约 §2.3）：在已建立的 mTLS 上提交 CSR。
//
// 身份取**证书**而不是请求体：请求体是调用方自己填的，证书是本 hub 签发的。
// 两者不一致时以证书为准并直接拒绝——否则一张合法证书就能替另一台机器续期。
func (s *Server) Renew(ctx context.Context, req *wire.RenewRequest) (*wire.RenewResponse, error) {
	cert, ok := peerCert(ctx)
	if !ok {
		return nil, status.Error(codes.Unauthenticated, "renewal must go over mTLS: this connection has no verifiable client certificate")
	}
	certID, err := identity.MachineIDFromCert(cert)
	if err != nil {
		return nil, status.Errorf(codes.PermissionDenied, "the peer certificate has no nodeferry identity: %v", err)
	}
	reqID, err := identity.CanonicalMachineID(req.GetMachineId())
	if err != nil {
		return nil, status.Errorf(codes.InvalidArgument, "invalid machine-id in the renewal request: %v", err)
	}
	if reqID != certID {
		return nil, status.Errorf(codes.PermissionDenied,
			"the machine-id %s in the renewal request does not match %s in the certificate: the certificate is the identity, the request body is not (a valid certificate must not renew for another machine)",
			reqID, certID)
	}
	node, ok := s.policy().identity.CanAccept(certID)
	if !ok {
		return nil, status.Errorf(codes.PermissionDenied,
			"machine-id %s is not admitted (not in identity.enrolled, or blocked by identity.revoked): refusing renewal means refusing this node further actions", certID)
	}
	if err := s.checkPeerSegment(ctx, "renew", certID); err != nil {
		return nil, err
	}
	pubFP, err := csrPublicKeyFingerprint(req.GetCsrPem())
	if err != nil {
		return nil, status.Errorf(codes.InvalidArgument, "the CSR in the renewal request is unusable: %v", err)
	}
	if err := csrIdentityMatches(req.GetCsrPem(), certID); err != nil {
		return nil, status.Errorf(codes.PermissionDenied, "%v", err)
	}
	if rec, ok := s.issued.replay(certID, pubFP); ok {
		s.log.Info("renewal replay: reporting previously issued certificate", "machineId", certID, "name", node.Name)
		return &wire.RenewResponse{ClientCertPem: rec.certPEM, CertNotAfterUnix: rec.notAfter.Unix()}, nil
	}
	certPEM, notAfter, err := s.signClientCSR(req.GetCsrPem())
	if err != nil {
		return nil, status.Errorf(codes.Internal, "issue renewed certificate failed: %v", err)
	}
	s.issued.record(certID, issuance{certPEM: certPEM, notAfter: notAfter, pubFP: pubFP})
	s.log.Info("renewal certificate issued", "machineId", certID, "name", node.Name, "notAfter", notAfter.UTC().Format(time.RFC3339))
	return &wire.RenewResponse{ClientCertPem: certPEM, CertNotAfterUnix: notAfter.Unix()}, nil
}

// signClientCSR 签发一张客户端证书，返回证书 PEM 与到期时刻。
func (s *Server) signClientCSR(csrPEM []byte) ([]byte, time.Time, error) {
	certPEM, err := s.ca.IssueClientFromCSR(csrPEM, ClientCertValidity)
	if err != nil {
		return nil, time.Time{}, err
	}
	leaf, err := identity.ParseCertPEM(certPEM)
	if err != nil {
		return nil, time.Time{}, fmt.Errorf("parse the just-issued certificate failed (CA implementation and parser disagree): %w", err)
	}
	return certPEM, leaf.NotAfter, nil
}

// enrollResponse 拼装入网响应：证书 + 信任锚 + 到期时间 + 是否已入网过。
func enrollResponse(rec issuance, caPEM []byte, alreadyEnrolled bool) *wire.EnrollResponse {
	return &wire.EnrollResponse{
		ClientCertPem:    rec.certPEM,
		CaCertPem:        caPEM,
		CertNotAfterUnix: rec.notAfter.Unix(),
		AlreadyEnrolled:  alreadyEnrolled,
	}
}

// csrPublicKeyFingerprint 算 CSR 公钥的指纹（SPKI DER 的 sha256）。
//
// 用途只有一个：判断"这是不是同一把密钥的**重放**"。用公钥而不是整个 CSR：
// CSR 的自签名是 ECDSA，同一把密钥两次生成的签名不同，拿 CSR 整体做键会让
// "重放"永远判不出来，从而每次都重新签发。
func csrPublicKeyFingerprint(csrPEM []byte) (string, error) {
	csr, err := identity.ParseCSRPEM(csrPEM)
	if err != nil {
		return "", err
	}
	der, err := x509.MarshalPKIXPublicKey(csr.PublicKey)
	if err != nil {
		return "", fmt.Errorf("serialize CSR public key failed: %w", err)
	}
	sum := sha256.Sum256(der)
	return hex.EncodeToString(sum[:]), nil
}

// csrIdentityMatches 核对 CSR 里的 machine-id 与请求声称的是否一致。
//
// 为什么必须查：token 是按 machine-id 发的（"这枚凭据属于这台机器"），而证书身份
// 取自 CSR 的 SAN。若两者可以不一致，一张为 A 发的 token 就能给 B 签出证书——
// 身份绑定在这里被绕过，后面所有按 machine-id 的判断全部失去意义。
func csrIdentityMatches(csrPEM []byte, machineID string) error {
	csr, err := identity.ParseCSRPEM(csrPEM)
	if err != nil {
		return fmt.Errorf("CSR is unusable: %w", err)
	}
	got, err := identity.MachineIDFromCSR(csr)
	if err != nil {
		return fmt.Errorf("the CSR has no nodeferry identity (SAN is missing URI:nodeferry://node/<machine-id>): %w", err)
	}
	if got != machineID {
		return fmt.Errorf("the machine-id %s in the CSR does not match the claimed %s: credentials are issued by machine-id, and signing for a mismatched machine would bypass the identity binding", got, machineID)
	}
	return nil
}

// checkPeerSegment 是"对端 IP 在允许网段"这道门禁（契约 §2.2 第 3 条）。
//
// 它**不承担身份**（身份由 machine-id 承担，契约 §2.1）：它只防"串台"——
// 一枚本该在节点网段使用的凭据从别处被用掉。因此：
//
//   - 配置了网段就强制；
//   - 没配置时不做判断（启动时已 Warn 一次，好让"这道门禁没开"是个可见的事实，
//     而不是一个只有读代码才知道的默认值）。
func (s *Server) checkPeerSegment(ctx context.Context, phase, machineID string) error {
	pol := s.policy()
	if len(pol.allowed) == 0 {
		return nil
	}
	ip := peerIP(ctx)
	if ip == nil {
		return status.Errorf(codes.PermissionDenied, "%s: cannot read the peer IP, while identity.allowedCIDRs is configured (%s): refused", phase, pol.allowedText)
	}
	for _, n := range pol.allowed {
		if n.Contains(ip) {
			return nil
		}
	}
	return status.Errorf(codes.PermissionDenied,
		"%s: peer IP %s (machine-id %s) is not inside identity.allowedCIDRs (%s): this gate prevents a credential being used from another network. "+
			"If this machine should be able to enroll, add its network to nodeferry.yaml", phase, ip, machineID, pol.allowedText)
}
