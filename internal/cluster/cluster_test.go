package cluster

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"encoding/pem"
	"fmt"
	"io"
	"math/big"
	"net/http"
	"net/http/httptest"
	"net/url"
	"regexp"
	"strings"
	"sync"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/dynamic"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/rest"
)

// 判据来自真机形态：池 /13、每节点掩码 24（下面的取值是文档地址，只要求形态一致）。
func TestPoolContainsRealWorldValues(t *testing.T) {
	const pool = "10.244.0.0/13"
	for _, cidr := range []string{
		"10.244.0.0/24", "10.244.11.0/24", "10.244.4.0/24", "10.247.255.0/24", // 池内取值（最后一个是池的上边界 /24）
	} {
		if err := PoolContains(pool, 24, cidr); err != nil {
			t.Errorf("%s should belong to %s: %v", cidr, pool, err)
		}
	}
	cases := map[string]string{
		"10.255.8.0/24":  "not in the pool (outside it, e.g. on the Service CIDR side)",
		"172.32.0.0/24":  "above the pool upper bound",
		"10.244.11.0/16": "mask is not 24 (larger than the in-pool block)",
		"10.244.11.0/28": "mask is not 24 (too small)",
	}
	for cidr, why := range cases {
		if err := PoolContains(pool, 24, cidr); err == nil {
			t.Errorf("%s should be rejected: %s", cidr, why)
		}
	}
	if err := PoolContains("not-a-cidr", 24, "10.244.0.0/24"); err == nil {
		t.Error("an invalid pool CIDR should be an error")
	}
	if err := PoolContains(pool, 24, ""); err == nil {
		t.Error("an empty node CIDR must be an error (no value = failure)")
	}
}

// TestPoolContainsCrossClusterResidue 覆盖"带着另一套集群的旧块加入"这一真实故障：
// 两套集群池相同，因此必须靠掩码与池边界判定，而不是靠"和 Node.spec.podCIDR 相等"。
// TestPoolContainsRequiresMaskSize 锁定"取不到掩码 = 失败"。
//
// 早期实现用 `maskSize > 0 && ...` 的条件，掩码缺失（=0）时静默跳过掩码比较，
// 而 design.md 把"掩码一致"列为验收判据之一——静默降级就是假绿灯。
func TestPoolContainsRequiresMaskSize(t *testing.T) {
	for _, mask := range []int{0, -1} {
		if err := PoolContains("10.244.0.0/13", mask, "10.244.11.0/24"); err == nil {
			t.Errorf("maskSize=%d must be an error (the mask check must not be silently skipped)", mask)
		}
	}
}

func TestPoolContainsCrossClusterResidue(t *testing.T) {
	err := PoolContains("10.244.0.0/13", 24, "10.255.5.0/24")
	if err == nil || !strings.Contains(err.Error(), "is not inside cluster pool") {
		t.Fatalf("a cross-pool leftover must be rejected, got: %v", err)
	}
}

func TestApplyRateLimits(t *testing.T) {
	// 限速的三条判据：配了就照配的来；没配用兜底；配反了（Burst < QPS）对齐而不是报错。
	// 为什么值得钉住：这一段的后果是"看起来卡住"或"把 apiserver 顶满"，
	// 两者都不会在日志里显眼，只会在批次跑得慢的时候变成一个说不清的现象。
	cases := []struct {
		name               string
		qps, burst         int
		wantQPS, wantBurst int
	}{
		{name: "use configured values", qps: 80, burst: 160, wantQPS: 80, wantBurst: 160},
		{name: "fall back when unset", qps: 0, burst: 0, wantQPS: defaultQPS, wantBurst: defaultBurst},
		{name: "QPS only", qps: 7, burst: 0, wantQPS: 7, wantBurst: defaultBurst},
		// 只配 Burst 且小于默认 QPS：先取默认 QPS，再被"Burst 不得小于 QPS"对齐上去。
		{name: "Burst only", qps: 0, burst: 12, wantQPS: defaultQPS, wantBurst: defaultQPS},
		{name: "swapped, aligned to QPS", qps: 30, burst: 5, wantQPS: 30, wantBurst: 30},
		{name: "negative treated as unset", qps: -1, burst: -5, wantQPS: defaultQPS, wantBurst: defaultBurst},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			rc := &rest.Config{}
			applyRateLimits(rc, tc.qps, tc.burst)
			if int(rc.QPS) != tc.wantQPS || rc.Burst != tc.wantBurst {
				t.Fatalf("QPS/Burst = %v/%d, want %d/%d", rc.QPS, rc.Burst, tc.wantQPS, tc.wantBurst)
			}
		})
	}
}

