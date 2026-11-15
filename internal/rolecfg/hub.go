package rolecfg

import (
	"errors"
	"fmt"
	"net"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/scclabs/nodeferry/internal/identity"
	"github.com/scclabs/nodeferry/internal/registry"
	"github.com/scclabs/nodeferry/internal/version"
)

// DefaultPort 是 hub 的监听端口（身份与协议契约 §4）。
//
// 27443 的选型理由（改之前先读契约）：避开 1024 以下特权端口，避开 Kubernetes 组件的
// 固定端口，不进 NodePort 段 30000-32767，也不进 Linux 临时端口段 32768-60999——
// 最后一条最隐蔽：hub 主动去连节点时内核分配的**源端口**就落在这个段里，
// 监听它等于跟内核抢同一批端口。
const DefaultPort = 27443

// 端口禁区。按 Linux 默认 ip_local_port_range 判定：hub 跑在 exec 机上，那就是它面对的环境。
var (
	nodePortRange  = [2]int{30000, 32767}
	ephemeralRange = [2]int{32768, 60999}
	// k8sFixedPorts 是 Kubernetes 组件固定占用的端口：hub 与它们同机时会撞。
	k8sFixedPorts = []int{2379, 2380, 6443, 10250, 10256, 10257, 10259}
)

// 护栏默认值。这些是**运维旋钮**：默认值是"能直接用在目标规模上"的那一档，
// 不是"以后再说"的占位；U2 的准入实现消费它们。
const (
	// DefaultCutoverConcurrency 是 B 段（不可逆窗口）的信号量宽度。
	// 判据（计划 §1）：500 台 ÷ C × W ≤ 600 秒；C=50 时约 200 秒，留 3 倍余量。
	DefaultCutoverConcurrency = 50
	// MaxCutoverConcurrency 沿用旧版本的上限：并发是不可逆窗口的真实宽度，
	// 多敲一个零是笔误而不是意图，必须在启动时就拦下。
	MaxCutoverConcurrency = 100
	// DefaultPrepConcurrency 是写入拍的准入宽度。prep 会重启节点上的 containerd，
	// 因此它**默认比窗口窄一档**：这不是"还没调优"，而是刻意让重启不要同时发生。
	DefaultPrepConcurrency = 10
	MaxPrepConcurrency     = 100
	// DefaultCooldown 是刚搬来的节点在多长时间内不允许再被搬走
	//（运行示例场景 3：Node 年龄小于 2 小时即拒绝，判据由目标集群的 kubelet 决定）。
	DefaultCooldown = 2 * time.Hour
	// DefaultAPIQPS / DefaultAPIBurst 是 hub 访问每个集群 apiserver 的限速。
	//
	// 为什么必须显式给：client-go 的默认值是 QPS 5 / Burst 10，那是给"一个控制器
	// 偶尔查一下"用的；按默认值跑 50 台节点的批次，光就绪核对与删记录就会把自己
	// 限流成龟速（表现为"批次卡住"，最难查的那种）。另一头也不能不限速——
	// 并发 50 时一次性打上去的请求会把 apiserver 的请求队列顶满，
	// 而那时**已经进入窗口**的节点会跟着一起变慢。
	DefaultAPIQPS   = 50
	DefaultAPIBurst = 100
	// MaxAPIQPS / MaxAPIBurst 拦笔误（多敲一个零）：限速的意义就是别把 apiserver 打满。
	MaxAPIQPS   = 500
	MaxAPIBurst = 1000
)

