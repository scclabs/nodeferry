package hub

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"errors"
	"strings"
	"testing"

	certv1 "k8s.io/api/certificates/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/scclabs/nodeferry/internal/cluster"
	"github.com/scclabs/nodeferry/internal/contract"
	"github.com/scclabs/nodeferry/internal/wire"
)

// 这组用例钉住"集群侧陈旧 Node 对象"的三条判据。真机来由见 nodeprune.go 顶部那段注释
// （2026-11-14：源集群墓碑、目标集群同名对象让 kubeadm 拒绝 join、两件事原本都要人跑
// `kubectl delete node`）。

const (
	pruneOwnID   = "9c7477922d914f9bb09125271fef746a" // 本机 machine-id
	pruneOtherID = "0afe0716ad75470dbaa2fa52e7a92ae5" // 另一台机器
)

// fakePruner 是 nodePruneClient 的替身：记下"删了哪些对象"，并可以注入读/删失败。
type fakePruner struct {
	objs    map[string]*corev1.Node
	deleted []string
	readErr error
	delErr  error
	reads   int

	// 源集群侧另两样：CiliumNode 与 CSR。
	cilium        map[string]bool
	csrs          []certv1.CertificateSigningRequest
	deletedCilium []string
	deletedCSRs   []string
	ciliumErr     error
	ciliumDelErr  error
	csrErr        error
	csrDelErr     error
}

func (f *fakePruner) Node(_ context.Context, name string) (*corev1.Node, error) {
	f.reads++
	if f.readErr != nil {
		return nil, f.readErr
	}
	n, ok := f.objs[name]
	if !ok {
		return nil, nil // 真实客户端用 (nil, nil) 表示"没有这个节点"
	}
	return n, nil
}

func (f *fakePruner) CiliumNode(_ context.Context, name string) (cluster.CiliumNodeInfo, error) {
	if f.ciliumErr != nil {
		return cluster.CiliumNodeInfo{}, f.ciliumErr
	}
	_, ok := f.cilium[name]
	return cluster.CiliumNodeInfo{Exists: ok}, nil
}

func (f *fakePruner) DeleteCiliumNode(_ context.Context, name string) error {
	if f.ciliumDelErr != nil {
		return f.ciliumDelErr
	}
	f.deletedCilium = append(f.deletedCilium, name)
	delete(f.cilium, name)
	return nil
}

func (f *fakePruner) CSRs(_ context.Context) ([]certv1.CertificateSigningRequest, error) {
	if f.csrErr != nil {
		return nil, f.csrErr
	}
	return f.csrs, nil
}

func (f *fakePruner) DeleteCSR(_ context.Context, name string) error {
	if f.csrDelErr != nil {
		return f.csrDelErr
	}
	f.deletedCSRs = append(f.deletedCSRs, name)
	return nil
}

func (f *fakePruner) DeleteNode(_ context.Context, name string) error {
	if f.delErr != nil {
		return f.delErr
	}
	f.deleted = append(f.deleted, name)
	delete(f.objs, name)
	return nil
}

// pruneNodeObj 造一个集群侧 Node 对象。
func pruneNodeObj(name, machineID string, ready bool) *corev1.Node {
	status := corev1.ConditionFalse
	if ready {
		status = corev1.ConditionTrue
	}
	return &corev1.Node{
		ObjectMeta: metav1.ObjectMeta{Name: name},
		Status: corev1.NodeStatus{
			NodeInfo:   corev1.NodeSystemInfo{MachineID: machineID},
			Conditions: []corev1.NodeCondition{{Type: corev1.NodeReady, Status: status}},
		},
	}
}

// pruneFixture 造一对 (batch, decision) 供两个 prune 函数直接调用。
func pruneFixture(t *testing.T, actions []contract.Action) (*Server, *batch, *decision, *fakePruner) {
	t.Helper()
	f := newFixture(t)
	fp := &fakePruner{objs: map[string]*corev1.Node{}, cilium: map[string]bool{}}
	f.srv.nodePruner = func(string) (nodePruneClient, error) { return fp, nil }
	b := &batch{spec: BatchSpec{ID: "b-prune", FromCluster: "cluster-a", ToCluster: "cluster-b",
		Actions: actions, Nodes: []batchNode{{Entry: testName, MachineID: pruneOwnID, Name: testName}}},
		creds: newBatchCreds(), breaker: newBreaker()}
	d := &decision{Node: batchNode{Entry: testName, MachineID: pruneOwnID, Name: testName}}
	return f.srv, b, d, fp
}