// kubeconfigFor 造一份最小 kubeconfig：contexts 决定"有几个 context、分别叫什么"。
func kubeconfigFor(contexts ...string) []byte {
	var b strings.Builder
	b.WriteString("apiVersion: v1\nkind: Config\nclusters:\n- name: cluster.local\n  cluster:\n    server: https://192.0.2.21:6443\nusers:\n- name: kubernetes-admin\n  user: {}\ncontexts:\n")
	for _, c := range contexts {
		b.WriteString("- name: " + c + "\n  context:\n    cluster: cluster.local\n    user: kubernetes-admin\n")
	}
	b.WriteString("current-context: " + contexts[0] + "\n")
	return []byte(b.String())
}

// TestRestConfigFallsBackToSingleContext 钉住真机上暴露的矛盾（2026-11-15）：
// 集群短名是从**文件路径**推导的（kubeadm 的 `cluster.local` 是通用名，不能用），
// 而 context 名（`kubernetes-admin@cluster.local`）与文件路径毫无关系。要求两者相等，
// 等于让最普通的 kubeconfig 永远构造不出客户端。
func TestRestConfigFallsBackToSingleContext(t *testing.T) {
	rc, err := restConfig(Options{
		Name:       "maas",
		Kubeconfig: kubeconfigFor("kubernetes-admin@cluster.local"),
		Context:    "maas",
	})
	if err != nil {
		t.Fatalf("with only one context it should fall back to it: %v", err)
	}
	if rc.Host != "https://192.0.2.21:6443" {
		t.Errorf("after fallback it should get this cluster's server, got %q", rc.Host)
	}
}

// TestRestConfigPrefersNamedContext 钉住主判据没被动过：名字对得上就用它（回退只是兜底）。
func TestRestConfigPrefersNamedContext(t *testing.T) {
	rc, err := restConfig(Options{
		Name:       "maas",
		Kubeconfig: kubeconfigFor("kubernetes-admin@cluster.local", "maas"),
		Context:    "maas",
	})
	if err != nil {
		t.Fatalf("failed to select context by name: %v", err)
	}
	if rc.Host != "https://192.0.2.21:6443" {
		t.Errorf("the selected context should be this cluster's server, got %q", rc.Host)
	}
}

// TestRestConfigRejectsAmbiguousMultiContext 钉住"有歧义时必须报错"：
// 多个 context 且没有同名的那一个，就得让人来指定，不能让程序去猜 current-context。
func TestRestConfigRejectsAmbiguousMultiContext(t *testing.T) {
	_, err := restConfig(Options{
		Name:       "maas",
		Kubeconfig: kubeconfigFor("admin@cluster-a", "admin@cluster-b"),
		Context:    "maas",
	})
	if err == nil {
		t.Fatal("with two contexts and none named maas, an error must be returned (a wrong guess sends the action to another cluster)")
	}
	for _, want := range []string{"maas", "admin@cluster-a", "admin@cluster-b", "rename-context"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("the error must say how to fix it (missing %q): %v", want, err)
		}
	}
}

// apiStub 是通用假 apiserver：任何路径都回同一个状态码与响应体，并记录每个请求。
// pod_test.go 的 stubAPIServer 只认 pods 路径；节点、CSR、CiliumNode、版本等端点用它。
type apiStub struct {
	mu   sync.Mutex
	code int
	body string
	reqs []seenReq
}

type seenReq struct {
	method, path string
	query        url.Values
	body         []byte
}