// Hub 是 hub 角色的配置：决策与调度所需的**全部**输入。
//
// 它不含 SSH 的任何字段（v0.6.x 的 fan-out 随 U5 删除），也不含"节点密码/私钥"——
// agent 自己就是节点侧的凭据持有者。
type Hub struct {
	Log      Log      `yaml:"log"`
	Listen   Listen   `yaml:"listen"`
	PKI      HubPKI   `yaml:"pki"`
	Identity Identity `yaml:"identity"`
	// Clusters 是集群注册表（名字、控制面、CA 指纹）。hub 用集群名定位 kubeconfig，
	// 具体路径由 kubeconfigDir 的约定决定，不在这里逐条写。
	Clusters []registry.Cluster `yaml:"clusters"`
	Limits   Limits             `yaml:"limits"`
	// MinAgentVersion 是 hub 愿意接受的最低 agent 版本；留空表示"与 hub 自身版本一致"。
	// 版本协商的方向性（agent 落后要提示升级、超前要提示先升 hub）见契约 §3.1。
	MinAgentVersion string `yaml:"minAgentVersion"`
	// KubeconfigDir 是登记 kubeconfig 的目录，默认 ~/.nodeferry/kubeconfig。
	KubeconfigDir string `yaml:"kubeconfigDir"`
	// Socket 是提交面（hub 监听，move / status 连接）的 unix socket，默认 ~/.nodeferry/hub.sock。
	//
	// 只有一份：它属于执行机这台机器，hub 与 move/status 读的是同一份 nodeferry.yaml，
	// 因此不存在"hub 监听 A、客户端连 B"这种只能靠日志猜的现场。
	Socket string `yaml:"socket"`
	// Move 是本机客户端（move / status / hub dispatch）的设置：它们与 hub 同机，
	// 读的就是这一份配置，所以不再有第二份文件去装这些键。
	Move MoveClient `yaml:"move"`
}

// MoveClient 是执行机上**本机客户端**的设置。
//
// 提交面是 unix socket，只有本机同 uid 的调用方能连，所以这几条命令必然与 hub 同机；
// 同机就把设置放进同一份配置，而不是再开一个 move.yaml——那样 socket 会被写两遍，
// 改了一边就得到"hub 明明在跑、move 报连不上"的假故障（契约 §1）。
type MoveClient struct {
	// Timeout 是等待批次结束的上限；0 = 不限制。
	//
	// 默认 0：一次搬运可能跑十几分钟，客户端超时只会把"还在跑"误报成失败，
	// 而用户看到失败就会重跑——那才是真正的破坏。要看进度用 `status`。
	Timeout Duration `yaml:"timeout"`
}

// validate 校验客户端设置：超时要么不限（0），要么是个像样的等待时长。
func (m MoveClient) validate() error {
	if t := m.Timeout.Std(); t != 0 && t < time.Second {
		return fmt.Errorf("move.timeout = %s 太小（要么不写 = 不限制，要么给个像样的时长，例如 30m）", m.Timeout)
	}
	return nil
}

// Listen 是 hub 的监听地址。
type Listen struct {
	// Address 必须是**节点能连到的具体 IP**：不写 0.0.0.0，也不写域名。
	Address string `yaml:"address"`
	Port    int    `yaml:"port"`
}

// Addr 返回 net 层用的 host:port。
func (l Listen) Addr() string { return net.JoinHostPort(l.Address, strconv.Itoa(l.Port)) }

func (l Listen) validate() error {
	var errs []error
	addr := strings.TrimSpace(l.Address)
	ip := net.ParseIP(addr)
	switch {
	case addr == "":
		errs = append(errs, errors.New("listen.address 不能为空：hub 必须绑一个节点能连到的具体 IP（契约 §4）；"+
			"绑 0.0.0.0 会让「绑在哪块网卡」取决于机器，节点连不上时也看不出原因"))
	case ip == nil:
		errs = append(errs, fmt.Errorf("listen.address %q 不是 IP：域名由各台机器各自解析，"+
			"等于把「绑哪块网卡」交给解析结果，因此这里只收 IP 字面量（示例 192.0.2.10）", l.Address))
	case ip.IsUnspecified():
		errs = append(errs, fmt.Errorf("listen.address %q 是未指定地址：绑 0.0.0.0/:: 会让证书 SAN 与"+
			"「节点该连哪里」都失去确定的判断对象", l.Address))
	}
	if err := validatePort("listen.port", l.Port); err != nil {
		errs = append(errs, err)
	}
	return errors.Join(errs...)
}

