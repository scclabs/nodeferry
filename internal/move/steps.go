package move

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"net"
	"regexp"
	"sort"
	"strings"
	"time"

	corev1 "k8s.io/api/core/v1"

	"github.com/scclabs/nodeferry/internal/cluster"
	"github.com/scclabs/nodeferry/internal/nodefacts"
	"github.com/scclabs/nodeferry/internal/sshx"
)

// minNodeDiskMB 是节点根分区余量下限（与巡检阈值一致）。
const minNodeDiskMB = 2048

// ---------------- 1. 预检（只读，无副作用） ----------------

func stepPreflight(ctx context.Context, s *Session) error {
	if err := s.resolve(ctx); err != nil {
		return err
	}
	var problems []string
	ok := func(format string, args ...any) { s.Log.Info("预检通过 " + fmt.Sprintf(format, args...)) }
	fail := func(format string, args ...any) { problems = append(problems, fmt.Sprintf(format, args...)) }
	resuming := s.Opts.Resume || s.Opts.JobID != ""

	// 1) 节点侧事实（resolve 阶段为了判定归属已经采集过，这里直接复用，不重复 SSH）
	facts, err := s.nodeFacts(ctx)
	if err != nil {
		return err
	}
	s.nodeCA = facts.CAFingerprint
	if s.noSource {
		// 无源接入：节点上不该有"活着的"旧身份（有就串集群）。
		switch {
		case facts.CAFingerprint == "":
			ok("节点 %s 上没有集群身份（干净节点）", s.label())
		case facts.CAFingerprint == s.To.CAFingerprint:
			if resuming {
				ok("resume：节点 %s 已在目标集群 %s", s.label(), s.To.Name)
			} else {
				fail("节点 %s 已经在目标集群 %s 里，无需再接入", s.label(), s.To.Name)
			}
		default:
			if s.Opts.Reset || resuming {
				s.Log.Warn("节点上已有其它集群的身份，将在 node-reset 步骤归档清理",
					"ca", short(facts.CAFingerprint))
			} else {
				fail("节点 %s 上已有其它集群的身份（CA %s）：直接接入会串集群，确认后加 --reset（工具会归档旧身份并清运行时残留）",
					s.label(), short(facts.CAFingerprint))
			}
		}
		// kubelet 与 kubelet.conf：用明确的探测，而不是"读不到就当没有"。
		if res, err := s.SSH.Run(ctx, s.NodeIP, "systemctl", "is-active", "kubelet"); err == nil {
			if strings.TrimSpace(res.Stdout) == "active" {
				if s.Opts.Reset || resuming {
					s.Log.Warn("kubelet 正在运行，node-reset 会先停掉它")
				} else {
					fail("节点 kubelet 正在运行：接入前必须停止（或加 --reset 由工具归档并清理）")
				}
			} else {
				ok("节点 kubelet 未运行")
			}
		} else {
			fail("无法确认 kubelet 状态: %v", err)
		}
		if _, err := s.SSH.Run(ctx, s.NodeIP, "test", "!", "-f", "/etc/kubernetes/kubelet.conf"); err != nil {
			if s.Opts.Reset || resuming {
				s.Log.Warn("节点上存在 /etc/kubernetes/kubelet.conf，node-reset 会归档它")
			} else {
				fail("节点上已有 /etc/kubernetes/kubelet.conf（旧集群身份）：请先 kubeadm reset，或加 --reset 由工具归档清理")
			}
		} else {
			ok("节点上没有残留的 /etc/kubernetes/kubelet.conf")
		}
	} else {
		// 有源：节点应该是源集群的活成员。
		switch {
		case facts.CAFingerprint == "":
			fail("节点 %s 读不到 /etc/kubernetes/ssl/ca.crt，无法确认当前位置", s.label())
		case facts.CAFingerprint == s.From.CAFingerprint:
			ok("节点 %s 当前属于源集群 %s", s.label(), s.From.Name)
		case facts.CAFingerprint == s.To.CAFingerprint:
			if resuming {
				ok("resume：节点 %s 已在目标集群 %s（join 已完成）", s.label(), s.To.Name)
			} else {
				fail("节点 %s 已经在目标集群 %s，无需平移", s.label(), s.To.Name)
			}
		default:
			if resuming {
				ok("resume：节点 %s 已脱离源集群（limbo，符合中途失败的预期）", s.label())
			} else {
				fail("节点 %s 的 CA 指纹（%s）既不属于 %s 也不属于 %s：位置不明",
					s.label(), short(facts.CAFingerprint), s.From.Name, s.To.Name)
			}
		}
		if facts.KubeletState != "active" && !resuming {
			fail("节点 kubelet 状态为 %s（源集群里应处于 active）", facts.KubeletState)
		}
	}
	if facts.KubeletState != "active" && !resuming {
		fail("节点 kubelet 状态为 %s（源集群里应处于 active）", facts.KubeletState)
	}
	if facts.DiskFreeMB < minNodeDiskMB {
		fail("节点根分区余量 %dMB < %dMB", facts.DiskFreeMB, minNodeDiskMB)
	}

	// 2/3) 源集群相关判据：无源作业不存在这些事实，显式声明跳过（不是静默略过）。
	if s.noSource {
		s.Log.Info("无源接入：跳过源集群相关判据（控制面可达性 / 源节点对象 / 节点负载）")
	} else {
		// 源集群控制面可达且 CA 与注册表一致
		if fp, err := controlPlaneCA(ctx, s, s.From.APIServer); err != nil {
			fail("控制面 %s(%s) 不可达或读不到 CA: %v", s.From.Name, s.From.APIServer, err)
		} else if fp != s.From.CAFingerprint {
			fail("控制面 %s(%s) 的 CA 指纹 %s ≠ 注册表 %s（CA 轮换或注册表过期）",
				s.From.Name, s.From.APIServer, short(fp), short(s.From.CAFingerprint))
		} else {
			ok("控制面 %s(%s) 可达，CA 与注册表一致", s.From.Name, s.From.APIServer)
		}

		// 源集群对象与负载
		if n, err := s.fromClient.Node(ctx, s.NodeName); err != nil {
			fail("读取源集群节点对象失败: %v", err)
		} else if n == nil {
			if !resuming {
				problems = append(problems, fmt.Sprintf("源集群 %s 里没有 node 对象 %s（cleanup 将跳过）", s.From.Name, s.NodeName))
			}
		} else {
			ok("源集群存在 node 对象 %s", s.NodeName)
		}
		if !resuming {
			busy, err := nonDaemonSetWorkloads(ctx, s, s.NodeName)
			switch {
			case err != nil:
				fail("检查节点负载失败: %v", err)
			case len(busy) > 0 && !s.Opts.Force:
				fail("节点上有非 DaemonSet 负载，平移会打断它们（确认可接受再加 --force）：%s", strings.Join(busy, ", "))
			case len(busy) > 0:
				s.Log.Warn("节点上有非 DaemonSet 负载，--force 放行", "pods", strings.Join(busy, ", "))
			default:
				ok("节点上只有 DaemonSet / 镜像 Pod")
			}
		}
	}
	// 4) 目标集群同名对象：按集群事实判定，不需要操作者预先授权（见 residue.go）
	d, err := assessResidue(ctx, s)
	switch {
	case err != nil:
		fail("检查目标集群残留对象失败: %v", err)
	case d.Action == ResidueNone:
		ok("目标集群无同名残留对象（将全新分配 podCIDR）")
	case d.Action == ResidueClean:
		cleaner := "source-cleanup"
		if s.noSource {
			cleaner = "target-prep"
		}
		ok("目标集群有这台机器的旧记录（%s）：将在 %s 自动清理，按全新节点加入", d.Detail, cleaner)
	default:
		fail("%s", d.Reason)
	}

	// 5) 目标集群：CA 一致 + apiserver 就绪 + 版本/运行时可比
	checkTargetReady(ctx, s, ok, fail)

	// 6) 节点环境类前提：环境类硬失败；形态偏离只警告（判据与分级见 docs/requirements.md）
	for _, n := range checkNodePreconditions(facts, hostOf(s.From.APIServer), ok, fail) {
		s.Log.Warn("前提偏离（未验证形态）: " + n)
	}

	if len(problems) > 0 {
		return preflightFailed(problems)
	}
	return nil
}