func (s *apiStub) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	body, _ := io.ReadAll(r.Body)
	s.mu.Lock()
	s.reqs = append(s.reqs, seenReq{r.Method, r.URL.Path, r.URL.Query(), body})
	s.mu.Unlock()
	if s.code >= 300 {
		http.Error(w, "stub failure", s.code)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(s.code)
	_, _ = io.WriteString(w, s.body)
}

// only 断言恰好收到一次请求，并返回它。
func (s *apiStub) only(t *testing.T) seenReq {
	t.Helper()
	s.mu.Lock()
	defer s.mu.Unlock()
	if len(s.reqs) != 1 {
		t.Fatalf("want exactly 1 request, got %d", len(s.reqs))
	}
	return s.reqs[0]
}

// newAPIStub 造一个指向 httptest 假 apiserver 的 Client（typed 与 dynamic 共用同一份 rest 配置）。
func newAPIStub(t *testing.T, code int, body string) (*Client, *apiStub) {
	t.Helper()
	stub := &apiStub{code: code, body: body}
	srv := httptest.NewServer(stub)
	t.Cleanup(srv.Close)
	rc := &rest.Config{Host: srv.URL, Timeout: 5 * time.Second, QPS: 50, Burst: 100}
	typed, err := kubernetes.NewForConfig(rc)
	if err != nil {
		t.Fatalf("build typed client: %v", err)
	}
	dyn, err := dynamic.NewForConfig(rc)
	if err != nil {
		t.Fatalf("build dynamic client: %v", err)
	}
	return &Client{name: "cluster-b", restConfig: rc, typed: typed, dynamic: dyn}, stub
}

func mustJSON(t *testing.T, v any) string {
	t.Helper()
	b, err := json.Marshal(v)
	if err != nil {
		t.Fatalf("marshal fixture: %v", err)
	}
	return string(b)
}

// TestDeleteIsIdempotent 锁住删除类判据：404 = 已经不在 = 成功；其它错误上抛；
// 请求必须是 DELETE 到正确路径（拼错路径会删到别的对象）。
func TestDeleteIsIdempotent(t *testing.T) {
	ctx := context.Background()
	cases := []struct {
		name, path string
		del        func(*Client) error
	}{
		{"node", "/api/v1/nodes/node-a", func(c *Client) error { return c.DeleteNode(ctx, "node-a") }},
		{"CiliumNode", "/apis/cilium.io/v2/ciliumnodes/node-a", func(c *Client) error { return c.DeleteCiliumNode(ctx, "node-a") }},
		{"CSR", "/apis/certificates.k8s.io/v1/certificatesigningrequests/csr-a", func(c *Client) error { return c.DeleteCSR(ctx, "csr-a") }},
	}
	for _, tc := range cases {
		for _, code := range []int{200, 202, 404, 403, 500} {
			t.Run(fmt.Sprintf("%s/%d", tc.name, code), func(t *testing.T) {
				c, stub := newAPIStub(t, code, "")
				err := tc.del(c)
				if req := stub.only(t); req.method != http.MethodDelete || req.path != tc.path {
					t.Fatalf("request = %s %s, want DELETE %s", req.method, req.path, tc.path)
				}
				if wantErr := code >= 400 && code != http.StatusNotFound; (err != nil) != wantErr {
					t.Fatalf("status %d: err = %v, want error = %v", code, err, wantErr)
				}
			})
		}
	}
}

