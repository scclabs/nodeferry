package cluster

import (
	"archive/tar"
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/rest"
)

// 本文件的测试分两层，对应 pod.go 的两段职责：
//   - 纯函数（tar 解析 / 日志载荷解析 / Pod 模板 / 请求校验）：直接比字节，不需要任何客户端；
//   - Pod 生命周期（创建 / 等待 / 读日志 / 删除）：跑在下面那个假 apiserver 上，
//     断言"失败时 Pod 一定被尝试删除"（这条是"用完即删"的全部保证）。
//
// 为什么不用 client-go 的 fake.NewSimpleClientset（它本该是首选）：
//   - 它经 k8s.io/client-go/testing 把 gopkg.in/evanphx/json-patch.v4 拉进依赖，而 go.sum 里
//     没有这个模块（本仓库不许新增第三方依赖，改 go.mod 又会和执行机上的模块缓存打架）；
//   - 更关键的是它给 GetLogs **固定**返回字符串 "fake logs"，
//     见 k8s.io/client-go@v0.31.1/kubernetes/typed/core/v1/fake/fake_pod_expansion.go，
//     于是"归档真的取回来了"这条主路径根本没法测。
//
// httptest 走的是**真实 HTTP + 真实 typed client**：请求编码、响应解码、日志流、状态码
// 全都过一遍真东西，比假客户端更接近现场。注入点仍然是 Client.typed 这个私有字段
// （它是 kubernetes.Interface），同包测试直接换掉，不需要为测试新增任何导出 API。

// stubAPIServer 是一个只实现本文件用得到的四个端点的假 apiserver：
//
//	POST   /api/v1/namespaces/{ns}/pods
//	GET    /api/v1/namespaces/{ns}/pods/{name}
//	GET    /api/v1/namespaces/{ns}/pods/{name}/log
//	DELETE /api/v1/namespaces/{ns}/pods/{name}
type stubAPIServer struct {
	mu sync.Mutex
	// created 是按顺序收到的 Pod 对象（断言"控制面上到底被建了什么"）。
	created []*corev1.Pod
	// deleted 是被请求删除的 Pod 名。
	deleted []string
	// phase 是 GET 返回的阶段；留空 = 一直没有终态（模拟"Pod 起不来"）。
	phase corev1.PodPhase
	// logBody 是日志接口返回的原始字节。
	logBody []byte
	// logCode 非 0 时日志接口返回这个状态码（模拟"读日志本身失败"）。
	logCode int
	// createCode 非 0 时创建接口返回这个状态码（模拟"Pod 建不起来"）。
	createCode int
}

func (s *stubAPIServer) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	// /api/v1/namespaces/<ns>/pods[/<name>[/log]]
	parts := strings.Split(strings.Trim(r.URL.Path, "/"), "/")
	if len(parts) < 5 || parts[0] != "api" || parts[1] != "v1" || parts[2] != "namespaces" || parts[4] != "pods" {
		http.Error(w, "unexpected path "+r.URL.Path, http.StatusNotFound)
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	ns := parts[3]

	switch {
	case r.Method == http.MethodPost && len(parts) == 5:
		var pod corev1.Pod
		if err := json.NewDecoder(r.Body).Decode(&pod); err != nil {
			http.Error(w, "request body is not a Pod: "+err.Error(), http.StatusBadRequest)
			return
		}
		if s.createCode != 0 {
			http.Error(w, "create Pod rejected", s.createCode)
			return
		}
		pod.Namespace = ns
		s.created = append(s.created, pod.DeepCopy())
		writeJSON(w, http.StatusCreated, &pod)

	case r.Method == http.MethodDelete && len(parts) == 6:
		s.deleted = append(s.deleted, parts[5])
		writeJSON(w, http.StatusOK, podJSON(parts[5], ns, ""))

	case r.Method == http.MethodGet && len(parts) == 6:
		writeJSON(w, http.StatusOK, podJSON(parts[5], ns, s.phase))

	case r.Method == http.MethodGet && len(parts) == 7 && parts[6] == "log":
		if s.logCode != 0 {
			http.Error(w, "reading logs rejected", s.logCode)
			return
		}
		w.Header().Set("Content-Type", "text/plain")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write(s.logBody)

	default:
		http.Error(w, "unexpected request "+r.Method+" "+r.URL.Path, http.StatusNotFound)
	}
}

