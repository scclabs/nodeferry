package agent

import (
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"errors"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/scclabs/nodeferry/internal/identity"
	"github.com/scclabs/nodeferry/internal/rolecfg"
	"github.com/scclabs/nodeferry/internal/wire"
)

// renewalThreshold 是续期触发的比例（契约 §2.3：有效期用到约 70% 时自动续期）。
//
// 按"已过时间 / 总时长"算，而不是"剩余时间 < 30%"：这两者在证书刚签发时给出的答案不同
// （前者是"用了 70% 才换"，后者在总时长的 70% 处同样触发，但有效期被改短时前者的判据更稳）。
// 70% 触发意味着还剩 30% 寿命去完成一次续期——即使这次连不上 hub、退避重试几小时，
// 也远在到期之前，因此"续期失败"不会直接变成"节点证书过期集体下线"。
const renewalThreshold = 0.7

// certInspection 是"本地身份现状"的一次快照，供 agent 决定走哪条路。
type certInspection struct {
	// Enrolled 表示证书与私钥都在本地、且能读、且 SAN 与本机 machine-id 一致、且配对、且未过期，
	// 信任锚 CA 也在且可解析（入网所需的工件齐全；dialPipe 每次拨号都要读 CA）。
	Enrolled bool
	// Stale 非空表示这一对文件**已确认坏掉**（"mismatch"：不配对；"expired"：已过期；
	// "incomplete"：只剩一半，或证书/私钥读不了、解析不了；"no-ca" / "bad-ca"：信任锚缺失 / 不是合法 PEM），
	// 它是重新入网时允许覆盖的对象（见 replaceIdentity）。
	Stale string
	// CertPEM / Leaf 是本地证书内容（Enrolled 时有效）。
	CertPEM []byte
	Leaf    *x509.Certificate
}

// inspectIdentity 判断本机是否已经入网。
//
// 以下几件事必须同时成立才算"已入网"：证书与私钥都在、能读、SAN 里的 machine-id == 本机当下值、证书与私钥配对且未过期，且信任锚 CA 在、可解析。
// machine-id 一致这一条是契约 §2.1 的"启动自检"，它拦的是把 A 机器的证书拷到 B 机器上用（或是
// 重装后 machine-id 变了）——那种情况下证书在 TLS 层完全合法，hub 也会按 A 的身份放行，
// 只有在本地拦住才能避免"这台机器以另一台的身份被下发动作"。
//
// 结果三档：两个文件都不存在 → 首次入网；能读出的 machine-id 与本机不符 → 不覆盖（SaveCertKey 挡住，
// 他机身份绝不被覆盖）；其余（只剩一半、读不了/解析不了、不配对、已过期、CA 缺失或不可解析）→ Stale 非空，**已确认不可用**，
// 入网时允许覆盖（见 replaceIdentity）。
func inspectIdentity(cfg rolecfg.Agent, machineID string) certInspection {
	certPEM, certErr := os.ReadFile(cfg.PKI.Cert)
	keyPEM, keyErr := os.ReadFile(cfg.PKI.Key)
	if errors.Is(certErr, os.ErrNotExist) && errors.Is(keyErr, os.ErrNotExist) {
		return certInspection{}
	}
	var leaf *x509.Certificate
	if certErr == nil {
		if l, err := identity.ParseCertPEM(certPEM); err == nil {
			if got, err := identity.MachineIDFromCert(l); err == nil {
				if got != machineID {
					return certInspection{}
				}
				leaf = l
			}
		}
	}
	// 只剩一半，或读不了/解析不了（读不出 machine-id 也算）：无法证明它属于别的机器，且它不能用，判为 incomplete。
	// 覆盖它是安全的：能读出的 machine-id 与本机不符已在上面直接返回，这里只会碰本机配置路径上已不可用的文件。
	if leaf == nil || keyErr != nil {
		return certInspection{Stale: "incomplete"}
	}
	if reason := staleReason(certPEM, keyPEM, leaf, time.Now()); reason != "" {
		return certInspection{Stale: reason}
	}
	// 信任锚是入网工件的第三件：dialPipe 每次拨号都读它，缺失或损坏时节点根本连不上 hub。
	// 与证书/私钥同口径判为 Stale，走同一条覆盖路径自愈（先写 CA，见 replaceIdentity）。
	if reason := trustAnchorStaleReason(cfg.TrustAnchor.CACert); reason != "" {
		return certInspection{Stale: reason}
	}
	return certInspection{Enrolled: true, CertPEM: certPEM, Leaf: leaf}
}