// TestNodeMissingIsNilNotError 锁住 Node 的缺失语义：不存在 = (nil, nil)（冷却年龄读它）；
// 200 时解析名字、创建时间与 InternalIP；其它错误上抛。
func TestNodeMissingIsNilNotError(t *testing.T) {
	ctx := context.Background()
	created := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
	node := corev1.Node{
		TypeMeta:   metav1.TypeMeta{Kind: "Node", APIVersion: "v1"},
		ObjectMeta: metav1.ObjectMeta{Name: "node-a", CreationTimestamp: metav1.NewTime(created)},
		Status:     corev1.NodeStatus{Addresses: []corev1.NodeAddress{{Type: corev1.NodeInternalIP, Address: "192.0.2.10"}}},
	}
	c, stub := newAPIStub(t, 200, mustJSON(t, node))
	got, err := c.Node(ctx, "node-a")
	if req := stub.only(t); req.method != http.MethodGet || req.path != "/api/v1/nodes/node-a" {
		t.Fatalf("request = %s %s", req.method, req.path)
	}
	if err != nil || got == nil || !got.CreationTimestamp.Time.Equal(created) || NodeInternalIP(*got) != "192.0.2.10" {
		t.Fatalf("Node = %+v, %v; want the parsed node", got, err)
	}
	c404, _ := newAPIStub(t, 404, "")
	if got, err := c404.Node(ctx, "node-a"); got != nil || err != nil {
		t.Fatalf("Node on 404 = %v, %v; want nil, nil", got, err)
	}
	c500, _ := newAPIStub(t, 500, "")
	if _, err := c500.Node(ctx, "node-a"); err == nil {
		t.Fatal("Node on 500 must be an error")
	}
}

// TestCiliumNodeExistsSemantics 锁住 Exists 判定：200 = 存在且带地址块；404 = 不存在且无错误。
func TestCiliumNodeExistsSemantics(t *testing.T) {
	ctx := context.Background()
	body := `{"apiVersion":"cilium.io/v2","kind":"CiliumNode","metadata":{"name":"node-a","creationTimestamp":"2026-01-02T03:04:05Z"},"spec":{"ipam":{"podCIDRs":["10.244.11.0/24"]}}}`
	c, stub := newAPIStub(t, 200, body)
	info, err := c.CiliumNode(ctx, "node-a")
	if req := stub.only(t); req.method != http.MethodGet || req.path != "/apis/cilium.io/v2/ciliumnodes/node-a" {
		t.Fatalf("request = %s %s", req.method, req.path)
	}
	if err != nil || !info.Exists || len(info.IPAMPodCIDRs) != 1 || info.IPAMPodCIDRs[0] != "10.244.11.0/24" ||
		!info.CreationTime.Equal(time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)) {
		t.Fatalf("CiliumNode = %+v, %v", info, err)
	}
	c404, _ := newAPIStub(t, 404, "")
	if info, err := c404.CiliumNode(ctx, "node-a"); err != nil || info.Exists {
		t.Fatalf("CiliumNode on 404 = %+v, %v; want Exists=false, nil", info, err)
	}
}

// TestCiliumPoolRequiresMaskAndCIDR 锁住 IPAM 池判据：齐全时解析；掩码或 CIDR 缺失必须报错
// （不得把 0 传下去静默跳过掩码比较）。
func TestCiliumPoolRequiresMaskAndCIDR(t *testing.T) {
	ctx := context.Background()
	cm := func(data map[string]string) string {
		return mustJSON(t, corev1.ConfigMap{
			TypeMeta:   metav1.TypeMeta{Kind: "ConfigMap", APIVersion: "v1"},
			ObjectMeta: metav1.ObjectMeta{Name: "cilium-config", Namespace: "kube-system"},
			Data:       data,
		})
	}
	full := map[string]string{"ipam": "cluster-pool", "cluster-pool-ipv4-cidr": "10.244.0.0/13", "cluster-pool-ipv4-mask-size": "24"}
	c, stub := newAPIStub(t, 200, cm(full))
	got, err := c.CiliumPool(ctx)
	if req := stub.only(t); req.method != http.MethodGet || req.path != "/api/v1/namespaces/kube-system/configmaps/cilium-config" {
		t.Fatalf("request = %s %s", req.method, req.path)
	}
	if err != nil || got != (CiliumPool{IPAM: "cluster-pool", CIDR: "10.244.0.0/13", MaskSize: 24}) {
		t.Fatalf("CiliumPool = %+v, %v", got, err)
	}
	for name, data := range map[string]map[string]string{
		"mask missing":    {"cluster-pool-ipv4-cidr": "10.244.0.0/13"},
		"mask zero":       {"cluster-pool-ipv4-cidr": "10.244.0.0/13", "cluster-pool-ipv4-mask-size": "0"},
		"mask not number": {"cluster-pool-ipv4-cidr": "10.244.0.0/13", "cluster-pool-ipv4-mask-size": "abc"},
		"CIDR empty":      {"cluster-pool-ipv4-mask-size": "24"},
	} {
		c, _ := newAPIStub(t, 200, cm(data))
		if got, err := c.CiliumPool(ctx); err == nil {
			t.Errorf("%s: CiliumPool = %+v, want an error", name, got)
		}
	}
}