// podJSON 造一个“像 apiserver 会返回的” Pod 壳：带 TypeMeta 才能被客户端解码成 *corev1.Pod
// （真实 apiserver 的响应总是带 kind/apiVersion，删掉它测试就变成了测一个不存在的场景）。
func podJSON(name, ns string, phase corev1.PodPhase) *corev1.Pod {
	return &corev1.Pod{
		TypeMeta:   metav1.TypeMeta{Kind: "Pod", APIVersion: "v1"},
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: ns},
		Status:     corev1.PodStatus{Phase: phase},
	}
}

func writeJSON(w http.ResponseWriter, code int, obj any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	_ = json.NewEncoder(w).Encode(obj)
}

// newHTTPClusterClient 造一个"指向假 apiserver 的真实 typed client"。
func newHTTPClusterClient(t *testing.T, stub *stubAPIServer) *Client {
	t.Helper()
	srv := httptest.NewServer(stub)
	t.Cleanup(srv.Close)
	typed, err := kubernetes.NewForConfig(&rest.Config{
		Host:    srv.URL,
		Timeout: 5 * time.Second,
		QPS:     50,
		Burst:   100,
	})
	if err != nil {
		t.Fatalf("failed to build typed client: %v", err)
	}
	return &Client{name: "cluster-b", typed: typed}
}

// testTarEntry 是造 tar 用的一条条目。
type testTarEntry struct {
	name    string
	content string
	dir     bool
}

// testTar 手工构造一份 tar。用标准库写而不是拼字节：512 字节头里的校验和手工算一次就得维护一辈子。
func testTar(t *testing.T, entries ...testTarEntry) []byte {
	t.Helper()
	var buf bytes.Buffer
	tw := tar.NewWriter(&buf)
	for _, e := range entries {
		hdr := &tar.Header{Name: e.name, Mode: 0o644, Size: int64(len(e.content))}
		if e.dir {
			hdr.Typeflag = tar.TypeDir
			hdr.Name = strings.TrimSuffix(e.name, "/") + "/"
			hdr.Size = 0
		} else {
			hdr.Typeflag = tar.TypeReg
		}
		if err := tw.WriteHeader(hdr); err != nil {
			t.Fatalf("failed to write tar header %s: %v", e.name, err)
		}
		if !e.dir {
			if _, err := tw.Write([]byte(e.content)); err != nil {
				t.Fatalf("failed to write tar content %s: %v", e.name, err)
			}
		}
	}
	if err := tw.Close(); err != nil {
		t.Fatalf("failed to finish tar: %v", err)
	}
	return buf.Bytes()
}

// testReadPodLogText 按 readPodScript 的形状拼一份 Pod 日志（头 + base64 载荷 + 尾部诊断）。
func testReadPodLogText(t *testing.T, archive []byte, head, tail string) []byte {
	t.Helper()
	encoded := base64.StdEncoding.EncodeToString(archive)
	// busybox 的 base64 默认每 76 字符折行：折行是真实的传输形态，解析必须能扛住。
	var wrapped strings.Builder
	for i := 0; i < len(encoded); i += 76 {
		end := min(i+76, len(encoded))
		wrapped.WriteString(encoded[i:end])
		wrapped.WriteString("\n")
	}
	var out strings.Builder
	out.WriteString("tar-rc=0\n")
	out.WriteString(head)
	out.WriteString(readPodMarkerBegin + "\n")
	out.WriteString(wrapped.String())
	out.WriteString(readPodMarkerEnd + "\n")
	out.WriteString(tail)
	return []byte(out.String())
}

