package cluster

// 本文件是"从目标集群控制面的**宿主机**上现取文件"的唯一实现（契约 contract-actions.md §2.2
// 的"只读 Pod"）：在指定节点上跑一个一次性的 busybox Pod，把 `hostPath: /` 以只读挂到 `/host`，
// 用 tar 把要读的路径打到 stdout，调用方读 Pod 日志拿回原始归档，用完即删。
//
// 为什么是 Pod 而不是别的通路：
//   - exec/SPDY 要额外引入 remotecommand 依赖，而且要造假 SPDY 流才能测；
//   - SSH 是旧实现（internal/move）：那份凭据模型正在被删掉，hub 侧不许再走它；
//   - 只读 Pod 复用的是集群本来就有的通路（apiserver → kubelet），不需要任何节点凭据。
//
// 四步（创建 / 等终态 / 读日志 / 删除）刻意分成四个方法：它们各有独立的失败模式，合在一起
// 就只剩一句"现取失败"，而运维需要知道到底是"Pod 起不来"还是"这台控制面上没这个文件"。

import (
	"archive/tar"
	"bytes"
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"path"
	"strings"
	"time"
	"unicode/utf8"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/rand"
)

const (
	// readPodNamespace 是现取 Pod 的落点：default。
	// 为什么不用 kube-system：这个 Pod 完全不访问 API（不挂 SA token）、也不读 kube-system 的任何
	// 东西，放进去只会让"为什么权限最敏感的命名空间里多了个 Pod"变成一个新问题；default 每个集群都有。
	readPodNamespace = "default"

	// readPodImage 是现取用的镜像。契约要求"用节点已有的 busybox"，所以用**不带 tag** 的
	// busybox + IfNotPresent：节点上已经有哪个 busybox 就用哪个，不再去拉。钉死 tag 反而会把
	// "本地就有"的操作变成"必须能连上镜像仓库"，而控制面常常没有公网出口。
	readPodImage = "busybox"

	// readPodContainer 是容器名。单容器 Pod 里 kubectl 可以不写 -c，但读日志的代码显式写死它：
	// 将来这里多一个容器（例如加个注入器）时，"默认容器"就会变成另一个东西。
	readPodContainer = "read"

	// readPodHostMount 是宿主机根目录在容器里的挂载点。
	readPodHostMount = "/host"
	// readPodTmpMount 是容器里的可写临时目录：tar 先把归档落到这里，再 base64 出来。
	// 单独挂一个 emptyDir 而不是依赖镜像的可写层：这样容器可以开 ReadOnlyRootFilesystem。
	readPodTmpMount = "/tmp"

	// readPodMarkerBegin / readPodMarkerEnd 圈出日志里的 base64 载荷。
	// 见 readPodScript 上方的说明：Pod 日志是 stdout 与 stderr 合并的**行**式通道，必须自己划边界。
	readPodMarkerBegin = "---nodeferry-payload-begin---"
	readPodMarkerEnd   = "---nodeferry-payload-end---"

	// readPodArchivePath / readPodTarErrPath / readPodB64ErrPath 是容器内的中转文件（都在 emptyDir 上）。
	readPodArchivePath = readPodTmpMount + "/nodeferry-archive.tar"
	readPodTarErrPath  = readPodTmpMount + "/nodeferry-tar.err"
	readPodB64ErrPath  = readPodTmpMount + "/nodeferry-base64.err"

	// readPodActiveDeadline 是 Pod 自己的上限（ActiveDeadlineSeconds）：即使 hub 进程半路死了，
	// 这个 Pod 也会被 kubelet 杀掉，不会在控制面上留一个永远 Pending 的东西。
	readPodActiveDeadline = 60 * time.Second
	// readPodWaitTimeout 比上一个宽一点：先让 Pod 因为 ActiveDeadlineSeconds 变成 Failed（那样
	// 我们能拿到"是被超时杀的"这条事实），而不是 hub 先放弃、Pod 还在集群里跑。
	readPodWaitTimeout = 75 * time.Second
	// readPodCleanupTimeout 是删除 Pod 的上限：删除是收尾动作，不能拖住整批。
	readPodCleanupTimeout = 10 * time.Second
	// readPodPollInterval 是轮询 Pod 阶段的间隔。500ms 对"起一个 busybox 读两个文件"足够快，
	// 也不会把 apiserver 打成轮询器（一次现取最多几十次 GET）。
	readPodPollInterval = 500 * time.Millisecond

	// readPodLogExcerpt 是错误信息里回显日志的开头长度。日志只有几百字节量级（配置很小），
	// 截断是为了防止"意外情况下把一大堆噪声刷进报告"。
	readPodLogExcerpt = 200
)