// TestServerVersionFailsClosed 锁住版本门禁输入：合法 gitVersion 原样返回；
// 畸形、空、服务端错误一律报错（门禁不能拿空值当通过）。
func TestServerVersionFailsClosed(t *testing.T) {
	c, stub := newAPIStub(t, 200, `{"major":"1","minor":"36","gitVersion":"v1.36.4"}`)
	if got, err := c.ServerVersion(); err != nil || got != "v1.36.4" {
		t.Fatalf("ServerVersion = %q, %v; want v1.36.4", got, err)
	}
	if req := stub.only(t); req.method != http.MethodGet || req.path != "/version" {
		t.Fatalf("request = %s %s", req.method, req.path)
	}
	for name, tc := range map[string]struct {
		code int
		body string
	}{"malformed": {200, "not json"}, "empty": {200, ""}, "server error": {500, ""}} {
		c, _ := newAPIStub(t, tc.code, tc.body)
		if got, err := c.ServerVersion(); err == nil {
			t.Errorf("%s: ServerVersion = %q, want an error", name, got)
		}
	}
}

// TestPodsOnNodeSelectsByNodeName 锁住业务负载查询：必须带 fieldSelector=spec.nodeName=<node>，
// 拼错会得到“无负载”而被放行；返回的 Pod 原样映射；服务端错误上抛。
func TestPodsOnNodeSelectsByNodeName(t *testing.T) {
	ctx := context.Background()
	list := corev1.PodList{
		TypeMeta: metav1.TypeMeta{Kind: "PodList", APIVersion: "v1"},
		Items: []corev1.Pod{
			{ObjectMeta: metav1.ObjectMeta{Name: "web-1", Namespace: "default"}},
			{ObjectMeta: metav1.ObjectMeta{Name: "cni-x", Namespace: "kube-system"}},
		},
	}
	c, stub := newAPIStub(t, 200, mustJSON(t, list))
	got, err := c.PodsOnNode(ctx, "node-a")
	req := stub.only(t)
	if req.method != http.MethodGet || req.path != "/api/v1/pods" {
		t.Fatalf("request = %s %s, want GET /api/v1/pods (all namespaces)", req.method, req.path)
	}
	if fs := req.query["fieldSelector"]; len(fs) != 1 || fs[0] != "spec.nodeName=node-a" {
		t.Fatalf("fieldSelector = %q, want exactly [spec.nodeName=node-a]", fs)
	}
	if err != nil || len(got) != 2 || got[0].Name != "web-1" || got[0].Namespace != "default" || got[1].Name != "cni-x" || got[1].Namespace != "kube-system" {
		t.Fatalf("PodsOnNode = %+v, %v", got, err)
	}
	c500, _ := newAPIStub(t, 500, "")
	if _, err := c500.PodsOnNode(ctx, "node-a"); err == nil {
		t.Fatal("PodsOnNode on 500 must be an error (the workload gate must not read it as 'no pods')")
	}
}

var bootstrapTokenRE = regexp.MustCompile(`^[a-z0-9]{6}\.[a-z0-9]{16}$`)

