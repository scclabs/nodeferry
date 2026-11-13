// Package setup 从一个 kubeconfig 推导集群注册表：kubeconfig 进，nodeferry.yaml 出。
//
// 只有一种输入，其余全部由工具推断——使用者的心智负担来自"要我做多少决定"，而不是"我能填多少项"：
//
//	kubeconfig 里的 cluster 名 → 集群短名（重复时用文件路径推导，仍然冲突就加序号）
//	kubeconfig 的 CA            → caFingerprint（公钥 DER 的 sha256，身份的唯一判据）
//	API 里的控制面节点           → controlPlanes（**必须完整**：节点侧 nginx-proxy 的 upstream）
//	控制面列表的第一个           → apiServer（取 CA、签 token 的那个控制面）
//
// 为什么坚持用 kubeconfig 而不是"给控制面 IP 让工具 SSH 去读"：kubeconfig 同时带来 CA 与凭据，
// 是唯一能**离线**算准指纹、又不用猜的输入；而且它的 cluster 名可以直接当集群名。
//
// 一个必须避开的坑：kubeconfig 里的 server 常常是 **LB VIP 或域名**，而工具要 SSH 进控制面
// 节点执行 kubeadm 取 token、读 ca.crt。因此 server 只用来访问 API，控制面 IP 一律取自
// API 返回的节点 InternalIP（见 controlPlanesOf）。
package setup

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/netip"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/client-go/tools/clientcmd"
	clientcmdapi "k8s.io/client-go/tools/clientcmd/api"

	"github.com/scclabs/nodeferry/internal/cluster"
	"github.com/scclabs/nodeferry/internal/registry"
)

// controlPlaneLabels 是"这台机器是控制面"的判据（kubespray 会打上 control-plane，老版本是 master）。
var controlPlaneLabels = []string{
	"node-role.kubernetes.io/control-plane",
	"node-role.kubernetes.io/master",
}

// genericNames 是不能当集群名的通用名：kubespray 每套集群的 kubeconfig 都叫 admin.conf、
// cluster 名都叫 cluster.local，直接用它们等于没有名字。撞上时改用文件路径推导。
var genericNames = map[string]bool{
	"admin": true, "config": true, "kubeconfig": true, "kube-config": true, "kube_config": true,
	"kubernetes": true, "cluster": true, "cluster.local": true, "k8s": true,
	"kube": true, ".kube": true, "etc": true, "artifacts": true,
	"inventories": true, "inventory": true, "home": true, "root": true, "users": true,
}

// kubeconfigExts 是推导名字时要剥掉的扩展名。
var kubeconfigExts = []string{".conf", ".config", ".kubeconfig", ".yaml", ".yml", ".json"}

// Resolved 是一套集群的推导结果。
type Resolved struct {
	Cluster registry.Cluster
	// From 是身份来源，写进生成文件的抬头：日后核对"这份配置是怎么来的"时不用猜。
	From string
	// SourcePath 是最初提供这套集群身份的 kubeconfig 文件路径（可能是合并过的多集群文件）。
	// 它让 `config init` 能把凭据按约定投放到 hub 侧，而不必再去猜哪份文件属于哪个集群。
	SourcePath string
}

// Options 是推导所需的依赖。
type Options struct {
	// Timeout 是单次 API 请求超时。
	Timeout time.Duration
	// Log 记录推导过程：每一项都要说清"从哪来"，不能让工具悄悄替用户决定。
	Log *slog.Logger
}