// staleReason 判断一对已存在的证书/私钥是否已经坏掉，返回原因码（"" 表示可用）。
//
// 两条判据都是"握手必然失败"的确定事实：证书与私钥不配对（私钥解析不了也归此类），
// 或证书已过 NotAfter。续期要先有 mTLS，证书过期后无法自愈，只能重新入网。
// 原因码只用于日志，不含任何证书或密钥内容。
func staleReason(certPEM, keyPEM []byte, leaf *x509.Certificate, now time.Time) string {
	if _, err := tls.X509KeyPair(certPEM, keyPEM); err != nil {
		return "mismatch"
	}
	if now.After(leaf.NotAfter) {
		return "expired"
	}
	return ""
}

// trustAnchorStaleReason 判断信任锚 CA 文件是否可用（"" 表示可用）。
//
// 判据与 dial 的 tlsConfig 同口径：读得到、非空、且 AppendCertsFromPEM 能解出至少一张证书。
// 同口径很关键：凡是现在能正常拨号的节点，这里一定判为可用，不会因升级被误判成 Stale。
func trustAnchorStaleReason(path string) string {
	data, err := readTrustAnchor(path)
	if err != nil {
		return "no-ca"
	}
	if !x509.NewCertPool().AppendCertsFromPEM(data) {
		return "bad-ca"
	}
	return ""
}

// certificateRequest 是本机生成的一套"私钥 + CSR"。
type certificateRequest struct {
	Key    *ecdsa.PrivateKey
	KeyPEM []byte
	CSRPEM []byte
}

// newCertificateRequest 生成密钥与 CSR，SAN 是 URI:nodeferry://node/<machine-id>。
//
// 为什么密钥与 CSR 的生成写在这里、而不是调 identity：identity 提供的是**解析、签发与落盘**
// （LoadCA / IssueClientFromCSR / SaveCertKey / ParseKeyPEM），它的 CA 侧签名不需要真实 CSR
// （IssueClient 直接吃公钥）。agent 侧要的还是"生成私钥 + 自签一个 CSR"这十几行，
// 把它塞进 identity 会让那个包多出一份只有 agent 用的入口。落盘、编解码与 SAN 拼装都仍然用
// identity 的实现（SaveCertKey / EncodeKeyPEM / ParseKeyPEM / SANURI），没有第二份口径。
func newCertificateRequest(machineID string) (certificateRequest, error) {
	sanURI, err := identity.SANURI(machineID)
	if err != nil {
		return certificateRequest{}, err
	}
	u, err := url.Parse(sanURI)
	if err != nil {
		return certificateRequest{}, fmt.Errorf("parse identity URI %q failed: %w", sanURI, err)
	}
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return certificateRequest{}, fmt.Errorf("generate private key failed: %w", err)
	}
	der, err := x509.CreateCertificateRequest(rand.Reader, &x509.CertificateRequest{
		Subject: pkix.Name{CommonName: machineID},
		URIs:    []*url.URL{u},
	}, key)
	if err != nil {
		return certificateRequest{}, fmt.Errorf("generate CSR failed: %w", err)
	}
	keyPEM, err := identity.EncodeKeyPEM(key)
	if err != nil {
		return certificateRequest{}, err
	}
	return certificateRequest{
		Key:    key,
		KeyPEM: keyPEM,
		CSRPEM: pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE REQUEST", Bytes: der}),
	}, nil
}