// readPodScript 是容器里跑的那段固定脚本，参数全部走位置参数（"$@"），脚本里不做任何字符串拼接。
//
// 为什么载荷要 base64 + 首尾标记：
//   - k8s 的日志接口把容器的 stdout 与 stderr **合并**成一条流返回（k8s.io/api v0.31.1 的
//     PodLogOptions 里没有任何"只要 stdout"的字段），于是 tar 自己的诊断（"某个路径不存在"——
//     恰恰是我们要处理的那种情形）会插进归档字节里；
//   - Pod 日志本身是 CRI 的**行**格式（`<时间> <流> <F|P> <内容>`，不以换行结尾或过长的消息按
//     partial 记录），而 tar 是二进制（512 字节头、NUL 填充）。让二进制直接走这条通道，取回
//     来的字节是否逐字节一致取决于运行时与 kubelet 的还原实现——出了偏差我们只会看到一个
//     "tar 解不开"的谜，而排障的人根本没法判断是集群的问题还是我们自己的问题。
//     base64 之后载荷是纯 ASCII 行，行式语义对它完全无副作用。
//
// 为什么还要打印 tar-rc / exists / missing：判定"归档里有什么"永远以归档内容为准，但错误文本
// 要说清是"这个文件不存在"还是"文件在、读不了"（tar 对读不了的路径只会非 0 退出 + 打一行 stderr）。
// 这几行落在标记**外面**，所以不会弄脏载荷。
const readPodScript = `
tar -C ` + readPodHostMount + ` -cf ` + readPodArchivePath + ` "$@" 2>` + readPodTarErrPath + `
printf 'tar-rc=%s\n' "$?"
for p in "$@"; do
  if [ -e "` + readPodHostMount + `/$p" ]; then printf 'exists %s\n' "$p"; else printf 'missing %s\n' "$p"; fi
done
printf '%s\n' '` + readPodMarkerBegin + `'
base64 ` + readPodArchivePath + ` 2>` + readPodB64ErrPath + `
printf '%s\n' '` + readPodMarkerEnd + `'
cat ` + readPodTarErrPath + ` ` + readPodB64ErrPath + ` 2>/dev/null
exit 0
`

// ReadHostPathsRequest 是"在某个节点上跑一次性只读 Pod，把宿主机的若干路径打包回来"的输入。
type ReadHostPathsRequest struct {
	// Node 是被钉住的节点名（写进 spec.nodeName）。**必填**：控制面通常带 NoSchedule 污点，
	// 交给调度器挑就可能落到 worker 上，而我们要读的是控制面的文件。
	Node string
	// Paths 是相对宿主机根目录的路径清单（tar 里就是这些名字），如 `etc/containerd/config.toml`。
	// 必须是相对路径：绝对路径与 `..` 会读到 /host 之外（或让 tar 去读容器自己的根）。
	Paths []string
	// Timeout 是"等 Pod 走到终态"的上限；0 = readPodWaitTimeout。
	Timeout time.Duration
}

func (r ReadHostPathsRequest) namespace() string { return readPodNamespace }

func (r ReadHostPathsRequest) image() string { return readPodImage }

func (r ReadHostPathsRequest) timeout() time.Duration {
	if r.Timeout > 0 {
		return r.Timeout
	}
	return readPodWaitTimeout
}

// validate 挡住明显拼错的路径。
//
// 判据与 agent 侧 prepCertsHostsPath 同类：路径最终变成容器里的 tar 参数，所以拒绝空串、
// 绝对路径、以 `-` 开头（会被 tar 当选项）与任何 `..` 片段。宁可在这里报错，也不要让
// "读到了容器自己的 /etc"变成一份看起来正常的配置。
func (r ReadHostPathsRequest) validate() error {
	if strings.TrimSpace(r.Node) == "" {
		return errors.New("a host-file read must specify the node (spec.nodeName): the control plane carries a NoSchedule taint, and letting the scheduler pick would land the Pod on a worker, but this reads files on the control plane")
	}
	if len(r.Paths) == 0 {
		return errors.New("a host-file read must give at least one path")
	}
	for _, p := range r.Paths {
		if !validHostRelPath(p) {
			return fmt.Errorf("invalid host path %q: must be a path relative to the root (rejects empty string, absolute paths, leading -, and any form containing ..)", p)
		}
	}
	return nil
}