// Resolve 从若干 kubeconfig 文件推导集群身份。
//
// 一个文件里的每个 cluster 都会被登记（合并过的 ~/.kube/config 可以直接用）；
// 推导结果与运行期读配置走同一套校验：集群名重复、两套集群共用 CA、控制面 IP 被两套集群
// 共用，都会在这里被拦住，而不是等到真正搬节点时才发现。
func Resolve(ctx context.Context, opts Options, kubeconfigPaths []string) ([]Resolved, error) {
	if len(kubeconfigPaths) == 0 {
		return nil, errors.New("至少要给一个 kubeconfig 文件")
	}
	if opts.Timeout <= 0 {
		opts.Timeout = 15 * time.Second
	}
	log := opts.Log
	if log == nil {
		log = slog.New(slog.DiscardHandler)
	}

	names := newNamePicker(log)
	var resolved []Resolved
	for _, path := range kubeconfigPaths {
		data, err := os.ReadFile(path)
		if err != nil {
			return nil, fmt.Errorf("读取 kubeconfig: %w", err)
		}
		cfg, err := clientcmd.Load(data)
		if err != nil {
			return nil, fmt.Errorf("解析 kubeconfig %s: %w", path, err)
		}
		if len(cfg.Clusters) == 0 {
			return nil, fmt.Errorf("kubeconfig %s 里没有任何集群", path)
		}
		for _, clusterName := range sortedKeys(cfg.Clusters) {
			name, how := names.take(clusterName, path)
			c, err := clientFor(cfg, clusterName, name, opts.Timeout)
			if err != nil {
				return nil, fmt.Errorf("集群 %s（来自 %s）: %w", clusterName, path, err)
			}
			planes, err := controlPlanesOf(ctx, c)
			if err != nil {
				return nil, fmt.Errorf("集群 %s（来自 %s）: %w", name, path, err)
			}
			resolved = append(resolved, Resolved{
				Cluster: registry.Cluster{Name: name, ControlPlanes: planes, CAFingerprint: c.CAFingerprint()},
				From:    fromLine(path, how, clusterName),
				// SourcePath 是这套集群的 kubeconfig 来源文件：`config init` 要按
				// ~/.nodeferry/kubeconfig/<集群名>.conf 的约定把它投放到 hub 侧。
				// 一个文件里有多套集群时这里是同一个路径（合并过的 kubeconfig 就是这样），
				// 因此 hub 取客户端时必须**按注册表里的集群名选 context**，不能依赖 current-context。
				SourcePath: path,
			})
			log.Info("集群身份已推导",
				"cluster", name, "controlPlanes", strings.Join(planes, ","),
				"caFingerprint", short(c.CAFingerprint()), "from", path, "nameFrom", how)
		}
	}
	clusters := make([]registry.Cluster, 0, len(resolved))
	for _, r := range resolved {
		clusters = append(clusters, r.Cluster)
	}
	// 与运行期同一套校验：宁可在这里报错，也不要生成一份"能读但会串集群"的配置。
	if _, err := registry.New(clusters); err != nil {
		// 校验错误按配置里的下标点名（clusters[0]），而人手里拿的是文件：把下标对回来源，
		// 否则"clusters[0] 是哪个文件"还得自己数一遍（曾经的实例：kubeconfig 里 cluster 没名字
		// → "clusters[0] (): name 不能为空"，看不出是哪个文件）。
		var from strings.Builder
		for i, r := range resolved {
			fmt.Fprintf(&from, "\n  clusters[%d] ← %s", i, r.From)
		}
		return nil, fmt.Errorf("%w（集群身份来源：%s）", err, from.String())
	}
	return resolved, nil
}

// fromLine 写"这份身份是怎么来的"：名字缺失时就直说没有名字，不要在抬头里留一个空的
// "（cluster ）"——那是排查时最碍眼的一处。
func fromLine(path, how, clusterName string) string {
	if strings.TrimSpace(clusterName) == "" {
		return fmt.Sprintf("%s：用%s（kubeconfig 里的 cluster 没有名字）", path, how)
	}
	return fmt.Sprintf("%s：用%s（cluster %s）", path, how, clusterName)
}

// clientFor 用 kubeconfig 里**指定**的 cluster 构造客户端。
//
// 不能直接把整个文件交给 cluster.New：它按 current-context 取集群，一个文件里有多个集群时
// 会全部连到同一个 server。这里把目标 cluster 与它的凭据拼成一份临时 kubeconfig。
func clientFor(cfg *clientcmdapi.Config, clusterName, displayName string, timeout time.Duration) (*cluster.Client, error) {
	userName, err := authInfoFor(cfg, clusterName)
	if err != nil {
		return nil, err
	}
	one := clientcmdapi.Config{
		Kind:           "Config",
		APIVersion:     "v1",
		Clusters:       map[string]*clientcmdapi.Cluster{clusterName: cfg.Clusters[clusterName]},
		AuthInfos:      map[string]*clientcmdapi.AuthInfo{userName: cfg.AuthInfos[userName]},
		Contexts:       map[string]*clientcmdapi.Context{"ctx": {Cluster: clusterName, AuthInfo: userName}},
		CurrentContext: "ctx",
	}
	data, err := clientcmd.Write(one)
	if err != nil {
		return nil, fmt.Errorf("重组 kubeconfig: %w", err)
	}
	return cluster.New(cluster.Options{Name: displayName, Kubeconfig: data, Timeout: timeout})
}

