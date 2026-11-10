package setup

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"fmt"
	"log/slog"
	"math/big"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/scclabs/nodeferry/internal/cluster"
	"github.com/scclabs/nodeferry/internal/config"
	"github.com/scclabs/nodeferry/internal/registry"
)

// TestResolveDerivesEverything：一次输入推齐四样——集群名、指纹、完整控制面列表、apiServer。
func TestResolveDerivesEverything(t *testing.T) {
	api := newFakeAPI(t, []corev1.Node{
		node("cp-1", "192.0.2.31", true),
		node("cp-2", "192.0.2.32", true),
		node("cp-3", "192.0.2.33", true),
		node("gpu-1", "192.0.2.54", false),
	})
	path := writeKubeconfig(t, "a.conf", "cluster-a", api)

	resolved, err := Resolve(context.Background(), Options{Timeout: 5 * time.Second}, []string{path})
	if err != nil {
		t.Fatalf("Resolve: %v", err)
	}
	if len(resolved) != 1 {
		t.Fatalf("应得到 1 套集群，实际 %d", len(resolved))
	}
	got := resolved[0].Cluster
	if got.Name != "cluster-a" {
		t.Fatalf("集群名应取自 kubeconfig，得到 %q", got.Name)
	}
	if strings.Join(got.ControlPlanes, ",") != "192.0.2.31,192.0.2.32,192.0.2.33" {
		t.Fatalf("控制面 = %v，期望 3 台控制面（工作节点不该进来）", got.ControlPlanes)
	}
	if got.CAFingerprint != fingerprintOf(t, api.caPEM) {
		t.Fatalf("指纹应来自 kubeconfig 的 CA，得到 %q", got.CAFingerprint)
	}
	// apiServer 不写进生成文件：运行期会默认成控制面列表的第一个
	if got.APIServer != "" {
		t.Fatalf("apiServer 不该由生成器决定，得到 %q", got.APIServer)
	}
}

// TestNameFallsBackToPath：两套 kubespray 集群的 cluster 名都是 cluster.local，
// 直接用它们等于没有名字——这时必须从文件路径推出可读的名字（inventories/<名>/artifacts/admin.conf）。
func TestNameFallsBackToPath(t *testing.T) {
	apiA := newFakeAPI(t, []corev1.Node{node("a-cp-1", "192.0.2.31", true)})
	apiB := newFakeAPI(t, []corev1.Node{node("b-cp-1", "192.0.2.41", true)})
	// 两套集群的 kubeconfig 都叫 admin.conf、cluster 名都叫 cluster.local
	dirA := filepath.Join(t.TempDir(), "inventories", "maas", "artifacts")
	dirB := filepath.Join(t.TempDir(), "inventories", "mlops", "artifacts")
	for _, d := range []string{dirA, dirB} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	pathA, pathB := filepath.Join(dirA, "admin.conf"), filepath.Join(dirB, "admin.conf")
	writeKubeconfigAt(t, pathA, "cluster.local", apiA)
	writeKubeconfigAt(t, pathB, "cluster.local", apiB)

	resolved, err := Resolve(context.Background(), Options{Timeout: 5 * time.Second}, []string{pathA, pathB})
	if err != nil {
		t.Fatalf("Resolve: %v", err)
	}
	names := []string{resolved[0].Cluster.Name, resolved[1].Cluster.Name}
	if strings.Join(names, ",") != "maas,mlops" {
		t.Fatalf("应从路径推出 maas/mlops，实际 %v", names)
	}
}

