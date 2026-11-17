// Package registry 定义"集群身份"的唯一真相来源。
//
// 设计要点：
//   - 一份 YAML 配置里声明所有集群（名字、控制面、CA 指纹），所有命令都从这里取事实，
//     禁止在代码里硬编码集群名或 IP。
//   - 任何一次破坏性动作前都必须先用 CA 指纹核对"我是不是目标集群"，指纹格式在这里
//     就校验死（64 位十六进制），避免"取不到指纹 → 空值比较 → 误通过"。
package registry

import (
	"errors"
	"fmt"
	"net"
	"regexp"
	"slices"
	"strings"

	"github.com/scclabs/nodeferry/internal/nodefacts"
)

// caFingerprintRe 是 CA 公钥 DER 的 sha256（小写十六进制）。
var caFingerprintRe = regexp.MustCompile(`^[0-9a-f]{64}$`)

// Cluster 描述一套独立物理集群的身份。
type Cluster struct {
	// Name 是集群短名（如 cluster-a / cluster-b），用于命令行 --from/--to 与日志。
	Name string `yaml:"name" json:"name"`
	// APIServer 是控制面主节点 IP：拉取 CA、签发 bootstrap token、执行 kubectl 等价操作都走它。
	// **可以留空**，此时取 ControlPlanes 的第一个（见 EffectiveAPIServer）——多控制面集群里"用哪一台"通常无所谓，
	// 真要钉住某一台（例如只有它的凭据可用）再显式写。
	APIServer string `yaml:"apiServer" json:"apiServer"`
	// ControlPlanes 是全部控制面 IP；节点侧 nginx-proxy 的 upstream 必须与它完全一致。
	ControlPlanes []string `yaml:"controlPlanes" json:"controlPlanes"`
	// CAFingerprint 是 /etc/kubernetes/ssl/ca.crt 公钥 DER 的 sha256（小写十六进制）。
	CAFingerprint string `yaml:"caFingerprint" json:"caFingerprint"`
}

// EffectiveAPIServer 返回这份身份**运行期实际**会用的控制面入口：显式写的 apiServer 优先，
// 留空时取 ControlPlanes 的第一个。
//
// 为什么要有这个方法：留空是**生成侧的常态**——setup.Resolve 只推导控制面列表，不替人决定
// apiServer（写进配置的也只有列表），所以任何要"这台集群的入口"的调用方都得先补上缺省值。
// 这条规则曾经在 New 里写一遍、别处又各写一遍（`hub init` 就因为漏了它拿空串去用），
// 现在只有这一份实现：谁要入口谁调它。
func (c Cluster) EffectiveAPIServer() string {
	if c.APIServer != "" {
		return c.APIServer
	}
	if len(c.ControlPlanes) > 0 {
		return c.ControlPlanes[0]
	}
	return ""
}

// Registry 是只读的集群集合。
type Registry struct {
	clusters map[string]Cluster
	order    []string
	// caOwner / cpOwner 是两张反查表：它们既是加载期的去重判据（见 New），也是运行时
	// 回答"这台现在算谁的"的唯一入口。两张表都只由 New 写、只读使用。
	//
	// 为什么必须由注册表自己回答：指纹与控制面 IP 的唯一性是在**这里**校验的
	// （New 拒绝重复），所以"指纹 → 集群"是个函数；谁要这个答案都得回到这里，
	// 自己再写一遍查找循环就等于把同一条规则抄成两份。
	caOwner map[string]string // CA fingerprint -> cluster name
	cpOwner map[string]string // control-plane IP -> cluster name
}