// enroll 走首次入网（契约 §2.2）。
//
// 顺序是刻意的：
//  1. 先把 token 文件读出来并校验（其中的 caCert 与 caFingerprint 若都在，必须互相一致）；
//  2. 用**token 里的 CA** 作信任锚拨号（不是 cfg.TrustAnchor——那是入网成功后才有内容的位置），
//     并把指纹钉死；
//  3. Enroll 拿回证书与 hub 的 CA；
//  4. **先校验响应里的 CA 指纹与信任锚一致**，再把任何东西写盘；
//  5. 落证书/私钥/CA。
//
// 第 4 步的位置是关键：如果先写盘再校验，一次被中间人接管的入网就会把**攻击者的 CA**
// 落到 cfg.TrustAnchor.CACert，从此这台机器把冒充者当 hub。校验放在写入之前，
// 失败时本机磁盘上不多任何东西。
//
// already_enrolled == true **不是失败**（契约 §2.2 第 4 条）：hub 会回放上次签发的证书，
// 这里的处理与首次完全一样；调用方随后按 §2.3 走一次 Renew 拿一张"新鲜"的证书
// （详见 agent.go 里 enrollIdentity 的说明）。
func enroll(ctx context.Context, dial DialFunc, cfg rolecfg.Agent, machineID string, log logger) (*certInspection, error) {
	tokenPath := cfg.TokenFile
	if strings.TrimSpace(tokenPath) == "" {
		return nil, errors.New("first enrollment needs the token file (tokenFile is empty in the config): it is both the enrollment credential and the trust anchor, " +
			"without it the agent knows neither what to enroll with nor whom to trust")
	}
	tf, err := identity.LoadTokenFile(tokenPath)
	if err != nil {
		return nil, err
	}
	// 信任锚：优先用 token 文件里显式写的指纹；没写就按 caCert 现算。
	// 两者都在时 LoadTokenFile 已经核对过一致性，这里不重复实现那条比较。
	anchorFP := strings.ToLower(strings.TrimSpace(tf.CAFingerprint))
	if anchorFP == "" {
		anchorFP, err = identity.Fingerprint([]byte(tf.CACertPEM))
		if err != nil {
			return nil, fmt.Errorf("compute trust-anchor fingerprint from caCert in the token file failed: %w", err)
		}
	}

	// hub 地址：配置里有就用配置的，否则用 token 文件里的。
	// 为什么允许配置覆盖：token 文件是随机器投放的，而 hub 地址可能因迁移而变化；
	// 配置是运维可以改的那一份。两者都没有时无法入网。
	hub := strings.TrimSpace(cfg.Hub)
	if hub == "" {
		hub = strings.TrimSpace(tf.Hub)
	}
	if hub == "" {
		return nil, fmt.Errorf("unknown hub address: the hub in the config and the hub in token file %s are both empty", tokenPath)
	}

	// 拨号走调用方注入的实现（Options.Dial）：入网用的是一条**未入网模式**的连接
	// （不带正式客户端证书），与后续的 mTLS 会话不是同一条，因此这里不能拿现成的管道。
	pipe, err := dial(ctx, dialConfig{
		MachineID:   machineID,
		Hub:         hub,
		CACertPEM:   []byte(tf.CACertPEM),
		Fingerprint: anchorFP,
	})
	if err != nil {
		return nil, fmt.Errorf("connect to hub %s before enrollment failed: %w", hub, err)
	}
	// 首跳用完**立刻断**：这条连接在 hub 侧没有（也不该有）客户端身份校验，
	// 因此它只能承载 hello/enroll。会话必须另起一条 mTLS 连接（见 Run 的会话循环：
	// 它每次都重新拨号，于是刚落盘的新证书从下一条连接起生效）。
	defer func() { _ = pipe.Close() }()

	req, err := newCertificateRequest(machineID)
	if err != nil {
		return nil, err
	}
	resp, err := pipe.Enroll(ctx, &wire.EnrollRequest{
		MachineId: machineID,
		Token:     tf.Token,
		CsrPem:    req.CSRPEM,
	})
	if err != nil {
		return nil, fmt.Errorf("submit enrollment request to hub %s failed (machine-id %s): %w", hub, machineID, err)
	}

	// 第 4 步：校验 hub 回的 CA 就是 token 里的信任锚。
	if err := verifyAnchor([]byte(resp.GetCaCertPem()), anchorFP); err != nil {
		return nil, err
	}
	if len(resp.GetClientCertPem()) == 0 {
		return nil, fmt.Errorf("the hub enrollment response has no client certificate: the hub reported success but issued nothing "+
			"(already_enrolled=%v). Do not write an empty certificate, or the next start would handshake with an empty file", resp.GetAlreadyEnrolled())
	}
	// 回执里的证书必须真的是我们的 CSR 对应的那张：SAN 里的 machine-id 对不上就说明
	// hub 签给了别的身份（或响应串了号），此时落盘等于把别人的身份装到本机。
	if err := verifyIssuedCert(resp.GetClientCertPem(), machineID, req); err != nil {
		return nil, err
	}

	// 落盘前再看一次本地现状：只有已确认坏掉的一对（Stale）才允许覆盖，其余仍走不覆盖的 saveIdentity。
	save := saveIdentity
	if stale := inspectIdentity(cfg, machineID).Stale; stale != "" {
		log.Warn("local identity is unusable, replacing it with the newly issued one", "reason", stale)
		save = replaceIdentity
	}
	if err := save(cfg, resp.GetClientCertPem(), req.KeyPEM, []byte(resp.GetCaCertPem())); err != nil {
		return nil, err
	}
	log.Info("first enrollment completed", "machineId", machineID, "hub", hub,
		"alreadyEnrolled", resp.GetAlreadyEnrolled(), "notAfterUnix", resp.GetCertNotAfterUnix())

	// 入网响应里的有效期只用来记一条日志：续期判据以**本地证书的实际 NotAfter** 为准，
	// 因为那才是以后每次启动都要重新看的东西（响应只在这一次存在）。
	inspection, err := loadIssuedIdentity(cfg.PKI.Cert, cfg.PKI.Key, machineID)
	if err != nil {
		return nil, err
	}
	return &inspection, nil
}

