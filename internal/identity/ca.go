package identity

import (
	"bytes"
	"crypto"
	"crypto/ecdsa"
	"crypto/ed25519"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/rsa"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"errors"
	"fmt"
	"io/fs"
	"math/big"
	"net"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/scclabs/nodeferry/internal/nodefacts"
)

// 证书有效期（契约 §2.2 / §2.3）。
const (
	// DefaultLeafValidity 是叶子证书（agent 客户端证书 / hub 服务端证书）的有效期：
	// 1 年，对齐 kubeadm 叶子证书的 8760h。选这个值的理由跟 kubeadm 一样——
	// agent 的自动续期（用到 70% 时换）必须在人可以不管的周期内完成，
	// 太短会在没人盯着的时候集中到期，太长则吊销成本高。
	DefaultLeafValidity = 365 * 24 * time.Hour
	// DefaultCAValidity 是 CA 的有效期：10 年。
	// CA 到期意味着**所有**在跑节点同时失去身份，必须一次现场换 CA；
	// 它远长于叶子周期，是为了让"换 CA"成为计划内动作而不是事故。
	DefaultCAValidity = 10 * 365 * 24 * time.Hour
)

// clockSkew 是签发时给 NotBefore 留的提前量。
//
// 为什么必须有：hub 与节点的时间不一定严格同步（节点靠 NTP，偶发偏几十秒）。
// 若 NotBefore 取"此刻"，一台慢了半分钟的节点会认为刚签发的证书"尚未生效"，
// 拿到的是 x509 的 "certificate is not yet valid"——这类故障看起来像证书损坏，
// 实际上只是时钟。回拨一小段纯属容错，不改变有效期长度。
const clockSkew = 5 * time.Minute

// fileModeDir / fileModeCert / fileModeKey 是 CA 与凭据落盘时的固定权限
// （契约 §2.1：CA 私钥是执行机本地文件 0600）。
//
// 显式 chmod 而不只依赖创建时的 mode：mode 会被进程 umask 削，而这里的三个值
// 是安全契约——私钥必须是 0600，证书可以是 0644（它本来就要发给节点）。
const (
	fileModeDir  fs.FileMode = 0o700
	fileModeCert fs.FileMode = 0o644
	fileModeKey  fs.FileMode = 0o600
)

// CA 是 hub 的证书颁发机构：自签的根证书 + 私钥，外加它们的 PEM 形态。
//
// 同时存 *x509.Certificate 与 PEM 的原因：签发要用解析后的对象（引用于 template 的
// Parent 与签名），而落盘/展示要用原始 PEM。两者都留一份，省掉每次签发的重复编码。
type CA struct {
	Cert    *x509.Certificate
	Key     *ecdsa.PrivateKey
	CertPEM []byte
	KeyPEM  []byte
}

// NewCA 生成一张自签的 CA 证书（ECDSA P-256）。
//
// 为什么是 ECDSA P-256 而不是 RSA：每次签发都要在 hub 上做一次签名，P-256 的密钥与
// 签名都小一个数量级，握手开销也低；P-256 是 TLS 1.3 的必备曲线，节点侧不需要额外配置。
//
// 私钥只存在于内存与调用方随后写入的文件里——本函数不落盘，落盘统一走 SaveNew，
// 这样"CA 文件已存在就不覆盖"这条保护不会被别的写入口绕过去。
func NewCA(commonName string) (*CA, error) {
	if strings.TrimSpace(commonName) == "" {
		return nil, errors.New("CA CommonName must not be empty: certificates are identified by it in `openssl x509 -subject`, error messages and audit trails; leaving it empty makes it impossible to tell who issued a certificate afterwards (e.g. hub-01-ca)")
	}

	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return nil, fmt.Errorf("failed to generate CA private key: %w", err)
	}
	serial, err := newSerialNumber()
	if err != nil {
		return nil, fmt.Errorf("failed to generate CA serial number: %w", err)
	}

	now := time.Now()
	tmpl := &x509.Certificate{
		SerialNumber: serial,
		Subject: pkix.Name{
			CommonName:   commonName,
			Organization: []string{"nodeferry"},
		},
		NotBefore: now.Add(-clockSkew),
		NotAfter:  now.Add(DefaultCAValidity),
		// CertSign 是"能签发"的前提，CRLSign 留给将来可能的外部工具；
		// DigitalSignature 让这张证书自身也能参与 TLS 握手（便于把 CA 直接放进信任链做实验）。
		KeyUsage:              x509.KeyUsageCertSign | x509.KeyUsageCRLSign | x509.KeyUsageDigitalSignature,
		BasicConstraintsValid: true,
		IsCA:                  true,
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	if err != nil {
		return nil, fmt.Errorf("failed to self-sign CA certificate (CN=%s): %w", commonName, err)
	}
	cert, err := x509.ParseCertificate(der)
	if err != nil {
		return nil, fmt.Errorf("failed to read back the CA certificate just generated: %w", err)
	}
	keyPEM, err := EncodeKeyPEM(key)
	if err != nil {
		return nil, err
	}
	return &CA{
		Cert:    cert,
		Key:     key,
		CertPEM: EncodeCertPEM(der),
		KeyPEM:  keyPEM,
	}, nil
}