// validHostRelPath 判断一个路径是否是"干净的、相对宿主机根目录"的路径。
//
// 用 path 而不是 filepath：这是**容器内**（Linux）的路径，分隔符语义不能随"编译/运行在哪种
// 宿主上"变化（测试在 macOS 上跑，两者恰好相同，容易掩盖这一点）。
func validHostRelPath(p string) bool {
	if p == "" || path.IsAbs(p) || strings.HasPrefix(p, "-") {
		return false
	}
	clean := path.Clean(p)
	if clean == "." || clean == ".." || strings.HasPrefix(clean, "../") {
		return false
	}
	return clean == p
}

// HostArchive 是一次现取的原始结果。
type HostArchive struct {
	// Tar 是容器里 `tar -C /host -cf - …` 打出来的归档字节（原样，未解析）。
	Tar []byte
	// Missing 是容器自己报告"宿主机上不存在"的请求路径（按请求顺序）。
	// 它是**辅助事实**：判定一律以归档内容为准，但"文件不存在"与"文件在但没进归档（权限）"
	// 在运维那边是两件事，只有容器能分辨。
	Missing []string
	// Note 是载荷两侧的排障文本（tar-rc / tar 与 base64 的 stderr）。不进判定，只进错误信息与日志。
	Note string
	// Cleanup 是删除 Pod 失败的原因（尽力而为的收尾失败）。它**不**影响本次取值的成败，
	// 由调用方写日志：删不掉的表现是控制面上留一个已退出的 Pod，而不是配置取错了。
	Cleanup error
}

// ReadHostArchive 在 req.Node 上跑一次性只读 Pod，把 req.Paths 打包成 tar 拿回来。
func (c *Client) ReadHostArchive(ctx context.Context, req ReadHostPathsRequest) (out HostArchive, err error) {
	if err := req.validate(); err != nil {
		return HostArchive{}, err
	}
	ns := req.namespace()
	name := "nodeferry-read-" + rand.String(5)

	if err := c.createReadPod(ctx, ns, readPodObject(name, req)); err != nil {
		// 创建都没成功就没有 Pod 要删（删不存在的 Pod 也问不出任何信息），所以这里直接返回。
		return HostArchive{}, fmt.Errorf("create the read Pod (%s/%s) on control plane %s failed: %w", ns, name, req.Node, err)
	}
	// 删除尽力而为：失败只记进 Cleanup，绝不改变本次取值的成败（配置已经拿到了）。
	defer func() {
		// 用"脱离取消"的 context：主路径超时/被取消时这条删除仍然必须发得出去，否则 Pod 会留在
		// 目标集群里——而"用完即删"正是这个方案的前提（留下的 Pod 会让后来的人以为有人在跑任务）。
		cleanupCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), readPodCleanupTimeout)
		defer cancel()
		if derr := c.deleteReadPod(cleanupCtx, ns, name); derr != nil {
			out.Cleanup = fmt.Errorf("delete read Pod %s/%s failed (it may still be on the target cluster; delete it by hand with `kubectl delete pod -n %s %s`): %w",
				ns, name, ns, name, derr)
		}
	}()

	pod, err := c.waitReadPodTerminal(ctx, ns, name, req.timeout())
	if err != nil {
		return out, fmt.Errorf("control plane %s: %w", req.Node, err)
	}
	logs, err := c.readPodLogs(ctx, ns, name)
	if err != nil {
		return out, fmt.Errorf("read logs of read Pod (%s/%s, control plane %s) failed: %w", ns, name, req.Node, err)
	}
	parsed, err := parseReadPodLog(logs)
	if err != nil {
		return out, fmt.Errorf("read Pod (%s/%s, control plane %s) %w (Pod reached a terminal state: %s; log start: %q)",
			ns, name, req.Node, err, podTermination(pod), clipForError(string(logs)))
	}
	out.Tar = parsed.Tar
	out.Missing = parsed.Missing
	out.Note = parsed.Note
	return out, nil
}