// checkTargetReady 校验目标集群是否"可接入"：控制面 CA 与注册表一致、
// apiserver /readyz 正常、节点与目标控制面的 kubelet/containerd/runc 可比、
// 运行时配置文件一致。move 与 join 共用同一份判据，避免两处逻辑漂移。
func checkTargetReady(ctx context.Context, s *Session, ok, fail func(string, ...any)) {
	if fp, err := controlPlaneCA(ctx, s, s.To.APIServer); err != nil {
		fail("控制面 %s(%s) 不可达或读不到 CA: %v", s.To.Name, s.To.APIServer, err)
	} else if fp != s.To.CAFingerprint {
		fail("控制面 %s(%s) 的 CA 指纹 %s ≠ 注册表 %s（CA 轮换或注册表过期）",
			s.To.Name, s.To.APIServer, short(fp), short(s.To.CAFingerprint))
	} else {
		ok("控制面 %s(%s) 可达，CA 与注册表一致", s.To.Name, s.To.APIServer)
	}

	if z, err := s.toClient.ReadyZ(ctx); err != nil {
		fail("目标集群 apiserver /readyz 失败: %v", err)
	} else if z != "ok" {
		fail("目标集群 apiserver /readyz 返回 %q", z)
	} else {
		ok("目标集群 %s apiserver /readyz=ok", s.To.Name)
	}

	facts, err := nodefacts.Collect(ctx, s.SSH, s.NodeIP)
	if err != nil {
		fail("采集节点 %s 的事实失败: %v", s.NodeIP, err)
		return
	}
	masterFacts, err := nodefacts.Collect(ctx, s.SSH, s.To.APIServer)
	if err != nil {
		fail("采集目标控制面 %s 的事实失败: %v", s.To.APIServer, err)
		return
	}
	// 版本门禁：受支持区间 + 上游 skew 规则（见 docs/compatibility.md）。
	// 原先用“kubelet+containerd+runc 字符串全等”，会把同 minor 不同 patch 误判为失败。
	vf := versionFacts{
		NodeKubelet:      facts.KubeletVersion,
		NodeKubeadm:      facts.Env.KubeadmVersion,
		NodeContainerd:   facts.ContainerdVersion,
		NodeRunc:         facts.RuncVersion,
		APIServer:        masterFacts.KubeletVersion,
		APIServerSource:  "目标控制面 kubelet",
		TargetKubeadm:    masterFacts.Env.KubeadmVersion,
		TargetContainerd: masterFacts.ContainerdVersion,
		TargetRunc:       masterFacts.RuncVersion,
	}
	if sv, err := s.toClient.ServerVersion(); err != nil {
		s.Log.Warn("读不到目标集群 apiserver 版本，退化为控制面 kubelet 版本判定", "err", err)
	} else {
		vf.APIServer = sv
		vf.APIServerSource = "apiserver"
	}
	problems, notes := vf.evaluate()
	for _, n := range notes {
		s.Log.Warn("版本提示: " + n)
	}
	for _, p := range problems {
		if s.Opts.AllowSkew {
			s.Log.Warn("版本不合规（--allow-skew 放行）: " + p)
			continue
		}
		fail("%s", p)
	}
	if len(problems) == 0 {
		ok("版本：kubelet %s、apiserver %s（%s），落在支持区间 %s 且 skew 合规",
			facts.KubeletVersion, vf.APIServer, vf.APIServerSource, supportedRangeText())
	}

	drift, skipped := checkRuntimeDrift(ctx, s)
	switch {
	case drift != nil && s.Opts.AllowRuntimeDrift:
		s.Log.Warn("运行时文件存在差异（--allow-runtime-drift 放行）", "detail", drift.Error())
	case drift != nil:
		fail("运行时文件与目标控制面不一致：%v（确认可接受后加 --allow-runtime-drift）", drift)
	case len(skipped) == 0:
		ok("containerd 配置与 CNI/runc 文件与目标控制面一致")
	default:
		// 两侧都不存在的文件无法核对：显式说明，绝不静默当成"一致"。
		s.Log.Warn("部分运行时文件在节点与目标控制面上都不存在，未参与核对",
			"files", strings.Join(skipped, ", "))
		ok("运行时文件核对完成（%d 项两侧均缺失，已跳过）", len(skipped))
	}

	// GPU 栈：只探测并告知，不阻断（见 docs/requirements.md §H）。
	// 节点当前还没有加入目标集群，但“这台机器上有没有 nvidia-smi”已经是
	// 目标集群 operator 会不会重装驱动的分水岭。
	checkGPUStack(ctx, s, facts, ok)
}

// ---------------- 2. 快照 ----------------