// TestParseHostTar 钉住"归档 → 相对路径 → 内容"的形状，含目录项与垃圾数据。
func TestParseHostTar(t *testing.T) {
	archive := testTar(t,
		testTarEntry{name: "etc/containerd/config.toml", content: "version = 3\n"},
		testTarEntry{name: "etc/containerd/certs.d", dir: true},
		testTarEntry{name: "etc/containerd/certs.d/docker.io/hosts.toml", content: "server = \"https://mirror\"\n"},
		testTarEntry{name: "etc/containerd/certs.d/docker.io/ca.crt", content: "PEM"},
	)
	files, err := ParseHostTar(archive)
	if err != nil {
		t.Fatalf("parsing a valid archive should not error: %v", err)
	}
	if len(files) != 3 {
		t.Fatalf("should keep only 3 regular files (directory entries have no content), got %d: %v", len(files), keysOf(files))
	}
	if got := string(files["etc/containerd/config.toml"]); got != "version = 3\n" {
		t.Fatalf("config.toml content is wrong: %q", got)
	}
	if _, ok := files["etc/containerd/certs.d"]; ok {
		t.Fatal("directory entries must not appear in the result (they are a tar intermediate layer, not host file content)")
	}
	if got := string(files["etc/containerd/certs.d/docker.io/hosts.toml"]); !strings.Contains(got, "mirror") {
		t.Fatalf("hosts.toml content is wrong: %q", got)
	}

	t.Run("empty archive", func(t *testing.T) {
		// tar 的"什么都没有"就是两块 0 字节；这是合法的归档，代表"请求的路径一个都不存在"。
		files, err := ParseHostTar(make([]byte, 1024))
		if err != nil {
			t.Fatalf("an empty archive is valid input: %v", err)
		}
		if len(files) != 0 {
			t.Fatalf("an empty archive should yield no entries: %v", keysOf(files))
		}
	})

	t.Run("garbage data", func(t *testing.T) {
		if _, err := ParseHostTar([]byte("this is not tar")); err == nil {
			t.Fatal("non-tar data must be an error, not treated as an empty archive")
		}
	})

	t.Run("truncated archive", func(t *testing.T) {
		// 只钉"切断在条目中间"：tar 格式里没有长度字段，若刚好切在 512 字节块的边界上，
		// 读起来与"正常结束"无法区分（这是格式本身的性质，不是本实现的宽容）。
		// 跨进程的完整性由日志里的结束标记保证（见 parseReadPodLog）。
		if _, err := ParseHostTar(archive[:512]); err == nil {
			t.Fatal("an archive cut mid-entry must be an error: silently returning partial content is far more dangerous than failing")
		}
	})

	t.Run("leading slash and ./ normalized", func(t *testing.T) {
		archive := testTar(t, testTarEntry{name: "./etc/containerd/config.toml", content: "x"})
		files, err := ParseHostTar(archive)
		if err != nil {
			t.Fatalf("parse failed: %v", err)
		}
		if _, ok := files["etc/containerd/config.toml"]; !ok {
			t.Fatalf("`./etc/...` should normalize to `etc/...`, got %v", keysOf(files))
		}
	})
}

func keysOf(m map[string][]byte) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	return out
}

// TestParseReadPodLog 钉住容器日志协议的两侧：载荷在标记之内，诊断在标记之外。
func TestParseReadPodLog(t *testing.T) {
	archive := testTar(t, testTarEntry{name: "etc/containerd/config.toml", content: "version = 3\n"})

	t.Run("normal payload", func(t *testing.T) {
		logs := testReadPodLogText(t, archive,
			"exists etc/containerd/config.toml\nmissing etc/containerd/certs.d\n",
			"tar: etc/containerd/certs.d: No such file or directory\n")
		got, err := parseReadPodLog(logs)
		if err != nil {
			t.Fatalf("a normal payload should not error: %v", err)
		}
		if !bytes.Equal(got.Tar, archive) {
			t.Fatalf("retrieved archive bytes differ: got %d bytes, want %d bytes", len(got.Tar), len(archive))
		}
		if len(got.Missing) != 1 || got.Missing[0] != "etc/containerd/certs.d" {
			t.Fatalf("missing line was not parsed: %v", got.Missing)
		}
		if !strings.Contains(got.Note, "tar-rc=0") || !strings.Contains(got.Note, "No such file") {
			t.Fatalf("Note should contain diagnostics from both sides, got %q", got.Note)
		}
	})

	t.Run("empty archive", func(t *testing.T) {
		logs := testReadPodLogText(t, nil, "missing etc/containerd/config.toml\nmissing etc/containerd/certs.d\n", "")
		got, err := parseReadPodLog(logs)
		if err != nil {
			t.Fatalf("an empty payload is valid input (both paths absent): %v", err)
		}
		if len(got.Tar) != 0 {
			t.Fatalf("an empty payload should decode to 0 bytes: %d", len(got.Tar))
		}
		if len(got.Missing) != 2 {
			t.Fatalf("both missing lines should be kept: %v", got.Missing)
		}
	})

	t.Run("no begin marker", func(t *testing.T) {
		if _, err := parseReadPodLog([]byte("fake logs")); err == nil ||
			!strings.Contains(err.Error(), "begin marker") {
			t.Fatalf("a missing begin marker must be an error with a clear reason, got: %v", err)
		}
	})

	t.Run("no end marker", func(t *testing.T) {
		logs := []byte(readPodMarkerBegin + "\nZm9v\n")
		if _, err := parseReadPodLog(logs); err == nil || !strings.Contains(err.Error(), "end marker") {
			t.Fatalf("a payload killed mid-write must be an error, got: %v", err)
		}
	})

	t.Run("payload is not valid base64", func(t *testing.T) {
		logs := []byte(readPodMarkerBegin + "\n!!!not base64!!!\n" + readPodMarkerEnd + "\n")
		if _, err := parseReadPodLog(logs); err == nil || !strings.Contains(err.Error(), "base64") {
			t.Fatalf("an invalid payload must be an error, got: %v", err)
		}
	})
}