// TestNameFallsBackWhenClusterNameUnusable：kubeconfig 里的 cluster 名"没有名字"时（name 缺失、
// 空串、纯空白——clientcmd 一律解析成键为 "" 的 cluster，而且不报任何错）必须像通用名一样
// 回退到文件路径。真机形态：/root/.nodeferry/sd1-maas.yaml 里的 cluster 没有名字，config init
// 报 "clusters[0] (): name 不能为空"——而工具本来就能从文件名推出 sd1-maas。
func TestNameFallsBackWhenClusterNameUnusable(t *testing.T) {
	cases := []struct {
		why     string
		cluster string
		path    string
		want    string
	}{
		{"空串（name: \"\"）", "", "/root/.nodeferry/sd1-maas.yaml", "sd1-maas"},
		{"单空格", " ", "/inv/mlops/artifacts/admin.conf", "mlops"},
		{"纯制表符", "\t", "/inv/mlops/artifacts/admin.conf", "mlops"},
		{"含空格（运行期校验本来也会拒绝）", "bad name", "/x/sd1-dev1.yaml", "sd1-dev1"},
	}
	for _, tc := range cases {
		t.Run(tc.why, func(t *testing.T) {
			// 每条用例一个取名器：名字都会被登记，共用一个会算成"重复"。
			p := newNamePicker(slog.New(slog.DiscardHandler))
			got, how := p.take(tc.cluster, tc.path)
			if got != tc.want || how != "文件路径" {
				t.Fatalf("take(%q, %q) = (%q, %q)，期望 (%q, 文件路径)", tc.cluster, tc.path, got, how, tc.want)
			}
		})
	}
}

// TestResolveEmptyClusterNameFallsBackToPath：端到端跑一遍——一个 cluster 没有名字的 kubeconfig
// 不该生成失败，而应推出可读的名字（sd1-maas.yaml → sd1-maas），并且抬头写清名字从哪来。
func TestResolveEmptyClusterNameFallsBackToPath(t *testing.T) {
	api := newFakeAPI(t, []corev1.Node{node("cp-1", "192.0.2.31", true)})
	path := filepath.Join(t.TempDir(), "sd1-maas.yaml")
	writeKubeconfigAt(t, path, "", api)

	resolved, err := Resolve(context.Background(), Options{Timeout: 5 * time.Second}, []string{path})
	if err != nil {
		t.Fatalf("cluster 没有名字时应回退到路径推导，而不是走到校验才报错: %v", err)
	}
	got := resolved[0]
	if got.Cluster.Name != "sd1-maas" {
		t.Fatalf("应从文件名推出 sd1-maas，得到 %q", got.Cluster.Name)
	}
	// 抬头是排查时的第一现场：既要写清"从路径推的"，也不能留一个空的"（cluster ）"。
	if !strings.Contains(got.From, "用文件路径") || !strings.Contains(got.From, "没有名字") {
		t.Fatalf("身份来源应写明名字是从路径推的、且原名缺失，得到 %q", got.From)
	}
	if strings.Join(got.Cluster.ControlPlanes, ",") != "192.0.2.31" {
		t.Fatalf("控制面 = %v", got.Cluster.ControlPlanes)
	}
}

// TestResolveMergedKubeconfig：合并过的 kubeconfig（一个文件多套集群）也能用，
// 且每套集群连的是它自己的 server（不能全用 current-context）。
func TestResolveMergedKubeconfig(t *testing.T) {
	apiA := newFakeAPI(t, []corev1.Node{node("a-cp-1", "192.0.2.31", true)})
	apiB := newFakeAPI(t, []corev1.Node{node("b-cp-1", "192.0.2.41", true)})
	path := filepath.Join(t.TempDir(), "config")
	merged := fmt.Sprintf(`apiVersion: v1
kind: Config
clusters:
  - name: maas
    cluster: {server: %s, certificate-authority-data: %s}
  - name: mlops
    cluster: {server: %s, certificate-authority-data: %s}
users:
  - name: admin
    user: {token: t}
contexts:
  - name: maas
    context: {cluster: maas, user: admin}
  - name: mlops
    context: {cluster: mlops, user: admin}
current-context: maas
`, apiA.server.URL, b64(apiA.caPEM), apiB.server.URL, b64(apiB.caPEM))
	if err := os.WriteFile(path, []byte(merged), 0o600); err != nil {
		t.Fatal(err)
	}

	resolved, err := Resolve(context.Background(), Options{Timeout: 5 * time.Second}, []string{path})
	if err != nil {
		t.Fatalf("Resolve: %v", err)
	}
	if len(resolved) != 2 {
		t.Fatalf("一个文件里的两套集群都应登记，实际 %d", len(resolved))
	}
	// 排序按 cluster 名：maas 在前
	if resolved[0].Cluster.Name != "maas" || strings.Join(resolved[0].Cluster.ControlPlanes, ",") != "192.0.2.31" {
		t.Fatalf("maas 推导错误: %#v", resolved[0].Cluster)
	}
	if resolved[1].Cluster.Name != "mlops" || strings.Join(resolved[1].Cluster.ControlPlanes, ",") != "192.0.2.41" {
		t.Fatalf("mlops 推导错误（每套集群必须用各自的 server）: %#v", resolved[1].Cluster)
	}
}