// verifyAnchor 校验 hub 出示的 CA 与信任锚指纹一致。
func verifyAnchor(caPEM []byte, wantFP string) error {
	if len(bytes.TrimSpace(caPEM)) == 0 {
		return errors.New("the hub enrollment response has no CA certificate: cannot confirm the peer is the hub named in the token file; refusing to write any credential to disk")
	}
	got, err := identity.Fingerprint(caPEM)
	if err != nil {
		return fmt.Errorf("compute the fingerprint of the CA certificate in the enrollment response failed: %w", err)
	}
	if !strings.EqualFold(got, wantFP) {
		return fmt.Errorf("the CA fingerprint %s in the enrollment response does not match the trust anchor %s in the token file: **refusing to write any credential**. "+
			"This means the enrollment request was answered by a different hub (or the token file and the hub are not from the same set). Do not continue: "+
			"writing now would hand this machine's identity to an impostor", got, wantFP)
	}
	return nil
}

// verifyIssuedCert 校验签回来的证书属于本机身份。
func verifyIssuedCert(certPEM []byte, machineID string, req certificateRequest) error {
	leaf, err := identity.ParseCertPEM(certPEM)
	if err != nil {
		return fmt.Errorf("the client certificate in the enrollment response is unusable: %w", err)
	}
	got, err := identity.MachineIDFromCert(leaf)
	if err != nil {
		return fmt.Errorf("cannot extract machine-id from the client certificate in the enrollment response: %w", err)
	}
	if got != machineID {
		return fmt.Errorf("the client certificate identity in the enrollment response is %s, but this machine is %s: refusing to write (the certificate belongs to another machine)", got, machineID)
	}
	// 公钥必须是本次 CSR 里那把：不符说明证书不是照着我们的 CSR 签的，
	// 配套私钥将无法完成握手——早失败在入网这一步，比启动后每一次 TLS 握手都失败好得多。
	issued, ok := leaf.PublicKey.(*ecdsa.PublicKey)
	if !ok || !issued.Equal(&req.Key.PublicKey) {
		return fmt.Errorf("the client certificate public key in the enrollment response does not match this CSR: the certificate does not pair with this private key, " +
			"so it cannot connect to the hub (refusing to write; check the hub-side signing path)")
	}
	return nil
}