func stepSnapshot(ctx context.Context, s *Session) error {
	script, err := EnsureNodeScript(ctx, s.SSH, s.NodeIP, s.Cfg.ToolsDir)
	if err != nil {
		return err
	}
	res, err := s.SSH.RunScript(ctx, s.NodeIP, fmt.Sprintf("MASTER=%s%s %s snapshot pre-move",
		sshx.ShellQuote(s.From.APIServer), s.backupRootEnv(), sshx.ShellQuote(script)))
	if err != nil {
		return fmt.Errorf("节点快照失败: %w", err)
	}
	snap := parseSnapshotDir(res.Stdout)
	if snap == "" {
		return fmt.Errorf("未能从快照输出中解析目录（输出: %s）", strings.TrimSpace(res.Stdout))
	}
	s.Job.Snapshot = snap
	if err := s.Job.Save(); err != nil {
		return err
	}
	s.Log.Info("回滚锚点已就绪", "snapshot", snap)
	return nil
}

func verifySnapshot(ctx context.Context, s *Session) error {
	res, err := s.SSH.Run(ctx, s.NodeIP, "test", "-d", s.Job.Snapshot)
	if err != nil {
		return fmt.Errorf("快照目录不存在或不可读: %s", s.Job.Snapshot)
	}
	_ = res
	return nil
}

// ---------------- 3. 目标集群准备（staging + token） ----------------

func stepTargetPrep(ctx context.Context, s *Session) error {
	// 3-0) 目标集群里这台节点的旧记录：先按事实判定并清理（活成员/归属不明会在此拒绝），
	// 然后才准备 token 等东西——不要"先发了 token 才发现对象冲突"。
	// join 流程没有 source-cleanup 步骤，这里是它真正执行清理的地方。
	if err := cleanTargetResidue(ctx, s); err != nil {
		return err
	}

	// 3a) 运行时配置对照：只推送小体积配置到 staging，不静默覆盖节点现网文件。
	driftErr, skipped := checkRuntimeDrift(ctx, s)
	if len(skipped) > 0 {
		s.Log.Warn("以下运行时文件在节点与目标控制面上都不存在，未参与核对",
			"files", strings.Join(skipped, ", "))
	}
	if driftErr == nil {
		s.Log.Info("运行时配置与目标一致，无需推送 staging")
	} else {
		s.Log.Warn("运行时配置存在差异，将差异文件推送到节点 staging 供人工核对（不自动覆盖）", "detail", driftErr.Error())
		if err := pushRuntimeConfigToStaging(ctx, s); err != nil {
			return err
		}
	}

	// 3b) join token（必须在破坏性步骤之前准备好）
	token, hash, err := createJoinToken(ctx, s)
	if err != nil {
		return err
	}
	caHash, err := controlPlaneCACertHash(ctx, s, s.To.APIServer)
	if err != nil {
		return fmt.Errorf("计算目标集群 CA cert hash 失败: %w", err)
	}
	if hash != caHash {
		return fmt.Errorf("token 的 CA hash(%s) 不属于目标集群 %s(%s)：取错集群？", short(hash), s.To.Name, short(caHash))
	}
	env := fmt.Sprintf("JOIN_TOKEN=%s\nJOIN_TOKEN_CACERT_HASH=%s\nJOIN_URL=%s:6443\n",
		token, hash, s.To.APIServer)
	path := strings.TrimRight(s.Cfg.ToolsDir, "/") + "/join-env-" + s.Job.ID + ".sh"
	remote := fmt.Sprintf("umask 077; cat > %s && chmod 600 %s && sha256sum %s | cut -d' ' -f1",
		sshx.ShellQuote(path), sshx.ShellQuote(path), sshx.ShellQuote(path))
	res, err := s.SSH.RunScriptStdin(ctx, s.To.APIServer, strings.NewReader(env), s.SSH.CommandTimeout(), remote)
	if err != nil {
		return fmt.Errorf("在目标控制面写入 join-env 失败: %w", err)
	}
	_ = res
	s.joinEnvRemote = path
	s.Job.CAHash = hash
	if err := s.Job.Save(); err != nil {
		return err
	}
	s.Log.Info("token 已生成并校验（明文只存在于控制面 0600 文件，不落台账/日志）",
		"caHash", short(hash), "env", path)
	return nil
}

func verifyTargetPrep(ctx context.Context, s *Session) error {
	if s.joinEnvRemote == "" {
		return errors.New("join-env 路径为空（target-prep 未完成）")
	}
	res, err := s.SSH.Run(ctx, s.To.APIServer, "test", "-s", s.joinEnvRemote)
	if err != nil {
		return fmt.Errorf("目标控制面上 join-env 不存在或为空: %s", s.joinEnvRemote)
	}
	_ = res
	return nil
}

// ---------------- 4. 源集群摘除 ----------------

func stepSourceCleanup(ctx context.Context, s *Session) error {
	if err := s.fromClient.DeleteNode(ctx, s.NodeName); err != nil {
		return err
	}
	if err := s.fromClient.DeleteCiliumNode(ctx, s.NodeName); err != nil {
		s.Log.Warn("删除源集群 CiliumNode 失败（不阻塞）", "err", err)
	}
	if n, err := deleteNodeCSRs(ctx, s); err != nil {
		s.Log.Warn("清理源集群 CSR 失败（不阻塞）", "err", err)
	} else if n > 0 {
		s.Log.Info("已清理源集群 CSR", "count", n)
	}
	// 目标集群里这台机器的旧记录：按事实判定后自动清理（判定为活成员/归属不明时会在此拒绝）。
	if err := cleanTargetResidue(ctx, s); err != nil {
		return err
	}
	return nil
}

func verifySourceCleanup(ctx context.Context, s *Session) error {
	deadline := time.Now().Add(30 * time.Second)
	for {
		n, err := s.fromClient.Node(ctx, s.NodeName)
		if err != nil {
			return err
		}
		if n == nil {
			break
		}
		if time.Now().After(deadline) {
			return fmt.Errorf("源集群 %s 仍有 node 对象 %s", s.From.Name, s.NodeName)
		}
		time.Sleep(2 * time.Second)
	}
	if cn, err := s.fromClient.CiliumNode(ctx, s.NodeName); err != nil {
		return err
	} else if cn.Exists {
		s.Log.Warn("源集群 CiliumNode 仍存在：不影响 join，但旧 IPAM 分配可能暂留")
	} else {
		s.Log.Info("源集群 CiliumNode 已回收（IPAM 分配随之释放）")
	}
	return nil
}

// ---------------- 5. 节点脱离旧身份 ----------------