// TestResolveRejectsSharedCA：两套集群共用 CA 时必须在生成阶段就拦住
// （运行期判定"这台节点属于谁"会失去意义）。
func TestResolveRejectsSharedCA(t *testing.T) {
	api := newFakeAPI(t, []corev1.Node{node("cp-1", "192.0.2.31", true)})
	pathA := writeKubeconfig(t, "a.conf", "cluster-a", api)
	pathB := writeKubeconfig(t, "b.conf", "cluster-b", api)

	_, err := Resolve(context.Background(), Options{Timeout: 5 * time.Second}, []string{pathA, pathB})
	if err == nil || !strings.Contains(err.Error(), "不能共用 CA") {
		t.Fatalf("共用 CA 应被拦下，实际 %v", err)
	}
	// 校验错误按配置下标点名，得同时把下标对回文件——否则还得自己去数 clusters[0] 是哪个文件。
	if !strings.Contains(err.Error(), "集群身份来源") || !strings.Contains(err.Error(), pathA) {
		t.Fatalf("校验错误应把 clusters[i] 对回来源文件，实际 %v", err)
	}
}

func TestResolveNeedsAtLeastOneKubeconfig(t *testing.T) {
	if _, err := Resolve(context.Background(), Options{}, nil); err == nil {
		t.Fatal("没有输入应当报错")
	}
}

func TestFromPath(t *testing.T) {
	cases := []struct{ path, want string }{
		{"/Users/x/.kube/a.conf", "a"},
		{"/inv/maas/artifacts/admin.conf", "maas"},
		{"/tmp/cluster-b.kubeconfig", "cluster-b"},
		{"/etc/kubernetes/cluster-a.conf", "cluster-a"},
		{"/etc/kubernetes/admin.conf", "admin"}, // 每一级都是通用名 → 退回文件名
	}
	for _, tc := range cases {
		if got := fromPath(tc.path); got != tc.want {
			t.Errorf("fromPath(%q) = %q，期望 %q", tc.path, got, tc.want)
		}
	}
}

// TestRenderRoundTripsThroughConfig：生成的文件必须能被运行期原样读回——
// 这是"生成器与加载器同源"的回归测试（字段名、apiServer 缺省、严格解析一起验）。
func TestRenderRoundTripsThroughConfig(t *testing.T) {
	fp1, fp2 := strings.Repeat("ab", 32), strings.Repeat("cd", 32)
	resolved := []Resolved{
		{Cluster: newCluster("cluster-a", []string{"192.0.2.31", "192.0.2.32"}, fp1), From: "a.conf：用 cluster 名"},
		{Cluster: newCluster("cluster-b", []string{"192.0.2.21"}, fp2), From: "b.conf：用 cluster 名"},
	}
	path := filepath.Join(t.TempDir(), "nodeferry.yaml")
	if err := os.WriteFile(path, []byte(Render(resolved)), 0o644); err != nil {
		t.Fatal(err)
	}
	cfg, err := config.Load(config.Options{Path: path, Env: func(string) string { return "" }})
	if err != nil {
		t.Fatalf("生成的文件应当能被加载: %v", err)
	}
	reg, err := cfg.Registry()
	if err != nil {
		t.Fatal(err)
	}
	a, err := reg.Get("cluster-a")
	if err != nil {
		t.Fatal(err)
	}
	if a.CAFingerprint != fp1 || len(a.ControlPlanes) != 2 {
		t.Fatalf("读回的集群不对: %#v", a)
	}
	if a.APIServer != "192.0.2.31" {
		t.Fatalf("apiServer 缺省应为 controlPlanes[0]，得到 %q", a.APIServer)
	}
}

