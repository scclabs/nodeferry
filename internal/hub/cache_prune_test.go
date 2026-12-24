package hub

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/base64"
	"encoding/pem"
	"fmt"
	"math/big"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/scclabs/nodeferry/internal/cluster"
	"github.com/scclabs/nodeferry/internal/registry"
	"github.com/scclabs/nodeferry/internal/rolecfg"
)

// makeTestCACertPEM 生成一张仅用于测试的自签名 CA 证书 PEM 及其公钥 sha256 指纹。
func makeTestCACertPEM(t *testing.T, cn string) ([]byte, string) {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatalf("generate key: %v", err)
	}
	tmpl := &x509.Certificate{
		SerialNumber:          big.NewInt(1),
		Subject:               pkix.Name{CommonName: cn},
		NotBefore:             time.Now().Add(-time.Hour),
		NotAfter:              time.Now().Add(24 * time.Hour),
		IsCA:                  true,
		BasicConstraintsValid: true,
		KeyUsage:              x509.KeyUsageCertSign | x509.KeyUsageDigitalSignature,
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	if err != nil {
		t.Fatalf("create cert: %v", err)
	}
	certPEM := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})
	fp, err := cluster.FingerprintFromCertPEM(certPEM)
	if err != nil {
		t.Fatalf("fingerprint: %v", err)
	}
	return certPEM, fp
}

// writeTestKubeconfig 写出合法单 context kubeconfig 到 <dir>/<clusterName>.conf。
func writeTestKubeconfig(t *testing.T, dir, clusterName, server string, caPEM []byte) string {
	t.Helper()
	caB64 := base64.StdEncoding.EncodeToString(caPEM)
	content := fmt.Sprintf(`apiVersion: v1
kind: Config
clusters:
- name: %s
  cluster:
    server: %s
    certificate-authority-data: %s
contexts:
- name: %s
  context:
    cluster: %s
    user: admin
current-context: %s
users:
- name: admin
  user:
    token: test-token
`, clusterName, server, caB64, clusterName, clusterName, clusterName)
	path := filepath.Join(dir, clusterName+".conf")
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatalf("write kubeconfig: %v", err)
	}
	return path
}