func stepDetach(ctx context.Context, s *Session) error {
	script, err := EnsureNodeScript(ctx, s.SSH, s.NodeIP, s.Cfg.ToolsDir)
	if err != nil {
		return err
	}
	// MASTER 必须显式传：脚本内置的默认值是某台真机 IP，不能让它决定归档/快照的位置。
	res, err := s.SSH.RunScript(ctx, s.NodeIP, fmt.Sprintf("MASTER=%s%s %s detach",
		sshx.ShellQuote(s.From.APIServer), s.backupRootEnv(), sshx.ShellQuote(script)))
	if err != nil {
		if res.Stdout != "" {
			s.Log.Error("detach 输出", "stdout", strings.TrimSpace(res.Stdout))
		}
		return fmt.Errorf("节点 detach 失败: %w", err)
	}
	for _, line := range strings.Split(strings.TrimSpace(res.Stdout), "\n") {
		if strings.TrimSpace(line) != "" {
			s.Log.Info("detach: " + strings.TrimSpace(line))
		}
	}
	return nil
}

func verifyDetach(ctx context.Context, s *Session) error {
	state, err := s.SSH.Run(ctx, s.NodeIP, "systemctl", "is-active", "kubelet")
	active := strings.TrimSpace(state.Stdout) == "active"
	if active {
		return errors.New("kubelet 仍在运行，后续下发代理会串集群")
	}
	if _, err := s.SSH.Run(ctx, s.NodeIP, "test", "!", "-f", "/etc/kubernetes/kubelet.conf"); err != nil {
		return errors.New("旧身份 /etc/kubernetes/kubelet.conf 仍在（join 会命中 preflight）")
	}
	if n, err := containerCount(ctx, s); err == nil && n > 0 {
		s.Log.Warn("节点上仍有容器未清理", "count", n)
	}
	s.Log.Info("门禁：kubelet 已停止，旧身份已归档")
	_ = err
	return nil
}

// ---------------- 6. 渲染代理指向目标控制面 ----------------

func stepRenderProxy(ctx context.Context, s *Session) error {
	conf := renderNginxConf(s.To.ControlPlanes, 6443)

	image := defaultNginxImage
	if res, err := s.SSH.Run(ctx, s.NodeIP, "awk", "/image:/{print $2; exit}", "/etc/kubernetes/manifests/nginx-proxy.yml"); err == nil {
		if v := strings.TrimSpace(res.Stdout); v != "" {
			image = v
		}
	}
	sum := sha256.Sum256([]byte(conf))
	pod := renderNginxPod(image, hex.EncodeToString(sum[:]))

	backup := fmt.Sprintf("%s/backup/proxy-%s", strings.TrimRight(s.Cfg.ToolsDir, "/"), time.Now().Format("20060102-150405"))
	prep := fmt.Sprintf("mkdir -p %s /etc/nginx /etc/kubernetes/manifests; for f in /etc/nginx/nginx.conf /etc/kubernetes/manifests/nginx-proxy.yml; do [ -f $f ] && cp -a $f %s/; done; echo BACKED_UP",
		sshx.ShellQuote(backup), sshx.ShellQuote(backup))
	if _, err := s.SSH.RunScript(ctx, s.NodeIP, prep); err != nil {
		return fmt.Errorf("备份节点现有代理配置失败: %w", err)
	}
	if err := pushFile(ctx, s, s.NodeIP, "/etc/nginx/nginx.conf", conf); err != nil {
		return err
	}
	if err := pushFile(ctx, s, s.NodeIP, "/etc/kubernetes/manifests/nginx-proxy.yml", pod); err != nil {
		return err
	}
	s.Log.Info("代理配置已下发", "upstreams", strings.Join(s.To.ControlPlanes, ","), "image", image, "backup", backup)

	// 静态 Pod 由 kubelet 拉起；detach 后 kubelet 是停的，交由 join 后自动生效。
	if _, err := s.SSH.RunScript(ctx, s.NodeIP, "systemctl is-active --quiet kubelet && { systemctl restart kubelet; echo restarted; } || echo 'kubelet 未运行，join 后自动生效'"); err != nil {
		return fmt.Errorf("重启 kubelet 失败: %w", err)
	}
	return nil
}

func verifyRenderProxy(ctx context.Context, s *Session) error {
	got, err := proxyUpstreams(ctx, s, s.NodeIP)
	if err != nil {
		return err
	}
	want := append([]string(nil), s.To.ControlPlanes...)
	sort.Strings(want)
	if strings.Join(got, ",") != strings.Join(want, ",") {
		return fmt.Errorf("节点代理 upstream=%s ≠ 目标集群控制面 %s（会连错集群）",
			strings.Join(got, ","), strings.Join(want, ","))
	}
	s.Log.Info("门禁：代理 upstream 指向目标集群控制面", "upstreams", strings.Join(got, ","))
	return nil
}

// ---------------- 7. join ----------------

func stepJoin(ctx context.Context, s *Session) error {
	// 目标控制面与节点上的 join-env 都含**明文 bootstrap token**，无论 join 成败都必须删除。
	// 早期实现只在成功路径删，于是一次失败的 join 就把 token 长期留在控制面磁盘上
	// （这正是 cp-hygiene 巡检会报的残留）。用 defer + WithoutCancel 保证取消/超时也清理。
	var nodeEnvFile string
	defer func() { s.dropJoinEnv(ctx, nodeEnvFile) }()

	script, err := EnsureNodeScript(ctx, s.SSH, s.NodeIP, s.Cfg.ToolsDir)
	if err != nil {
		return err
	}
	// 从目标控制面取回 join-env（明文 token 不经命令行、不经日志）
	res, err := s.SSH.Run(ctx, s.To.APIServer, "base64", "-w0", s.joinEnvRemote)
	if err != nil {
		return fmt.Errorf("读取目标控制面的 join-env 失败: %w", err)
	}
	envBytes, err := base64.StdEncoding.DecodeString(strings.TrimSpace(res.Stdout))
	if err != nil {
		return fmt.Errorf("解码 join-env 失败: %w", err)
	}
	remoteEnv := fmt.Sprintf("%s/.join-env-%s.sh", strings.TrimRight(s.Cfg.ToolsDir, "/"), s.Job.ID)
	nodeEnvFile = remoteEnv
	push := fmt.Sprintf("umask 077; cat > %s && chmod 600 %s", sshx.ShellQuote(remoteEnv), sshx.ShellQuote(remoteEnv))
	if _, err := s.SSH.RunScriptStdin(ctx, s.NodeIP, strings.NewReader(string(envBytes)), s.SSH.CommandTimeout(), push); err != nil {
		return fmt.Errorf("下发 join-env 到节点失败: %w", err)
	}

	run := fmt.Sprintf("set -a; . %s; set +a; rc=0; MASTER=%s SERVER_OVERRIDE=localhost:6443 ASSUME_YES=1 %s join || rc=$?; rm -f %s; exit $rc",
		sshx.ShellQuote(remoteEnv), sshx.ShellQuote(s.To.APIServer), sshx.ShellQuote(script), sshx.ShellQuote(remoteEnv))
	joinRes, err := s.SSH.RunScript(ctx, s.NodeIP, run)
	if err != nil {
		logs, _ := s.SSH.Run(ctx, s.NodeIP, "journalctl", "-u", "kubelet", "-n", "25", "--no-pager")
		return fmt.Errorf("kubeadm join 失败: %w\n  kubelet 最近日志:\n%s", err, indent(strings.TrimSpace(logs.Stdout), "    | "))
	}
	if out := strings.TrimSpace(joinRes.Stdout); out != "" {
		for _, line := range strings.Split(out, "\n") {
			s.Log.Info("join: " + strings.TrimSpace(line))
		}
	}
	return nil
}

