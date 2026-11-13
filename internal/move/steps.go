package move

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"regexp"
	"sort"
	"strings"
	"time"

	corev1 "k8s.io/api/core/v1"

	"github.com/scclabs/nodeferry/internal/cluster"
	"github.com/scclabs/nodeferry/internal/gate"
	"github.com/scclabs/nodeferry/internal/logging"
	"github.com/scclabs/nodeferry/internal/nodefacts"
	"github.com/scclabs/nodeferry/internal/sshx"
)

// minNodeDiskMB 是节点根分区余量下限（join 前必须够用，否则中途写满会留下半成品）。
const minNodeDiskMB = 2048

// ---------------- 1. 预检（只读，无副作用） ----------------

func stepPreflight(ctx context.Context, s *Session) error {
	if err := s.resolve(ctx); err != nil {
		return err
	}
	var problems []string
	ok := func(format string, args ...any) { s.Log.Info("预检通过 " + fmt.Sprintf(format, args...)) }
	fail := func(format string, args ...any) { problems = append(problems, fmt.Sprintf(format, args...)) }

	// 1) 节点侧事实（resolve 阶段为了判定归属已经采集过，这里直接复用，不重复 SSH）
	facts, err := s.nodeFacts(ctx)
	if err != nil {
		return err
	}
	s.nodeCA = facts.CAFingerprint

	// 节点现状门禁：一条纯函数，覆盖"有源/无源/已是目标成员"三种现状。
	// 判据全部是节点事实，不看"上次跑到哪一步"——重跑因此永远可行（见 gates.go）。
	stateGate := nodeStateGate(facts, s.path, s.From, s.To, s.Opts.Reset)
	problems = append(problems, stateGate.Problems...)
	for _, n := range stateGate.Notes {
		ok("%s", n)
	}
	for _, w := range stateGate.Warnings {
		s.Log.Warn("预检提示: " + w)
	}
	if facts.DiskFreeMB < minNodeDiskMB {
		fail("节点根分区余量 %dMB < %dMB", facts.DiskFreeMB, minNodeDiskMB)
	}

	// 2/3) 源集群相关判据：无源路径不存在这些事实，显式声明跳过（不是静默略过）。
	if s.path != PathSource {
		s.Log.Info("无源接入：跳过源集群相关判据（控制面可达性 / 源节点对象 / 节点负载）")
	} else {
		// 前提一：源集群控制面可达且 CA 与注册表一致
		if fp, err := controlPlaneCA(ctx, s, s.From.APIServer); err != nil {
			fail("控制面 %s(%s) 不可达或读不到 CA: %v", s.From.Name, s.From.APIServer, err)
		} else if fp != s.From.CAFingerprint {
			fail("控制面 %s(%s) 的 CA 指纹 %s ≠ 注册表 %s（CA 轮换或注册表过期）",
				s.From.Name, s.From.APIServer, short(fp), short(s.From.CAFingerprint))
		} else {
			ok("控制面 %s(%s) 可达，CA 与注册表一致", s.From.Name, s.From.APIServer)
		}

		// 前提二：源集群 apiserver 就绪。
		//
		// 这是本工具的前提条件而不是可选项：搬运要求**两个控制面都健康**——目标侧有问题时
		// 应当先修好再搬，而不是抱着"反正能在节点上回滚"的侥幸去动一台机器。
		// 无源路径不查源集群（它本来就没有源集群）；节点已属于源集群却联系不上它时，
		// 上面读节点对象那一步也会失败。
		if z, err := s.fromClient.ReadyZ(ctx); err != nil {
			fail("源集群 %s apiserver /readyz 失败: %v", s.From.Name, err)
		} else if z != "ok" {
			fail("源集群 %s apiserver /readyz 返回 %q", s.From.Name, z)
		} else {
			ok("源集群 %s apiserver /readyz=ok", s.From.Name)
		}

		// 源集群对象与负载
		if n, err := s.fromClient.Node(ctx, s.NodeName); err != nil {
			fail("读取源集群节点对象失败: %v", err)
		} else if n == nil {
			problems = append(problems, fmt.Sprintf("源集群 %s 里没有 node 对象 %s（cleanup 将跳过）", s.From.Name, s.NodeName))
		} else {
			ok("源集群存在 node 对象 %s", s.NodeName)
		}
		loadGate, err := nonDaemonSetWorkloads(ctx, s, s.NodeName)
		switch {
		case err != nil:
			fail("检查节点负载失败: %v", err)
		// 这一条（错误信息）刻意不缩水：要不要加 --force，取决于**被打算断的到底是哪些 Pod**，
		// 列全了操作者才有判断依据。日志侧才做预览（见下面）。
		case len(loadGate.Interrupting) > 0 && !s.Opts.Force:
			fail("节点上有非 DaemonSet 负载，平移会打断它们（确认可接受再加 --force）：%s", strings.Join(loadGate.Interrupting, ", "))
		case len(loadGate.Interrupting) > 0:
			s.Log.Warn("节点上有非 DaemonSet 负载，--force 放行",
				"pods", listPreview(loadGate.Interrupting), "count", len(loadGate.Interrupting))
			s.logFullList("会被打断的 Pod", loadGate.Interrupting)
		default:
			ok("节点上只有 DaemonSet / 镜像 Pod")
		}
		// 已终结的（Job 跑完留下的）不算打断，但也不静默吞掉：列出来，免得读者以为漏判。
		// 数量不受本工具控制（GPU Operator 能在一台机器上留几十个），所以日志里只给前几项 + 总数，
		// 全量落到 debug——要看就有，不看就不吵（见 listPreview / logFullList）。
		if len(loadGate.Finished) > 0 {
			ok("非 DaemonSet 但已终结的 Pod 不计入打断: %s", listPreview(loadGate.Finished))
			s.logFullList("已终结的 Pod（不计入打断）", loadGate.Finished)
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
		ok("目标集群有这台机器的旧记录（%s）：将在 target-prep 自动清理，按全新节点加入", d.Detail)
	default:
		fail("%s", d.Reason)
	}

	// 5) 目标集群：CA 一致 + apiserver 就绪 + 版本/运行时可比
	checkTargetReady(ctx, s, ok, fail)

	// 5b) 节点 → 目标控制面的 SSH 第二跳：verify 阶段的 CA 交叉校验要走它（可选、冗余），
	// 搬迁本身不依赖它——所以这里只警告、不拦。放在 preflight 是因为 cutover 不可逆：
	// 操作者该在动那一步之前就知道“这跳不通、最后那次交叉校验会被跳过”。
	// 只在前面判据都通过时探，免得目标集群本身不可达时白等一个 6s 连接超时。
	if len(problems) == 0 {
		checkSecondHop(ctx, s, ok)
	}

	// 6) 节点环境类前提：环境类硬失败；形态偏离只警告（判据与分级见 docs/requirements.md）
	for _, n := range gate.Check(facts, gate.HostOf(s.From.APIServer), ok, fail) {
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

	// 远端工作目录在这里就定下来：配置可能是 `~/.nodeferry/tools`，而 `~` 只有远端知道
	// 展开成什么。放在零副作用的预检里有两个好处：`--plan` 能提前告诉操作者文件会落到哪里，
	// 展开失败（取不到 $HOME）也挡在动任何东西之前。
	nodeTools, err := s.nodeToolsDir(ctx)
	if err != nil {
		fail("%v", err)
		return
	}
	cpTools, err := s.targetCPToolsDir(ctx)
	if err != nil {
		fail("%v", err)
		return
	}
	ok("节点 %s 的工作目录 %s", s.NodeIP, nodeTools)
	ok("目标控制面 %s 的工作目录 %s", s.To.APIServer, cpTools)

	facts, err := nodefacts.Collect(ctx, s.SSH, s.NodeIP, nodeTools)
	if err != nil {
		fail("采集节点 %s 的事实失败: %v", s.NodeIP, err)
		return
	}
	masterFacts, err := nodefacts.Collect(ctx, s.SSH, s.To.APIServer, cpTools)
	if err != nil {
		fail("采集目标控制面 %s 的事实失败: %v", s.To.APIServer, err)
		return
	}
	// 版本门禁：受支持区间 + 上游 skew 规则（见 docs/compatibility.md）。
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

	drift, benign, skipped := checkRuntimeDrift(ctx, s)
	switch {
	case drift != nil && s.Opts.AllowRuntimeDrift:
		s.Log.Warn("运行时文件存在差异（--allow-runtime-drift 放行）", "detail", drift.Error())
	case drift != nil:
		fail("运行时文件与目标控制面不一致：%v（确认可接受后加 --allow-runtime-drift）", drift)
	case len(benign) == 0 && len(skipped) == 0:
		ok("containerd 配置与 CNI/runc 文件与目标控制面一致")
	default:
		// 按预期可忽略的注入（GPU Operator）：字节确实不同，但差异是确定性的，不该逼操作者
		// 每次加旗标；仍然明说忽略了什么，绝不静默当成"一致"。
		for _, b := range benign {
			s.Log.Info("运行时文件差异按预期忽略（GPU Operator 的标准注入）", "detail", b)
		}
		if len(benign) > 0 {
			ok("运行时文件：除按预期忽略的注入外与目标控制面一致（%s）", strings.Join(benign, "；"))
		}
		if len(skipped) > 0 {
			// 两侧都不存在的文件无法核对：显式说明，绝不静默当成"一致"。
			s.Log.Warn("部分运行时文件在节点与目标控制面上都不存在，未参与核对",
				"files", strings.Join(skipped, ", "))
			ok("运行时文件核对完成（%d 项两侧均缺失，已跳过）", len(skipped))
		}
	}

	// GPU 栈：只探测并告知，不阻断（见 docs/requirements.md §H）。
	// 节点当前还没有加入目标集群，但“这台机器上有没有 nvidia-smi”已经是
	// 目标集群 operator 会不会重装驱动的分水岭。
	checkGPUStack(ctx, s, facts, ok)
}

// secondHopSSHOpts 是“节点 → 控制面”这一跳用的 ssh 选项：必须与节点脚本里的 SSH_OPTS 一致。
//
// 为什么用一个 Go 常量单独探这一跳：选项本身就是失败原因的一部分——少了 accept-new 就测不出
// 真实的 known_hosts 行为，少了 UserKnownHostsFile 就会去用别的 known_hosts 而“看起来是好的”。
// 两边漂移由 TestSecondHopProbeMirrorsScriptSSHOpts 钉住。
const secondHopSSHOpts = "-o BatchMode=yes -o StrictHostKeyChecking=accept-new -o ConnectTimeout=6 " +
	"-o LogLevel=ERROR -o UserKnownHostsFile=/root/.ssh/known_hosts"

// checkSecondHop 探测节点能否 SSH 到目标控制面，只警告不拦。
//
// 这一跳在编排路径里只被 verify 的 CA 交叉校验用到（见节点脚本的 crosscheck_master_ca），
// 所以不通不影响搬迁的正确性；但 cutover 不可逆，提前告诉操作者比事后在日志里猜好得多。
func checkSecondHop(ctx context.Context, s *Session, ok func(string, ...any)) {
	master := s.To.APIServer
	probe := fmt.Sprintf("mkdir -p -m 700 /root/.ssh 2>/dev/null || true; ssh %s %s true",
		secondHopSSHOpts, sshx.ShellQuote("root@"+master))
	res, err := s.SSH.Run(ctx, s.NodeIP, "sh", "-c", probe)
	if err == nil {
		ok("节点能 SSH 到目标控制面 %s（verify 的 CA 交叉校验可用）", master)
		return
	}
	stderr := plainText(res.Stderr)
	// 只报“最后一句 + 结论”，不要把 ssh 的整段横幅和 err 原文塞进日志：
	// 那既刷屏，又会让 sshx 的错误分类把内层 ssh（节点 → 控制面）的失败说成“连接节点失败”，
	// 指错方向。真正有用的信息是最后一句（Host key verification failed.）与可照抄的修法。
	s.Log.Warn("预检提示: 节点无法 SSH 到目标控制面，verify 的 CA 交叉校验会被跳过（只影响这一项冗余佐证，搬迁本身不依赖它）",
		"node", s.NodeIP, "master", master, "exit", res.ExitCode,
		"reason", lastLine(res.Stderr), "hint", secondHopHint(master, stderr))
}

// secondHopHint 把这一跳最常见的几种失败翻成可以直接照抄的修复动作。
//
// 为什么值得专门写：这几种失败的 ssh 输出长得很不一样，而真机上遇到的那个
// （known_hosts 里留着目标控制面的旧 host key）恰恰是输出最长、最容易被一眼跳过的一种。
func secondHopHint(master, stderr string) string {
	switch {
	case strings.Contains(stderr, "REMOTE HOST IDENTIFICATION HAS CHANGED"),
		strings.Contains(stderr, "Host key verification failed"):
		return fmt.Sprintf("节点上留着 %s 的旧 host key：在节点上执行 ssh-keygen -f /root/.ssh/known_hosts -R %s 后重跑（accept-new 会写入新 key）", master, master)
	case strings.Contains(stderr, "Permission denied"):
		return fmt.Sprintf("节点的 root 公钥不在 %s 的 authorized_keys 里：把节点的 /root/.ssh/id_*.pub 加过去", master)
	case strings.Contains(stderr, "Connection refused"), strings.Contains(stderr, "Connection timed out"):
		return fmt.Sprintf("节点到 %s 的 22 端口不通：检查防火墙与 sshd 监听", master)
	default:
		return fmt.Sprintf("在节点上手工复现：ssh -v root@%s true", master)
	}
}

// ---------------- 2. 目标集群准备（staging + token） ----------------

func stepTargetPrep(ctx context.Context, s *Session) error {
	// 2-0) 目标集群里这台节点的旧记录：先按事实判定并清理（活成员/归属不明会在此拒绝），
	// 然后才准备 token 等东西——不要"先发了 token 才发现对象冲突"。
	// 无源路径没有源集群可清，这里是两条路径共同的清理点。
	if err := cleanTargetResidue(ctx, s); err != nil {
		return err
	}

	// 2a) 运行时配置对照：只推送小体积配置到 staging，不静默覆盖节点现网文件。
	driftErr, benign, skipped := checkRuntimeDrift(ctx, s)
	if len(skipped) > 0 {
		s.Log.Warn("以下运行时文件在节点与目标控制面上都不存在，未参与核对",
			"files", strings.Join(skipped, ", "))
	}
	for _, b := range benign {
		s.Log.Info("运行时配置差异按预期忽略（GPU Operator 的标准注入）", "detail", b)
	}
	switch {
	case driftErr != nil:
		s.Log.Warn("运行时配置存在差异，将差异文件推送到节点 staging 供人工核对（不自动覆盖）", "detail", driftErr.Error())
		if err := pushRuntimeConfigToStaging(ctx, s); err != nil {
			return err
		}
	case len(benign) > 0:
		s.Log.Info("除按预期忽略的注入外，运行时配置与目标一致，无需推送 staging")
	default:
		s.Log.Info("运行时配置与目标一致，无需推送 staging")
	}

	// 2b) join token（必须在破坏性步骤之前准备好）
	//
	// 先把 join-env 的落点定下来再签 token：`~` 的展开要问远端（预检已经问过一次，这里是
	// 缓存命中），万一取不到主目录，也不该先签出一个随后必须善后的 bootstrap token。
	toolsDir, err := s.targetCPToolsDir(ctx)
	if err != nil {
		return err
	}
	token, hash, err := createJoinToken(ctx, s)
	if err != nil {
		return err
	}
	// 签发之后**立刻**记住 token 对应的 Secret：后面任何一步失败（算 CA hash、写 join-env、
	// 切换、join）都要能把它删掉——token 一旦签发就能在目标集群里换到 kubelet 身份，
	// 不能因为中途故障而留在集群里活到 TTL 到期。形状异常时为空串，直接用跳过。
	s.joinTokenSecret = bootstrapTokenSecretName(token)
	caHash, err := controlPlaneCACertHash(ctx, s, s.To.APIServer)
	if err != nil {
		return fmt.Errorf("计算目标集群 CA cert hash 失败: %w", err)
	}
	if hash != caHash {
		return fmt.Errorf("token 的 CA hash(%s) 不属于目标集群 %s(%s)：取错集群？", short(hash), s.To.Name, short(caHash))
	}
	env := fmt.Sprintf("JOIN_TOKEN=%s\nJOIN_TOKEN_CACERT_HASH=%s\nJOIN_URL=%s:6443\n",
		token, hash, s.To.APIServer)
	// 文件名按**节点**而不是作业：工具不再有作业 ID，而且同一个节点重复执行时
	// 覆盖的是同一个文件（dropJoinEnv 必删），不在控制面上积累凭据残留。
	path := joinEnvRemotePath(toolsDir, s.NodeName)
	remote := joinEnvWriteScript(path)
	res, err := s.SSH.RunScriptStdin(ctx, s.To.APIServer, strings.NewReader(env), s.SSH.CommandTimeout(), remote)
	if err != nil {
		return fmt.Errorf("在目标控制面写入 join-env 失败: %w", err)
	}
	_ = res
	s.joinEnvRemote = path
	s.Log.Info("token 已生成并校验（明文只存在于控制面 0600 文件，不落日志）",
		"caHash", short(hash), "env", path)
	return nil
}

// joinEnvRemotePath 是 join-env 在目标控制面上的落点（纯函数，便于单测）。
func joinEnvRemotePath(toolsDir, nodeName string) string {
	return strings.TrimRight(toolsDir, "/") + "/join-env-" + sanitize(nodeName) + ".sh"
}

// joinEnvWriteScript 生成把 join-env 落到控制面的远端脚本（纯函数，便于单测）。
//
// **必须先 mkdir -p**：工具只在**节点**上建过 toolsDir（下放节点脚本时建），目标控制面上
// 不一定存在。原来的写法直接 `cat > /root/tools/join-env-X.sh`，在没建过目录的控制面上会以
// `bash: line 1: /root/tools/join-env-g0008.sh: No such file or directory` 失败——报错看上去
// 像“文件写不进去”，完全指不到“目录不存在”这个真因。
// umask 077 在 mkdir 之前生效，目录因此是 0700（里面是明文 bootstrap token）。
func joinEnvWriteScript(path string) string {
	dir := path[:strings.LastIndex(path, "/")]
	return fmt.Sprintf("umask 077; mkdir -p %s && cat > %s && chmod 600 %s && sha256sum %s | cut -d' ' -f1",
		sshx.ShellQuote(dir), sshx.ShellQuote(path), sshx.ShellQuote(path), sshx.ShellQuote(path))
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

// ---------------- 3. 切换：摘除源集群 + 转向目标控制面 ----------------
//
// 这一步（连同紧随其后的 join）就是整条流程的**不可逆窗口**：窗口打开后节点两边都不属于
// （limbo），只能向前走完，或反向再 move 一次搬回去。内部顺序固定，每条都有理由：
//
//	① 停 kubelet + 清运行时残留——让"源集群里不再有这台机器"成为**终局**事实：kubelet
//	   还在跑（或还会被重启拉起）时删掉的记录，会被它自己重新注册回来。
//	② 删源集群记录——用工具自己的凭据删，与节点身份无关。排在 ③ 之前是为了留退路：删记录
//	   失败时旧身份还在，重启 kubelet 就能回到源集群，而不是卡在 limbo。
//	③ 销毁旧身份（不可逆）——kubeadm 会拒绝带 kubelet.conf 的节点，留着它 join 也会串集群。
//	④ 代理指向目标控制面——join 走 localhost:6443，代理不先改就 join 会落到源集群；排在 ③
//	   之后，节点即使重启也不会出现"拿着源集群证书、代理却指向目标"的怪状态。
func stepCutover(ctx context.Context, s *Session) error {
	toolsDir, err := s.nodeToolsDir(ctx)
	if err != nil {
		return err
	}
	script, err := EnsureNodeScript(ctx, s.SSH, s.NodeIP, toolsDir)
	if err != nil {
		return err
	}
	// ① 停 kubelet + 清运行时残留（脚本里的 hygiene 就是这一件事）。
	if err := s.runNodeScript(ctx, script, "hygiene", "hygiene"); err != nil {
		return fmt.Errorf("停 kubelet / 清理运行时残留失败: %w", err)
	}
	// ② 源集群里这台机器的登记。
	if err := deleteSourceRecords(ctx, s); err != nil {
		return err
	}
	// ③ 销毁旧身份。purge 会再停一次 kubelet（此时它已经停着，无副作用）；FORCE=1 表示确认
	// 已由预检完成，脚本不再交互询问；MASTER 必须显式传——脚本没有内置默认值，
	// 也就永远不会替我们决定去哪套集群取配置。
	if err := s.runNodeScript(ctx, script, "purge", "purge",
		"FORCE=1", "MASTER="+sshx.ShellQuote(s.From.APIServer)); err != nil {
		return fmt.Errorf("销毁旧身份失败: %w", err)
	}
	s.Log.Info("旧身份已删除（节点上不留任何副本；要回去就反向再 move 一次）")
	// ④ 代理指向目标控制面。
	return renderProxyToTarget(ctx, s)
}

// deleteSourceRecords 删除源集群里这台机器的登记：Node 必须成功，CiliumNode/CSR 只告警。
func deleteSourceRecords(ctx context.Context, s *Session) error {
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
	return nil
}

func verifyCutover(ctx context.Context, s *Session) error {
	// ① 节点侧：kubelet 已停、旧身份已删。这既是本步的出口门禁，也是下面②的前提。
	if err := verifyNodeDetached(ctx, s); err != nil {
		return err
	}
	// ② 源集群侧：**此刻**才核对"源集群里不再有这台机器"。kubelet 已停、身份已毁，没有东西
	// 能把它重建回来，所以这个断言是稳定的；若放在删除的那一刻核对，只能证明"删除调用被接受"。
	if err := verifySourceRecordsGone(ctx, s); err != nil {
		return err
	}
	// ③ 节点只会连到目标控制面（join 走 localhost:6443）。
	return verifyProxyUpstreams(ctx, s)
}

// verifyNodeDetached 确认节点侧已经脱离旧集群：kubelet 已停、旧身份文件不存在。
func verifyNodeDetached(ctx context.Context, s *Session) error {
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
	s.Log.Info("门禁：kubelet 已停止，kubelet.conf 与旧客户端证书都已删除")
	_ = err
	return nil
}

// verifySourceRecordsGone 确认源集群里不再有这台机器：Node 必须已消失，CiliumNode 只告警。
func verifySourceRecordsGone(ctx context.Context, s *Session) error {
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

// ---------------- 4. 渲染代理指向目标控制面 ----------------

// renderProxyToTarget 渲染并下发本机代理配置，使节点只会连到目标集群控制面。
//
// 调用方必须保证 kubelet 已停止（本步内它排在停 kubelet 之后，出口门禁也会再验一次）：
// 静态 Pod 由 kubelet 拉起，此刻它停着，新配置交由 join 后自动生效。
func renderProxyToTarget(ctx context.Context, s *Session) error {
	conf := renderNginxConf(s.To.ControlPlanes, 6443)

	// 镜像取预检读到的那个事实：同一个值既做过门禁、又用来渲染，不会出现"检查的是一个、
	// 渲染的是另一个"。工具不提供镜像、也不猜镜像——凭空的镜像会变成 join 那一刻的联网拉取。
	facts, err := s.nodeFacts(ctx)
	if err != nil {
		return err
	}
	image := facts.Env.ProxyImage
	if image == "" {
		return errors.New("节点上读不出代理镜像（预检本应拦下）：拒绝凭空挑一个镜像去渲染代理")
	}
	sum := sha256.Sum256([]byte(conf))
	pod := renderNginxPod(image, hex.EncodeToString(sum[:]))

	toolsDir, err := s.nodeToolsDir(ctx)
	if err != nil {
		return err
	}
	backup := fmt.Sprintf("%s/backup/proxy-%s", strings.TrimRight(toolsDir, "/"), time.Now().Format("20060102-150405"))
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
	return nil
}

// usesLocalProxy 回答"这台机器是否依赖本地 nginx-proxy 才能连上 apiserver"。
//
// 判据取"代理清单在不在"（nginx-proxy 是静态 Pod，清单在 = 这台机器靠它连控制面）。
// 刻意不看 kubelet.conf 的 server 是否写着 localhost：那只在代理真的起来时才成立，
// 而这里问的是"该不该有代理"——用它当判据，会把"代理没起来"误判成"不需要代理"，
// 于是漏掉一个真问题。
//
// 只给 verifyFinal 用：那条路径会被 status 在**任意**节点上调用。verifyCutover 是搬运
// 流程内部的步骤，跑的时候必然是计算节点，保持严格核对（不放松）。
func usesLocalProxy(f nodefacts.Facts) bool { return f.Env.ProxyManifest }

// checkUpstreams 核对节点代理的 upstream 是否恰好等于目标集群控制面清单。
//
// 单独成函数（而不是内联）只为一件事：这条判据要能**被单测直接钉住**。
// 它必须在真机上靠"改坏 nginx 配置"才能验证，而那是拿活节点做破坏性实验——
// 代价太高，于是容易永远没人验。拆出来后用表驱动测试就能穷举各种不一致。
//
// 用集合比较（排序后逐项比）而不是逐字符比：节点上的 upstream 顺序不该影响判定。
func checkUpstreams(got, want []string) error {
	g := append([]string(nil), got...)
	w := append([]string(nil), want...)
	sort.Strings(g)
	sort.Strings(w)
	if strings.Join(g, ",") != strings.Join(w, ",") {
		return fmt.Errorf("节点代理 upstream=%s ≠ 目标集群控制面 %s（会连错集群）",
			strings.Join(g, ","), strings.Join(w, ","))
	}
	return nil
}

// verifyProxyUpstreams 确认节点代理的 upstream 恰好等于目标集群控制面清单。
func verifyProxyUpstreams(ctx context.Context, s *Session) error {
	got, err := proxyUpstreams(ctx, s, s.NodeIP)
	if err != nil {
		return err
	}
	if err := checkUpstreams(got, s.To.ControlPlanes); err != nil {
		return err
	}
	s.Log.Info("门禁：代理 upstream 指向目标集群控制面", "upstreams", strings.Join(got, ","))
	return nil
}

// nodeScriptCmd 拼出在节点上执行脚本的命令行：env 赋值在前，脚本路径（必要时加引号）与
// 子命令在后。
//
// 单独成函数只为一件事：调用方不可能漏掉脚本路径。曾经的写法是把整条命令行拼好再传进来，
// 于是 `hygiene` 被当成一个可执行文件名去 PATH 里找——这种错误只有真机运行才会暴露。
func nodeScriptCmd(script, sub string, env ...string) string {
	parts := append(append([]string{}, env...), sshx.ShellQuote(script), sub)
	return strings.Join(parts, " ")
}

// runNodeScript 在节点上执行内嵌脚本的子命令，并把脚本输出逐行转成工具日志（前缀=子命令名）。
func (s *Session) runNodeScript(ctx context.Context, script, label, sub string, env ...string) error {
	res, err := s.SSH.RunScript(ctx, s.NodeIP, nodeScriptCmd(script, sub, env...))
	if err != nil {
		if res.Stdout != "" {
			s.Log.Error("节点脚本输出", "cmd", label, "stdout", plainText(res.Stdout))
		}
		return err
	}
	s.logScriptOutput(label, res.Stdout)
	return nil
}

// logScriptOutput 把节点脚本的标准输出逐行转成工具日志（前缀=子命令名）。
//
// 四件事在这里一次做完：
//   - 剥掉 ANSI 控制码。脚本本身已不再输出颜色，但节点上可能还留着旧副本、
//     手动改过的副本，或将来某个子命令又带上了颜色——日志不该被这些字节糊住。
//   - 丢掉空行。脚本的 step() 前后各留一个空行，若原样透传，日志里就会刷出
//     成片的 "join: " 空消息（曾经就是这样）。
//   - 按行首标记定级别（见 scriptLineLevel）：脚本用 [WARN]/[FAIL] 表达判定，
//     kubeadm 用行首的 W/E 表达级别，一律当 INFO 搬进来等于把"警告"和"通过"抹平。
//   - 把 journal 原文（见 journalLine）请到 debug：那是第三方日志原文，值里带 klog
//     自己的反斜杠转义，默认铺一屏只会把结论挤没；默认改留一行提示，说明有多少行、怎么看。
func (s *Session) logScriptOutput(label, out string) {
	journal := 0
	for _, line := range strings.Split(out, "\n") {
		line = strings.TrimSpace(logging.StripANSI(line))
		if line == "" {
			continue
		}
		if journalLine.MatchString(line) {
			s.Log.Debug(label + ": " + line)
			journal++
			continue
		}
		// 这里刻意用 context.Background()，而不是把上游 ctx 传进来：ctx 被取消（超时、Ctrl-C）
		// 恰恰是最需要这些诊断信息的时刻，日志不该跟着一起消失。
		s.Log.Log(context.Background(), scriptLineLevel(line), label+": "+line)
	}
	if journal > 0 {
		s.Log.Info(fmt.Sprintf("%s: %d 行 journal 原文只在 debug 输出（kubelet/klog 自带反斜杠转义）：加 --log-level debug 看", label, journal))
	}
}

// journalLine 匹配 journalctl 的短格式行：`Nov 10 14:55:21 g0008 kubelet[1817170]: …`。
//
// 这一类行是**第三方原文**：节点脚本 verify 用 `journalctl -u kubelet | tail -10` 取回近期错误
// 作为证据，而 kubelet/klog 会在自己的 `key="…"` 字段里带上 Go 风格转义
// （`err="… desc = \"transport: …\""`），于是日志里出现成片的 `\"`。那些反斜杠是原文自带的，
// 不是本工具加的——就地解码等于改写第三方日志，所以这里只把它们从默认输出里请出去：
// 证据一行不丢，加 `--log-level debug` 就有。
//
// 只认 journalctl 的短格式（月 日 时:分:秒 主机 标签[pid]: ），不会误伤 kubeadm 自己打到 stdout
// 的 `I/W/E1110 …` 行——那是命令输出本身，仍在默认级别显示。
var journalLine = regexp.MustCompile(`^[A-Z][a-z]{2} [ 0-9]\d \d{2}:\d{2}:\d{2} \S+ \S+(\[[0-9]+\])?: `)

// klogLine 匹配 kubeadm/klog 的日志行：`I1110 14:54:26.716091 1816834 remote_runtime.go:97] …`。
// 行首那个字母就是级别（I/W/E/F），这也是 kubeadm 输出里唯一可用的级别信号。
var klogLine = regexp.MustCompile(`^[IWEF]\d{4} \d{2}:\d{2}:\d{2}\.\d+ `)

// scriptLineLevel 决定一条远端输出行该以什么级别落日志。
//
// 只认**行首**标记：`PASS=8  WARN=2  FAIL=0` 这种汇总行里同样含 `WARN=`/`FAIL=`，
// 用包含匹配会把汇总行误标成警告——那就成了"看起来有信号、其实是噪声"。
func scriptLineLevel(line string) slog.Level {
	switch {
	case strings.HasPrefix(line, "[FAIL]"), strings.HasPrefix(line, "[ERROR]"):
		return slog.LevelError
	case strings.HasPrefix(line, "[WARN]"):
		return slog.LevelWarn
	case klogLine.MatchString(line):
		switch line[0] {
		case 'W':
			return slog.LevelWarn
		case 'E', 'F':
			return slog.LevelError
		}
	}
	return slog.LevelInfo
}

// listPreviewMax 是日志里逐项列出的清单上限，多出来的只报总数、全量走 debug。
// 与错误摘要的上限（scriptFailSummaryMax）取同一个数：读日志的人只需要记一个数。
const listPreviewMax = 5

// listPreview 把清单压成日志里的一行：前 listPreviewMax 项，超出时附上总数。
//
// 为什么需要：清单长度不受本工具控制——GPU Operator 会在一台机器上留下几十个已终结的
// Pod，一行 2.5KB 的 INFO 会把真正的结论（"不计入打断"）挤出屏幕。全量并不丢，见 logFullList。
func listPreview(list []string) string {
	if len(list) <= listPreviewMax {
		return strings.Join(list, ", ")
	}
	return fmt.Sprintf("%s …（共 %d 个）", strings.Join(list[:listPreviewMax], ", "), len(list))
}

// logFullList 把被 listPreview 省掉的那部分清单落到 debug：信息不丢，只是默认不吵。
func (s *Session) logFullList(what string, list []string) {
	if len(list) <= listPreviewMax {
		return
	}
	s.Log.Debug(what+"：全量清单", "count", len(list), "items", strings.Join(list, ", "))
}

// plainText 把远端原文整理成适合放进日志/错误信息的单段文本：
// 剥掉 ANSI 控制码，并去掉首尾空白。
func plainText(s string) string {
	return strings.TrimSpace(logging.StripANSI(s))
}

// lastLine 取远端原文里最后一个非空行，并剥掉 ANSI 与 CR。
//
// ssh 的 known_hosts 告警是一大段以 @@@@ 边框开头、带 CR 的横幅，真正说明问题的是最后一句
// （Host key verification failed.）。日志里只该出现那一句。
func lastLine(s string) string {
	last := ""
	for _, line := range strings.Split(logging.StripANSI(s), "\n") {
		if line = strings.TrimSpace(line); line != "" {
			last = line
		}
	}
	return last
}

// scriptFailSummaryMax 是错误摘要里最多列几条失败项（多出来的只报数，避免错误信息被刷屏）。
const scriptFailSummaryMax = 5

// scriptFailSummary 从节点脚本的输出里抽出失败项，附在错误后面。
//
// 为什么需要：RunScript 的错误描述只是“<内嵌脚本 N 字节>”，而脚本把 [FAIL] 写在 stdout、
// stderr 为空——于是错误摘要本身对排障零信息，操作者只能翻回上面的日志逐行找。
func scriptFailSummary(out string) string {
	var fails []string
	summary := ""
	for _, line := range strings.Split(out, "\n") {
		line = strings.TrimSpace(logging.StripANSI(line))
		switch {
		case strings.HasPrefix(line, "[FAIL]"):
			fails = append(fails, line)
		case strings.HasPrefix(line, "PASS="):
			summary = line
		}
	}
	if len(fails) == 0 && summary == "" {
		return ""
	}
	shown := fails
	if len(shown) > scriptFailSummaryMax {
		shown = shown[:scriptFailSummaryMax]
	}
	var b strings.Builder
	for _, f := range shown {
		b.WriteString("\n  " + f)
	}
	if extra := len(fails) - len(shown); extra > 0 {
		fmt.Fprintf(&b, "\n  …还有 %d 项失败（见上面的完整输出）", extra)
	}
	if summary != "" {
		b.WriteString("\n  " + summary)
	}
	return b.String()
}

// ---------------- 5. join ----------------

func stepJoin(ctx context.Context, s *Session) error {
	// 目标控制面与节点上的 join-env 都含**明文 bootstrap token**，无论 join 成败都必须删除；
	// 只删成功路径会让一次失败的 join 把 token 长期留在控制面磁盘上。用 defer + WithoutCancel
	// 保证取消/超时也清理。
	var nodeEnvFile string
	defer func() { s.dropJoinEnv(ctx, nodeEnvFile) }()

	toolsDir, err := s.nodeToolsDir(ctx)
	if err != nil {
		return err
	}
	script, err := EnsureNodeScript(ctx, s.SSH, s.NodeIP, toolsDir)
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
	remoteEnv := fmt.Sprintf("%s/.join-env-%s.sh", strings.TrimRight(toolsDir, "/"), sanitize(s.NodeName))
	nodeEnvFile = remoteEnv
	push := fmt.Sprintf("umask 077; cat > %s && chmod 600 %s", sshx.ShellQuote(remoteEnv), sshx.ShellQuote(remoteEnv))
	if _, err := s.SSH.RunScriptStdin(ctx, s.NodeIP, strings.NewReader(string(envBytes)), s.SSH.CommandTimeout(), push); err != nil {
		return fmt.Errorf("下发 join-env 到节点失败: %w", err)
	}

	run := fmt.Sprintf("set -a; . %s; set +a; rc=0; MASTER=%s SERVER_OVERRIDE=localhost:6443 ASSUME_YES=1 %s join || rc=$?; rm -f %s; exit $rc",
		sshx.ShellQuote(remoteEnv), sshx.ShellQuote(s.To.APIServer), sshx.ShellQuote(script), sshx.ShellQuote(remoteEnv))
	joinRes, err := s.SSH.RunScript(ctx, s.NodeIP, run)
	// 无论成败都要把脚本输出搬进日志：失败时它的 [FAIL] 行就是“为什么没成”的第一手答案。
	s.logScriptOutput("join", joinRes.Stdout)
	if err != nil {
		logs, _ := s.SSH.Run(ctx, s.NodeIP, "journalctl", "-u", "kubelet", "-n", "25", "--no-pager")
		return fmt.Errorf("kubeadm join 失败: %w%s\n  kubelet 最近日志:\n%s",
			err, scriptFailSummary(joinRes.Stdout), indent(plainText(logs.Stdout), "    | "))
	}
	// join 成功了 → token 已经没用了，立刻删掉：它在日志里出现过（遮罩后仍能看出是哪个
	// Secret），没有理由让它再有效到 TTL 到期。删不掉只记 WARN，不改 join 的结果。
	s.dropBootstrapToken(ctx)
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

// dropBootstrapToken 删掉本次 join 用的 bootstrap token（用完即删）。
//
// 删不掉**不算失败**：搬迁已经完成，token 只是活到 TTL 到期（k8s 的 tokencleaner 还会回收）。
// 所以这里只记 WARN 并给出可照做的收尾命令，绝不改变 join 的结果。
func (s *Session) dropBootstrapToken(ctx context.Context) {
	if s.joinTokenSecret == "" {
		return
	}
	secret := "kube-system/" + s.joinTokenSecret
	hint := fmt.Sprintf("kubectl -n kube-system delete secret %s", s.joinTokenSecret)
	if s.toClient == nil {
		s.Log.Warn("无法删除 bootstrap token Secret（目标集群客户端未就绪），它会一直有效到 TTL 到期",
			"secret", secret, "ttl", s.Opts.TokenTTL.String(), "hint", hint)
		return
	}
	// 收尾不该被 Ctrl-C / 步骤超时打断（也适用于“步骤失败后的兜底清理”）。
	if err := s.toClient.DeleteSecret(context.WithoutCancel(ctx), "kube-system", s.joinTokenSecret); err != nil {
		s.Log.Warn("删除 bootstrap token Secret 失败：它会一直有效到 TTL 到期，建议手工删除",
			"secret", secret, "ttl", s.Opts.TokenTTL.String(), "err", err, "hint", hint)
		return
	}
	// 删干净了就把记下的名字清掉：成功路径与失败兜底路径可能都调到过这里，
	// 留着它会让第二次调用又去删一次（幂等，但会多打一行“已删除”）。
	s.joinTokenSecret = ""
	s.Log.Info("bootstrap token 已删除（用完即删，不留一个 TTL 内有效的准入凭据）", "secret", secret)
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

// ---------------- 6. 验收 ----------------

func stepVerify(ctx context.Context, s *Session) error {
	if err := waitNodeReady(ctx, s, s.Opts.ReadyTimeout); err != nil {
		return err
	}
	toolsDir, err := s.nodeToolsDir(ctx)
	if err != nil {
		return err
	}
	script, err := EnsureNodeScript(ctx, s.SSH, s.NodeIP, toolsDir)
	if err != nil {
		return err
	}
	res, err := s.SSH.RunScript(ctx, s.NodeIP, fmt.Sprintf("MASTER=%s %s verify",
		sshx.ShellQuote(s.To.APIServer), sshx.ShellQuote(script)))
	s.logScriptOutput("节点自检", res.Stdout)
	if err != nil {
		return fmt.Errorf("节点侧自检未通过: %w%s", err, scriptFailSummary(res.Stdout))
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
	// kube-controller-manager 写入的 Node.spec.podCIDR；真机集群里绝大多数健康节点这两个
	// 值都不相等（例如某台控制面：Node=10.244.0.0/24，Cilium=10.244.3.0/24）。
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

	// 事实先收集：代理 upstream 的判据要从"这台机器需不需要本地代理"出发（见下）。
	toolsDir, err := s.nodeToolsDir(ctx)
	if err != nil {
		return err
	}
	facts, err := nodefacts.Collect(ctx, s.SSH, s.NodeIP, toolsDir)
	if err != nil {
		return err
	}

	// 代理 upstream 只在**该有代理**的节点上核对。
	//
	// 控制面自带 apiserver，kubelet 直连自己的 :6443，本来就没有也不需要 nginx-proxy
	// （真机核对：控制面 /etc/kubernetes/manifests 里只有 apiserver/controller-manager/
	// scheduler/kube-vip，kubelet.conf 的 server 是它自己的 IP；worker 才有 nginx-proxy.yml
	// 且 kubelet.conf 指向 localhost:6443）。
	// 对控制面套用 worker 的判据会得到"读取 nginx upstream 失败"的**假告警**，
	// 而假告警会让人开始怀疑一台完全健康的机器——这比漏报更伤。
	if usesLocalProxy(facts) {
		ups, err := proxyUpstreams(ctx, s, s.NodeIP)
		if err != nil {
			return err
		}
		if err := checkUpstreams(ups, s.To.ControlPlanes); err != nil {
			return err
		}
	} else {
		s.Log.Info("该节点不需要本地代理（控制面自带 apiserver），跳过 upstream 核对",
			"node", s.NodeName, "kubeletServer", facts.KubeletServer)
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
				s.Log.Info("cilium-agent 已就绪", "state", state)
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

func isIP(s string) bool { return net.ParseIP(strings.TrimSpace(s)) != nil }

func contains(list []string, v string) bool {
	for _, x := range list {
		if x == v {
			return true
		}
	}
	return false
}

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
// 三类结论严格分开，绝不合并：
//   - drift 非空：确实不一致（或一侧缺失），需要 --allow-runtime-drift 放行；
//   - benign 非空：字节确实不同，但差异**只**落在按预期可忽略的注入上（GPU Operator 的
//     nvidia 运行时 / conf.d imports，见 runtimeconfig.go）——不拦，但要说清忽略了什么；
//   - skipped 非空：两侧都不存在，无法核对。**显式**报出来，而不是当成"一致"。
func checkRuntimeDrift(ctx context.Context, s *Session) (drift error, benign, skipped []string) {
	paths := []string{containerdConfigPath, runcPath}
	var diffs []string
	for _, p := range paths {
		node, err := fileSHA256(ctx, s.SSH, s.NodeIP, p)
		if err != nil {
			return err, nil, nil
		}
		master, err := fileSHA256(ctx, s.SSH, s.To.APIServer, p)
		if err != nil {
			return err, nil, nil
		}
		switch {
		case node.Exists && master.Exists:
			if node.SHA256 == master.SHA256 {
				continue
			}
			// 哈希只说"字节不同"，说不清差在哪。config.toml 是文本，把两份取回来做语义判定：
			// 确定性注入（GPU Operator）忽略；其余差异连**差异行**一起报出来，好让人直接判断。
			if p == containerdConfigPath {
				nodeText, exists, err := fileText(ctx, s.SSH, s.NodeIP, p)
				if err != nil || !exists {
					return err, nil, nil
				}
				cpText, exists, err := fileText(ctx, s.SSH, s.To.APIServer, p)
				if err != nil || !exists {
					return err, nil, nil
				}
				ok, ignored, detail := classifyContainerdDrift(nodeText, cpText)
				if ok {
					benign = append(benign, fmt.Sprintf("%s（%s）", p, ignored))
					continue
				}
				if ignored != "" {
					// 混合情形：真有差异，同时也摘掉了注入。两个事实都要说，
					// 否则操作者会以为「nvidia 那段怎么没被提」而重新猜一遍。
					detail = fmt.Sprintf("%s；另已按预期忽略：%s", detail, ignored)
				}
				diffs = append(diffs, fmt.Sprintf("%s（%s；节点 %s ≠ 目标 %s）", p, detail, node, master))
				continue
			}
			diffs = append(diffs, fmt.Sprintf("%s（节点 %s ≠ 目标 %s）", p, node, master))
		case node.Exists != master.Exists:
			diffs = append(diffs, fmt.Sprintf("%s（节点 %s，目标 %s）", p, node, master))
		default:
			skipped = append(skipped, p)
		}
	}
	if len(diffs) > 0 {
		return errors.New(strings.Join(diffs, "; ")), benign, skipped
	}
	return nil, benign, skipped
}

func pushRuntimeConfigToStaging(ctx context.Context, s *Session) error {
	toolsDir, err := s.nodeToolsDir(ctx)
	if err != nil {
		return err
	}
	staging := strings.TrimRight(toolsDir, "/") + "/staging"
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
		return "", "", fmt.Errorf("解析 kubeadm join 参数失败（输出: %s）", redactJoinToken(plainText(res.Stdout)))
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

// nodePodGate 是"节点上还有哪些活会因平移被打断"的判定结果。纯数据，便于单测。
type nodePodGate struct {
	// Interrupting 是会被打断的非 DaemonSet / 非静态 Pod。
	Interrupting []string
	// Finished 是非 DaemonSet 但已经终结（Succeeded/Failed）的 Pod：它们不会被打断，
	// 单独列出来是因为"不拦"与"没看见"必须能分出来。
	Finished []string
}

func nonDaemonSetWorkloads(ctx context.Context, s *Session, nodeName string) (nodePodGate, error) {
	pods, err := s.fromClient.PodsOnNode(ctx, nodeName)
	if err != nil {
		return nodePodGate{}, err
	}
	return classifyNodePods(pods), nil
}

// classifyNodePods 挑出"平移会打断"的 Pod（这道门禁的纯函数部分）。
//
// 三类不算打断：
//   - DaemonSet / 静态 Pod（owner 是 Node）：本来就跟着节点走；
//   - kube-system/nginx-proxy*：本工具自己下发的节点代理；
//   - **已终结**（Succeeded/Failed）的 Pod：Job 跑完留下来的空壳根本不会被打断。
//
// 最后一条是真机上撞到的：GPU Operator 的 nvidia-cuda-validator 是**一次性 Job**，
// 跑完 Completed 后 Pod 会一直挂在节点上（见 docs/research/nvidia-k8s-compat-research.md），
// 把它算成"会被打断的负载"，这台机器就**永远**过不了这道门禁——"--force"于是从
// "确认风险"退化成"习惯动作"，门禁也就白设了。
func classifyNodePods(pods []corev1.Pod) nodePodGate {
	var g nodePodGate
	for _, p := range pods {
		if p.Namespace == "kube-system" && strings.HasPrefix(p.Name, "nginx-proxy") {
			continue
		}
		owned := false
		for _, o := range p.OwnerReferences {
			if o.Kind == "DaemonSet" || o.Kind == "Node" {
				owned = true
				break
			}
		}
		if owned {
			continue
		}
		name := p.Namespace + "/" + p.Name
		if p.Status.Phase == corev1.PodSucceeded || p.Status.Phase == corev1.PodFailed {
			g.Finished = append(g.Finished, name)
			continue
		}
		g.Interrupting = append(g.Interrupting, name)
	}
	sort.Strings(g.Interrupting)
	sort.Strings(g.Finished)
	return g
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

// nginxConfTemplate 与真机上验证过的渲染结果逐字节一致。
//
// 为什么必须是这一份：Cilium 用 k8sServiceHost=localhost，节点全靠本机这个代理连控制面，
// 换一个 upstream 写法就等于换了一条连接路径（见 docs/design.md 的代理小节）。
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