// LoadCA 从文件加载已有 CA，并做两项自检：证书确实是 CA、私钥与证书公钥匹配。
//
// 为什么"不匹配必须报错"而不是只警告：证书与私钥不匹配时，签发能成功（用私钥签），
// 但签出来的叶子**验不过**这张证书——故障点在节点上表现为"hub 证书不可信"，
// 而真正的错在执行机上（两个文件被混用/半途覆盖）。在这里把错误拦住，
// 报的是"这两个文件不是一对"。
func LoadCA(certPath, keyPath string) (*CA, error) {
	certPEM, err := os.ReadFile(certPath)
	if err != nil {
		return nil, fmt.Errorf("failed to read CA certificate %s: %w (check the path spelling and that this process can read the file)", certPath, err)
	}
	cert, err := ParseCertPEM(certPEM)
	if err != nil {
		return nil, fmt.Errorf("failed to parse CA certificate %s: %w (the file should be a PEM certificate; verify with `openssl x509 -in %s -noout -subject`)", certPath, err, certPath)
	}
	if !cert.IsCA || cert.KeyUsage&x509.KeyUsageCertSign == 0 {
		return nil, fmt.Errorf("%s is not a CA certificate usable for signing (IsCA=%t, KeyUsage includes CertSign=%t): leaves signed with it fail chain validation on nodes; use the correct CA certificate instead (or regenerate a set with identity.NewCA)",
			certPath, cert.IsCA, cert.KeyUsage&x509.KeyUsageCertSign != 0)
	}

	keyPEM, err := os.ReadFile(keyPath)
	if err != nil {
		return nil, fmt.Errorf("failed to read CA private key %s: %w (the file is a 0600 local file; make sure you run as the same user)", keyPath, err)
	}
	key, err := ParseKeyPEM(keyPEM)
	if err != nil {
		return nil, fmt.Errorf("failed to parse CA private key %s: %w", keyPath, err)
	}

	// 比较公钥的 PKIX DER 而不是比较类型断言的结果：DER 比较对密钥类型与曲线都成立，
	// 也不会因为编码细节（如 P-256 点的压缩/非压缩）产生假不匹配。
	certPubDER, err := x509.MarshalPKIXPublicKey(cert.PublicKey)
	if err != nil {
		return nil, fmt.Errorf("failed to serialize public key of %s: %w", certPath, err)
	}
	keyPubDER, err := x509.MarshalPKIXPublicKey(&key.PublicKey)
	if err != nil {
		return nil, fmt.Errorf("failed to serialize public key of %s: %w", keyPath, err)
	}
	if !bytes.Equal(certPubDER, keyPubDER) {
		return nil, fmt.Errorf("CA certificate %s does not match private key %s: the two files are not a pair (common causes: two CA sets were generated historically, or a backup restored only one of them). Certificates signed this way fail validation on nodes; recover the matching private key, or regenerate a set with identity.NewCA + SaveNew and have all nodes re-enroll", certPath, keyPath)
	}

	return &CA{Cert: cert, Key: key, CertPEM: certPEM, KeyPEM: keyPEM}, nil
}

