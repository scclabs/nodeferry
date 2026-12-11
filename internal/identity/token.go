package identity

import (
	"bytes"
	"crypto/rand"
	"crypto/subtle"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"

	"gopkg.in/yaml.v3"
)

// tokenPartBytes 是 token 两段各自的随机字节数（16 字节 → 32 位 hex）。
//
// 16 字节是"猜不出来"的量级：enrollment token 是长期凭据（同一台机器可凭它重复入网，契约 §2.2），
// 但它在投放期可能落在 cloud-init 日志、平台 metadata 这类半公开的地方，128 位随机
// 让穷举没有意义；同时 32 位 hex 人也能照抄不抄错。
const tokenPartBytes = 16

// Token 是 enrollment token（长期凭据，契约 §2.2）：ID 用来定位（日志里可以出现），Secret 是凭据本体。
//
// 分成两段的来历与 kubeadm bootstrap token 一致：只记 ID 就能在日志里说"是哪个 token"；
// Secret 不进日志（进了就等于泄漏），错误与拒绝文案也不回显 token 的任何部分。
type Token struct {
	ID     string
	Secret string
}

// NewToken 生成一枚随机 token（两段各 16 字节 → hex）。
func NewToken() (Token, error) {
	id, err := randomHex(tokenPartBytes)
	if err != nil {
		return Token{}, fmt.Errorf("generate enrollment token ID failed: %w", err)
	}
	secret, err := randomHex(tokenPartBytes)
	if err != nil {
		return Token{}, fmt.Errorf("generate enrollment token secret failed: %w", err)
	}
	return Token{ID: id, Secret: secret}, nil
}

// ParseToken 解析 "<id>.<secret>" 形式的 token，两段都必须是 32 位 hex。
//
// 大写 hex 会被接受并规范成小写：hex 的大小写不携带任何信息，而 token 是从
// cloud-init 日志或平台 metadata 里**人眼复制**到别处的，因为字母大小写被判非法
// 只会让人反复核对"看起来一样的字符串"。规范化之后 Equal/String 都是稳定的。
//
// 反过来，段数、长度、字符集一律严格：多余的段说明复制时粘进了别的内容，
// 长度不对说明复制被截断——这两种情况必须当场报错，而不是留给"连不上"去体现。
func ParseToken(s string) (Token, error) {
	parts := strings.Split(s, ".")
	if len(parts) != 2 {
		return Token{}, fmt.Errorf("token is not in \"<id>.<secret>\" form (split on '.' gives %d part(s), need 2): check whether extra characters were copied, such as a trailing quote or a pasted note", len(parts))
	}
	id, err := canonicalTokenPart("id", parts[0])
	if err != nil {
		return Token{}, err
	}
	secret, err := canonicalTokenPart("secret", parts[1])
	if err != nil {
		return Token{}, err
	}
	return Token{ID: id, Secret: secret}, nil
}

// String 拼回 "<id>.<secret>" 形态（用于写入 token 文件与日志里的 ID）。
//
// 注意：整个 token 是凭据，String 的结果只应写进 0600 的文件；
// 需要往日志里留痕时只写 Token.ID。
func (t Token) String() string {
	return t.ID + "." + t.Secret
}

// Equal 用 crypto/subtle 做常量时间比较。
//
// 为什么不用 ==：token 是长期可比对的秘密，普通比较会在第一个不同字节处提前返回，
// 攻击者能靠计时差一个字节一个字节地把 Secret 猜出来。这里两段都算完再合并结果。
func (t Token) Equal(other Token) bool {
	idOK := subtle.ConstantTimeCompare([]byte(t.ID), []byte(other.ID))
	secretOK := subtle.ConstantTimeCompare([]byte(t.Secret), []byte(other.Secret))
	return idOK&secretOK == 1
}

// TokenFile 是随 agent 一起投放的那份文件（cloud-init / 平台 metadata），
// 既是入网凭据也是首次连接前的信任锚。
//
// 为什么要带 CA 证书而不只是 hub 地址：首次连接时 agent 手里还没有任何可信根，
// 若只凭系统根证书去连，任何能签出一张"看起来像 hub"的证书的人都能收走这台机器的
// 入网请求。把 hub CA 的 PEM 随 token 一起投放，agent 就能在第一次连接时就把
// 对端钉死在这张 CA 上（契约 §2.2：禁止跳过信任锚校验）。
type TokenFile struct {
	Hub           string `yaml:"hub"` // hub host:port
	Token         string `yaml:"token"`
	CACertPEM     string `yaml:"caCert"`        // trust anchor: hub CA certificate (PEM)
	CAFingerprint string `yaml:"caFingerprint"` // optional redundancy: if set, must match the fingerprint computed from caCert
	MachineID     string `yaml:"machineId"`     // optional: pre-registered value; agent self-check uses it to print a copyable hint
}