// validatePort 按契约 §4 的选型规则判端口：越界、特权段、NodePort 段、临时端口段、
// Kubernetes 固定端口都会在这里被拦下，并说明"为什么不能是它"。
func validatePort(field string, port int) error {
	switch {
	case port < 1 || port > 65535:
		return fmt.Errorf("%s = %d 越界（1-65535）", field, port)
	case port < 1024:
		return fmt.Errorf("%s = %d 是特权端口：hub 不该以 root 运行", field, port)
	case port >= nodePortRange[0] && port <= nodePortRange[1]:
		return fmt.Errorf("%s = %d 落在 NodePort 段 %d-%d：登记集群里任何一个 NodePort 服务都可能占着它（契约 §4）",
			field, port, nodePortRange[0], nodePortRange[1])
	case port >= ephemeralRange[0] && port <= ephemeralRange[1]:
		return fmt.Errorf("%s = %d 落在 Linux 临时端口段 %d-%d：hub 主动连节点时内核分配的源端口就在这里，"+
			"监听它等于跟内核抢（契约 §4）", field, port, ephemeralRange[0], ephemeralRange[1])
	case slices.Contains(k8sFixedPorts, port):
		return fmt.Errorf("%s = %d 是 Kubernetes 组件的固定端口：hub 与组件同机时会撞", field, port)
	}
	return nil
}

// HubPKI 是 hub 侧的证书路径（由 `nodeferry ca init` 生成，见契约 §5）。
type HubPKI struct {
	CACert     string `yaml:"caCert"`
	CAKey      string `yaml:"caKey"`
	ServerCert string `yaml:"serverCert"`
	ServerKey  string `yaml:"serverKey"`
}

// Limits 是不可逆窗口的护栏。
type Limits struct {
	// CutoverConcurrency 是 B 段信号量宽度（唯一的窗口宽度旋钮）。
	CutoverConcurrency int `yaml:"cutoverConcurrency"`
	// PrepConcurrency 是写入拍的准入宽度（prep 会重启 containerd）。
	PrepConcurrency int `yaml:"prepConcurrency"`
	// Cooldown 是刚搬来的节点的冷却期；0 表示不设冷却（演练时用）。
	Cooldown Duration `yaml:"cooldown"`
	// APIQPS / APIBurst 是访问每个集群 apiserver 的限速（每集群一个客户端，各自计数）。
	APIQPS   int `yaml:"apiQPS"`
	APIBurst int `yaml:"apiBurst"`
}

func (l Limits) validate() error {
	var errs []error
	if l.CutoverConcurrency < 1 || l.CutoverConcurrency > MaxCutoverConcurrency {
		errs = append(errs, fmt.Errorf("limits.cutoverConcurrency = %d 越界（1-%d）：并发是不可逆窗口的真实宽度，"+
			"0 或负数不是「不限」而是永远拿不到槽位，超过 %d 则是笔误", l.CutoverConcurrency, MaxCutoverConcurrency, MaxCutoverConcurrency))
	}
	if l.PrepConcurrency < 1 || l.PrepConcurrency > MaxPrepConcurrency {
		errs = append(errs, fmt.Errorf("limits.prepConcurrency = %d 越界（1-%d）", l.PrepConcurrency, MaxPrepConcurrency))
	}
	if l.Cooldown.Std() < 0 {
		errs = append(errs, fmt.Errorf("limits.cooldown = %s 不能为负", l.Cooldown))
	}
	if l.APIQPS < 1 || l.APIQPS > MaxAPIQPS {
		errs = append(errs, fmt.Errorf("limits.apiQPS = %d 越界（1-%d）：%d 与 client-go 的默认值一样低，"+
			"会让批次看起来像卡住；超过 %d 则是在拿 apiserver 的稳定性换速度", l.APIQPS, MaxAPIQPS, 5, MaxAPIQPS))
	}
	if l.APIBurst < 1 || l.APIBurst > MaxAPIBurst {
		errs = append(errs, fmt.Errorf("limits.apiBurst = %d 越界（1-%d）", l.APIBurst, MaxAPIBurst))
	}
	if l.APIBurst < l.APIQPS {
		// Burst < QPS 是可以跑的，但意味着"瞬时只能放 QPS 里的一小部分"，
		// 与"给突发留余量"的意图相反，几乎总是配置写颠倒了。
		errs = append(errs, fmt.Errorf("limits.apiBurst = %d 小于 limits.apiQPS = %d：突发额度应当不小于稳态速率"+
			"（写反了会让每个请求都排队）", l.APIBurst, l.APIQPS))
	}
	return errors.Join(errs...)
}