// readPodObject 构造只读 Pod（纯函数：把"这个 Pod 必须长什么样"单独钉住，便于断言）。
func readPodObject(name string, req ReadHostPathsRequest) *corev1.Pod {
	deadline := int64(readPodActiveDeadline / time.Second)
	// 优雅期 0：这个容器没有任何需要收尾的副作用（只读挂载 + 一个 pod 内的临时文件），
	// 留着默认的 30 秒只会让 "用完即删" 变成 "用完后还挂 30 秒"。
	grace := int64(0)
	no := false
	yes := true
	hostPathType := corev1.HostPathDirectory

	return &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name:      name,
			Namespace: req.namespace(),
			// 标签只用于"这是谁留下的"：真出问题时要能在集群里一眼认出来。
			Labels: map[string]string{
				"app.kubernetes.io/name":    "nodeferry-read",
				"app.kubernetes.io/part-of": "nodeferry",
			},
		},
		Spec: corev1.PodSpec{
			// 钉住节点：要读的是这台控制面的文件。
			NodeName: req.Node,
			// Never：读一次就结束，容器退出即终态；不给"失败后反复重启刷日志"的机会。
			RestartPolicy: corev1.RestartPolicyNever,
			// 明确 false：要读的是文件系统，不需要（也不该）借用节点网络。
			HostNetwork: false,
			// 这个 Pod 不访问 API，不需要凭据：不留 token 就没有"这个 Pod 能拿它干什么"的问题。
			AutomountServiceAccountToken:  &no,
			ActiveDeadlineSeconds:         &deadline,
			TerminationGracePeriodSeconds: &grace,
			Tolerations: []corev1.Toleration{
				// 控制面通常带 `node-role.kubernetes.io/control-plane:NoSchedule`（老集群是 master）。
				// 说清一点：spec.nodeName 是直接绑定、不经过调度器的，所以 NoSchedule 本来拦不住它
				// （静态 Pod 就是这么在带污点的控制面上跑的）。这两条容忍是给"有人改成 NoExecute"
				// 以及"将来改成让调度器挑节点"留的余地——一行的成本，换掉一整类"控制面上永远取不到配置"。
				{Key: "node-role.kubernetes.io/control-plane", Operator: corev1.TolerationOpExists, Effect: corev1.TaintEffectNoSchedule},
				{Key: "node-role.kubernetes.io/master", Operator: corev1.TolerationOpExists, Effect: corev1.TaintEffectNoSchedule},
			},
			Volumes: []corev1.Volume{
				{
					Name: "host",
					VolumeSource: corev1.VolumeSource{
						HostPath: &corev1.HostPathVolumeSource{Path: "/", Type: &hostPathType},
					},
				},
				// 归档的中转地。挂 emptyDir 而不是用镜像的可写层，是为了能开 ReadOnlyRootFilesystem。
				{
					Name:         "tmp",
					VolumeSource: corev1.VolumeSource{EmptyDir: &corev1.EmptyDirVolumeSource{}},
				},
			},
			Containers: []corev1.Container{
				{
					Name:            readPodContainer,
					Image:           req.image(),
					ImagePullPolicy: corev1.PullIfNotPresent,
					// 位置参数：$0 是脚本名（sh -c 的约定），$@ 是要打包的路径。
					Command: []string{"sh", "-c", readPodScript, "nodeferry-read"},
					Args:    append([]string{}, req.Paths...),
					VolumeMounts: []corev1.VolumeMount{
						// 只读挂载：这个 Pod 的存在意义就是"看一眼"，任何写操作都越界了。
						{Name: "host", MountPath: readPodHostMount, ReadOnly: true},
						{Name: "tmp", MountPath: readPodTmpMount},
					},
					SecurityContext: &corev1.SecurityContext{
						ReadOnlyRootFilesystem:   &yes,
						AllowPrivilegeEscalation: &no,
					},
				},
			},
		},
	}
}

// createReadPod 建 Pod。
func (c *Client) createReadPod(ctx context.Context, ns string, pod *corev1.Pod) error {
	if _, err := c.typed.CoreV1().Pods(ns).Create(ctx, pod, metav1.CreateOptions{}); err != nil {
		return err
	}
	return nil
}

// deleteReadPod 删 Pod（幂等：已经不在就算成功）。
func (c *Client) deleteReadPod(ctx context.Context, ns, name string) error {
	grace := int64(0)
	err := c.typed.CoreV1().Pods(ns).Delete(ctx, name, metav1.DeleteOptions{GracePeriodSeconds: &grace})
	if err != nil && !apierrors.IsNotFound(err) {
		return err
	}
	return nil
}