// ParseTokenFile 严格解析 token 文件：未知键必须报错（yaml.v3 的 KnownFields(true)）。
//
// 为什么要严格：这份文件是"入网凭据 + 信任锚"，写错一个键（例如把 caCert 写成 caCrt、
// 或把版本升级后的新键写在旧 agent 上）如果被静默忽略，得到的是一个**字段为空的
// TokenFile**——信任锚是空字符串，接下来要么 panic 要么退化成"不校验"，
// 两种结果都比一句"未知键 caCrt"糟得多。
//
// 本函数只做"格式与结构"的解析，不判断内容是否可用（那由 Validate 负责）：
// 调用方若想一次做完，用 LoadTokenFile。
func ParseTokenFile(data []byte) (TokenFile, error) {
	var tf TokenFile
	dec := yaml.NewDecoder(bytes.NewReader(data))
	dec.KnownFields(true)
	if err := dec.Decode(&tf); err != nil {
		if errors.Is(err, io.EOF) {
			return TokenFile{}, errors.New("token file is empty: it must contain at least the hub, token and caCert fields (check whether cloud-init actually wrote the file to the node)")
		}
		var te *yaml.TypeError
		if errors.As(err, &te) {
			// yaml 的类型错误会把出错的标量原文（即可能是 token）放进文案，这里逐条去掉值，只保留行号、类型与键名。
			msgs := make([]string, 0, len(te.Errors))
			for _, e := range te.Errors {
				msgs = append(msgs, redactYAMLTypeError(e))
			}
			return TokenFile{}, fmt.Errorf("parse token file failed (strict mode: unknown keys and wrong types are rejected): %s", strings.Join(msgs, "; "))
		}
		return TokenFile{}, fmt.Errorf("parse token file failed (strict mode: unknown keys and wrong types are rejected): %w", err)
	}
	// 只解码第一份会把后面的文档静默丢掉；末尾单独的 `---` 是空文档，允许。错误文案不回显内容（它可能含 token）。
	var extra any
	if err := dec.Decode(&extra); !errors.Is(err, io.EOF) && (err != nil || extra != nil) {
		return TokenFile{}, errors.New("token file must contain exactly one YAML document: content after a `---` separator would be silently ignored")
	}
	return tf, nil
}

// redactYAMLTypeError 去掉 yaml 类型错误里的值："line N: cannot unmarshal !!str `...` into T" → "line N: value has the wrong YAML type into T"。
// 键名（unknown field）等其它文案原样保留。
func redactYAMLTypeError(e string) string {
	i := strings.Index(e, ": cannot unmarshal ")
	if i < 0 {
		return e
	}
	j := strings.LastIndex(e, " into ")
	if j < 0 {
		return e[:i] + ": value has the wrong YAML type"
	}
	return e[:i] + ": value has the wrong YAML type" + e[j:]
}

const maxTokenFileBytes = 1 << 20 // token 文件上限：只有几行，超过 1 MiB 几乎必是误投的文件

// LoadTokenFile 读文件、严格解析并校验内容。
//
// 解析与校验一步做完，是因为这个文件的用途只有"拿它入网"：内容不全的文件读出来
// 也没有别的用处，早一点把错误指到具体字段（而不是等 agent 发起连接时才失败）更好。
func LoadTokenFile(path string) (TokenFile, error) {
	if fi, err := os.Stat(path); err == nil && fi.Size() > maxTokenFileBytes {
		return TokenFile{}, fmt.Errorf("token file %s is %d bytes, over the %d-byte limit (a token file is a few lines; this is likely the wrong file)", path, fi.Size(), maxTokenFileBytes)
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return TokenFile{}, fmt.Errorf("read token file %s failed: %w (this file is delivered by cloud-init / platform metadata; check the path and this process's read permission)", path, err)
	}
	tf, err := ParseTokenFile(data)
	if err != nil {
		return TokenFile{}, fmt.Errorf("token file %s is unusable: %w", path, err)
	}
	if err := tf.Validate(); err != nil {
		return TokenFile{}, fmt.Errorf("token file %s is incomplete: %w", path, err)
	}
	return tf, nil
}