// Identity 是 hub 侧的名单：**预登记名单**（谁能成为节点）与**拒绝名单**（谁被踢出去）。
//
// 两份名单都以 machine-id 为键（契约 §2.1）：证书里的 URI SAN 也是它，
// 于是"预登记 / 建连 / 执行动作"三处检查用的是同一个值，不会各查各的。
type Identity struct {
	Enrolled []Node `yaml:"enrolled"`
	Revoked  []Node `yaml:"revoked"`
	// AllowedCIDRs 是入网/续期时允许的对端网段（契约 §2.2 第 3 条的"对端 IP 在允许网段"）。
	//
	// 它**不承担身份**（身份由 machine-id 承担，契约 §2.1）：只防"一枚本该在节点网段
	// 使用的凭据从别处被用掉"。留空 = 这道门禁不生效——hub 启动时会 Warn 一句，
	// 让"门禁没开"是个可见的事实，而不是只有读代码才知道的默认值。
	AllowedCIDRs []string `yaml:"allowedCIDRs"`
}

// Node 是名单条目。Name 与 Note 只是给人看的，不参与准入判断。
type Node struct {
	MachineID string `yaml:"machineId"`
	Name      string `yaml:"name"`
	Note      string `yaml:"note"`
}

// Validate 校验两份名单：machine-id 必须合法，同一份名单里不能重复，
// 同一台机器也不能**同时**出现在两份名单里。
//
// 重复登记要报错而不是"后者覆盖前者"：名单是人工维护的，重复通常意味着
// 换了机器名但忘了删旧条目，静默取一条会让"这台到底能不能进"无法从配置读出来。
func (in Identity) Validate() error {
	var errs []error
	for i, c := range in.AllowedCIDRs {
		if _, _, err := net.ParseCIDR(strings.TrimSpace(c)); err != nil {
			errs = append(errs, fmt.Errorf("identity.allowedCIDRs[%d] 的 %q 不是合法网段: %w（要写成 CIDR，例如 192.0.2.0/24；写成单个 IP 或主机名都会被拒绝）", i, c, err))
		}
	}
	enrolled := make(map[string]string, len(in.Enrolled))
	canon := func(field string, list []Node, out map[string]string) {
		for i, n := range list {
			where := fmt.Sprintf("%s[%d]", field, i)
			id, err := identity.CanonicalMachineID(n.MachineID)
			if err != nil {
				errs = append(errs, fmt.Errorf("%s 的 machineId %q 非法: %w", where, n.MachineID, err))
				continue
			}
			if prev, dup := out[id]; dup {
				errs = append(errs, fmt.Errorf("%s 与 %s 重复登记同一台机器（machine-id %s）", where, prev, id))
				continue
			}
			out[id] = where
		}
	}
	canon("identity.enrolled", in.Enrolled, enrolled)
	revoked := make(map[string]string, len(in.Revoked))
	canon("identity.revoked", in.Revoked, revoked)

	// 同时出现在两份名单里 = 配置自相矛盾。CanAccept 里"拒绝优先"是执行时的兜底，
	// 但配置本身要先被人改对：否则"这台能不能进"取决于谁去读代码。
	for i, n := range in.Revoked {
		id, err := identity.CanonicalMachineID(n.MachineID)
		if err != nil {
			continue // 合法性已在上面报过，这里不重复报
		}
		if where, both := enrolled[id]; both {
			errs = append(errs, fmt.Errorf("identity.revoked[%d] 的 machine-id %s 也出现在 %s："+
				"同一台机器不能既被预登记又被拒绝，请删掉其中一条", i, id, where))
		}
	}
	return errors.Join(errs...)
}