func TestPruneTargetNodeBeforeJoin(t *testing.T) {
	cases := []struct {
		name       string
		obj        *corev1.Node // nil = 集群里没有这条对象
		wantErr    string       // 非空 = 必须拒绝（并在原因里说清）
		wantDel    bool
		readErr    error
		verifyOnly bool // 节点已是目标集群完整成员（这条路径不许碰任何对象）
	}{
		{name: "自己的旧登记：Ready 也删（本机身份已被 cutover 抹掉）",
			obj: pruneNodeObj(testName, pruneOwnID, true), wantDel: true},
		{name: "自己的旧登记：非 Ready 同样删", obj: pruneNodeObj(testName, pruneOwnID, false), wantDel: true},
		{name: "别人的、还活着的同名对象：必须拒绝且不删",
			obj: pruneNodeObj(testName, pruneOtherID, true), wantErr: "在运行", wantDel: false},
		{name: "别人的、已经不在跑的：不碰（kubeadm 只拦 Ready）",
			obj: pruneNodeObj(testName, pruneOtherID, false), wantDel: false},
		{name: "集群里本来没有这条对象", obj: nil, wantDel: false},
		{name: "判据读不到：只 Warn，不拦这台机器", readErr: errors.New("apiserver 不可达"), wantDel: false},
		{name: "已是目标集群完整成员：一个对象都不许碰",
			obj: pruneNodeObj(testName, pruneOwnID, true), wantDel: false, verifyOnly: true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			srv, b, d, fp := pruneFixture(t, []contract.Action{contract.ActionCutover, contract.ActionJoin})
			fp.readErr = tc.readErr
			if tc.obj != nil {
				fp.objs[testName] = tc.obj
			}
			if tc.verifyOnly {
				d.Locate.Path = contract.PathVerifyOnly
			}
			err := srv.pruneTargetNodeBeforeJoin(context.Background(), b, d)
			switch {
			case tc.wantErr == "" && err != nil:
				t.Fatalf("不该报错：%v", err)
			case tc.wantErr != "" && err == nil:
				t.Fatalf("必须报错（原因里要有 %q）", tc.wantErr)
			case tc.wantErr != "" && !strings.Contains(err.Error(), tc.wantErr):
				t.Fatalf("错误信息应含 %q，实际: %v", tc.wantErr, err)
			}
			if got := len(fp.deleted) > 0; got != tc.wantDel {
				t.Fatalf("删除动作 = %v（%v），期望 %v", got, fp.deleted, tc.wantDel)
			}
			if tc.wantErr != "" && !strings.Contains(err.Error(), pruneOtherID) {
				t.Fatalf("拒绝时要说清是哪个 machineID 占着这个名字: %v", err)
			}
		})
	}
}

// TestPruneTargetNodeRefusesInsteadOfDeletingALiveMachine 单独把"最危险的那条"写死一遍：
// 同名对象活着而且不是这台机器时，绝对不能删——删掉一条活机器的登记会把它的 Pod 全部带走，
// 而正确的处置是人改名/换机（kubeadm 的 already exists 保护的正是这个场景）。
func TestPruneTargetNodeRefusesInsteadOfDeletingALiveMachine(t *testing.T) {
	srv, b, d, fp := pruneFixture(t, []contract.Action{contract.ActionCutover, contract.ActionJoin})
	fp.objs[testName] = pruneNodeObj(testName, pruneOtherID, true)

	err := srv.pruneTargetNodeBeforeJoin(context.Background(), b, d)
	if err == nil {
		t.Fatal("活的同名对象必须拒绝")
	}
	if len(fp.deleted) != 0 {
		t.Fatalf("绝不能删一台活机器的登记: %v", fp.deleted)
	}
	for _, want := range []string{"在运行", "machineID", "改名"} {
		if !strings.Contains(err.Error(), want) {
			t.Fatalf("拒绝原因应含 %q，实际: %v", want, err)
		}
	}
}