func TestClusterCacheRecoversAfterMissingOrBrokenKubeconfig(t *testing.T) {
	dir := t.TempDir()
	caPEM, fp := makeTestCACertPEM(t, "test-ca-a")
	cfg := rolecfg.Hub{
		KubeconfigDir: dir,
		Clusters: []registry.Cluster{
			{Name: "cluster-a", ControlPlanes: []string{"192.0.2.1"}, CAFingerprint: fp},
		},
	}
	cache := newClusterCache()

	// 1. 首次调用时文件缺失 -> 报错。
	if _, err := cache.client(cfg, "cluster-a"); err == nil {
		t.Fatal("missing kubeconfig must return error")
	}

	// 2. 写入损坏文件 -> 报错，但绝不永久缓存错误。
	path := filepath.Join(dir, "cluster-a.conf")
	if err := os.WriteFile(path, []byte(":::not-valid-kubeconfig:::"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := cache.client(cfg, "cluster-a"); err == nil {
		t.Fatal("corrupt kubeconfig must return error")
	}

	// 3. 修复为合法 kubeconfig -> 无需重建 clusterCache，下一次调用立即成功。
	writeTestKubeconfig(t, dir, "cluster-a", "https://192.0.2.10:6443", caPEM)
	bump := time.Now().Add(2 * time.Second)
	_ = os.Chtimes(path, bump, bump)

	cli, err := cache.client(cfg, "cluster-a")
	if err != nil {
		t.Fatalf("client should recover after valid kubeconfig is written: %v", err)
	}
	if got := cli.APIServer(); got != "https://192.0.2.10:6443" {
		t.Fatalf("APIServer = %q, want https://192.0.2.10:6443", got)
	}

	// 4. 文件被删后必须清理旧缓存并返回错误，不能继续复用过期客户端。
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	if _, err := cache.client(cfg, "cluster-a"); err == nil {
		t.Fatal("deleted kubeconfig must invalidate cache and return error")
	}
}

func TestClusterCacheReloadsOnKubeconfigChange(t *testing.T) {
	dir := t.TempDir()
	caPEM, fp := makeTestCACertPEM(t, "test-ca-reload")
	cfg := rolecfg.Hub{
		KubeconfigDir: dir,
		Clusters: []registry.Cluster{
			{Name: "cluster-a", ControlPlanes: []string{"192.0.2.1"}, CAFingerprint: fp},
		},
	}
	cache := newClusterCache()

	path := writeTestKubeconfig(t, dir, "cluster-a", "https://192.0.2.11:6443", caPEM)
	cli1, err := cache.client(cfg, "cluster-a")
	if err != nil {
		t.Fatalf("first client: %v", err)
	}
	// 文件未变化时命中缓存，返回同一个客户端实例。
	cli1Again, err := cache.client(cfg, "cluster-a")
	if err != nil {
		t.Fatalf("cached client: %v", err)
	}
	if cli1Again != cli1 {
		t.Fatal("unchanged kubeconfig should return cached *cluster.Client")
	}

	// 更新 kubeconfig 指向新 server 并推进 mtime，验证自动热重载。
	writeTestKubeconfig(t, dir, "cluster-a", "https://192.0.2.22:6443", caPEM)
	bump := time.Now().Add(3 * time.Second)
	if err := os.Chtimes(path, bump, bump); err != nil {
		t.Fatal(err)
	}

	cli2, err := cache.client(cfg, "cluster-a")
	if err != nil {
		t.Fatalf("reloaded client: %v", err)
	}
	if cli2 == cli1 {
		t.Fatal("updated kubeconfig must rebuild a new *cluster.Client")
	}
	if got := cli2.APIServer(); got != "https://192.0.2.22:6443" {
		t.Fatalf("reloaded APIServer = %q, want https://192.0.2.22:6443", got)
	}
}

func TestClusterClientVerifiesCAFingerprint(t *testing.T) {
	dir := t.TempDir()
	caPEMGood, fpGood := makeTestCACertPEM(t, "test-ca-good")
	caPEMWrong, fpWrong := makeTestCACertPEM(t, "test-ca-wrong")

	cfg := rolecfg.Hub{
		KubeconfigDir: dir,
		Clusters: []registry.Cluster{
			// 刻意带大写与 sha256: 前缀，验证归一化后再比对。
			{Name: "cluster-a", ControlPlanes: []string{"192.0.2.1"}, CAFingerprint: "SHA256:" + strings.ToUpper(fpGood)},
		},
	}
	cache := newClusterCache()

	// 写入不匹配 CA 的 kubeconfig -> ClusterClient 与 clusterCache.client 均明确报错拒绝。
	path := writeTestKubeconfig(t, dir, "cluster-a", "https://192.0.2.10:6443", caPEMWrong)
	for _, tc := range []struct {
		name string
		call func() (*cluster.Client, error)
	}{
		{"ClusterClient", func() (*cluster.Client, error) { return ClusterClient(cfg, "cluster-a") }},
		{"clusterCache.client", func() (*cluster.Client, error) { return cache.client(cfg, "cluster-a") }},
	} {
		t.Run("mismatch_"+tc.name, func(t *testing.T) {
			_, err := tc.call()
			if err == nil {
				t.Fatalf("%s accepted kubeconfig with mismatched CA fingerprint", tc.name)
			}
			for _, want := range []string{"does not match registered CA fingerprint", fpWrong, fpGood} {
				if !strings.Contains(err.Error(), want) {
					t.Errorf("%s error %q missing %q", tc.name, err.Error(), want)
				}
			}
		})
	}

	// 替换为匹配 CA 的 kubeconfig -> 两者均通过。
	writeTestKubeconfig(t, dir, "cluster-a", "https://192.0.2.10:6443", caPEMGood)
	bump := time.Now().Add(2 * time.Second)
	_ = os.Chtimes(path, bump, bump)

	if _, err := ClusterClient(cfg, "cluster-a"); err != nil {
		t.Fatalf("ClusterClient rejected matching CA fingerprint: %v", err)
	}
	if _, err := cache.client(cfg, "cluster-a"); err != nil {
		t.Fatalf("clusterCache.client rejected matching CA fingerprint: %v", err)
	}
}

func TestBatchesPrunesOldestFinishedBeyondLimit(t *testing.T) {
	bs := newBatches(time.Now)
	if bs.maxFinished != defaultMaxFinishedBatches {
		t.Fatalf("default maxFinished = %d, want %d", bs.maxFinished, defaultMaxFinishedBatches)
	}
	bs.maxFinished = 3

	for i := 1; i <= 5; i++ {
		id := fmt.Sprintf("b-%d", i)
		b, err := bs.create(BatchSpec{ID: id, Concurrency: 1})
		if err != nil {
			t.Fatalf("create %s: %v", id, err)
		}
		b.finish(bs, "succeeded")
		// 验证 done 通道已关闭且重复 finish 不会 panic。
		select {
		case <-b.done:
		default:
			t.Fatalf("batch %s done channel not closed after finish", id)
		}
		b.finish(bs, "succeeded")
	}

	for _, evicted := range []string{"b-1", "b-2"} {
		if _, ok := bs.get(evicted); ok {
			t.Errorf("old finished batch %s should have been pruned", evicted)
		}
	}
	got := bs.list()
	if len(got) != 3 {
		t.Fatalf("remaining batches = %d, want 3", len(got))
	}
	wantIDs := []string{"b-3", "b-4", "b-5"}
	for i, want := range wantIDs {
		if got[i].spec.ID != want {
			t.Errorf("list[%d].ID = %q, want %q", i, got[i].spec.ID, want)
		}
	}
}

func TestBatchesPruneSkipsRunningAndSubscribedBatches(t *testing.T) {
	bs := newBatches(time.Now)
	bs.maxFinished = 2

	// 1. 创建一个持续 running 的老批次 -> 永不淘汰。
	bRunning, err := bs.create(BatchSpec{ID: "b-running", Concurrency: 1})
	if err != nil {
		t.Fatal(err)
	}
	defer bRunning.finish(bs, "succeeded")

	// 2. 创建一个带活跃 Watch 订阅者的老终态批次 -> 订阅期间不淘汰。
	bSub, err := bs.create(BatchSpec{ID: "b-sub", Concurrency: 1})
	if err != nil {
		t.Fatal(err)
	}
	_, cancelSub := bs.subscribe("b-sub")
	bSub.finish(bs, "succeeded")

	// 3. 再创建并结束 2 个普通批次并都加上订阅，使已结束批次数暂时超过上限（3 > 2）。
	b2, err := bs.create(BatchSpec{ID: "b-2", Concurrency: 1})
	if err != nil {
		t.Fatal(err)
	}
	_, cancel2 := bs.subscribe("b-2")
	defer cancel2()
	b2.finish(bs, "succeeded")

	b3, err := bs.create(BatchSpec{ID: "b-3", Concurrency: 1})
	if err != nil {
		t.Fatal(err)
	}
	_, cancel3 := bs.subscribe("b-3")
	defer cancel3()
	b3.finish(bs, "succeeded")

	// 此时 b-running（运行中）与 b-sub/b-2/b-3（均有活跃订阅者）均必须保留。
	for _, id := range []string{"b-running", "b-sub", "b-2", "b-3"} {
		if _, ok := bs.get(id); !ok {
			t.Fatalf("batch %s must not be pruned while running or subscribed", id)
		}
	}

	// 4. 取消 b-sub 的订阅：退订回调触发淘汰，最老的已结束且无订阅批次 b-sub 应被回收，
	// 而 b-running、b-2、b-3 保留。
	cancelSub()
	if _, ok := bs.get("b-sub"); ok {
		t.Fatal("b-sub should be pruned once its Watch subscriber unsubscribes")
	}
	for _, id := range []string{"b-running", "b-2", "b-3"} {
		if _, ok := bs.get(id); !ok {
			t.Fatalf("batch %s should remain after pruning b-sub", id)
		}
	}
}