// lookup 在名单里按 machine-id 找条目。
//
// 查不到、或给的 machine-id 本身非法，一律返回 false——准入判断上"取不到值 = 拒绝"。
func lookup(list []Node, machineID string) (Node, bool) {
	want, err := identity.CanonicalMachineID(machineID)
	if err != nil {
		return Node{}, false
	}
	for _, n := range list {
		got, err := identity.CanonicalMachineID(n.MachineID)
		if err != nil {
			continue
		}
		if got == want {
			return n, true
		}
	}
	return Node{}, false
}

// IsEnrolled 报告这台机器是否在预登记名单内。
func (in Identity) IsEnrolled(machineID string) (Node, bool) { return lookup(in.Enrolled, machineID) }

// IsRevoked 报告这台机器是否在拒绝名单内。
func (in Identity) IsRevoked(machineID string) (Node, bool) { return lookup(in.Revoked, machineID) }

// CanAccept 是连接准入的唯一判据：在预登记名单内，且不在拒绝名单内。
//
// 拒绝优先（契约 §2.1）：拒绝名单是"把某台机器踢出去"的操作面，任何情况下都必须赢；
// 若这里反过来，踢一台机器就得同时改两份名单，而漏改一处就是安全漏洞。
func (in Identity) CanAccept(machineID string) (Node, bool) {
	if _, revoked := in.IsRevoked(machineID); revoked {
		return Node{}, false
	}
	return in.IsEnrolled(machineID)
}

// Enroll 把一台机器登记进预登记名单（幂等）。
//
// 为什么它住在配置层而不是命令层：`agent install`（成批登记）与将来的手工排障都要写这份
// 名单，两处各写一遍的结果是"一个用 canonical id、一个用原文"——而名单是按 machine-id
// 的规范形态查的，写法不一致会让刚登记的那台机器查不到自己。
//
// 返回值 changed 是幂等判据：false = 它本来就在名单里（重跑不该改文件、更不该重启 hub）。
// name / note 只为人读；已有条目的名字变了就顺手更新（名字改了，名单里应当看到新名字）。
func (h *Hub) Enroll(machineID, name, note string) (changed bool, err error) {
	id, err := identity.CanonicalMachineID(machineID)
	if err != nil {
		return false, fmt.Errorf("machine-id %q 非法: %w", machineID, err)
	}
	if _, revoked := h.Identity.IsRevoked(id); revoked {
		return false, fmt.Errorf("machine-id %s 在 identity.revoked 名单里：同一台机器不能既被预登记又被拒绝。"+
			"要重新接入请先从 revoked 里删掉它（那是人的决定，不是工具的决定）", id)
	}
	for i := range h.Identity.Enrolled {
		cur, cerr := identity.CanonicalMachineID(h.Identity.Enrolled[i].MachineID)
		if cerr != nil || cur != id {
			continue
		}
		// 已有的名字**不覆盖**：那个名字是人的抓手（操作者预登记时写下的、命令行与清单里引用的
		// 都是它），而 `agent install` 传进来的是"这次用的是哪个目标"（常常是个 IP）——
		// 用 IP 盖掉 `gpu-a1` 会让引用旧名字的清单与 `nodes <名字>` 一起失效，而且没有任何提示。
		// 真机 2026-11-15 踩过：一次 `agent install --from-file nodes.txt`（清单里是 IP）
		// 把 5 台机器登记名从 `cn-192-168-3-50` 之类改成了 IP。要改名是人的决定：直接改
		// nodeferry.yaml 里的 `identity.enrolled[].name`。
		if name != "" && h.Identity.Enrolled[i].Name == "" {
			h.Identity.Enrolled[i].Name = name
			changed = true
		}
		if note != "" && h.Identity.Enrolled[i].Note != note {
			h.Identity.Enrolled[i].Note = note
			changed = true
		}
		return changed, nil
	}
	h.Identity.Enrolled = append(h.Identity.Enrolled, Node{MachineID: id, Name: name, Note: note})
	return true, nil
}