// TestPruneTargetNodeReadyOwnObjectThatCannotBeDeletedFails 锁住"该拦就拦"：
// 自己的旧登记仍是 Ready 时删不掉，就要在派发 join 之前失败——否则节点会拿着凭据去撞
// kubeadm 的 already exists（那时错误在集群侧，不在我们这句话里）。
func TestPruneTargetNodeReadyOwnObjectThatCannotBeDeletedFails(t *testing.T) {
	srv, b, d, fp := pruneFixture(t, []contract.Action{contract.ActionCutover, contract.ActionJoin})
	fp.objs[testName] = pruneNodeObj(testName, pruneOwnID, true)
	fp.delErr = errors.New("forbidden")

	err := srv.pruneTargetNodeBeforeJoin(context.Background(), b, d)
	if err == nil {
		t.Fatal("删不掉一条仍为 Ready 的自己的旧登记时必须失败")
	}
	if !strings.Contains(err.Error(), "already exists") {
		t.Fatalf("原因要说清 kubeadm 会怎么拒绝: %v", err)
	}
}

func TestPruneSourceNodeAfterCutover(t *testing.T) {
	cases := []struct {
		name      string
		obj       *corev1.Node
		keep      bool
		readErr   error
		delErr    error
		prunerErr error
		wantDel   bool
	}{
		{name: "自己的墓碑：删", obj: pruneNodeObj(testName, pruneOwnID, false), wantDel: true},
		{name: "自己的、还是 Ready 的（刚停 kubelet 的灰度里）：也删", obj: pruneNodeObj(testName, pruneOwnID, true), wantDel: true},
		{name: "同名但不是这台机器：不碰", obj: pruneNodeObj(testName, pruneOtherID, false), wantDel: false},
		{name: "集群里没有这条对象：什么都不做", obj: nil, wantDel: false},
		{name: "--keep-source-node：留着", obj: pruneNodeObj(testName, pruneOwnID, false), keep: true, wantDel: false},
		{name: "读失败：只 Warn，不 panic 也不改结论", readErr: errors.New("apiserver 不可达"), wantDel: false},
		{name: "删失败：只 Warn（不可逆点已过，向前做完 join 优先）", obj: pruneNodeObj(testName, pruneOwnID, false), delErr: errors.New("forbidden"), wantDel: false},
		{name: "取不到集群客户端：只 Warn", prunerErr: errors.New("kubeconfig 不在"), wantDel: false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			srv, b, d, fp := pruneFixture(t, []contract.Action{contract.ActionCutover, contract.ActionJoin})
			b.spec.KeepSourceNode = tc.keep
			fp.readErr = tc.readErr
			fp.delErr = tc.delErr
			if tc.prunerErr != nil {
				srv.nodePruner = func(string) (nodePruneClient, error) { return nil, tc.prunerErr }
			}
			if tc.obj != nil {
				fp.objs[testName] = tc.obj
			}
			// 这个函数没有返回值：它**不许**把清理失败变成节点失败（见 nodeprune.go 的注释）。
			srv.pruneSourceNodeAfterCutover(context.Background(), b, d.Node)
			if got := len(fp.deleted) > 0; got != tc.wantDel {
				t.Fatalf("删除动作 = %v（%v），期望 %v", got, fp.deleted, tc.wantDel)
			}
		})
	}
}