// waitReadPodTerminal 轮询到 Pod 走到终态（Succeeded 或 Failed），返回最后一个观察到的对象。
//
// 为什么 Failed 也算"到了"：tar 对不存在的路径会非 0 退出（这正是"控制面上没有 certs.d"的
// 正常形态），此时容器**已经**把能打的都打到归档里了。到底取到了什么，由归档内容说了算，
// 不由退出码说了算；这里提前返回，才不会把一个正常结果当超时。
func (c *Client) waitReadPodTerminal(ctx context.Context, ns, name string, timeout time.Duration) (*corev1.Pod, error) {
	deadline := time.Now().Add(timeout)
	ticker := time.NewTicker(readPodPollInterval)
	defer ticker.Stop()
	for {
		pod, err := c.typed.CoreV1().Pods(ns).Get(ctx, name, metav1.GetOptions{})
		if err != nil {
			return nil, fmt.Errorf("query status of read Pod %s/%s failed: %w", ns, name, err)
		}
		switch pod.Status.Phase {
		case corev1.PodSucceeded, corev1.PodFailed:
			return pod, nil
		}
		if time.Now().After(deadline) {
			return nil, fmt.Errorf("read Pod %s/%s did not reach a terminal state within %s (current phase %s%s): this control plane may be unable to pull image %s, or the kubelet on the node is unhealthy; first confirm the image and kubelet on that node",
				ns, name, timeout, pod.Status.Phase, podWaitDetail(pod), req0Image(pod))
		}
		select {
		case <-ctx.Done():
			return nil, fmt.Errorf("waiting for read Pod %s/%s was cancelled: %w", ns, name, ctx.Err())
		case <-ticker.C:
		}
	}
}

// readPodLogs 取 Pod 的日志（stdout 与 stderr 合并的那一条流），返回原始字节。
//
// 用的是 restclient 的流式接口 `GetLogs(...).Stream(ctx)`：它把响应体当**字节流**读回来，
// 不做任何解码；载荷自己用 base64 划了边界，所以"合并流里混进诊断"对解析没有影响。
func (c *Client) readPodLogs(ctx context.Context, ns, name string) ([]byte, error) {
	stream, err := c.typed.CoreV1().Pods(ns).GetLogs(name, &corev1.PodLogOptions{
		Container: readPodContainer,
	}).Stream(ctx)
	if err != nil {
		return nil, err
	}
	defer func() { _ = stream.Close() }()
	data, err := io.ReadAll(stream)
	if err != nil {
		return nil, fmt.Errorf("read log stream: %w", err)
	}
	return data, nil
}

// readPodLog 是从 Pod 日志里解出来的事实（纯函数产物，便于单测）。
type readPodLog struct {
	Tar     []byte
	Missing []string
	Note    string
}

// parseReadPodLog 从 Pod 日志里把 base64 载荷解回 tar 字节，并收下容器打印的辅助事实。
//
// 解析规则与 readPodScript 是一对（改一个必须改另一个）：
//
//	载荷 = 第一个 begin 标记与它之后的第一个 end 标记之间的内容（去掉所有空白后 base64 解）；
//	tar-rc / exists / missing 行 = begin 标记之前的部分；tar/base64 的 stderr = end 标记之后的部分。
func parseReadPodLog(logs []byte) (readPodLog, error) {
	text := string(logs)
	begin := strings.Index(text, readPodMarkerBegin)
	if begin < 0 {
		return readPodLog{}, fmt.Errorf("no payload begin marker %s in the log: the container most likely did not reach the packing step (the image lacks sh/tar/base64, or the Pod was killed early)", readPodMarkerBegin)
	}
	head := text[:begin]
	rest := text[begin+len(readPodMarkerBegin):]
	end := strings.Index(rest, readPodMarkerEnd)
	if end < 0 {
		return readPodLog{}, fmt.Errorf("no payload end marker %s in the log: the container was killed while writing the payload (the archive is incomplete and must not be used as a result)", readPodMarkerEnd)
	}
	payload := rest[:end]
	tail := rest[end+len(readPodMarkerEnd):]

	// 去掉换行（busybox base64 默认每 76 字符折行）：折行是传输层的选择，与数据无关。
	raw, err := base64.StdEncoding.DecodeString(strings.Join(strings.Fields(payload), ""))
	if err != nil {
		return readPodLog{}, fmt.Errorf("payload in the log is not valid base64 (%w): the log was truncated or other output got mixed in", err)
	}
	return readPodLog{
		Tar:     raw,
		Missing: missingHostPaths(head),
		Note:    strings.TrimSpace(head + tail),
	}, nil
}