// Revoke 把一台机器从预登记名单里删掉（找不到就返回 changed=false）。
//
// 它与 Enroll 是同一份名单的两端，所以住在同一个文件里：**"删干净"必须用与"写进去"同一条
// canonical 口径**，否则会出现"登记时归一化过、删的时候按原文找不着"的幽灵条目——
// 那条幽灵会让 `agent uninstall` 报"撤销成功"而机器下次还能接进来。
//
// 已签发的客户端证书不在这里处理（本仓库没有 CRL）：撤销登记的含义是"不再允许它走预登记入网"，
// 已经拿到手的证书随节点上的 ~/.nodeferry 一起被清理。
func (h *Hub) Revoke(machineID string) (changed bool, err error) {
	id, err := identity.CanonicalMachineID(machineID)
	if err != nil {
		return false, fmt.Errorf("machine-id %q 非法: %w", machineID, err)
	}
	kept := make([]Node, 0, len(h.Identity.Enrolled))
	for i := range h.Identity.Enrolled {
		cur, cerr := identity.CanonicalMachineID(h.Identity.Enrolled[i].MachineID)
		if cerr == nil && cur == id {
			changed = true
			continue
		}
		kept = append(kept, h.Identity.Enrolled[i])
	}
	if !changed {
		return false, nil
	}
	h.Identity.Enrolled = kept
	return true, nil
}

// AllowedNetworks 解析 identity.allowedCIDRs，返回解析好的网段与一份用于提示的原文。
//
// 解析放在这里、而不是让每个使用点各跑一遍 net.ParseCIDR：判据"哪些网段算数"
// 只该有一处实现，而配置校验（Validate）与运行期检查必须用同一份口径。
// 全部网段都解析失败时返回空切片——配置校验已经会报错，运行期只需知道"没有生效的网段"。
func (in Identity) AllowedNetworks() ([]*net.IPNet, []string) {
	var nets []*net.IPNet
	var text []string
	for _, c := range in.AllowedCIDRs {
		c = strings.TrimSpace(c)
		if c == "" {
			continue
		}
		_, n, err := net.ParseCIDR(c)
		if err != nil {
			continue
		}
		nets = append(nets, n)
		text = append(text, c)
	}
	return nets, text
}

// DefaultHub 返回 hub 配置的默认值（不含任何集群与名单）。
func DefaultHub() (Hub, error) {
	pki, err := PKIDir()
	if err != nil {
		return Hub{}, err
	}
	kube, err := KubeconfigDir()
	if err != nil {
		return Hub{}, err
	}
	sock, err := SocketPath()
	if err != nil {
		return Hub{}, err
	}
	return Hub{
		Log: DefaultLog(),
		// Listen.Address 故意留空：它必须由人写出"节点能连到的那个 IP"，默认值给不出来。
		Listen: Listen{Port: DefaultPort},
		Socket: sock,
		PKI: HubPKI{
			CACert:     filepath.Join(pki, "ca.crt"),
			CAKey:      filepath.Join(pki, "ca.key"),
			ServerCert: filepath.Join(pki, "hub.crt"),
			ServerKey:  filepath.Join(pki, "hub.key"),
		},
		KubeconfigDir: kube,
		Limits: Limits{
			CutoverConcurrency: DefaultCutoverConcurrency,
			PrepConcurrency:    DefaultPrepConcurrency,
			Cooldown:           Duration(DefaultCooldown),
			APIQPS:             DefaultAPIQPS,
			APIBurst:           DefaultAPIBurst,
		},
	}, nil
}

// Validate 校验整份 hub 配置，一次报出所有问题（配置修复应当一轮改完）。
func (h Hub) Validate() error {
	var errs []error
	errs = append(errs, h.Log.Validate())
	if err := h.Listen.validate(); err != nil {
		errs = append(errs, err)
	}
	for _, p := range []struct{ field, path string }{
		{"pki.caCert", h.PKI.CACert},
		{"pki.caKey", h.PKI.CAKey},
		{"pki.serverCert", h.PKI.ServerCert},
		{"pki.serverKey", h.PKI.ServerKey},
		{"kubeconfigDir", h.KubeconfigDir},
		{"socket", h.Socket},
	} {
		if err := validatePathLike(p.field, p.path); err != nil {
			errs = append(errs, err)
		}
	}
	errs = append(errs, h.Identity.Validate())
	if err := h.Limits.validate(); err != nil {
		errs = append(errs, err)
	}
	if err := h.Move.validate(); err != nil {
		errs = append(errs, err)
	}
	if _, err := h.Registry(); err != nil {
		errs = append(errs, err)
	}
	if v := strings.TrimSpace(h.MinAgentVersion); v != "" {
		if _, err := version.Parse(v); err != nil {
			errs = append(errs, fmt.Errorf("minAgentVersion %q 不是版本号（留空表示跟随 hub 自身版本）: %w", h.MinAgentVersion, err))
		}
	}
	return errors.Join(errs...)
}