// authInfoFor 找出这套集群该用哪份凭据：优先"指向它的 context"，退而求其次用 current-context
// 的凭据（合并过的 kubeconfig 里常见），两者都没有就只能报错——没有凭据列不出节点列表。
func authInfoFor(cfg *clientcmdapi.Config, clusterName string) (string, error) {
	for _, ctxName := range sortedKeys(cfg.Contexts) {
		if ctx := cfg.Contexts[ctxName]; ctx.Cluster == clusterName && ctx.AuthInfo != "" {
			return ctx.AuthInfo, nil
		}
	}
	if ctx, ok := cfg.Contexts[cfg.CurrentContext]; ok && ctx.AuthInfo != "" {
		return ctx.AuthInfo, nil
	}
	return "", errors.New("kubeconfig 里没有指向它的凭据（需要一个引用该 cluster 的 context）")
}

// controlPlanesOf 取整套控制面列表。
//
// 这里是"完整"二字的落点：少写一台控制面就等于少一个 apiserver 入口，而 verify 会拿这份
// 列表核对节点，所以宁可在这里失败，也不要生成一份不完整的上游。
func controlPlanesOf(ctx context.Context, c *cluster.Client) ([]string, error) {
	nodes, err := c.Nodes(ctx)
	if err != nil {
		return nil, fmt.Errorf("列控制面节点失败（需要可 list nodes 的凭据）: %w", err)
	}
	var planes []string
	for _, n := range nodes {
		if !isControlPlane(n) {
			continue
		}
		if ip := internalIP(n); ip != "" && !contains(planes, ip) {
			planes = append(planes, ip)
		}
	}
	if len(planes) == 0 {
		return nil, errors.New("API 里没有带控制面角色的节点（不是 kubeadm/kubespray 集群？）")
	}
	sortIPs(planes)
	return planes, nil
}

func isControlPlane(n corev1.Node) bool {
	for _, label := range controlPlaneLabels {
		if _, ok := n.Labels[label]; ok {
			return true
		}
	}
	return false
}

func internalIP(n corev1.Node) string {
	for _, a := range n.Status.Addresses {
		if a.Type == corev1.NodeInternalIP {
			return a.Address
		}
	}
	return ""
}

// namePicker 决定集群短名，并且**总是**能给出一个：先用 kubeconfig 里的 cluster 名，
// 缺失/空白、撞车（多套 kubespray 集群的 cluster 名都叫 cluster.local）、或名字本身运行期
// 校验过不了时，改用文件路径推导，再撞车就加序号。取名依据会写进生成文件的抬头——
// 自动决定不等于不透明。
type namePicker struct {
	taken map[string]bool
	log   *slog.Logger
}

func newNamePicker(log *slog.Logger) *namePicker {
	return &namePicker{taken: map[string]bool{}, log: log}
}

// take 返回集群名与"名字是怎么来的"。
func (p *namePicker) take(clusterName, path string) (name, how string) {
	why := unusableName(clusterName)
	if why == "" {
		if !p.taken[clusterName] {
			p.taken[clusterName] = true
			return clusterName, "kubeconfig 里的 cluster 名"
		}
		why = "与已登记的集群名重复"
	}
	base, from := fromPath(path), "文件路径"
	candidate := base
	// 这里只判"撞车/通用名"，不判 unusableName：带空格的名字换多少次序号都仍带空格，
	// 把它写进循环条件会变成死循环。路径名本身带空格属于另一件事，交给运行期校验点名。
	for i := 2; p.taken[candidate] || genericNames[strings.ToLower(candidate)]; i++ {
		candidate = fmt.Sprintf("%s-%d", base, i)
		from = "文件路径 + 序号"
	}
	p.log.Info("kubeconfig 里的集群名不能用，改用路径推导",
		"cluster", clusterName, "why", why, "name", candidate, "how", from, "path", path)
	p.taken[candidate] = true
	return candidate, from
}

// unusableName 判定 kubeconfig 里的 cluster 名能不能直接当集群短名：能用返回空串，
// 不能用则返回一句原因（写进日志，让人知道名字为什么被换掉）。
//
// 空名是真实存在的输入：kubeconfig 里 name 键缺失、写空串、写 null，clientcmd 都会解析成
// 一个键为 "" 的 cluster，且不报任何错。它不是"合法但难看的名字"，而是**没有名字**——
// 必须像通用名一样回退到文件路径，否则会一路走到 registry 校验，最后报一句
// "clusters[0] (): name 不能为空"，既看不出是哪个文件，也浪费了工具本来就能推出来的名字。
// 带空格/制表/斜杠的名字运行期校验（registry.Cluster.validate）本来就会拒绝，同样回退。
func unusableName(clusterName string) string {
	switch {
	case strings.TrimSpace(clusterName) == "":
		return "cluster 名为空（kubeconfig 里 name 缺失或为空串）"
	case strings.ContainsAny(clusterName, " \t/"):
		return "cluster 名含空格或斜杠"
	case genericNames[strings.ToLower(clusterName)]:
		return "cluster 名过于通用"
	}
	return ""
}