// TestCreateBootstrapTokenWritesSecret 锁住窗口凭据写进 API 的形态（kubelet 的 bootstrap 认证器按名字与类型找它）：
// kube-system/bootstrap-token-<id>、类型、token 字段、用途开关、组、过期 = 现在 + 2h（±2 分钟）、token 形态；只报字段名，不回显 token 值。
func TestCreateBootstrapTokenWritesSecret(t *testing.T) {
	c, stub := newAPIStub(t, http.StatusCreated, `{"apiVersion":"v1","kind":"Secret","metadata":{"name":"stub"}}`)
	before := time.Now()
	tok, err := c.CreateBootstrapToken(context.Background(), 2*time.Hour, "batch-1")
	after := time.Now()
	if err != nil {
		t.Fatalf("CreateBootstrapToken: %v", err)
	}
	req := stub.only(t)
	if req.method != http.MethodPost || req.path != "/api/v1/namespaces/kube-system/secrets" {
		t.Fatalf("request = %s %s, want POST /api/v1/namespaces/kube-system/secrets", req.method, req.path)
	}
	var sec corev1.Secret
	if err := json.Unmarshal(req.body, &sec); err != nil {
		t.Fatalf("request body is not a Secret: %v", err)
	}
	if sec.Name != "bootstrap-token-"+tok.ID || sec.Namespace != "kube-system" || sec.Type != "bootstrap.kubernetes.io/token" {
		t.Fatalf("Secret name/namespace/type = %s/%s/%s; want kube-system/bootstrap-token-<id>/bootstrap.kubernetes.io/token", sec.Namespace, sec.Name, sec.Type)
	}
	d := sec.StringData
	for k, want := range map[string]string{
		"token-id":                       tok.ID,
		"token-secret":                   tok.Secret,
		"description":                    "batch-1",
		"usage-bootstrap-authentication": "true",
		"usage-bootstrap-signing":        "true",
		"auth-extra-groups":              "system:bootstrappers:kubeadm:default-node-token",
	} {
		if d[k] != want {
			t.Errorf("stringData[%s] does not match the kubeadm contract", k)
		}
	}
	exp, err := time.Parse(time.RFC3339, d["expiration"])
	if err != nil || exp.Before(before.Add(2*time.Hour-2*time.Minute)) || exp.After(after.Add(2*time.Hour+2*time.Minute)) {
		t.Fatalf("expiration = %q, %v; want now + 2h (±2m)", d["expiration"], err)
	}
	if !bootstrapTokenRE.MatchString(tok.Token()) {
		t.Fatal("token is not in the kubeadm form [a-z0-9]{6}.[a-z0-9]{16}")
	}
}

// TestDeleteBootstrapTokenIsIdempotent 锁住窗口关闭后的清理：删的是 kube-system/bootstrap-token-<id>；
// 404 = 已清干净 = 成功；其它错误上抛。
func TestDeleteBootstrapTokenIsIdempotent(t *testing.T) {
	const path = "/api/v1/namespaces/kube-system/secrets/bootstrap-token-abc123"
	for _, code := range []int{200, 404, 403, 500} {
		c, stub := newAPIStub(t, code, "")
		err := c.DeleteBootstrapToken(context.Background(), "abc123")
		if req := stub.only(t); req.method != http.MethodDelete || req.path != path {
			t.Fatalf("request = %s %s, want DELETE %s", req.method, req.path, path)
		}
		if wantErr := code >= 400 && code != http.StatusNotFound; (err != nil) != wantErr {
			t.Fatalf("status %d: err = %v, want error = %v", code, err, wantErr)
		}
	}
}

// TestServerVersionRequiresGitVersion：合法 JSON 但缺 gitVersion（或为空白）时不得返回空串当成功，
// 否则版本门禁会把"目标版本不可用"当作通过。
func TestServerVersionRequiresGitVersion(t *testing.T) {
	for _, body := range []string{`{}`, `{"major":"1"}`, `{"gitVersion":""}`, `{"gitVersion":"  "}`} {
		c, _ := newAPIStub(t, 200, body)
		if got, err := c.ServerVersion(); err == nil {
			t.Errorf("ServerVersion on body %s = %q, nil; want an error (the version gate must not pass an empty value)", body, got)
		}
	}
}