// TestPruneSourceCleansCiliumNodeAndCSRs 钉住"契约 §2.3 点名的三样都清"：
// Node 对象 + CiliumNode + 这台机器的 CSR（`system:node:<名字>` 用户名下）。
//
// 三样的删除顺序是有意的：**先用 Node 对象证明这个名字在源集群里属于本机**，再去碰另两样。
// 别人的 CiliumNode / CSR 一个都不许动——这条用例同时钉住"只删本机用户名下的 CSR"。
func TestPruneSourceCleansCiliumNodeAndCSRs(t *testing.T) {
	srv, b, d, fp := pruneFixture(t, []contract.Action{contract.ActionCutover, contract.ActionJoin})
	fp.objs[testName] = pruneNodeObj(testName, pruneOwnID, false)
	fp.cilium[testName] = true
	fp.csrs = []certv1.CertificateSigningRequest{
		{ObjectMeta: metav1.ObjectMeta{Name: "csr-mine-1"}, Spec: certv1.CertificateSigningRequestSpec{Username: "system:node:" + testName}},
		{ObjectMeta: metav1.ObjectMeta{Name: "csr-mine-2"}, Spec: certv1.CertificateSigningRequestSpec{Username: "system:node:" + testName}},
		{ObjectMeta: metav1.ObjectMeta{Name: "csr-other"}, Spec: certv1.CertificateSigningRequestSpec{Username: "system:node:someone-else"}},
	}

	srv.pruneSourceNodeAfterCutover(context.Background(), b, d.Node)

	if len(fp.deleted) != 1 {
		t.Fatalf("Node 对象应当被删: %v", fp.deleted)
	}
	if len(fp.deletedCilium) != 1 || fp.deletedCilium[0] != testName {
		t.Fatalf("CiliumNode 应当被删: %v", fp.deletedCilium)
	}
	if len(fp.deletedCSRs) != 2 {
		t.Fatalf("只该删本机的两条 CSR，实际 %v", fp.deletedCSRs)
	}
	for _, name := range fp.deletedCSRs {
		if name == "csr-other" {
			t.Fatal("绝不能删别的机器的 CSR")
		}
	}
}

// TestNodeCSRForNameMatchesTheRequestCN 钉住 CSR 那条判据。
//
// 真机 2026-11-14 实测（kubeadm/kubespray 1.36）：kubelet 自举那几条 CSR 的
// `spec.username` 是 `system:bootstrap:<tokenID>`，身份在**请求体的 Subject CN** 里
// （`system:node:<名字>` / `O=system:nodes`），而且请求体是 **PEM**（不是 DER）。
// 按 username 过滤等于一条都不删——那是静默的 no-op，最坏的一种"做了"。
func TestNodeCSRForNameMatchesTheRequestCN(t *testing.T) {
	minePEM := testCSR(t, "system:node:"+testName, "system:nodes", true)
	mineDER := testCSR(t, "system:node:"+testName, "system:nodes", false)
	otherPEM := testCSR(t, "system:node:exec-99", "system:nodes", true)
	wrongOrg := testCSR(t, "system:node:"+testName, "system:masters", true)

	cases := []struct {
		name string
		csr  certv1.CertificateSigningRequest
		want bool
	}{
		{name: "PEM 请求体 + CN 对得上：是这台机器的", csr: rawCSR("csr-1", "system:bootstrap:aaaa", minePEM), want: true},
		{name: "DER 请求体也一样（两种都出现过）", csr: rawCSR("csr-2", "system:bootstrap:bbbb", mineDER), want: true},
		{name: "别的节点名的 CSR：不许动", csr: rawCSR("csr-3", "system:bootstrap:cccc", otherPEM), want: false},
		{name: "组织不是 system:nodes：不认", csr: rawCSR("csr-4", "system:bootstrap:dddd", wrongOrg), want: false},
		{name: "username 直接就是 system:node:<名字>：认", csr: certv1.CertificateSigningRequest{
			ObjectMeta: metav1.ObjectMeta{Name: "csr-5"},
			Spec:       certv1.CertificateSigningRequestSpec{Username: "system:node:" + testName}}, want: true},
		{name: "请求体解不出来：不动手", csr: rawCSR("csr-6", "system:bootstrap:eeee", []byte("not a csr")), want: false},
		{name: "请求体是空的：不动手", csr: rawCSR("csr-7", "system:bootstrap:ffff", nil), want: false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := nodeCSRForName(tc.csr, testName); got != tc.want {
				t.Fatalf("nodeCSRForName = %v，期望 %v", got, tc.want)
			}
		})
	}
}

func rawCSR(name, username string, req []byte) certv1.CertificateSigningRequest {
	return certv1.CertificateSigningRequest{
		ObjectMeta: metav1.ObjectMeta{Name: name},
		Spec:       certv1.CertificateSigningRequestSpec{Username: username, Request: req},
	}
}