// dropJoinEnv 删除控制面与节点上的 join-env（两者都含明文 bootstrap token）。
//
// 幂等；用 WithoutCancel 包装 ctx，保证 Ctrl-C / 步骤超时之后仍然会执行清理。
func (s *Session) dropJoinEnv(ctx context.Context, nodeEnvFile string) {
	cleanupCtx := context.WithoutCancel(ctx)
	if s.joinEnvRemote != "" {
		if _, err := s.SSH.Run(cleanupCtx, s.To.APIServer, "rm", "-f", s.joinEnvRemote); err != nil {
			s.Log.Error("删除目标控制面 join-env 失败，请立即手工删除（含明文 bootstrap token）",
				"path", s.joinEnvRemote, "err", err)
		}
	}
	if nodeEnvFile != "" {
		if _, err := s.SSH.Run(cleanupCtx, s.NodeIP, "rm", "-f", nodeEnvFile); err != nil {
			s.Log.Warn("删除节点上的 join-env 失败（含明文 bootstrap token）",
				"path", nodeEnvFile, "err", err)
		}
	}
}

func verifyJoin(ctx context.Context, s *Session) error {
	fp, err := nodeCAFingerprint(ctx, s.SSH, s.NodeIP)
	if err != nil {
		return err
	}
	if fp != s.To.CAFingerprint {
		return fmt.Errorf("节点 CA(%s) ≠ 目标集群 CA(%s)：join 后身份不对", short(fp), short(s.To.CAFingerprint))
	}
	s.Log.Info("门禁：节点身份已切换为目标集群", "cluster", s.To.Name, "ca", short(fp))
	return nil
}

// ---------------- 8. 验收 ----------------

func stepVerify(ctx context.Context, s *Session) error {
	if err := waitNodeReady(ctx, s, s.Opts.ReadyTimeout); err != nil {
		return err
	}
	script, err := EnsureNodeScript(ctx, s.SSH, s.NodeIP, s.Cfg.ToolsDir)
	if err != nil {
		return err
	}
	res, err := s.SSH.RunScript(ctx, s.NodeIP, fmt.Sprintf("MASTER=%s %s verify",
		sshx.ShellQuote(s.To.APIServer), sshx.ShellQuote(script)))
	if res.Stdout != "" {
		for _, line := range strings.Split(strings.TrimSpace(res.Stdout), "\n") {
			s.Log.Info("节点自检: " + strings.TrimSpace(line))
		}
	}
	if err != nil {
		return fmt.Errorf("节点侧自检未通过: %w", err)
	}
	return nil
}

func verifyFinal(ctx context.Context, s *Session) error {
	n, err := s.toClient.Node(ctx, s.NodeName)
	if err != nil {
		return err
	}
	if n == nil {
		return fmt.Errorf("目标集群 %s 里没有 node 对象 %s", s.To.Name, s.NodeName)
	}
	if !isReady(n) {
		return fmt.Errorf("目标集群里 %s 未 Ready", s.NodeName)
	}

	// 地址块必须落在目标集群的 Cilium IPAM 池里。
	//
	// 注意：不能拿 Node.spec.podCIDR 与 CiliumNode IPAM 做相等比较——真机核对过，
	// Cilium（cluster-pool 模式）自己分配并写入 CiliumNode，根本不读
	// kube-controller-manager 写入的 Node.spec.podCIDR；现网两套集群里绝大多数健康节点
	// 这两个值都不相等（例如 mn-192-168-3-21：Node=172.24.0.0/24，Cilium=172.24.3.0/24）。
	// 真正要判定的是：Cilium 给这个节点分的块，是否属于目标集群的池。
	pool, err := s.toClient.CiliumPool(ctx)
	if err != nil {
		return err
	}
	cn, err := s.toClient.CiliumNode(ctx, s.NodeName)
	if err != nil {
		return err
	}
	if !cn.Exists {
		return fmt.Errorf("目标集群里没有 %s 的 CiliumNode：cilium-agent 尚未注册 IPAM，节点上的 Pod 拿不到地址（检查 cilium-agent 与节点标签）", s.NodeName)
	}
	if len(cn.IPAMPodCIDRs) == 0 {
		return fmt.Errorf("%s 的 CiliumNode 没有 IPAM 分配（cilium-agent 未就绪？）", s.NodeName)
	}
	for _, cidr := range cn.IPAMPodCIDRs {
		if err := cluster.PoolContains(pool.CIDR, pool.MaskSize, cidr); err != nil {
			return fmt.Errorf("Cilium 给 %s 分配的地址块有问题: %w", s.NodeName, err)
		}
	}
	if podCIDR := strings.TrimSpace(n.Spec.PodCIDR); podCIDR != "" {
		if err := cluster.PoolContains(pool.CIDR, pool.MaskSize, podCIDR); err != nil {
			return fmt.Errorf("Node.spec.podCIDR 不属于目标集群池: %w", err)
		}
		if !contains(cn.IPAMPodCIDRs, podCIDR) {
			s.Log.Info("Node.spec.podCIDR 与 Cilium IPAM 不同（本环境属正常：两者各自分配，Cilium 不读 Node.spec.podCIDR）",
				"nodePodCIDR", podCIDR, "ciliumIPAM", strings.Join(cn.IPAMPodCIDRs, ","))
		}
	}

	// 节点上的 Cilium agent 必须就绪，否则地址块分配了也下发不下去。
	if err := ciliumAgentReady(ctx, s); err != nil {
		return err
	}

	ups, err := proxyUpstreams(ctx, s, s.NodeIP)
	if err != nil {
		return err
	}
	sort.Strings(ups)
	want := append([]string(nil), s.To.ControlPlanes...)
	sort.Strings(want)
	if strings.Join(ups, ",") != strings.Join(want, ",") {
		return fmt.Errorf("代理 upstream=%s ≠ 目标控制面 %s", strings.Join(ups, ","), strings.Join(want, ","))
	}
	facts, err := nodefacts.Collect(ctx, s.SSH, s.NodeIP)
	if err != nil {
		return err
	}
	if facts.KubeletState != "active" {
		return fmt.Errorf("kubelet 状态为 %s（应为 active）", facts.KubeletState)
	}
	s.Log.Info("最终验收通过", "node", s.NodeName, "cluster", s.To.Name,
		"ciliumIPAM", strings.Join(cn.IPAMPodCIDRs, ","), "pool", pool.CIDR+"/"+fmt.Sprint(pool.MaskSize),
		"certDaysLeft", facts.CertDaysLeft, "certCN", facts.ClientCertCN)
	return nil
}