// SaveNew 把 CA 写到指定路径；任一目标已存在就整体拒绝。
//
// 为什么"已存在即拒绝"而不是覆盖：CA 私钥一换，**所有**已签发证书立即验不过，
// 在跑的 agent 会集体断连。覆盖是最容易发生也最难挽回的一步误操作（例如重复执行
// `nodeferry hub init`），所以这里用 O_EXCL 硬拦：要换 CA 就得先显式删掉旧文件，
// 那是人的决定，不是程序的默认行为。
//
// 目录 0700、证书 0644、私钥 0600；已存在的目录权限不动（可能是别人的目录）。
func (ca *CA) SaveNew(certPath, keyPath string) error {
	if ca == nil || ca.Cert == nil || ca.Key == nil {
		return errors.New("CA not initialized (Cert/Key empty): first obtain a CA via NewCA or LoadCA")
	}
	if certPath == "" || keyPath == "" {
		return errors.New("CA certificate path and private key path must both be non-empty")
	}
	if certPath == keyPath {
		return fmt.Errorf("CA certificate and private key must not be written to the same file %s: the certificate is distributed as 0644 and the private key must stay 0600 on this machine; mixing them publishes the private key as a public file", certPath)
	}

	// 先一次性检查两个目标都不存在：任一已存在就整体拒绝，不留下"证书写了、私钥没写"的半套。
	for _, p := range []string{certPath, keyPath} {
		if _, err := os.Stat(p); err == nil {
			return fmt.Errorf("%s already exists: SaveNew never overwrites an existing CA (overwriting invalidates every issued certificate immediately and takes all running agents offline). To really replace the CA, first back up and delete the file manually; afterwards all nodes must re-enroll", p)
		} else if !errors.Is(err, fs.ErrNotExist) {
			return fmt.Errorf("failed to check whether %s exists: %w", p, err)
		}
	}

	for _, dir := range []string{filepath.Dir(certPath), filepath.Dir(keyPath)} {
		if err := ensureDir(dir); err != nil {
			return err
		}
	}

	if err := writeFileExclusive(certPath, ca.CertPEM, fileModeCert); err != nil {
		return fmt.Errorf("failed to write CA certificate %s: %w", certPath, err)
	}
	if err := writeFileExclusive(keyPath, ca.KeyPEM, fileModeKey); err != nil {
		// 私钥没落盘，留下的证书文件是半套：删掉它，避免下次 SaveNew 被自己刚写的文件拦住。
		_ = os.Remove(certPath)
		return fmt.Errorf("failed to write CA private key %s: %w", keyPath, err)
	}
	return nil
}

// IssueServer 签发 hub 的服务端证书（TLS 1.3 的 ServerAuth）。
//
// hosts 为空必须报错：服务端证书的 SAN 就是 agent 校验"连的是不是真 hub"的唯一依据，
// 空 SAN 的证书在 Go 里会被一律拒绝，但它要等到 agent 连接时才暴露——那时人已经在
// 排查网络了。这里拦下来，错误直接说"缺 hosts"。
//
// 返回值第二项是本次新生成的私钥（PEM）：服务端私钥不复用 CA 私钥，
// 这样即使 hub 的服务端密钥泄漏，也签不出新证书。
func (ca *CA) IssueServer(hosts []string, validity time.Duration) (certPEM, keyPEM []byte, err error) {
	if err := ca.ready(); err != nil {
		return nil, nil, err
	}
	if err := checkValidity(validity); err != nil {
		return nil, nil, err
	}
	hosts, err = cleanHosts(hosts)
	if err != nil {
		return nil, nil, err
	}

	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return nil, nil, fmt.Errorf("failed to generate server private key: %w", err)
	}
	tmpl, err := ca.newLeafTemplate(hosts[0], validity, x509.ExtKeyUsageServerAuth, &key.PublicKey)
	if err != nil {
		return nil, nil, err
	}
	for _, h := range hosts {
		// SAN 分 DNS 与 IP 两类，判据只能是字面形态：Hub 是绑 IP 监听的（契约 §4），
		// 所以 "192.0.2.10" 必须进 IPAddresses——放进 DNSNames 的话
		// cert.VerifyHostname("192.0.2.10") 会因为类型不匹配而失败。
		if ip := net.ParseIP(h); ip != nil {
			tmpl.IPAddresses = append(tmpl.IPAddresses, ip)
			continue
		}
		tmpl.DNSNames = append(tmpl.DNSNames, h)
	}

	der, err := x509.CreateCertificate(rand.Reader, tmpl, ca.Cert, &key.PublicKey, ca.Key)
	if err != nil {
		return nil, nil, fmt.Errorf("failed to issue server certificate (hosts=%v): %w", hosts, err)
	}
	keyPEM, err = EncodeKeyPEM(key)
	if err != nil {
		return nil, nil, err
	}
	return EncodeCertPEM(der), keyPEM, nil
}