// TestReadPodObjectPinsControlPlane 钉住这个 Pod 的形态：钉节点、只读挂载、允许落在控制面、有超时。
func TestReadPodObjectPinsControlPlane(t *testing.T) {
	req := ReadHostPathsRequest{Node: "cp-1", Paths: []string{"etc/containerd/config.toml", "etc/containerd/certs.d"}}
	pod := readPodObject("nodeferry-read-abcde", req)

	if pod.Namespace != readPodNamespace {
		t.Fatalf("namespace = %q, want %q", pod.Namespace, readPodNamespace)
	}
	if pod.Spec.NodeName != "cp-1" {
		t.Fatalf("must pin the node (the files to read belong to this control plane), got %q", pod.Spec.NodeName)
	}
	if pod.Spec.RestartPolicy != corev1.RestartPolicyNever {
		t.Fatalf("RestartPolicy must be Never (read once, then finish), got %q", pod.Spec.RestartPolicy)
	}
	if pod.Spec.HostNetwork {
		t.Fatal("HostNetwork must be false: it reads the filesystem and does not need the node network")
	}
	if pod.Spec.AutomountServiceAccountToken == nil || *pod.Spec.AutomountServiceAccountToken {
		t.Fatal("must not mount an SA token: this Pod does not access the API and has no reason to carry cluster credentials")
	}
	if pod.Spec.ActiveDeadlineSeconds == nil || *pod.Spec.ActiveDeadlineSeconds <= 0 {
		t.Fatal("must set ActiveDeadlineSeconds: even if the hub dies midway, it must not leave a Pod that never ends on the control plane")
	}
	if pod.Spec.TerminationGracePeriodSeconds == nil || *pod.Spec.TerminationGracePeriodSeconds != 0 {
		t.Fatal("the grace period must be 0: this container has no side effects needing cleanup")
	}

	var hostVolume *corev1.Volume
	for i := range pod.Spec.Volumes {
		if pod.Spec.Volumes[i].Name == "host" {
			hostVolume = &pod.Spec.Volumes[i]
		}
	}
	if hostVolume == nil || hostVolume.HostPath == nil {
		t.Fatal("missing hostPath volume for the host root")
	}
	if hostVolume.HostPath.Path != "/" {
		t.Fatalf("hostPath must be / (contract §2.2), got %q", hostVolume.HostPath.Path)
	}

	if len(pod.Spec.Containers) != 1 {
		t.Fatalf("should have exactly one container (looked up by name when reading logs), got %d", len(pod.Spec.Containers))
	}
	c := pod.Spec.Containers[0]
	if c.Name != readPodContainer {
		t.Fatalf("container name = %q, want %q", c.Name, readPodContainer)
	}
	if c.Image != readPodImage || c.ImagePullPolicy != corev1.PullIfNotPresent {
		t.Fatalf("wrong image shape: %q / %q (the contract requires the busybox already on the node)", c.Image, c.ImagePullPolicy)
	}
	var hostMount *corev1.VolumeMount
	for i := range c.VolumeMounts {
		if c.VolumeMounts[i].Name == "host" {
			hostMount = &c.VolumeMounts[i]
		}
	}
	if hostMount == nil || !hostMount.ReadOnly {
		t.Fatal("the host root must be a **read-only** mount: this Pod exists only to look")
	}
	if hostMount.MountPath != readPodHostMount {
		t.Fatalf("mount point = %q, want %q", hostMount.MountPath, readPodHostMount)
	}
	if len(c.Command) != 4 || c.Command[0] != "sh" || c.Command[1] != "-c" || c.Command[3] != "nodeferry-read" {
		t.Fatalf("wrong command shape (paths must be passed as positional arguments, no string concatenation in the script): %v", c.Command)
	}
	if strings.Join(c.Args, ",") != strings.Join(req.Paths, ",") {
		t.Fatalf("paths must be passed to the container unchanged as positional arguments: %v", c.Args)
	}
	if c.SecurityContext == nil || c.SecurityContext.ReadOnlyRootFilesystem == nil || !*c.SecurityContext.ReadOnlyRootFilesystem {
		t.Fatal("the container root filesystem should be read-only (the writable staging dir is a separate emptyDir)")
	}

	// 容忍控制面污点：NoSchedule 本身拦不住直接绑定的 Pod，但 NoExecute 与将来改成走调度器时用得着。
	wantTolerations := map[string]bool{
		"node-role.kubernetes.io/control-plane": false,
		"node-role.kubernetes.io/master":        false,
	}
	for _, tol := range pod.Spec.Tolerations {
		if _, ok := wantTolerations[tol.Key]; ok &&
			tol.Operator == corev1.TolerationOpExists && tol.Effect == corev1.TaintEffectNoSchedule {
			wantTolerations[tol.Key] = true
		}
	}
	for key, ok := range wantTolerations {
		if !ok {
			t.Fatalf("missing toleration for %s:NoSchedule", key)
		}
	}
}