// Registry 把集群列表变成只读注册表（重复名、CA 指纹冲突、控制面冲突在这里被发现）。
func (h Hub) Registry() (*registry.Registry, error) {
	r, err := registry.New(h.Clusters)
	if err != nil {
		return nil, fmt.Errorf("clusters 配置非法: %w", err)
	}
	return r, nil
}

// Cluster 按名字取一个集群。
func (h Hub) Cluster(name string) (registry.Cluster, bool) {
	r, err := h.Registry()
	if err != nil {
		return registry.Cluster{}, false
	}
	c, err := r.Get(name)
	if err != nil {
		return registry.Cluster{}, false
	}
	return c, true
}

// KubeconfigPath 返回某个集群的登记 kubeconfig 路径（目录取本配置的 kubeconfigDir）。
//
// 只按集群名定位、不接受任意路径：kubeconfig 是"哪个集群的凭据"这件事必须能从
// 约定里读出来，否则一个手滑的路径就能让动作打到另一个集群上（契约 §5.2）。
func (h Hub) KubeconfigPath(cluster string) (string, error) {
	name := strings.TrimSpace(cluster)
	if name == "" {
		return "", errors.New("集群名为空：kubeconfig 的落点是「目录 + 集群名 + .conf」，名字不能省")
	}
	if strings.ContainsAny(name, `/\`) || name == "." || name == ".." {
		return "", fmt.Errorf("集群名 %q 不能包含路径分隔符（它是文件名的一部分）", cluster)
	}
	dir := strings.TrimSpace(h.KubeconfigDir)
	if dir == "" {
		d, err := KubeconfigDir()
		if err != nil {
			return "", err
		}
		dir = d
	}
	return filepath.Join(Expand(dir), name+".conf"), nil
}

// EffectiveMinAgentVersion 返回实际生效的"最低 agent 版本"：配置留空时 = 传入的 hub 自身版本。
//
// 参数 self 由调用方传 version.Version（本包不反向依赖构建信息）。
func (h Hub) EffectiveMinAgentVersion(self string) (string, error) {
	v := strings.TrimSpace(h.MinAgentVersion)
	if v == "" {
		v = strings.TrimSpace(self)
	}
	if _, err := version.Parse(v); err != nil {
		return "", fmt.Errorf("最低 agent 版本 %q 不是 x.y.z 版本号（配置留空时取 hub 自身版本 %q）: %w",
			v, self, err)
	}
	return v, nil
}

// Save 把 hub 配置写回文件（路径为空 = 默认落点）。
//
// 它用于 `config init` 把集群合并进已有配置：**先加载再整体写回**，
// 因此不会像"追加一段 YAML"那样产生重复的键。
func (h Hub) Save(path string) error {
	if strings.TrimSpace(path) == "" {
		p, err := HubPath()
		if err != nil {
			return err
		}
		path = p
	}
	return saveYAML(path, h)
}

// expandPaths 把配置里的 `~` 与环境变量展开成真实路径（日志里出现的必须是真实路径）。
func (h *Hub) expandPaths() {
	h.PKI.CACert = Expand(h.PKI.CACert)
	h.PKI.CAKey = Expand(h.PKI.CAKey)
	h.PKI.ServerCert = Expand(h.PKI.ServerCert)
	h.PKI.ServerKey = Expand(h.PKI.ServerKey)
	h.KubeconfigDir = Expand(h.KubeconfigDir)
	h.Socket = Expand(h.Socket)
}