// saveIdentity 把 hub 签发的证书、配套私钥与 CA 落盘。
//
// 权限：私钥 0600、证书 0644、目录 0700（identity.SaveCertKey 已经保证前两项并拒绝覆盖）。
// CA 单独写（它不属于"证书/私钥"这一对），并且用"临时文件 + rename"：
// agent 可能在运行中被重启，半截的 CA 文件会让下一次启动报一句与真实原因无关的
// "信任锚不是可用的 PEM 证书"。
func saveIdentity(cfg rolecfg.Agent, certPEM, keyPEM, caPEM []byte) error {
	if err := identity.SaveCertKey(cfg.PKI.Cert, cfg.PKI.Key, certPEM, keyPEM); err != nil {
		return fmt.Errorf("writing the client certificate/private key failed: %w", err)
	}
	if err := writeTrustAnchor(cfg.TrustAnchor.CACert, caPEM); err != nil {
		// 证书与私钥已经落盘而 CA 没写成功。下次启动时 inspectIdentity 发现 CA 缺失，判为 Stale（no-ca），
		// 走 replaceIdentity 覆盖路径补齐 CA，不需要人工删文件。这里不做回滚（删掉刚写好的证书会让
		// hub 侧的 token 状态与本地文件更难对上）。
		return fmt.Errorf("the client certificate was written to %s, but writing the trust anchor to %s failed: %w",
			cfg.PKI.Cert, cfg.TrustAnchor.CACert, err)
	}
	return nil
}

// replaceIdentity 覆盖一对已确认坏掉的凭据（inspectIdentity 报 Stale）。
//
// 顺序是先写 CA、后换证书/私钥对：CA 写失败时证书/私钥原样不动，仍为 Stale，下次启动重试。
// 写完 CA 之后若崩溃，证书/私钥仍是旧的那一对：若它本身坏了（不配对、过期、不完整），仍为 Stale，
// 由下次启动覆盖；若只是缺 CA，则 CA 已补齐，下次启动判为已入网。换证书/私钥两个文件之间的崩溃窗口见 replaceCertKey。
// 与 saveIdentity 的区别只在证书/私钥那一步：这里允许覆盖。只由 enroll 在 Stale 时调用。
func replaceIdentity(cfg rolecfg.Agent, certPEM, keyPEM, caPEM []byte) error {
	if err := writeTrustAnchor(cfg.TrustAnchor.CACert, caPEM); err != nil {
		return fmt.Errorf("writing the trust anchor to %s failed (the existing client certificate was left in place): %w",
			cfg.TrustAnchor.CACert, err)
	}
	return replaceCertKey(cfg.PKI.Cert, cfg.PKI.Key, certPEM, keyPEM)
}

// writeTrustAnchor 原子地把 hub CA 写到信任锚路径（目录 0700、文件 0644）。
func writeTrustAnchor(path string, caPEM []byte) error {
	if strings.TrimSpace(path) == "" {
		return errors.New("trust-anchor path is empty (trustAnchor.caCert): it must be written after enrollment, or the next start has nothing to verify against")
	}
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return fmt.Errorf("create trust-anchor directory %s failed: %w", dir, err)
	}
	tmp, err := os.CreateTemp(dir, ".hub-ca-*.tmp")
	if err != nil {
		return fmt.Errorf("create temp file in %s failed: %w", dir, err)
	}
	tmpName := tmp.Name()
	defer func() {
		if tmpName != "" {
			_ = os.Remove(tmpName)
		}
	}()
	if _, err := tmp.Write(caPEM); err != nil {
		_ = tmp.Close()
		return fmt.Errorf("write trust-anchor temp file %s failed: %w", tmpName, err)
	}
	// 0644：CA 证书本来就要分发给节点，不是秘密；但也不能宽到任意用户可改（那等于可换信任锚）。
	if err := tmp.Chmod(0o644); err != nil {
		_ = tmp.Close()
		return fmt.Errorf("set permissions on %s failed: %w", tmpName, err)
	}
	if err := tmp.Close(); err != nil {
		return fmt.Errorf("close trust-anchor temp file %s failed: %w", tmpName, err)
	}
	if err := os.Rename(tmpName, path); err != nil {
		return fmt.Errorf("write trust anchor to %s failed: %w", path, err)
	}
	tmpName = ""
	return nil
}