// fromPath 从文件路径推导集群名：文件名（剥掉扩展名）优先，通用名（admin.conf/config）则
// 往上找第一个不像"通用目录"的那一级——kubespray 的 inventories/<集群名>/artifacts/admin.conf
// 因此会得到 <集群名>。
func fromPath(path string) string {
	dir, file := filepath.Split(filepath.Clean(path))
	base := stripExt(file)
	if base != "" && !genericNames[strings.ToLower(base)] {
		return base
	}
	dir = filepath.Clean(dir)
	for i := 0; i < 3; i++ { // 最多上溯三级：再往上就是 /home、/Users 这类无意义的名字
		parent, name := filepath.Split(filepath.Clean(dir))
		if name == "" || name == string(filepath.Separator) {
			break
		}
		if !genericNames[strings.ToLower(name)] {
			return name
		}
		if parent == dir {
			break
		}
		dir = parent
	}
	if base != "" {
		return base
	}
	return "cluster"
}

func stripExt(name string) string {
	lower := strings.ToLower(name)
	for _, ext := range kubeconfigExts {
		if strings.HasSuffix(lower, ext) {
			return name[:len(name)-len(ext)]
		}
	}
	return name
}

// Render 生成配置内容。
//
// 值一律加引号：YAML 里 on/off/yes/no 这类词会被解析成布尔，集群名不该因为叫 on 就变成 true。
// 生成的文件里只有集群名、控制面 IP 与 CA 指纹（公钥的 sha256，公开信息）——不含任何密钥。
func Render(resolved []Resolved) string {
	var b strings.Builder
	b.WriteString("# nodeferry 配置（由 nodeferry config init 生成，可以直接编辑）\n")
	b.WriteString("#\n")
	b.WriteString("# 本文件不含任何密钥：只有集群短名、控制面 IP 与 CA 指纹（公钥的 sha256，公开信息）。\n")
	b.WriteString("# 位置：~/.nodeferry/config.yaml（默认位置；--config <路径> 可指向别处）\n")
	b.WriteString("# 覆盖优先级：命令行参数 > NODEFERRY_* 环境变量 > 本文件 > 内置默认值\n")
	b.WriteString("# 严格解析：未知键会直接报错并点名，不会被静默忽略\n")
	b.WriteString("#\n")
	b.WriteString("# 其余可选项（toolsDir、ssh、move、日志）都有可用的默认值，见 examples/nodeferry.yaml。\n")
	b.WriteString("#\n")
	b.WriteString("# 身份来源：\n")
	for _, r := range resolved {
		fmt.Fprintf(&b, "#   %s ← %s\n", r.Cluster.Name, r.From)
	}
	b.WriteString("clusters:\n")
	for _, r := range resolved {
		c := r.Cluster
		fmt.Fprintf(&b, "  - name: %q\n", c.Name)
		fmt.Fprintf(&b, "    controlPlanes: [%s]\n", strings.Join(c.ControlPlanes, ", "))
		if c.APIServer != "" {
			fmt.Fprintf(&b, "    apiServer: %s\n", c.APIServer)
		}
		fmt.Fprintf(&b, "    caFingerprint: %s\n", c.CAFingerprint)
	}
	return b.String()
}

func sortedKeys[V any](m map[string]V) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}

func sortIPs(ips []string) {
	sort.SliceStable(ips, func(i, j int) bool {
		a, errA := netip.ParseAddr(ips[i])
		b, errB := netip.ParseAddr(ips[j])
		if errA != nil || errB != nil {
			return ips[i] < ips[j]
		}
		return a.Less(b)
	})
}

func contains(list []string, want string) bool {
	for _, v := range list {
		if v == want {
			return true
		}
	}
	return false
}

// short 把 64 位指纹缩成首尾各 4 位，只用于日志；配置里始终写全长。
func short(fp string) string {
	if len(fp) <= 12 {
		return fp
	}
	return fp[:4] + "…" + fp[len(fp)-4:]
}