// IssueClient 为节点签发客户端证书，SAN 写 nodeferry://node/<machineID>。
//
// 私钥由调用方提供（通常是 agent 在本地生成后只把公钥送出来）：CA 与 hub 从头到尾
// 不接触节点私钥，这样 hub 被攻破也冒充不了节点。
func (ca *CA) IssueClient(machineID string, pub crypto.PublicKey, validity time.Duration) (certPEM []byte, err error) {
	if err := ca.ready(); err != nil {
		return nil, err
	}
	if err := checkValidity(validity); err != nil {
		return nil, err
	}
	uri, err := SANURI(machineID)
	if err != nil {
		return nil, err
	}
	if err := checkLeafPublicKey(pub); err != nil {
		return nil, err
	}

	tmpl, err := ca.newLeafTemplate(machineID, validity, x509.ExtKeyUsageClientAuth, pub)
	if err != nil {
		return nil, err
	}
	parsed, err := parseIdentityURI(uri)
	if err != nil {
		return nil, err
	}
	tmpl.URIs = []*url.URL{parsed}

	der, err := x509.CreateCertificate(rand.Reader, tmpl, ca.Cert, pub, ca.Key)
	if err != nil {
		return nil, fmt.Errorf("failed to issue client certificate (machine-id=%s): %w", machineID, err)
	}
	return EncodeCertPEM(der), nil
}

// IssueClientFromCSR 用节点提交的 CSR 签发客户端证书（契约 §2.3 的续期路径）。
//
// 校验三件事：PEM 能解、CSR 自签名成立、SAN 里有合法的 machine-id。
//
// **CSR 里除公钥以外的字段一律不采用**：签发的证书模板是现场新建的，只从 CSR 取
// 公钥（证明私钥在对方手里，靠 CheckSignature 保证）与 URI 里的 machine-id。
// 为什么不把 csr.Subject 抄进模板：那等于让节点自选证书身份——节点可以要求 CN 写成
// 另一台机器的名字，hub 的留痕与准入核对随后就会出现"证书说的"与"它其实是"不一致，
// 而 CSR 本身没有任何机制能阻止这种自述。同理 DNS/IP SAN 与 Extensions 全部丢弃：
// 节点的网络身份由 hub 侧的预登记名单决定，不由节点自报。
//
// 对这些被丢弃的字段不报错：它们不影响签发出的证书内容，为它们失败只会让"节点多带了
// 一个无关扩展"这种无害情况阻断续期。
func (ca *CA) IssueClientFromCSR(csrPEM []byte, validity time.Duration) (certPEM []byte, err error) {
	if err := ca.ready(); err != nil {
		return nil, err
	}
	if err := checkValidity(validity); err != nil {
		return nil, err
	}

	block, _ := pem.Decode(csrPEM)
	if block == nil {
		return nil, errors.New("CSR is not valid PEM: missing a -----BEGIN CERTIFICATE REQUEST----- block (the agent must submit PEM text, not DER or base64)")
	}
	switch block.Type {
	case "CERTIFICATE REQUEST", "NEW CERTIFICATE REQUEST":
	default:
		return nil, fmt.Errorf("PEM block type is %q, not a CSR: identity.IssueClientFromCSR only accepts CERTIFICATE REQUEST", block.Type)
	}
	csr, err := x509.ParseCertificateRequest(block.Bytes)
	if err != nil {
		return nil, fmt.Errorf("failed to parse CSR: %w", err)
	}
	if err := csr.CheckSignature(); err != nil {
		return nil, fmt.Errorf("CSR self-signature check failed: %w (the CSR must be signed by the private key matching its own public key, otherwise anyone could request certificates on behalf of others)", err)
	}
	machineID, err := MachineIDFromCSR(csr)
	if err != nil {
		return nil, fmt.Errorf("CSR cannot be used as a node renewal request: %w", err)
	}
	if err := checkLeafPublicKey(csr.PublicKey); err != nil {
		return nil, err
	}

	uri, err := SANURI(machineID)
	if err != nil {
		return nil, err
	}
	parsed, err := parseIdentityURI(uri)
	if err != nil {
		return nil, err
	}
	tmpl, err := ca.newLeafTemplate(machineID, validity, x509.ExtKeyUsageClientAuth, csr.PublicKey)
	if err != nil {
		return nil, err
	}
	tmpl.URIs = []*url.URL{parsed}

	der, err := x509.CreateCertificate(rand.Reader, tmpl, ca.Cert, csr.PublicKey, ca.Key)
	if err != nil {
		return nil, fmt.Errorf("failed to issue client certificate for the CSR (machine-id=%s): %w", machineID, err)
	}
	return EncodeCertPEM(der), nil
}