// ciliumAgentReady 确认节点上的 cilium-agent 已就绪。
//
// 必须轮询：节点 Ready 由 kubelet 决定，往往比 cilium-agent 的就绪探针早十几秒
// （真机实测：kubelet Ready 时 cilium-agent 才 Running 4 秒，探针尚未通过）。
// 单次采样会把正常的收敛过程误判成故障。
func ciliumAgentReady(ctx context.Context, s *Session) error {
	timeout := s.Opts.ReadyTimeout
	if timeout <= 0 || timeout > 2*time.Minute {
		timeout = 2 * time.Minute
	}
	deadline := time.Now().Add(timeout)
	var last string
	for {
		state, ready, err := ciliumAgentState(ctx, s)
		switch {
		case err != nil:
			return err
		case ready:
			if last != "" {
				s.Log.Info("cilium-agent 已就绪", "状态", state)
			}
			return nil
		default:
			last = state
		}
		if time.Now().After(deadline) {
			return fmt.Errorf("等待 %s 上 cilium-agent 就绪超时（%s）：%s", s.NodeName, timeout, last)
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(2 * time.Second):
		}
	}
}

// ciliumAgentState 返回 cilium-agent 容器的可读状态与是否就绪。
func ciliumAgentState(ctx context.Context, s *Session) (string, bool, error) {
	pods, err := s.toClient.PodsOnNode(ctx, s.NodeName)
	if err != nil {
		return "", false, err
	}
	for _, p := range pods {
		if !strings.HasPrefix(p.Name, "cilium-") || strings.Contains(p.Name, "envoy") {
			continue
		}
		if p.DeletionTimestamp != nil {
			continue // 旧 Pod 正在删除，等新 Pod
		}
		for _, cs := range p.Status.ContainerStatuses {
			if cs.Name != "cilium-agent" {
				continue
			}
			switch {
			case cs.Ready:
				return "Ready", true, nil
			case cs.State.Running != nil:
				return fmt.Sprintf("Running（启动于 %s，就绪探针尚未通过）",
					cs.State.Running.StartedAt.Format("15:04:05")), false, nil
			case cs.State.Waiting != nil:
				return fmt.Sprintf("Waiting: %s %s", cs.State.Waiting.Reason, cs.State.Waiting.Message), false, nil
			case cs.State.Terminated != nil:
				return fmt.Sprintf("Terminated: %s (exit %d) %s",
					cs.State.Terminated.Reason, cs.State.Terminated.ExitCode, cs.State.Terminated.Message), false, nil
			}
			return "状态未知", false, nil
		}
	}
	return "节点上没有 cilium-agent Pod（CNI 不会生效）", false, nil
}

// ---------------- 辅助 ----------------

const defaultNginxImage = "mir.blsc.cn/docker.io/library/nginx:1.30.1-alpine"

func isIP(s string) bool { return net.ParseIP(strings.TrimSpace(s)) != nil }

func contains(list []string, v string) bool {
	for _, x := range list {
		if x == v {
			return true
		}
	}
	return false
}

// backupRootEnv 让节点脚本把快照/归档写到配置的快照目录（脚本默认 ${TOOLS_DIR}/backup）。
// 返回带前导空格的前缀，便于拼进 `MASTER=... BACKUP_ROOT=... <script>` 形式。
func (s *Session) backupRootEnv() string {
	root := strings.TrimSpace(s.Cfg.Move.SnapshotDir)
	if root == "" {
		return ""
	}
	return " BACKUP_ROOT=" + sshx.ShellQuote(root)
}

// fileDigest 描述某一侧文件的存在性与内容哈希。
type fileDigest struct {
	Exists bool
	SHA256 string
}

func (d fileDigest) String() string {
	if !d.Exists {
		return "缺失"
	}
	return short(d.SHA256)
}

// checkRuntimeDrift 对比节点与目标控制面的运行时文件。
//
// 两类结论严格分开，绝不合并：
//   - drift 非空：确实不一致（或一侧缺失），需要 --allow-runtime-drift 放行；
//   - skipped 非空：两侧都不存在，无法核对。**显式**报出来，而不是当成"一致"。
func checkRuntimeDrift(ctx context.Context, s *Session) (drift error, skipped []string) {
	paths := []string{"/etc/containerd/config.toml", "/usr/local/bin/runc"}
	var diffs []string
	for _, p := range paths {
		node, err := fileSHA256(ctx, s.SSH, s.NodeIP, p)
		if err != nil {
			return err, nil
		}
		master, err := fileSHA256(ctx, s.SSH, s.To.APIServer, p)
		if err != nil {
			return err, nil
		}
		switch {
		case node.Exists && master.Exists:
			if node.SHA256 != master.SHA256 {
				diffs = append(diffs, fmt.Sprintf("%s（节点 %s ≠ 目标 %s）", p, node, master))
			}
		case node.Exists != master.Exists:
			diffs = append(diffs, fmt.Sprintf("%s（节点 %s，目标 %s）", p, node, master))
		default:
			skipped = append(skipped, p)
		}
	}
	if len(diffs) > 0 {
		return errors.New(strings.Join(diffs, "; ")), skipped
	}
	return nil, skipped
}