// selfSignedCAPEM 在内存里生成一张自签 CA 证书（ECDSA P-256）。不落盘、不提交，只供口径断言。
// 返回证书 PEM，以及按口径算出的期望指纹：公钥 SPKI（MarshalPKIXPublicKey）的 sha256。
func selfSignedCAPEM(t *testing.T) (certPEM []byte, wantFP string) {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatalf("generate key: %v", err)
	}
	tmpl := &x509.Certificate{
		SerialNumber:          big.NewInt(1),
		Subject:               pkix.Name{CommonName: "nodeferry-test-ca"},
		NotBefore:             time.Now().Add(-time.Hour),
		NotAfter:              time.Now().Add(time.Hour),
		IsCA:                  true,
		BasicConstraintsValid: true,
		KeyUsage:              x509.KeyUsageCertSign,
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	if err != nil {
		t.Fatalf("create certificate: %v", err)
	}
	spki, err := x509.MarshalPKIXPublicKey(&key.PublicKey)
	if err != nil {
		t.Fatalf("marshal public key: %v", err)
	}
	sum := sha256.Sum256(spki)
	return pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}), hex.EncodeToString(sum[:])
}

var lowerHex64RE = regexp.MustCompile(`^[0-9a-f]{64}$`)

// TestFingerprintIsSPKISHA256 锁住 CA 指纹口径：64 位小写十六进制，等于公钥 SPKI 的 sha256，
// 且不是整张证书 DER 的 sha256（两者不同，口径写错会被这里抓到）。
func TestFingerprintIsSPKISHA256(t *testing.T) {
	certPEM, wantFP := selfSignedCAPEM(t)
	got, err := FingerprintFromCertPEM(certPEM)
	if err != nil {
		t.Fatalf("FingerprintFromCertPEM: %v", err)
	}
	if !lowerHex64RE.MatchString(got) {
		t.Fatalf("fingerprint %q is not 64 lowercase hex characters", got)
	}
	if got != wantFP {
		t.Fatalf("fingerprint = %s, want SPKI sha256 %s", got, wantFP)
	}
	block, _ := pem.Decode(certPEM)
	wholeCert := sha256.Sum256(block.Bytes)
	if got == hex.EncodeToString(wholeCert[:]) {
		t.Fatal("fingerprint must be over the public key, not over the whole certificate")
	}
}

// TestFingerprintFromCertPEMRejectsBadInput：非 PEM、PEM 块里不是证书 DER，都必须报错（不得返回空指纹）。
func TestFingerprintFromCertPEMRejectsBadInput(t *testing.T) {
	badDER := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: []byte("garbage")})
	for name, in := range map[string][]byte{
		"not PEM":        []byte("not a pem"),
		"empty":          nil,
		"bad DER in PEM": badDER,
	} {
		if got, err := FingerprintFromCertPEM(in); err == nil {
			t.Errorf("%s: FingerprintFromCertPEM = %q, nil; want an error", name, got)
		}
	}
}

// TestFingerprintFromRESTConfigBranches 锁住 rc 的 CA 来源分支：
// 没有 CA（既无 CAData 也无 CAFile）报错；CAFile 不存在报错；CAData 有效时与 PEM 口径一致并保留 CAData。
func TestFingerprintFromRESTConfigBranches(t *testing.T) {
	if _, err := FingerprintFromRESTConfig(&rest.Config{}); err == nil || !strings.Contains(err.Error(), "no CA") {
		t.Fatalf("no CA at all must be an error naming the missing CA, got %v", err)
	}
	missing := &rest.Config{TLSClientConfig: rest.TLSClientConfig{CAFile: "/nonexistent/nodeferry-test-ca.pem"}}
	if _, err := FingerprintFromRESTConfig(missing); err == nil || !strings.Contains(err.Error(), "read CA file") {
		t.Fatalf("missing CAFile must be a read error, got %v", err)
	}
	certPEM, wantFP := selfSignedCAPEM(t)
	rc := &rest.Config{TLSClientConfig: rest.TLSClientConfig{CAData: certPEM}}
	got, err := FingerprintFromRESTConfig(rc)
	if err != nil || got != wantFP {
		t.Fatalf("FingerprintFromRESTConfig(CAData) = %q, %v; want %s", got, err, wantFP)
	}
	if string(rc.CAData) != string(certPEM) {
		t.Fatal("CAData must be kept on the config (CACertPEM reads it)")
	}
	bad := &rest.Config{TLSClientConfig: rest.TLSClientConfig{CAData: []byte("not a pem")}}
	if _, err := FingerprintFromRESTConfig(bad); err == nil {
		t.Fatal("invalid CAData must be an error, not an empty fingerprint")
	}
}