// Fingerprint 返回证书的信任锚指纹：公钥 SPKI（PKIX DER）的 sha256，hex 小写。
//
// 【这个算法与这份实现的来历】仓库里已经有一份权威实现：
// internal/nodefacts.FingerprintFromCertPEM。它算的**不是**证书整体 DER 的 sha256，
// 而是公钥 SPKI 的 sha256——因为 kubeadm join token 的 --discovery-token-ca-cert-hash
// 就是这个值（真机核对过，见该函数注释与 internal/nodefacts/facts.go 的
// KubeadmJoinTokenHashFromPEM）。用错算法的后果不是"不精确"，而是把"CA 指纹不符"
// 误判成"取错集群"，进而否掉一个本来正确的目标集群。
//
// 【为什么不在这里写第二份】本仓库的硬规矩是"同一件事只有一个实现"。指纹出现在两个
// 场景——cluster 注册表识别集群 CA、identity 的 enrollment token 文件里带信任锚——
// 它们必须逐字节可比；两份实现只要有一处改动（换编码、加分隔符）就会让
// "token 文件里的指纹"与"注册表里的指纹"互相否认。所以这里只做一层转发。
func Fingerprint(certPEM []byte) (string, error) {
	fp, err := nodefacts.FingerprintFromCertPEM(certPEM)
	if err != nil {
		return "", fmt.Errorf("failed to compute certificate fingerprint: %w", err)
	}
	return fp, nil
}

// Abbrev 把超过 12 位的长串（指纹、machine-id）截成前 12 位加省略号，只用于人读输出；
// 不超过 12 位的原样返回。
func Abbrev(s string) string {
	if len(s) <= 12 {
		return s
	}
	return s[:12] + "…"
}

// EncodeCertPEM 把证书 DER 编成 PEM。
func EncodeCertPEM(der []byte) []byte {
	return pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})
}

// EncodeKeyPEM 把 ECDSA 私钥编成 PEM（SEC1 的 "EC PRIVATE KEY"）。
//
// 选 SEC1 而不是 PKCS#8：kubeadm/openssl 生态里 ECDSA 私钥常见的就是这个形态，
// 出问题时 `openssl ec -in` 能直接读；解析侧两种都接受（见 ParseKeyPEM）。
func EncodeKeyPEM(key *ecdsa.PrivateKey) ([]byte, error) {
	if key == nil {
		return nil, errors.New("private key is nil: cannot encode as PEM")
	}
	der, err := x509.MarshalECPrivateKey(key)
	if err != nil {
		return nil, fmt.Errorf("failed to serialize ECDSA private key: %w", err)
	}
	return pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: der}), nil
}

// ParseKeyPEM 解析 PEM 私钥，接受 SEC1（"EC PRIVATE KEY"）与 PKCS#8（"PRIVATE KEY"）两种形态。
//
// 两种都收的原因：本仓库自己写的是 SEC1，但运维手工用 `openssl genpkey` 生成的往往是
// PKCS#8；对加载方来说两者都是"一个 ECDSA 私钥"，没有理由因为封装格式不同就拒绝启动。
func ParseKeyPEM(keyPEM []byte) (*ecdsa.PrivateKey, error) {
	block, _ := pem.Decode(keyPEM)
	if block == nil {
		return nil, errors.New("not a valid PEM private key: missing an EC PRIVATE KEY / PRIVATE KEY block")
	}
	switch block.Type {
	case "EC PRIVATE KEY":
		key, err := x509.ParseECPrivateKey(block.Bytes)
		if err != nil {
			return nil, fmt.Errorf("failed to parse EC PRIVATE KEY: %w", err)
		}
		return key, nil
	case "PRIVATE KEY":
		parsed, err := x509.ParsePKCS8PrivateKey(block.Bytes)
		if err != nil {
			return nil, fmt.Errorf("failed to parse PKCS#8 private key: %w", err)
		}
		key, ok := parsed.(*ecdsa.PrivateKey)
		if !ok {
			return nil, fmt.Errorf("private key type is %T, not ECDSA: this repository uses P-256 for both CA and leaves", parsed)
		}
		return key, nil
	default:
		return nil, fmt.Errorf("PEM block type is %q, not an ECDSA private key: only EC PRIVATE KEY or PRIVATE KEY is accepted (use another tool for RSA keys)", block.Type)
	}
}