func pushRuntimeConfigToStaging(ctx context.Context, s *Session) error {
	staging := strings.TrimRight(s.Cfg.ToolsDir, "/") + "/staging"
	res, err := s.SSH.Run(ctx, s.To.APIServer, "tar", "-C", "/", "-cf", "-", "etc/containerd/config.toml", "etc/containerd/certs.d")
	if err != nil {
		return fmt.Errorf("在目标控制面打包运行时配置失败: %w", err)
	}
	script := fmt.Sprintf("umask 077; mkdir -p %s && tar -C %s -xf - && echo PUSHED",
		sshx.ShellQuote(staging), sshx.ShellQuote(staging))
	if _, err := s.SSH.RunScriptStdin(ctx, s.NodeIP, strings.NewReader(res.Stdout), 5*time.Minute, script); err != nil {
		return fmt.Errorf("推送运行时配置到节点 staging 失败: %w", err)
	}
	s.Log.Info("运行时配置已推送到节点 staging（未覆盖现网文件）", "staging", staging)
	return nil
}

// fileSHA256 取远端文件的 sha256 与存在性。
//
// 关键：**不能**把"命令非 0 退出"直接当成"文件不存在"——权限不足等错误同样会非 0，
// 那样两侧都拿到空串就退化成"空 == 空 判一致"（bash 版正是这样假通过的）。
// 这里让远端显式输出 MISSING，其余输出必须是合法的 64 位小写十六进制，否则直接报错。
func fileSHA256(ctx context.Context, ex *sshx.Client, host, path string) (fileDigest, error) {
	script := fmt.Sprintf("if [ -e %s ]; then sha256sum %s | cut -d' ' -f1; else echo MISSING; fi",
		sshx.ShellQuote(path), sshx.ShellQuote(path))
	res, err := ex.RunScript(ctx, host, script)
	if err != nil {
		return fileDigest{}, fmt.Errorf("读取 %s:%s 的哈希失败: %w", host, path, err)
	}
	return parseDigest(host, path, res.Stdout)
}

// parseDigest 解析 fileSHA256 的远端输出（纯函数，便于单测）。
func parseDigest(host, path, out string) (fileDigest, error) {
	out = strings.TrimSpace(out)
	if out == "MISSING" {
		return fileDigest{}, nil
	}
	if len(out) != 64 {
		return fileDigest{}, fmt.Errorf("%s:%s 的 sha256 输出无法解析（长度 %d，期望 64）: %q",
			host, path, len(out), clip(out, 80))
	}
	for _, c := range out {
		if (c < '0' || c > '9') && (c < 'a' || c > 'f') {
			return fileDigest{}, fmt.Errorf("%s:%s 的 sha256 输出含非法字符: %q", host, path, clip(out, 80))
		}
	}
	return fileDigest{Exists: true, SHA256: out}, nil
}

// clip 截断过长输出，避免把远端噪声刷进错误信息。
func clip(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return s[:n] + "…"
}

func pushFile(ctx context.Context, s *Session, host, path, content string) error {
	script := fmt.Sprintf("umask 022; cat > %s", sshx.ShellQuote(path))
	if _, err := s.SSH.RunScriptStdin(ctx, host, strings.NewReader(content), s.SSH.CommandTimeout(), script); err != nil {
		return fmt.Errorf("写入 %s:%s 失败: %w", host, path, err)
	}
	return nil
}

func controlPlaneCA(ctx context.Context, s *Session, host string) (string, error) {
	return nodeCAFingerprint(ctx, s.SSH, host)
}

func nodeCAFingerprint(ctx context.Context, ex *sshx.Client, host string) (string, error) {
	res, err := ex.Run(ctx, host, "base64", "-w0", "/etc/kubernetes/ssl/ca.crt")
	if err != nil {
		return "", err
	}
	pem, err := base64.StdEncoding.DecodeString(strings.TrimSpace(res.Stdout))
	if err != nil {
		return "", err
	}
	return nodefacts.FingerprintFromCertPEM(pem)
}

// controlPlaneCACertHash 返回 kubeadm 的 --discovery-token-ca-cert-hash（公钥 SPKI 的 sha256）。
func controlPlaneCACertHash(ctx context.Context, s *Session, host string) (string, error) {
	res, err := s.SSH.Run(ctx, host, "base64", "-w0", "/etc/kubernetes/ssl/ca.crt")
	if err != nil {
		return "", err
	}
	pem, err := base64.StdEncoding.DecodeString(strings.TrimSpace(res.Stdout))
	if err != nil {
		return "", err
	}
	return nodefacts.KubeadmJoinTokenHashFromPEM(pem)
}

// createJoinToken 在目标控制面上用 kubeadm 生成 bootstrap token 与 join 参数。
func createJoinToken(ctx context.Context, s *Session) (token, caHash string, err error) {
	res, err := s.SSH.Run(ctx, s.To.APIServer, "kubeadm", "token", "create", "--print-join-command", "--ttl", s.Opts.TokenTTL.String())
	if err != nil {
		return "", "", fmt.Errorf("kubeadm token create 失败（目标控制面 %s）: %w", s.To.APIServer, err)
	}
	fields := strings.Fields(res.Stdout)
	for i := 0; i < len(fields); i++ {
		switch fields[i] {
		case "--token":
			if i+1 < len(fields) {
				token = fields[i+1]
			}
		case "--discovery-token-ca-cert-hash":
			if i+1 < len(fields) {
				caHash = fields[i+1]
			}
		}
	}
	if token == "" || caHash == "" {
		return "", "", fmt.Errorf("解析 kubeadm join 参数失败（输出: %s）", strings.TrimSpace(res.Stdout))
	}
	return token, caHash, nil
}

func containerCount(ctx context.Context, s *Session) (int, error) {
	res, err := s.SSH.RunScript(ctx, s.NodeIP,
		"crictl --runtime-endpoint unix:///run/containerd/containerd.sock ps -q 2>/dev/null | wc -l")
	if err != nil {
		return 0, err
	}
	var n int
	fmt.Sscanf(strings.TrimSpace(res.Stdout), "%d", &n)
	return n, nil
}

