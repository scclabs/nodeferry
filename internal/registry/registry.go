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
)

// caFingerprintRe 是 CA 公钥 DER 的 sha256（小写十六进制）。
var caFingerprintRe = regexp.MustCompile(`^[0-9a-f]{64}$`)

// Cluster 描述一套独立物理集群的身份。
type Cluster struct {
	// Name 是集群短名（如 cluster-a / cluster-b），用于命令行 --from/--to 与日志。
	Name string `yaml:"name" json:"name"`
	// APIServer 是控制面主节点 IP：拉取 CA、签发 bootstrap token、执行 kubectl 等价操作都走它。
	// **可以留空**，此时取 ControlPlanes 的第一个（见 New）——多控制面集群里"用哪一台"通常无所谓，
	// 真要钉住某一台（例如只有它的凭据可用）再显式写。
	APIServer string `yaml:"apiServer" json:"apiServer"`
	// ControlPlanes 是全部控制面 IP；节点侧 nginx-proxy 的 upstream 必须与它完全一致。
	ControlPlanes []string `yaml:"controlPlanes" json:"controlPlanes"`
	// CAFingerprint 是 /etc/kubernetes/ssl/ca.crt 公钥 DER 的 sha256（小写十六进制）。
	CAFingerprint string `yaml:"caFingerprint" json:"caFingerprint"`
}

// Registry 是只读的集群集合。
type Registry struct {
	clusters map[string]Cluster
	order    []string
}

// New 校验并构造 Registry；一次性返回所有错误，便于配置修复。
func New(clusters []Cluster) (*Registry, error) {
	r := &Registry{clusters: make(map[string]Cluster, len(clusters))}
	caOwner := make(map[string]string, len(clusters)) // CA 指纹 → 集群名
	cpOwner := make(map[string]string, len(clusters)) // 控制面 IP → 集群名
	var errs []error
	for i, c := range clusters {
		// apiServer 缺省 = 控制面列表的第一个：少一个必填项，且不会指向列表外的地址。
		if c.APIServer == "" && len(c.ControlPlanes) > 0 {
			c.APIServer = c.ControlPlanes[0]
		}
		if err := c.validate(); err != nil {
			errs = append(errs, fmt.Errorf("clusters[%d] (%s): %w", i, c.Name, err))
			continue
		}
		if _, dup := r.clusters[c.Name]; dup {
			errs = append(errs, fmt.Errorf("clusters[%d]: 集群名重复: %s", i, c.Name))
			continue
		}
		// 跨集群自洽：CA 指纹重复意味着"这台节点属于谁"无法判定；控制面 IP 被两套集群共用
		// 则意味着这台机器同时是两边的控制面。两者都会让身份判定失去意义，必须在加载阶段拦住。
		if prev, dup := caOwner[c.CAFingerprint]; dup {
			errs = append(errs, fmt.Errorf("clusters[%d] (%s): caFingerprint 与集群 %s 相同（两套集群不能共用 CA）", i, c.Name, prev))
			continue
		}
		if prev, dup := cpOwner[c.APIServer]; dup {
			errs = append(errs, fmt.Errorf("clusters[%d] (%s): apiServer %s 已属于集群 %s", i, c.Name, c.APIServer, prev))
			continue
		}
		r.clusters[c.Name] = c
		r.order = append(r.order, c.Name)
		caOwner[c.CAFingerprint] = c.Name
		for _, ip := range c.ControlPlanes {
			cpOwner[ip] = c.Name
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
		errs = append(errs, errors.New("name 不能为空"))
	} else if strings.ContainsAny(c.Name, " \t/") {
		errs = append(errs, fmt.Errorf("name %q 不能包含空格或斜杠", c.Name))
	}
	if len(c.ControlPlanes) == 0 {
		errs = append(errs, errors.New("controlPlanes 不能为空"))
	} else if net.ParseIP(c.APIServer) == nil {
		// 走到这里说明 apiServer 是显式写的（缺省会被 New 填成 controlPlanes[0]）。
		errs = append(errs, fmt.Errorf("apiServer %q 不是合法 IP", c.APIServer))
	}
	for _, ip := range c.ControlPlanes {
		if net.ParseIP(ip) == nil {
			errs = append(errs, fmt.Errorf("controlPlanes 含非法 IP: %q", ip))
		}
	}
	if !slices.Contains(c.ControlPlanes, c.APIServer) {
		errs = append(errs, fmt.Errorf("apiServer %q 不在 controlPlanes 里", c.APIServer))
	}
	if !caFingerprintRe.MatchString(c.CAFingerprint) {
		errs = append(errs, fmt.Errorf("caFingerprint 必须是 64 位小写十六进制（当前 %q）", c.CAFingerprint))
	}
	return errors.Join(errs...)
}

// Get 返回指定集群；名字未知时错误里列出可用名字，避免"打错名字静默用默认集群"。
func (r *Registry) Get(name string) (Cluster, error) {
	c, ok := r.clusters[name]
	if !ok {
		return Cluster{}, fmt.Errorf("未知集群 %q（可用: %s）", name, strings.Join(r.order, ", "))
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

// Len 返回集群数量。
func (r *Registry) Len() int { return len(r.clusters) }