// ready 检查 CA 可用。放在一处是为了让每个签发入口的失败方式一致。
func (ca *CA) ready() error {
	if ca == nil || ca.Cert == nil || ca.Key == nil {
		return errors.New("CA not initialized (Cert/Key empty): first generate one with NewCA or load one with LoadCA")
	}
	return nil
}

// newLeafTemplate 造叶子证书模板：只放"我们决定的内容"，其余字段保持零值。
//
// cn 用 machine-id（客户端）或第一个 host（服务端）：它不参与身份校验（现代校验器只看
// SAN），但排障时 `openssl x509 -subject` 能直接看出"这张证书是哪台机器的"。
func (ca *CA) newLeafTemplate(cn string, validity time.Duration, eku x509.ExtKeyUsage, pub crypto.PublicKey) (*x509.Certificate, error) {
	serial, err := newSerialNumber()
	if err != nil {
		return nil, fmt.Errorf("failed to generate serial number: %w", err)
	}
	// KeyUsage 按密钥类型给：ECDSA 只需要 DigitalSignature（TLS 1.3 的签名用途）；
	// 只有 RSA 才需要 KeyEncipherment，写进 ECDSA 证书属于无效声明。
	usage := x509.KeyUsageDigitalSignature
	if _, ok := pub.(*rsa.PublicKey); ok {
		usage |= x509.KeyUsageKeyEncipherment
	}
	now := time.Now()
	return &x509.Certificate{
		SerialNumber:          serial,
		Subject:               pkix.Name{CommonName: cn},
		NotBefore:             now.Add(-clockSkew),
		NotAfter:              now.Add(validity),
		KeyUsage:              usage,
		ExtKeyUsage:           []x509.ExtKeyUsage{eku},
		BasicConstraintsValid: true,
		IsCA:                  false,
	}, nil
}

// checkValidity 拦非法有效期。
//
// 为什么不把 <=0 当作"用默认值"：有效期直接决定多久之后要续期，静默替换会让人以为
// 自己设置的短周期生效了（例如想试 1 小时的证书，却拿到 1 年）。
func checkValidity(validity time.Duration) error {
	if validity <= 0 {
		return fmt.Errorf("validity %v is not positive: an explicit validity must be given when issuing (the contract value for leaf certificates is identity.DefaultLeafValidity = %v)", validity, DefaultLeafValidity)
	}
	return nil
}

// cleanHosts 修整 hosts 列表，并拦住最常见的两种写法错误。
func cleanHosts(hosts []string) ([]string, error) {
	out := make([]string, 0, len(hosts))
	for _, h := range hosts {
		h = strings.TrimSpace(h)
		if h == "" {
			continue
		}
		// "192.0.2.10:27443" 看起来"更具体"，但 SAN 里放地址/域名，端口由监听配置决定；
		// 带上端口会让 VerifyHostname 一律失败，而错误信息只说"证书对不上"。
		if _, _, err := net.SplitHostPort(h); err == nil {
			return nil, fmt.Errorf("%q in hosts includes a port: SAN holds only addresses or domain names (the port is set by the hub listen config); remove the :port and retry", h)
		}
		// [::1] 这种不带端口的 IPv6 字面量：去掉方括号才能被 net.ParseIP 认出来。
		if strings.HasPrefix(h, "[") && strings.HasSuffix(h, "]") {
			h = strings.TrimSuffix(strings.TrimPrefix(h, "["), "]")
		}
		out = append(out, h)
	}
	if len(out) == 0 {
		return nil, errors.New("hosts is empty: the server certificate SAN is the only basis for the agent to verify the hub identity, and a certificate with an empty SAN is always rejected in TLS validation. Pass the address nodes actually connect to, e.g. []string{\"192.0.2.10\"}")
	}
	return out, nil
}