// Validate 校验入网所需的全部内容：hub 非空、token 可解析、caCert 可解析，
// 且（若填了）caFingerprint 与 caCert 算出来的一致。
//
// 指纹一致性为什么要查：指纹是"信任锚"的第二份表述，典型投放方式是 token 文件里
// 写 caCert、人工登记处写指纹。两者不一致时，唯一正确的结论是"这份文件不是给这个 hub 的"，
// 绝不能挑一个信——挑错的那次连接正好就是把凭据交给了冒名者。
func (tf TokenFile) Validate() error {
	if strings.TrimSpace(tf.Hub) == "" {
		return errors.New("the hub in the token file is empty: the agent does not know where to connect; set the hub to host:port at an address the node can actually reach (for example 192.0.2.10:27443)")
	}
	if _, err := ParseToken(tf.Token); err != nil {
		return fmt.Errorf("the token in the token file is invalid: %w", err)
	}
	// 这里只要求"能解析成证书"，不额外要求 IsCA：本函数管的是文件自身的一致性与可用性，
	// 而"这张证书能不能当 CA 用"是真正建立校验链时的事，由 LoadCA 这类使用点把关。
	if _, err := ParseCertPEM([]byte(tf.CACertPEM)); err != nil {
		return fmt.Errorf("the caCert in the token file is not a usable certificate: %w (it should be the PEM text of the hub CA, used to pin the first connection to this CA)", err)
	}
	if fp := strings.TrimSpace(tf.CAFingerprint); fp != "" {
		want, err := Fingerprint([]byte(tf.CACertPEM))
		if err != nil {
			return fmt.Errorf("compute fingerprint from the token file's caCert failed: %w", err)
		}
		// 大小写不敏感：指纹是十六进制字符串，人工誊抄时常见全大写，
		// 它不影响任何安全性（值本身仍必须完全一致）。
		if !strings.EqualFold(fp, want) {
			return fmt.Errorf("the caFingerprint in the token file does not match caCert: the file says %q, but computing from caCert gives %q. This means the file was edited or a wrong backup was used; redeliver using the result of `identity.Fingerprint(caCertPEM)` on the hub, and do not trust either value on its own", fp, want)
		}
	}
	// MachineID 故意不在这里校验：它是可选的自检提示值，且它的权威形态要在真正与
	// 本机比对时才由 CanonicalMachineID 统一（写在这里拦住只会让"预登记值"这种
	// 无害的展示性内容阻断入网）。
	return nil
}

// Save 把 token 文件写到 path：目录 0700、文件 0600。
//
// 权限为什么必须是 0600：文件里是凭据本体（token）与信任锚。权限一宽，
// 同机的任何用户都能拿走 token 去以这台机器的身份入网——而 hub 只会觉得
// "这台机器又来入网了"。目录 0700 同理：避免把文件名本身暴露出去（也避免被替换）。
//
// 写盘做成"临时文件 + rename"：agent 可能在任意时刻读到这个文件，
// 半截内容会让它拿着被截断的 token 去入网并收到一句莫名其妙的"token 非法"；
// rename 是原子的，读到的要么是旧内容要么是新内容。
func (tf TokenFile) Save(path string) error {
	out, err := yaml.Marshal(tf)
	if err != nil {
		return fmt.Errorf("serialize token file failed: %w", err)
	}
	dir := filepath.Dir(path)
	if err := ensureDir(dir); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(dir, ".tokenfile-*.tmp")
	if err != nil {
		return fmt.Errorf("create temp file in %s failed: %w", dir, err)
	}
	tmpName := tmp.Name()
	// 任何一步失败都要清掉临时文件：凭据的残留文件比普通垃圾危险（它还带着 0600 权限，
	// 但内容是真 token）。
	defer func() {
		if tmpName != "" {
			_ = os.Remove(tmpName)
		}
	}()
	if _, err := tmp.Write(out); err != nil {
		_ = tmp.Close()
		return fmt.Errorf("write token temp file %s failed: %w", tmpName, err)
	}
	if err := tmp.Chmod(fileModeKey); err != nil {
		_ = tmp.Close()
		return fmt.Errorf("set token file permissions to 0600 failed: %w", err)
	}
	if err := tmp.Close(); err != nil {
		return fmt.Errorf("close token temp file %s failed: %w", tmpName, err)
	}
	if err := os.Rename(tmpName, path); err != nil {
		return fmt.Errorf("write token file to %s failed: %w", path, err)
	}
	tmpName = "" // already renamed; don't delete the freshly written file in defer
	return nil
}

// randomHex 生成 n 字节随机数的 hex 表示。
func randomHex(n int) (string, error) {
	buf := make([]byte, n)
	if _, err := rand.Read(buf); err != nil {
		return "", err
	}
	return hex.EncodeToString(buf), nil
}

// canonicalTokenPart 校验并规范化 token 的一段。
func canonicalTokenPart(name, part string) (string, error) {
	if len(part) != tokenPartBytes*2 {
		return "", fmt.Errorf("the %s segment of the token is %d characters, but must be %d hex characters: most likely truncated or extra characters were copied", name, len(part), tokenPartBytes*2)
	}
	// 逐字节检查字符集并报告位置：不用 hex 库的错误，它会把出错的那个字节原样放进文案。
	for i := 0; i < len(part); i++ {
		c := part[i]
		if !('0' <= c && c <= '9' || 'a' <= c && c <= 'f' || 'A' <= c && c <= 'F') {
			return "", fmt.Errorf("the %s segment of the token has an invalid character at byte position %d: only 0-9 and a-f (case-insensitive) are allowed", name, i+1)
		}
	}
	return strings.ToLower(part), nil
}