// loadIssuedIdentity 读回落盘后的证书，供调用方继续使用（续期判据要用 NotAfter）。
func loadIssuedIdentity(certPath, keyPath, machineID string) (certInspection, error) {
	certPEM, err := os.ReadFile(certPath)
	if err != nil {
		return certInspection{}, fmt.Errorf("read back the just-written certificate %s failed: %w", certPath, err)
	}
	keyFile, err := os.Open(keyPath) // 只验证可读，不把私钥整读进内存
	if err != nil {
		return certInspection{}, fmt.Errorf("read back the just-written private key %s failed: %w", keyPath, err)
	}
	_ = keyFile.Close()
	leaf, err := identity.ParseCertPEM(certPEM)
	if err != nil {
		return certInspection{}, err
	}
	got, err := identity.MachineIDFromCert(leaf)
	if err != nil {
		return certInspection{}, err
	}
	if got != machineID {
		return certInspection{}, fmt.Errorf("the just-written certificate identity is %s, but this machine is %s: the file was modified while being written", got, machineID)
	}
	return certInspection{Enrolled: true, CertPEM: certPEM, Leaf: leaf}, nil
}

// renewalDue 判断本地证书是否已经用到 70%（契约 §2.3）。
//
// 时间基准取 NotBefore → NotAfter，而不是"签发时刻 + 有效期"：NotBefore 有 5 分钟的时钟容差
// （identity.clockSkew），用它能保证判据与证书自己声明的时间一致，不依赖任何本地记录。
func renewalDue(leaf *x509.Certificate, now time.Time) bool {
	if leaf == nil {
		return false
	}
	total := leaf.NotAfter.Sub(leaf.NotBefore)
	if total <= 0 {
		// 有效期非正说明这张证书本身不可用（NotBefore/NotAfter 反了或被改过）。
		// 判成"该续期"，让 agent 去换一张新的，而不是继续用一张看不懂的证书。
		return true
	}
	elapsed := now.Sub(leaf.NotBefore)
	// 整数比较：elapsed/total > 0.7 等价于 elapsed*10 > total*7（Duration 是整数纳秒），
	// 不在边界上留浮点误差。
	return elapsed > 0 && elapsed*10 > total*7
}