// checkLeafPublicKey 拦住 x509.CreateCertificate 认不出的公钥类型，并对签发用的叶子公钥做强度下限：
//
//   - RSA：位数必须在 2048~8192 之间（含边界）；太小易被破解，太大拖慢握手且无实际收益；
//   - ECDSA：只接受 P-256、P-384、P-521（拒绝 P-224 等弱曲线）；
//   - ed25519：接受；
//   - 其它类型：保持拒绝。
//
// 自己先判一次的原因：x509 的报错是 "x509: unsupported public key type: %T"，
// 它不说"该传什么"，也不说这来自哪个调用；这里补上前因后果。
//
// 错误只说明拒绝原因（类型/位数），不回显公钥或 CSR 内容，避免把密钥细节写进日志。
func checkLeafPublicKey(pub crypto.PublicKey) error {
	if pub == nil {
		return errors.New("public key is nil: issuing a certificate needs a real public key (the agent generates its private key locally and sends only the public key)")
	}
	switch k := pub.(type) {
	case *rsa.PublicKey:
		if k == nil || k.N == nil {
			return errors.New("RSA public key is nil: issuing a certificate needs a real public key")
		}
		bits := k.N.BitLen()
		if bits < rsaMinBits {
			return fmt.Errorf("RSA key size %d bits is below the minimum %d bits: CSR public keys must be at least %d bits", bits, rsaMinBits, rsaMinBits)
		}
		if bits > rsaMaxBits {
			return fmt.Errorf("RSA key size %d bits exceeds the maximum %d bits: CSR public keys must not exceed %d bits", bits, rsaMaxBits, rsaMaxBits)
		}
		return nil
	case *ecdsa.PublicKey:
		if k == nil || k.Curve == nil {
			return errors.New("ECDSA public key is nil or has no curve: issuing a certificate needs a real public key")
		}
		switch k.Curve {
		case elliptic.P256(), elliptic.P384(), elliptic.P521():
			return nil
		default:
			return fmt.Errorf("unsupported ECDSA curve %s: only P-256, P-384 and P-521 are accepted", k.Curve.Params().Name)
		}
	case ed25519.PublicKey:
		return nil
	default:
		return fmt.Errorf("unsupported public key type %T: x509.CreateCertificate only accepts ECDSA / RSA / Ed25519 public keys (note: pass values, not pointers, where applicable)", pub)
	}
}

// rsaMinBits / rsaMaxBits 是 CSR 公钥对 RSA 位数的允许范围（含边界）。
//
// 2048 是当前行业对 RSA 的最低可接受强度；8192 是上限，防止把异常巨大的
// 密钥塞进 CSR 拖慢 hub 签发与节点握手。这两个值对合法 agent 生成的密钥
// 不产生影响（agent 生成的是 ECDSA P-256，见 internal/agent/enroll.go）。
const (
	rsaMinBits = 2048
	rsaMaxBits = 8192
)

// parseIdentityURI 把 SANURI 生成的字符串解析回 *url.URL。
//
// 解析一遍而不是手拼 url.URL 结构体：证书里的 SAN 最终是字符串形式，
// 手工填 Host/Path 很容易与字符串形态不一致（例如忘了 Path 前的斜杠），
// 而"生成--解析"走同一条路由才能保证 cert.URIs 与原机算出的值逐字节相同。
func parseIdentityURI(uri string) (*url.URL, error) {
	u, err := url.Parse(uri)
	if err != nil {
		return nil, fmt.Errorf("failed to parse identity URI %q: %w", uri, err)
	}
	return u, nil
}

// newSerialNumber 生成 128 位随机正序列号。
//
// 随机而不是自增的原因（RFC 5280 §4.1.2.2）：CA 可能有多个签发进程或历史文件，
// 自增序列号在冲突时会签出两张序列号相同的证书，于是吊销与去重都失去唯一键。
func newSerialNumber() (*big.Int, error) {
	limit := new(big.Int).Lsh(big.NewInt(1), 128)
	serial, err := rand.Int(rand.Reader, limit)
	if err != nil {
		return nil, fmt.Errorf("failed to generate random serial number: %w", err)
	}
	// 概率极小，但序列号 0 与负数在部分实现里被当作异常值，直接换成 1 更省事。
	if serial.Sign() == 0 {
		serial = big.NewInt(1)
	}
	return serial, nil
}