func proxyUpstreams(ctx context.Context, s *Session, host string) ([]string, error) {
	res, err := s.SSH.Run(ctx, host, "awk",
		"/^[[:space:]]*server[[:space:]]+[0-9.]+:6443/ {for(i=1;i<=NF;i++) if ($i ~ /:6443;?$/) {gsub(/;/,\"\",$i); print $i}}",
		"/etc/nginx/nginx.conf")
	if err != nil {
		return nil, fmt.Errorf("读取 %s 的 nginx upstream 失败: %w", host, err)
	}
	seen := map[string]bool{}
	var out []string
	for _, line := range strings.Split(res.Stdout, "\n") {
		ip := strings.TrimSuffix(strings.TrimSpace(strings.SplitN(line, ":", 2)[0]), ":")
		if ip == "" || seen[ip] {
			continue
		}
		seen[ip] = true
		out = append(out, ip)
	}
	sort.Strings(out)
	return out, nil
}

func nonDaemonSetWorkloads(ctx context.Context, s *Session, nodeName string) ([]string, error) {
	pods, err := s.fromClient.PodsOnNode(ctx, nodeName)
	if err != nil {
		return nil, err
	}
	var out []string
	for _, p := range pods {
		if p.Namespace == "kube-system" && strings.HasPrefix(p.Name, "nginx-proxy") {
			continue
		}
		skip := false
		for _, o := range p.OwnerReferences {
			if o.Kind == "DaemonSet" || o.Kind == "Node" {
				skip = true
				break
			}
		}
		if !skip {
			out = append(out, p.Namespace+"/"+p.Name)
		}
	}
	sort.Strings(out)
	return out, nil
}
func deleteNodeCSRs(ctx context.Context, s *Session) (int, error) {
	csrs, err := s.fromClient.CSRs(ctx)
	if err != nil {
		return 0, err
	}
	n := 0
	for _, c := range csrs {
		if !strings.Contains(c.Spec.Username, s.NodeName) {
			continue
		}
		if err := s.fromClient.DeleteCSR(ctx, c.Name); err == nil {
			n++
		}
	}
	return n, nil
}

func waitNodeReady(ctx context.Context, s *Session, timeout time.Duration) error {
	if timeout <= 0 {
		timeout = 5 * time.Minute
	}
	deadline := time.Now().Add(timeout)
	var last string
	for {
		n, err := s.toClient.Node(ctx, s.NodeName)
		switch {
		case err != nil:
			last = err.Error()
		case n == nil:
			last = "节点对象尚未出现在目标集群"
		case isReady(n):
			return nil
		default:
			last = "Ready 条件尚未为 True"
		}
		if time.Now().After(deadline) {
			return fmt.Errorf("等待 %s 在 %s 中 Ready 超时（%s）：%s", s.NodeName, s.To.Name, timeout, last)
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(3 * time.Second):
		}
	}
}

func isReady(n *corev1.Node) bool {
	for _, c := range n.Status.Conditions {
		if c.Type == corev1.NodeReady {
			return c.Status == corev1.ConditionTrue
		}
	}
	return false
}

// snapshotDirRe 精确匹配快照目录：/…/rollback-<tag>-YYYYMMDD-HHMMSS。
// 不能简单地"取最后一个含 rollback- 的字段"——脚本最后一行是
// "回滚: <dir>/restore.sh"，那样会把 /restore.sh 也吞进路径（单测已覆盖）。
var snapshotDirRe = regexp.MustCompile(`/[^\s]*/rollback-[^\s/]*-[0-9]{8}-[0-9]{6}`)

// parseSnapshotDir 从脚本输出里解析出快照目录；无匹配返回空串。
func parseSnapshotDir(out string) string {
	matches := snapshotDirRe.FindAllString(out, -1)
	if len(matches) == 0 {
		return ""
	}
	return matches[len(matches)-1]
}

func indent(s, prefix string) string {
	if s == "" {
		return prefix
	}
	lines := strings.Split(s, "\n")
	for i := range lines {
		lines[i] = prefix + lines[i]
	}
	return strings.Join(lines, "\n")
}

// nginxConfTemplate 与真机验证过的渲染结果保持逐字节一致（见 k8s/kubespray/tools/mc01-join-admin.sh 的 render_nginx_conf）。
const nginxConfTemplate = `error_log stderr notice;

worker_processes 2;
worker_rlimit_nofile 65535;
worker_shutdown_timeout 10s;

events {
  multi_accept on;
  use epoll;
  worker_connections 16384;
}

stream {
  upstream kube_apiserver {
    least_conn;
%UPSTREAMS%    }

  server {
    listen        127.0.0.1:6443;
    proxy_pass    kube_apiserver;
    proxy_timeout 10m;
    proxy_connect_timeout 1s;
  }
}

http {
  aio threads;
  aio_write on;
  tcp_nopush on;
  tcp_nodelay on;

  keepalive_timeout 5m;
  keepalive_requests 100;
  reset_timedout_connection on;
  server_tokens off;
  autoindex off;

  server {
    listen 8081;
    location /healthz {
      access_log off;
      return 200;
    }
    location /stub_status {
      stub_status on;
      access_log off;
    }
  }
}
`

func renderNginxConf(controlPlanes []string, port int) string {
	cps := append([]string(nil), controlPlanes...)
	sort.Strings(cps)
	var b strings.Builder
	for _, ip := range cps {
		fmt.Fprintf(&b, "    server %s:%d;\n", ip, port)
	}
	return strings.Replace(nginxConfTemplate, "%UPSTREAMS%", b.String(), 1)
}

// nginxPodTemplate 与真机验证过的静态 Pod 清单一致（见 render_nginx_pod）。
const nginxPodTemplate = `apiVersion: v1
kind: Pod
metadata:
  name: nginx-proxy
  namespace: kube-system
  labels:
    addonmanager.kubernetes.io/mode: Reconcile
    k8s-app: kube-nginx
  annotations:
    nginx-cfg-checksum: "%CHECKSUM%"
spec:
  hostNetwork: true
  dnsPolicy: ClusterFirstWithHostNet
  nodeSelector:
    kubernetes.io/os: linux
  priority: 2000001000
  priorityClassName: system-node-critical
  containers:
  - name: nginx-proxy
    image: %IMAGE%
    imagePullPolicy: IfNotPresent
    resources:
      requests:
        cpu: 25m
        memory: 32M
    livenessProbe:
      httpGet:
        path: /healthz
        port: 8081
    readinessProbe:
      httpGet:
        path: /healthz
        port: 8081
    volumeMounts:
    - mountPath: /etc/nginx
      name: etc-nginx
      readOnly: true
  volumes:
  - name: etc-nginx
    hostPath:
      path: /etc/nginx
`

func renderNginxPod(image, checksum string) string {
	out := strings.Replace(nginxPodTemplate, "%IMAGE%", image, 1)
	return strings.Replace(out, "%CHECKSUM%", checksum, 1)
}