// missingHostPaths 从脚本打印的前缀里挑出 `missing <路径>` 行。
func missingHostPaths(head string) []string {
	var out []string
	for _, line := range strings.Split(head, "\n") {
		if p, ok := strings.CutPrefix(strings.TrimSpace(line), "missing "); ok && p != "" {
			out = append(out, p)
		}
	}
	return out
}

// ParseHostTar 把现取回来的 tar 归档解析成"相对宿主机根目录的路径 → 内容"。
//
// 为什么导出：hub 侧要拿它把归档变成 prep 的下发体，而它与本文件的 readPodScript 是一对
// （脚本怎么打，这里就怎么解），放在同一个包、同一个文件里才不会各改各的。
//
// 只收**普通文件**：目录项没有内容（`certs.d` 自己也会出现在归档里），符号链接一律不收
// （tar 默认不跟随，跟着走就可能把 /host 之外的内容读进来）。
// 同名条目后写的覆盖先写的——这与 tar 解包的语义一致。
func ParseHostTar(data []byte) (map[string][]byte, error) {
	files := map[string][]byte{}
	tr := tar.NewReader(bytes.NewReader(data))
	for {
		hdr, err := tr.Next()
		if errors.Is(err, io.EOF) {
			return files, nil
		}
		if err != nil {
			return nil, fmt.Errorf("tar archive cannot be parsed (%d bytes retrieved, possibly truncated): %w", len(data), err)
		}
		name := normalizeTarName(hdr.Name)
		if name == "" {
			continue
		}
		switch hdr.Typeflag {
		case tar.TypeReg:
		default:
			continue
		}
		content, err := io.ReadAll(tr)
		if err != nil {
			return nil, fmt.Errorf("read tar entry %s failed: %w", name, err)
		}
		files[name] = content
	}
}

// normalizeTarName 归一化 tar 条目名：去掉前导 `./` 与 `/`（`tar -C /host -cf - etc/...` 打出来
// 的就是 `etc/...`，但将来换一种调用方式时不该让整条链路崩掉），目录项结尾的 `/` 也去掉。
func normalizeTarName(name string) string {
	name = strings.TrimPrefix(name, "./")
	name = strings.TrimPrefix(name, "/")
	name = strings.TrimSuffix(name, "/")
	return name
}

// podTermination 把 Pod 的终态写成一行，供错误信息使用。
func podTermination(pod *corev1.Pod) string {
	out := string(pod.Status.Phase)
	if pod.Status.Reason != "" {
		out += "/" + pod.Status.Reason
	}
	return out + podWaitDetail(pod)
}

// podWaitDetail 汇总容器状态里对排障有用的部分（等在什么上 / 退出码多少）。
func podWaitDetail(pod *corev1.Pod) string {
	var notes []string
	for _, cs := range pod.Status.ContainerStatuses {
		switch {
		case cs.State.Waiting != nil:
			note := fmt.Sprintf("container %s is waiting: %s", cs.Name, cs.State.Waiting.Reason)
			if cs.State.Waiting.Message != "" {
				note += "（" + clipForError(cs.State.Waiting.Message) + "）"
			}
			notes = append(notes, note)
		case cs.State.Terminated != nil:
			notes = append(notes, fmt.Sprintf("container %s has exited: code=%d reason=%s",
				cs.Name, cs.State.Terminated.ExitCode, cs.State.Terminated.Reason))
		}
	}
	if len(notes) == 0 {
		return ""
	}
	return "（" + strings.Join(notes, "；") + "）"
}

// req0Image 取 Pod 里容器的镜像名（错误信息里要能看出"在哪一步、用的是什么"）。
func req0Image(pod *corev1.Pod) string {
	if len(pod.Spec.Containers) == 0 {
		return "<no containers>"
	}
	return pod.Spec.Containers[0].Image
}

// clipForError 截断过长文本，避免把一片噪声刷进错误信息。
//
// 截断点会退到字符边界：按字节切会把一个 UTF-8 字符劈成两半，错误信息里冒出 U+FFFD 时
// 读的人会先去怀疑文件名坏了，而真正的原因（Pod 没起来）反而被藏起来了。
func clipForError(s string) string {
	s = strings.TrimSpace(s)
	if len(s) <= readPodLogExcerpt {
		return s
	}
	cut := readPodLogExcerpt
	for cut > 0 && !utf8.RuneStart(s[cut]) {
		cut--
	}
	return s[:cut] + "…"
}