// ensureDir 建目录并保证新目录是 0700；已存在的目录不动它的权限。
//
// 为什么不动已有目录：那个目录可能是运维的 /etc/nodeferry 并带有自己的 ACL/SELinux 标签，
// 擅自 chmod 0700 会把别人的访问一起挡掉。新建的目录由我们负责，才设成 0700。
func ensureDir(dir string) error {
	if dir == "" || dir == "." {
		return nil
	}
	if _, err := os.Stat(dir); err == nil {
		return nil
	} else if !errors.Is(err, fs.ErrNotExist) {
		return fmt.Errorf("failed to check directory %s: %w", dir, err)
	}
	if err := os.MkdirAll(dir, fileModeDir); err != nil {
		return fmt.Errorf("failed to create directory %s: %w", dir, err)
	}
	if err := os.Chmod(dir, fileModeDir); err != nil {
		return fmt.Errorf("failed to set directory %s mode to 0700: %w", dir, err)
	}
	return nil
}

// writeFileExclusive 以"不覆盖"的方式写文件，并把权限精确设成 mode。
//
// O_EXCL 是这里的关键：SaveNew 的"已存在即拒绝"必须由内核保证，
// 用 Stat 判断再 Write 之间存在竞态窗口（两个进程同时初始化就会有一个把另一个覆盖掉）。
//
// 写完显式 Chmod 的原因：创建时给的 mode 会被 umask 削（例如 umask 077 让证书变成 0600），
// 而这三个权限值是安全契约的一部分，不该随进程环境漂移。
func writeFileExclusive(path string, data []byte, mode fs.FileMode) error {
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, mode)
	if err != nil {
		return err
	}
	if _, err := f.Write(data); err != nil {
		_ = f.Close()
		_ = os.Remove(path)
		return err
	}
	if err := f.Chmod(mode); err != nil {
		_ = f.Close()
		_ = os.Remove(path)
		return err
	}
	if err := f.Close(); err != nil {
		_ = os.Remove(path)
		return err
	}
	return nil
}

// SaveCertKey 把一对叶子证书/私钥落盘：证书 0644、私钥 0600，目标已存在即拒绝。
//
// 为什么放在这个包而不是命令行层：文件的权限值（0644/0600/0700）与"不覆盖"策略是
// 安全契约的一部分；在命令行里再写一遍 os.WriteFile，两处迟早会漂移，
// 而权限漂移是那种"看代码看不出来、看事故报告才发现"的问题。
// 写盘原语与权限常量与 SaveNew 共用（writeFileExclusive / ensureDir / fileMode*），
// 只有面向人的措辞不同（CA 与叶子证书换掉后的后果不一样）。
func SaveCertKey(certPath, keyPath string, certPEM, keyPEM []byte) error {
	if certPath == "" || keyPath == "" {
		return errors.New("certificate path and private key path must both be non-empty")
	}
	if certPath == keyPath {
		return fmt.Errorf("certificate and private key must not be written to the same file %s: the certificate is distributed as 0644 and the private key must stay 0600 on this machine", certPath)
	}
	if len(certPEM) == 0 || len(keyPEM) == 0 {
		return errors.New("certificate or private key content is empty: not writing empty files (an empty certificate makes the agent fail the handshake with an unhelpful error)")
	}
	for _, p := range []string{certPath, keyPath} {
		if _, err := os.Stat(p); err == nil {
			return fmt.Errorf("%s already exists: not overwriting the existing certificate. Replacing the hub server certificate requires rerunning `nodeferry ca init` (delete the old file manually first), "+
				"already-enrolled agents using old certificates signed by the same CA can keep working", p)
		} else if !errors.Is(err, fs.ErrNotExist) {
			return fmt.Errorf("failed to check whether %s exists: %w", p, err)
		}
	}
	for _, dir := range []string{filepath.Dir(certPath), filepath.Dir(keyPath)} {
		if err := ensureDir(dir); err != nil {
			return err
		}
	}
	if err := writeFileExclusive(certPath, certPEM, fileModeCert); err != nil {
		return fmt.Errorf("failed to write certificate %s: %w", certPath, err)
	}
	if err := writeFileExclusive(keyPath, keyPEM, fileModeKey); err != nil {
		// 私钥没落盘，留下的证书是半套：删掉它，避免下次被自己刚写的文件拦住。
		_ = os.Remove(certPath)
		return fmt.Errorf("failed to write private key %s: %w", keyPath, err)
	}
	return nil
}
