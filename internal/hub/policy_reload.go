package hub

import (
	"net"
	"strings"
	"sync"
	"time"

	"github.com/scclabs/nodeferry/internal/rolecfg"
)

// policyCheckInterval 是 nodeferry.yaml 变更检查的最小间隔（包内变量，测试可缩短）。
var policyCheckInterval = 2 * time.Second

// policySnapshot 是支持运行期热加载的准入与版本策略快照（只读，整体替换）。
//
// 只覆盖四类频繁调整、且不影响监听端口与证书链的策略字段：
//   - identity.enrolled / identity.revoked（扩缩容入网与应急吊销）
//   - identity.allowedCIDRs（入网网段门禁）
//   - minAgentVersion（升级期临时放宽最低 agent 版本）
//
// 其它配置（listen、clusters、pki、limits 等）仍以启动时为准，避免中途换监听地址或注册表造成半途不一致。
type policySnapshot struct {
	identity        rolecfg.Identity
	allowed         []*net.IPNet
	allowedText     string
	minAgentVersion string
}

// policyReloader 按配置文件的 (size, mtime) 懒加载更新准入策略，与 certReloader 同形。
//
// 若 ConfigPath 为空（单测构造的纯内存 Server），退化为无文件检查，直接读取 Server.cfg（兼容测试原地改 s.cfg）。
// 若重载时文件不可读或校验失败，保留上一份有效快照并记 WARN（fail-safe，不放行也不崩）。
type policyReloader struct {
	path string
	srv  *Server

	mu   sync.Mutex
	cur  policySnapshot
	sig  string
	next time.Time
	bad  bool
}

func newPolicyReloader(path string, cfg rolecfg.Hub, s *Server) *policyReloader {
	allowed, allowedText := cfg.Identity.AllowedNetworks()
	snap := policySnapshot{
		identity:        cfg.Identity,
		allowed:         allowed,
		allowedText:     strings.Join(allowedText, ", "),
		minAgentVersion: cfg.MinAgentVersion,
	}
	var sig string
	if strings.TrimSpace(path) != "" {
		sig = fileSig(path)
	}
	return &policyReloader{
		path: strings.TrimSpace(path),
		srv:  s,
		cur:  snap,
		sig:  sig,
	}
}

func (r *policyReloader) current() policySnapshot {
	if r == nil || r.path == "" {
		// 纯内存模式（无配置文件路径）：直接读 s.cfg，保证单测原地修改 s.cfg.MinAgentVersion 等继续生效。
		allowed, allowedText := r.srv.cfg.Identity.AllowedNetworks()
		return policySnapshot{
			identity:        r.srv.cfg.Identity,
			allowed:         allowed,
			allowedText:     strings.Join(allowedText, ", "),
			minAgentVersion: r.srv.cfg.MinAgentVersion,
		}
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	now := r.srv.now()
	if now.Before(r.next) {
		return r.cur
	}
	r.next = now.Add(policyCheckInterval)
	sig := fileSig(r.path)
	if sig == r.sig {
		return r.cur
	}
	r.sig = sig
	loaded, err := rolecfg.LoadHub(rolecfg.Options{Path: r.path})
	if err != nil {
		if !r.bad {
			r.bad = true
			r.srv.log.Warn("hub policy config reload failed; keep using previous identity and minAgentVersion",
				"path", r.path, "err", err)
		}
		return r.cur
	}
	allowed, allowedText := loaded.Config.Identity.AllowedNetworks()
	next := policySnapshot{
		identity:        loaded.Config.Identity,
		allowed:         allowed,
		allowedText:     strings.Join(allowedText, ", "),
		minAgentVersion: loaded.Config.MinAgentVersion,
	}
	r.cur = next
	r.bad = false
	r.srv.log.Info("hub policy config reloaded",
		"path", r.path,
		"enrolled", len(next.identity.Enrolled),
		"revoked", len(next.identity.Revoked),
		"minAgentVersion", next.minAgentVersion)
	return next
}

// policy 返回当前生效的准入与最低版本策略（必要时触发热重载）。
func (s *Server) policy() policySnapshot {
	if s.policyRL == nil {
		allowed, allowedText := s.cfg.Identity.AllowedNetworks()
		return policySnapshot{
			identity:        s.cfg.Identity,
			allowed:         allowed,
			allowedText:     strings.Join(allowedText, ", "),
			minAgentVersion: s.cfg.MinAgentVersion,
		}
	}
	return s.policyRL.current()
}

// effectiveMinAgentVersion 基于热加载后的 minAgentVersion 计算当前生效的最低 agent 版本。
func (s *Server) effectiveMinAgentVersion(hubVersion string) (string, error) {
	p := s.policy()
	tmp := rolecfg.Hub{MinAgentVersion: p.minAgentVersion}
	return tmp.EffectiveMinAgentVersion(hubVersion)
}