// ---- 测试辅助 ----

type fakeAPI struct {
	server *httptest.Server
	caPEM  []byte
}

func newFakeAPI(t *testing.T, nodes []corev1.Node) *fakeAPI {
	t.Helper()
	list := corev1.NodeList{TypeMeta: metav1.TypeMeta{Kind: "NodeList", APIVersion: "v1"}, Items: nodes}
	data, err := json.Marshal(list)
	if err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !strings.HasPrefix(r.URL.Path, "/api/v1/nodes") {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write(data)
	}))
	// 必须用**每台服务器各自**的自签证书：httptest 默认共享同一张测试证书，
	// 那会让两套"不同集群"算出同一个 CA 指纹（正是 registry 要拦下的情形）。
	certPEM, tlsCert := selfSignedCert(t)
	srv.TLS = &tls.Config{Certificates: []tls.Certificate{tlsCert}}
	srv.StartTLS()
	t.Cleanup(srv.Close)
	return &fakeAPI{server: srv, caPEM: certPEM}
}

func selfSignedCert(t *testing.T) ([]byte, tls.Certificate) {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	tmpl := &x509.Certificate{
		SerialNumber:          big.NewInt(time.Now().UnixNano()),
		Subject:               pkix.Name{CommonName: "127.0.0.1"},
		NotBefore:             time.Now().Add(-time.Hour),
		NotAfter:              time.Now().Add(24 * time.Hour),
		IsCA:                  true,
		KeyUsage:              x509.KeyUsageCertSign | x509.KeyUsageDigitalSignature,
		ExtKeyUsage:           []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
		BasicConstraintsValid: true,
		IPAddresses:           []net.IP{net.ParseIP("127.0.0.1")},
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	certPEM := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})
	return certPEM, tls.Certificate{Certificate: [][]byte{der}, PrivateKey: key}
}

func node(name, ip string, controlPlane bool) corev1.Node {
	labels := map[string]string{"kubernetes.io/hostname": name}
	if controlPlane {
		labels["node-role.kubernetes.io/control-plane"] = ""
	}
	return corev1.Node{
		ObjectMeta: metav1.ObjectMeta{Name: name, Labels: labels},
		Status: corev1.NodeStatus{Addresses: []corev1.NodeAddress{
			{Type: corev1.NodeInternalIP, Address: ip},
			{Type: corev1.NodeHostName, Address: name},
		}},
	}
}

func writeKubeconfig(t *testing.T, fileName, clusterName string, api *fakeAPI) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), fileName)
	writeKubeconfigAt(t, path, clusterName, api)
	return path
}

func writeKubeconfigAt(t *testing.T, path, clusterName string, api *fakeAPI) {
	t.Helper()
	if err := os.WriteFile(path, kubeconfigBytes(clusterName, api.server.URL, api.caPEM), 0o600); err != nil {
		t.Fatal(err)
	}
}

func kubeconfigBytes(clusterName, server string, caPEM []byte) []byte {
	return []byte(fmt.Sprintf(`apiVersion: v1
kind: Config
clusters:
  - name: %s
    cluster:
      server: %s
      certificate-authority-data: %s
users:
  - name: admin
    user:
      token: test-token
contexts:
  - name: %s-ctx
    context:
      cluster: %s
      user: admin
current-context: %s-ctx
`, clusterName, server, b64(caPEM), clusterName, clusterName, clusterName))
}

func b64(b []byte) string { return base64.StdEncoding.EncodeToString(b) }

func newCluster(name string, planes []string, fp string) registry.Cluster {
	return registry.Cluster{Name: name, ControlPlanes: planes, CAFingerprint: fp}
}

// fingerprintOf 用一张真自签 CA 验算指纹（与 kubeconfig 里的 CA 无关，只用来对照 httptest 证书）。
func fingerprintOf(t *testing.T, certPEM []byte) string {
	t.Helper()
	fp, err := cluster.FingerprintFromCertPEM(certPEM)
	if err != nil {
		t.Fatal(err)
	}
	return fp
}