// renewIdentity 在已建立的 mTLS 上提交 CSR 换一张新证书（契约 §2.3）。
//
// 幂等性由 hub 保证（同一 CSR 重放返回同一证书），agent 侧只负责"提交、校验、落盘"。
// 这里同样有校验：新证书的 machine-id 必须仍是本机。落盘用 identity.SaveCertKey 时目标已存在，
// 因此**续期必须先删旧文件**——这个删除动作要写成"只在拿到并通过校验之后"，
// 否则一次失败的续期会把节点变成没有身份的机器。
func renewIdentity(ctx context.Context, pipe Pipe, cfg rolecfg.Agent, machineID string, log logger) (*certInspection, error) {
	req, err := newCertificateRequest(machineID)
	if err != nil {
		return nil, err
	}
	resp, err := pipe.Renew(ctx, &wire.RenewRequest{MachineId: machineID, CsrPem: req.CSRPEM})
	if err != nil {
		return nil, fmt.Errorf("submit renewal request failed (machine-id %s): %w", machineID, err)
	}
	certPEM := resp.GetClientCertPem()
	if len(certPEM) == 0 {
		return nil, errors.New("the hub renewal response has no client certificate: do not write an empty certificate (that would leave the next start with no identity)")
	}
	if err := verifyIssuedCert(certPEM, machineID, req); err != nil {
		return nil, err
	}
	// 旧文件必须让位：SaveCertKey 的"已存在即拒绝"是防止覆盖手工凭据的保护，
	// 而续期正是那个"明确的、由程序发起的替换"场景。
	//
	// 顺序上刻意先写临时文件再换名（而不是"先删旧的再写新的"）：后者在两步之间崩溃
	// 会留下"证书没了、私钥还在"的机器，而 inspectIdentity 会因此判定未入网——虽然仍能
	// 重新入网，但那是一次不必要的身份重建。新文件先落好再换名，但两个文件之间仍有崩溃窗口（见 replaceCertKey），由下次启动的自检兜底。
	if err := replaceCertKey(cfg.PKI.Cert, cfg.PKI.Key, certPEM, req.KeyPEM); err != nil {
		return nil, err
	}
	log.Info("certificate renewal completed", "machineId", machineID, "notAfterUnix", resp.GetCertNotAfterUnix())
	fresh, err := loadIssuedIdentity(cfg.PKI.Cert, cfg.PKI.Key, machineID)
	if err != nil {
		return nil, err
	}
	return &fresh, nil
}

// replaceCertKey 覆盖式替换证书/私钥对（续期，以及覆盖已坏掉的凭据时使用）。
//
// 两个文件不能原子地一起替换：每个文件各自是"临时文件 + rename"，两次 rename 之间崩溃
// 会留下"证书新、私钥旧"（或反过来）的磁盘状态，即两者不配对。这个窗口存在，且无法靠调换顺序消除——
// 两种顺序的窗口都是"不配对"，只是方向相反。本函数的写入顺序是先证书后私钥，保持不变。
// 兜底在下一次启动：inspectIdentity 用 tls.X509KeyPair 发现不配对，判为 Stale，
// 入网流程会覆盖回一对完整的凭据。注意：同一进程内若在窗口里重连，拨号会因
// LoadX509KeyPair 失败而退避，直到下次启动才自愈。
func replaceCertKey(certPath, keyPath string, certPEM, keyPEM []byte) error {
	if err := replaceFile(certPath, certPEM, 0o644); err != nil {
		return fmt.Errorf("replace client certificate %s failed: %w", certPath, err)
	}
	if err := replaceFile(keyPath, keyPEM, 0o600); err != nil {
		return fmt.Errorf("replace client private key %s failed: %w", keyPath, err)
	}
	return nil
}

// replaceFile 原子地把内容写到 path（同目录临时文件 + rename），权限精确设为 mode。
func replaceFile(path string, data []byte, mode os.FileMode) error {
	if strings.TrimSpace(path) == "" {
		return errors.New("path is empty")
	}
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return fmt.Errorf("create directory %s failed: %w", dir, err)
	}
	tmp, err := os.CreateTemp(dir, "."+filepath.Base(path)+"-*.tmp")
	if err != nil {
		return fmt.Errorf("create temp file failed: %w", err)
	}
	tmpName := tmp.Name()
	defer func() {
		if tmpName != "" {
			_ = os.Remove(tmpName)
		}
	}()
	if _, err := tmp.Write(data); err != nil {
		_ = tmp.Close()
		return fmt.Errorf("write temp file %s failed: %w", tmpName, err)
	}
	// Chmod 显式设置：创建时的 mode 会被 umask 削，而 0600/0644 是安全契约的一部分。
	if err := tmp.Chmod(mode); err != nil {
		_ = tmp.Close()
		return fmt.Errorf("set permissions of %s to %o failed: %w", tmpName, mode, err)
	}
	if err := tmp.Close(); err != nil {
		return fmt.Errorf("close temp file %s failed: %w", tmpName, err)
	}
	if err := os.Rename(tmpName, path); err != nil {
		return fmt.Errorf("write to %s failed: %w", path, err)
	}
	tmpName = ""
	return nil
}