// testCSR 造一份真实的证书请求（PEM 或 DER），与真机上的形状一致。
func testCSR(t *testing.T, cn, org string, asPEM bool) []byte {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatalf("造密钥失败: %v", err)
	}
	der, err := x509.CreateCertificateRequest(rand.Reader, &x509.CertificateRequest{
		Subject: pkix.Name{CommonName: cn, Organization: []string{org}},
	}, key)
	if err != nil {
		t.Fatalf("造 CSR 失败: %v", err)
	}
	if !asPEM {
		return der
	}
	return pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE REQUEST", Bytes: der})
}

// TestPruneSourceExtrasAreBestEffort 钉住"另两样失败也不改变结论"：它们的失败只该留日志。
func TestPruneSourceExtrasAreBestEffort(t *testing.T) {
	srv, b, d, fp := pruneFixture(t, []contract.Action{contract.ActionCutover, contract.ActionJoin})
	fp.objs[testName] = pruneNodeObj(testName, pruneOwnID, false)
	fp.cilium[testName] = true
	fp.ciliumDelErr = errors.New("forbidden")
	fp.csrs = []certv1.CertificateSigningRequest{
		{ObjectMeta: metav1.ObjectMeta{Name: "csr-mine"}, Spec: certv1.CertificateSigningRequestSpec{Username: "system:node:" + testName}},
	}
	fp.csrDelErr = errors.New("forbidden")

	// 关键：这个函数没有返回值，也没有 panic——不可逆点已过，向前做完 join 优先。
	srv.pruneSourceNodeAfterCutover(context.Background(), b, d.Node)
	if len(fp.deleted) != 1 {
		t.Fatalf("Node 对象本身仍该被删: %v", fp.deleted)
	}
	if len(fp.deletedCilium) != 0 || len(fp.deletedCSRs) != 0 {
		t.Fatalf("删失败时不该记账成删掉了: cilium=%v csr=%v", fp.deletedCilium, fp.deletedCSRs)
	}
}

// TestJoinArgsPrunesTargetNodeBeforeDispatch 钉住接缝：join 的参数装配里必须先核对目标集群的
// 同名对象——kubeadm 的拒绝发生在节点上（kubelet-start 相），那时再补救已经晚了。
func TestJoinArgsPrunesTargetNodeBeforeDispatch(t *testing.T) {
	f := newFixture(t)
	fp := &fakePruner{objs: map[string]*corev1.Node{
		testName: pruneNodeObj(testName, pruneOwnID, true), // 自己的旧登记，仍是 Ready
	}, cilium: map[string]bool{}}
	f.srv.nodePruner = func(string) (nodePruneClient, error) { return fp, nil }
	tw := stubTokenWriter(f)

	b := &batch{spec: BatchSpec{ID: "b-join", FromCluster: "cluster-a", ToCluster: "cluster-b",
		Actions: []contract.Action{contract.ActionJoin}, Nodes: []batchNode{{Entry: testName, MachineID: pruneOwnID, Name: testName}}},
		creds: newBatchCreds(), breaker: newBreaker()}
	d := &decision{Node: batchNode{Entry: testName, MachineID: pruneOwnID, Name: testName}}

	if _, err := f.srv.joinArgs(context.Background(), b, d); err != nil {
		t.Fatalf("装配 join 参数失败: %v", err)
	}
	if len(fp.deleted) != 1 || fp.deleted[0] != testName {
		t.Fatalf("装配 join 参数时必须先删掉目标集群里的同名旧登记，实际 %v", fp.deleted)
	}
	tw.mu.Lock()
	created := len(tw.created)
	tw.mu.Unlock()
	if created == 0 {
		t.Fatal("本台不跑 cutover，参数里必须带一份现场签发的凭据")
	}
}