// TestReadHostPathsRequestValidate 钉住路径校验：绝对路径与 .. 会让 tar 读到 /host 之外。
func TestReadHostPathsRequestValidate(t *testing.T) {
	ok := ReadHostPathsRequest{Node: "cp-1", Paths: []string{"etc/containerd/config.toml", "etc/containerd/certs.d"}}
	if err := ok.validate(); err != nil {
		t.Fatalf("a normal request should not be rejected: %v", err)
	}
	bad := []ReadHostPathsRequest{
		{Paths: []string{"etc/a"}},
		{Node: "  ", Paths: []string{"etc/a"}},
		{Node: "cp-1"},
		{Node: "cp-1", Paths: []string{""}},
		{Node: "cp-1", Paths: []string{"/etc/containerd/config.toml"}},
		{Node: "cp-1", Paths: []string{"../../etc/shadow"}},
		{Node: "cp-1", Paths: []string{"etc/../.."}},
		{Node: "cp-1", Paths: []string{"-rf"}},
	}
	for _, req := range bad {
		if err := req.validate(); err == nil {
			t.Fatalf("an invalid request must be rejected: %+v", req)
		}
	}
}

// TestReadHostArchiveHappyPath 是这条接缝的主路径：建 Pod → 到终态 → 读日志 → 解出归档 → 删 Pod。
//
// 它同时钉住了两件容易漂移的事：
//   - 容器真的按位置参数收到了要打包的路径（假 apiserver 解出的是**过了一遍 JSON 的** Pod）；
//   - 成功路径也必须删 Pod（契约 §2.2 的"用完即删"）。
func TestReadHostArchiveHappyPath(t *testing.T) {
	archive := testTar(t, testTarEntry{name: "etc/containerd/config.toml", content: "version = 3\n"})
	stub := &stubAPIServer{
		phase: corev1.PodSucceeded,
		logBody: testReadPodLogText(t, archive,
			"exists etc/containerd/config.toml\nmissing etc/containerd/certs.d\n",
			"tar: etc/containerd/certs.d: No such file or directory\n"),
	}
	c := newHTTPClusterClient(t, stub)

	got, err := c.ReadHostArchive(context.Background(), ReadHostPathsRequest{
		Node:  "cp-1",
		Paths: []string{"etc/containerd/config.toml", "etc/containerd/certs.d"},
	})
	if err != nil {
		t.Fatalf("the main path should not error: %v", err)
	}
	if !bytes.Equal(got.Tar, archive) {
		t.Fatalf("archive bytes differ: %d bytes vs %d bytes", len(got.Tar), len(archive))
	}
	if len(got.Missing) != 1 || got.Missing[0] != "etc/containerd/certs.d" {
		t.Fatalf("missing facts should be returned too: %v", got.Missing)
	}

	stub.mu.Lock()
	defer stub.mu.Unlock()
	if len(stub.created) != 1 {
		t.Fatalf("should create exactly one Pod, got %d", len(stub.created))
	}
	created := stub.created[0]
	if created.Spec.NodeName != "cp-1" {
		t.Fatalf("Pod must be pinned to control plane cp-1, got %q", created.Spec.NodeName)
	}
	if got := strings.Join(created.Spec.Containers[0].Args, ","); got != "etc/containerd/config.toml,etc/containerd/certs.d" {
		t.Fatalf("container received the wrong path: %q", got)
	}
	if len(stub.deleted) != 1 || stub.deleted[0] != created.Name {
		t.Fatalf("the success path must also delete the Pod: deleted %v, created Pod is %q", stub.deleted, created.Name)
	}
}