// kubeconfigWithCA 造一份带内存 CA（certificate-authority-data）的最小 kubeconfig，
// 让 New 能走完"指纹 + 限速"的构造路径；不发任何网络请求。
func kubeconfigWithCA(caPEM []byte) []byte {
	return []byte("apiVersion: v1\nkind: Config\nclusters:\n- name: cluster.local\n  cluster:\n    server: https://192.0.2.21:6443\n    certificate-authority-data: " +
		base64.StdEncoding.EncodeToString(caPEM) + "\nusers:\n- name: kubernetes-admin\n  user: {}\ncontexts:\n- name: kubernetes-admin@cluster.local\n  context:\n    cluster: cluster.local\n    user: kubernetes-admin\ncurrent-context: kubernetes-admin@cluster.local\n")
}

// TestNewWritesRateLimitsAndFingerprint 锁住 New 写入 rest 配置的限速（配了用配的值，没配用生产兜底常量）
// 以及客户端持有的指纹与 CA 材料；没有 CA 的 kubeconfig 必须让 New 失败（不得构造出无指纹的客户端）。
func TestNewWritesRateLimitsAndFingerprint(t *testing.T) {
	certPEM, wantFP := selfSignedCAPEM(t)
	cases := []struct {
		name               string
		qps, burst         int
		wantQPS, wantBurst int
	}{
		{name: "configured", qps: 80, burst: 160, wantQPS: 80, wantBurst: 160},
		{name: "unset uses production defaults", qps: 0, burst: 0, wantQPS: defaultQPS, wantBurst: defaultBurst},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			c, err := New(Options{Name: "cluster-b", Kubeconfig: kubeconfigWithCA(certPEM), QPS: tc.qps, Burst: tc.burst})
			if err != nil {
				t.Fatalf("New: %v", err)
			}
			if c.restConfig.QPS != float32(tc.wantQPS) || c.restConfig.Burst != tc.wantBurst {
				t.Fatalf("rest QPS/Burst = %v/%d, want %d/%d", c.restConfig.QPS, c.restConfig.Burst, tc.wantQPS, tc.wantBurst)
			}
			if c.CAFingerprint() != wantFP {
				t.Fatalf("CAFingerprint = %s, want %s", c.CAFingerprint(), wantFP)
			}
			if string(c.CACertPEM()) != string(certPEM) {
				t.Fatal("CACertPEM must return the kubeconfig CA certificate")
			}
			if c.APIServer() != "https://192.0.2.21:6443" || c.Name() != "cluster-b" {
				t.Fatalf("APIServer/Name = %q/%q", c.APIServer(), c.Name())
			}
		})
	}
	if _, err := New(Options{Name: "cluster-b", Kubeconfig: kubeconfigFor("kubernetes-admin@cluster.local")}); err == nil {
		t.Fatal("a kubeconfig without CA must make New fail (no fingerprint, no client)")
	}
}

func TestIsControlPlaneNode(t *testing.T) {
	cases := []struct {
		name   string
		labels map[string]string
		want   bool
	}{
		{
			name:   "control-plane label",
			labels: map[string]string{"node-role.kubernetes.io/control-plane": ""},
			want:   true,
		},
		{
			name:   "legacy master label",
			labels: map[string]string{"node-role.kubernetes.io/master": ""},
			want:   true,
		},
		{
			name:   "both control-plane and master labels",
			labels: map[string]string{"node-role.kubernetes.io/control-plane": "", "node-role.kubernetes.io/master": ""},
			want:   true,
		},
		{
			name:   "worker label only",
			labels: map[string]string{"node-role.kubernetes.io/worker": "", "kubernetes.io/hostname": "worker-01"},
			want:   false,
		},
		{
			name:   "empty labels map",
			labels: map[string]string{},
			want:   false,
		},
		{
			name:   "nil labels",
			labels: nil,
			want:   false,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			n := corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: "node-1", Labels: tc.labels}}
			if got := IsControlPlaneNode(n); got != tc.want {
				t.Errorf("IsControlPlaneNode(%v) = %v, want %v", tc.labels, got, tc.want)
			}
		})
	}
}