// TestMoveCleansSourceRegistrationOnRealPath 用整条流水线跑一遍：窗口动作成功后，
// **源集群**里的这台机器的登记要被清掉（默认行为），并且这件事不能拖慢也不能拦住 join。
func TestMoveCleansSourceRegistrationOnRealPath(t *testing.T) {
	f := newFixture(t)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	agent := newRecordingAgent()
	f.connectAgent(t, ctx, agent)
	stubTokenWriter(f)
	stubRuntimeFetch(f)
	stubSourceCluster(f)
	stubGatePasses(f)

	// 源集群里这台机器的登记（machineID 与在线会话一致 = testMachineID）；目标集群里没有同名对象。
	src := &fakePruner{objs: map[string]*corev1.Node{testName: pruneNodeObj(testName, testMachineID, true)}, cilium: map[string]bool{}}
	tgt := &fakePruner{objs: map[string]*corev1.Node{}, cilium: map[string]bool{}}
	f.srv.nodePruner = func(cluster string) (nodePruneClient, error) {
		if cluster == "cluster-a" {
			return src, nil
		}
		return tgt, nil
	}

	snap := f.submitAndWait(t, ctx, &wire.SubmitRequest{
		FromCluster: "cluster-a", ToCluster: "cluster-b",
		Nodes:   []string{testName},
		Actions: []wire.Action{wire.Action_FACTS, wire.Action_PREP, wire.Action_CUTOVER, wire.Action_JOIN, wire.Action_VERIFY},
	})
	if snap.GetState() != "succeeded" {
		t.Fatalf("批次应当成功，实际 %q（%+v）", snap.GetState(), snap)
	}
	if len(src.deleted) != 1 || src.deleted[0] != testName {
		t.Fatalf("搬完之后应当把源集群里的旧登记删掉（默认行为），实际 deleted=%v", src.deleted)
	}
	if len(tgt.deleted) != 0 {
		t.Fatalf("目标集群里没有同名对象，不该删任何东西: %v", tgt.deleted)
	}
}

// TestKeepSourceNodeFlagKeepsTheRegistration 同上，但打开退出口：一条对象都不许删。
func TestKeepSourceNodeFlagKeepsTheRegistration(t *testing.T) {
	f := newFixture(t)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	agent := newRecordingAgent()
	f.connectAgent(t, ctx, agent)
	stubTokenWriter(f)
	stubRuntimeFetch(f)
	stubSourceCluster(f)
	stubGatePasses(f)

	src := &fakePruner{objs: map[string]*corev1.Node{testName: pruneNodeObj(testName, testMachineID, true)}, cilium: map[string]bool{}}
	tgt := &fakePruner{objs: map[string]*corev1.Node{}, cilium: map[string]bool{}}
	f.srv.nodePruner = func(cluster string) (nodePruneClient, error) {
		if cluster == "cluster-a" {
			return src, nil
		}
		return tgt, nil
	}

	snap := f.submitAndWait(t, ctx, &wire.SubmitRequest{
		FromCluster: "cluster-a", ToCluster: "cluster-b",
		Nodes:          []string{testName},
		Actions:        []wire.Action{wire.Action_FACTS, wire.Action_PREP, wire.Action_CUTOVER, wire.Action_JOIN, wire.Action_VERIFY},
		KeepSourceNode: true,
	})
	if snap.GetState() != "succeeded" {
		t.Fatalf("批次应当成功，实际 %q（%+v）", snap.GetState(), snap)
	}
	if len(src.deleted) != 0 || len(tgt.deleted) != 0 {
		t.Fatalf("--keep-source-node 时一条对象都不该删，实际 src=%v tgt=%v", src.deleted, tgt.deleted)
	}
}

// TestNodeMachineIDAndReady 把两个小判据本身钉住（它们的取值直接决定删不删对象）。
func TestNodeMachineIDAndReady(t *testing.T) {
	n := pruneNodeObj("exec-01", "abc", true)
	if nodeMachineID(n) != "abc" {
		t.Fatalf("machineID = %q", nodeMachineID(n))
	}
	if !nodeReady(n) {
		t.Fatal("Ready=true 应当判为在跑")
	}
	if nodeReady(pruneNodeObj("exec-01", "abc", false)) {
		t.Fatal("Ready=false 不该判为在跑")
	}
	if nodeReady(nil) || nodeMachineID(nil) != "" {
		t.Fatal("nil 对象要安全：判据读不到就是读不到")
	}
	if pruneOrUnknown("") != "(未知)" {
		t.Fatal("machineID 缺失时要显式说未知，不能打印成空")
	}
}