// TestReadHostArchiveWaitTimeoutDeletesPod：Pod 起不来（一直没有终态）→ 报错，且必须尝试删除。
func TestReadHostArchiveWaitTimeoutDeletesPod(t *testing.T) {
	stub := &stubAPIServer{} // phase 留空 = 永远 Pending
	c := newHTTPClusterClient(t, stub)

	_, err := c.ReadHostArchive(context.Background(), ReadHostPathsRequest{
		Node:    "cp-1",
		Paths:   []string{"etc/containerd/config.toml"},
		Timeout: 20 * time.Millisecond,
	})
	if err == nil {
		t.Fatal("a Pod that never reaches a terminal state must be an error")
	}
	if !strings.Contains(err.Error(), "did not reach a terminal state") || !strings.Contains(err.Error(), "cp-1") {
		t.Fatalf("the error must say which control plane and which step is stuck, got: %v", err)
	}
	stub.mu.Lock()
	defer stub.mu.Unlock()
	if len(stub.created) != 1 {
		t.Fatalf("should have created a Pod, got %d", len(stub.created))
	}
	if len(stub.deleted) != 1 || stub.deleted[0] != stub.created[0].Name {
		t.Fatalf("the failure path must also try to delete the Pod (a leftover Pod makes others think a job is running), deleted %v", stub.deleted)
	}
}

// TestReadHostArchiveBrokenPayloadDeletesPod：Pod 到终态了但日志里没有载荷 → 报错，且必须尝试删除。
func TestReadHostArchiveBrokenPayloadDeletesPod(t *testing.T) {
	stub := &stubAPIServer{phase: corev1.PodSucceeded, logBody: []byte("fake logs")}
	c := newHTTPClusterClient(t, stub)

	_, err := c.ReadHostArchive(context.Background(), ReadHostPathsRequest{
		Node:  "cp-1",
		Paths: []string{"etc/containerd/config.toml"},
	})
	if err == nil || !strings.Contains(err.Error(), "begin marker") {
		t.Fatalf("with no payload in the logs, an error must say the payload was not printed, got: %v", err)
	}
	stub.mu.Lock()
	defer stub.mu.Unlock()
	if len(stub.deleted) != 1 {
		t.Fatalf("a corrupt payload must also try to delete the Pod, deleted %v", stub.deleted)
	}
}

// TestReadHostArchiveLogFailureDeletesPod：日志接口本身失败（权限/网络）→ 报错，且必须尝试删除。
func TestReadHostArchiveLogFailureDeletesPod(t *testing.T) {
	stub := &stubAPIServer{phase: corev1.PodSucceeded, logCode: http.StatusInternalServerError}
	c := newHTTPClusterClient(t, stub)

	_, err := c.ReadHostArchive(context.Background(), ReadHostPathsRequest{
		Node:  "cp-1",
		Paths: []string{"etc/containerd/config.toml"},
	})
	if err == nil || !strings.Contains(err.Error(), "read logs of read Pod") {
		t.Fatalf("a failed log read must be an error, got: %v", err)
	}
	stub.mu.Lock()
	defer stub.mu.Unlock()
	if len(stub.deleted) != 1 {
		t.Fatalf("a failed log read must also try to delete the Pod, deleted %v", stub.deleted)
	}
}

// TestReadHostArchiveCreateFailureSkipsDelete：建都建不起来就没有 Pod 要删（删一个不存在的 Pod 没有意义）。
func TestReadHostArchiveCreateFailureSkipsDelete(t *testing.T) {
	stub := &stubAPIServer{createCode: http.StatusForbidden}
	c := newHTTPClusterClient(t, stub)

	_, err := c.ReadHostArchive(context.Background(), ReadHostPathsRequest{
		Node:  "cp-1",
		Paths: []string{"etc/containerd/config.toml"},
	})
	if err == nil || !strings.Contains(err.Error(), "create the read Pod") || !strings.Contains(err.Error(), "cp-1") {
		t.Fatalf("a failed create must be an error that names the control plane, got: %v", err)
	}
	stub.mu.Lock()
	defer stub.mu.Unlock()
	if len(stub.deleted) != 0 {
		t.Fatalf("creation never succeeded, so there should be no delete action: %v", stub.deleted)
	}
}