// New 校验并构造 Registry；一次性返回所有错误，便于配置修复。
func New(clusters []Cluster) (*Registry, error) {
	r := &Registry{
		clusters: make(map[string]Cluster, len(clusters)),
		caOwner:  make(map[string]string, len(clusters)),
		cpOwner:  make(map[string]string, len(clusters)),
	}
	var errs []error
	for i, c := range clusters {
		// apiServer 缺省 = 控制面列表的第一个：少一个必填项，且不会指向列表外的地址。
		// 缺省规则只有一份实现（EffectiveAPIServer），生成侧与运行期共用。
		c.APIServer = c.EffectiveAPIServer()
		if err := c.validate(); err != nil {
			errs = append(errs, fmt.Errorf("clusters[%d] (%s): %w", i, c.Name, err))
			continue
		}
		if _, dup := r.clusters[c.Name]; dup {
			errs = append(errs, fmt.Errorf("clusters[%d]: duplicate cluster name: %s", i, c.Name))
			continue
		}
		// 跨集群自洽：CA 指纹重复意味着"这台节点属于谁"无法判定；控制面 IP 被两套集群共用
		// 则意味着这台机器同时是两边的控制面。两者都会让身份判定失去意义，必须在加载阶段拦住。
		if prev, dup := r.caOwner[c.CAFingerprint]; dup {
			errs = append(errs, fmt.Errorf("clusters[%d] (%s): caFingerprint is the same as cluster %s (clusters must not share a CA)", i, c.Name, prev))
			continue
		}
		if prev, dup := r.cpOwner[c.APIServer]; dup {
			errs = append(errs, fmt.Errorf("clusters[%d] (%s): apiServer %s already belongs to cluster %s", i, c.Name, c.APIServer, prev))
			continue
		}
		r.clusters[c.Name] = c
		r.order = append(r.order, c.Name)
		r.caOwner[c.CAFingerprint] = c.Name
		for _, ip := range c.ControlPlanes {
			r.cpOwner[ip] = c.Name
		}
	}
	if len(errs) > 0 {
		return nil, errors.Join(errs...)
	}
	return r, nil
}

func (c Cluster) validate() error {
	var errs []error
	if c.Name == "" {
		errs = append(errs, errors.New("name must not be empty"))
	} else if strings.ContainsAny(c.Name, " \t/") {
		errs = append(errs, fmt.Errorf("name %q must not contain spaces or slashes", c.Name))
	}
	if len(c.ControlPlanes) == 0 {
		errs = append(errs, errors.New("controlPlanes must not be empty"))
	} else if net.ParseIP(c.APIServer) == nil {
		// 走到这里说明 apiServer 是显式写的（缺省会被 New 填成 controlPlanes[0]）。
		errs = append(errs, fmt.Errorf("apiServer %q is not a valid IP", c.APIServer))
	}
	for _, ip := range c.ControlPlanes {
		if net.ParseIP(ip) == nil {
			errs = append(errs, fmt.Errorf("controlPlanes contains an invalid IP: %q", ip))
		}
	}
	if !slices.Contains(c.ControlPlanes, c.APIServer) {
		errs = append(errs, fmt.Errorf("apiServer %q is not in controlPlanes", c.APIServer))
	}
	if !caFingerprintRe.MatchString(c.CAFingerprint) {
		errs = append(errs, fmt.Errorf("caFingerprint must be 64 lowercase hex characters (got %q)", c.CAFingerprint))
	}
	return errors.Join(errs...)
}

// Get 返回指定集群；名字未知时错误里列出可用名字，避免"打错名字静默用默认集群"。
func (r *Registry) Get(name string) (Cluster, error) {
	c, ok := r.clusters[name]
	if !ok {
		return Cluster{}, fmt.Errorf("unknown cluster %q (available: %s)", name, strings.Join(r.order, ", "))
	}
	return c, nil
}

// Names 按配置顺序返回集群名。
func (r *Registry) Names() []string { return slices.Clone(r.order) }

// All 按配置顺序返回全部集群。
func (r *Registry) All() []Cluster {
	out := make([]Cluster, 0, len(r.order))
	for _, n := range r.order {
		out = append(out, r.clusters[n])
	}
	return out
}

// ClusterByFingerprint 按 CA 指纹反查集群。
//
// 指纹在加载期已被校验唯一（New 拒绝重复），因此这里是 0 或 1 的函数——
// "这台节点属于哪套已登记集群"从这个问题出发永远只有一个答案，不需要调用方再挑。
// 指纹形态先归一化（去掉 kubeadm 的 `sha256:` 前缀、转小写）：节点侧算出来的形态与控制面
// 工具输出未必一致，而"同形"这件事只允许有一份实现（nodefacts.NormalizeFingerprint）。
func (r *Registry) ClusterByFingerprint(fp string) (Cluster, bool) {
	name, ok := r.caOwner[nodefacts.NormalizeFingerprint(fp)]
	if !ok {
		return Cluster{}, false
	}
	return r.clusters[name], true
}

// ClusterByControlPlane 按控制面 IP 反查集群（用于回答"流量现在指向谁"）。
//
// 与指纹同理：控制面 IP 跨集群唯一由 New 保证，所以这就是一个函数。
func (r *Registry) ClusterByControlPlane(ip string) (Cluster, bool) {
	name, ok := r.cpOwner[strings.TrimSpace(ip)]
	if !ok {
		return Cluster{}, false
	}
	return r.clusters[name], true
}

// Len 返回集群数量。
func (r *Registry) Len() int { return len(r.clusters) }
