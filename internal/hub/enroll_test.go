package hub

import (
	"context"
	"crypto/x509"
	"strings"
	"testing"
	"time"

	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/scclabs/nodeferry/internal/identity"
	"github.com/scclabs/nodeferry/internal/wire"
)

// TestVerifyErrorsDoNotEchoCredential 证明入网校验的拒绝文案不回显原件里的 token 值：
// 错误会经 status 返回给对端，因此原件的 ID 与 Secret 都不能出现在里面。
func TestVerifyErrorsDoNotEchoCredential(t *testing.T) {
	f := newFixture(t)
	if _, _, err := f.srv.IssueEnrollmentToken(testMachineID, false); err != nil {
		t.Fatalf("failed to issue enrollment credential: %v", err)
	}
	orig, err := identity.ParseToken(mustTokenFile(t, f.tokensDir, testMachineID).Token)
	if err != nil {
		t.Fatalf("stored credential should parse: %v", err)
	}
	other, err := identity.NewToken()
	if err != nil {
		t.Fatalf("NewToken failed: %v", err)
	}

	cases := map[string]string{
		"wrong token":     other.String(),
		"malformed token": orig.ID + "." + orig.Secret[:20],
	}
	for name, in := range cases {
		err := f.srv.tokens.Verify(testMachineID, in)
		if err == nil {
			t.Fatalf("%s: verify should be rejected", name)
		}
		msg := err.Error()
		for _, secret := range []string{orig.ID, orig.Secret} {
			if strings.Contains(msg, secret) {
				t.Errorf("%s: error echoes credential value %q: %s", name, secret, msg)
			}
		}
	}
}

// TestRenewIssuesACertificateForTheSameMachine 钉住续期正路（契约 §2.3）：新 CSR（新钥匙）→ 新证书，
// 身份仍是这台机器，公钥是新 CSR 的，有效期 = 签发时刻 + ClientCertValidity。
func TestRenewIssuesACertificateForTheSameMachine(t *testing.T) {
	f := newFixture(t)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	kp, oldPEM := f.enrolled(t, ctx)
	oldLeaf, err := identity.ParseCertPEM(oldPEM)
	if err != nil {
		t.Fatalf("enrolled certificate should parse: %v", err)
	}
	conn, err := f.dialWithCert(ctx, oldPEM, kp)
	if err != nil {
		t.Fatalf("dial with enrolled cert failed: %v", err)
	}
	defer conn.Close()

	next := f.newKeyPair(t, testMachineID)
	before := time.Now()
	resp, err := wire.NewNodeAgentClient(conn).Renew(ctx, &wire.RenewRequest{MachineId: testMachineID, CsrPem: next.csrPEM})
	after := time.Now()
	if err != nil {
		t.Fatalf("Renew failed: %v", err)
	}
	leaf, err := identity.ParseCertPEM(resp.GetClientCertPem())
	if err != nil {
		t.Fatalf("renewed certificate should parse: %v", err)
	}
	if got, err := identity.MachineIDFromCert(leaf); err != nil || got != testMachineID {
		t.Fatalf("renewed certificate identity = %q (%v), want %s", got, err, testMachineID)
	}
	gotKey, err1 := x509.MarshalPKIXPublicKey(leaf.PublicKey)
	wantKey, err2 := x509.MarshalPKIXPublicKey(next.pubKey)
	if err1 != nil || err2 != nil || string(gotKey) != string(wantKey) {
		t.Fatal("renewed certificate must carry the new CSR's public key")
	}
	// x509 精确到秒，所以下界按秒截断；窗口由 hub 的 time.Now() 两侧夹出，不依赖 CA 的时钟注入。
	lo, hi := before.Add(ClientCertValidity).Truncate(time.Second), after.Add(ClientCertValidity)
	if leaf.NotAfter.Before(lo) || leaf.NotAfter.After(hi) || leaf.NotAfter.Before(oldLeaf.NotAfter) {
		t.Fatalf("renewed NotAfter = %s, want within [%s, %s] and not before the old %s", leaf.NotAfter, lo, hi, oldLeaf.NotAfter)
	}
	if resp.GetCertNotAfterUnix() != leaf.NotAfter.Unix() {
		t.Fatalf("receipt NotAfter = %d, certificate says %d", resp.GetCertNotAfterUnix(), leaf.NotAfter.Unix())
	}
}

// TestRenewRefusesWhatItCannotAttribute 钉住续期的身份判据：身份取证书；请求体与 CSR 都必须与证书一致；
// 没有已校验链、或机器不在准入名单内，一律拒绝。每条用例断言状态码与文案，以区分是哪一道判据拒绝的。
func TestRenewRefusesWhatItCannotAttribute(t *testing.T) {
	f := newFixture(t)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	kp, oldPEM := f.enrolled(t, ctx)
	const other = "ffffffffffffffffffffffffffffffff"
	otherKP := f.newKeyPair(t, other)
	selfKP := f.newKeyPair(t, testMachineID)
	rogue, err := identity.NewCA("rogue-test-ca")
	if err != nil {
		t.Fatalf("failed to create rogue CA: %v", err)
	}
	rogueCert, err := rogue.IssueClient(testMachineID, kp.pubKey, ClientCertValidity)
	if err != nil {
		t.Fatalf("failed to issue rogue cert: %v", err)
	}
	unenrolledCert, err := f.ca.IssueClient(other, otherKP.pubKey, ClientCertValidity)
	if err != nil {
		t.Fatalf("failed to issue cert for an unenrolled machine: %v", err)
	}

	cases := []struct {
		name string
		cert []byte // nil = 不带证书（入网首跳）
		key  *keyPair
		body string // 请求体里的 machine-id
		csr  []byte
		want codes.Code
		msg  string
	}{
		{"body names another machine, CSR is this machine's", oldPEM, kp, other, selfKP.csrPEM, codes.PermissionDenied, "does not match"},
		{"body names this machine, CSR names another machine", oldPEM, kp, testMachineID, otherKP.csrPEM, codes.PermissionDenied, "does not match"},
		{"body and CSR name another machine, certificate is this machine's", oldPEM, kp, other, otherKP.csrPEM, codes.PermissionDenied, "does not match"},
		{"no client certificate (no verified chain)", nil, nil, testMachineID, selfKP.csrPEM, codes.Unauthenticated, "no verifiable client identity"},
		{"certificate not issued by this hub's CA", rogueCert, kp, testMachineID, selfKP.csrPEM, codes.Unauthenticated, "no verifiable client identity"},
		{"valid chain, but the machine was never enrolled", unenrolledCert, otherKP, other, otherKP.csrPEM, codes.PermissionDenied, "not admitted"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			err := renewAs(t, f, ctx, c.cert, c.key, c.body, c.csr)
			if got := status.Code(err); got != c.want {
				t.Fatalf("code = %v (%v), want %v", got, err, c.want)
			}
			if !contains(err.Error(), c.msg) {
				t.Fatalf("error should contain %q, got: %v", c.msg, err)
			}
		})
	}
}

// renewAs 用给定证书（nil = 不带证书）建立连接，以 machineID 与 csrPEM 调用 Renew，返回错误。
func renewAs(t *testing.T, f *fixture, ctx context.Context, certPEM []byte, key *keyPair, machineID string, csrPEM []byte) error {
	t.Helper()
	var conn *grpc.ClientConn
	var err error
	if certPEM == nil {
		conn, err = f.dialNoCert(ctx)
	} else {
		conn, err = f.dialWithCert(ctx, certPEM, key)
	}
	if err != nil {
		t.Fatalf("dial failed: %v", err)
	}
	defer conn.Close()
	_, err = wire.NewNodeAgentClient(conn).Renew(ctx, &wire.RenewRequest{MachineId: machineID, CsrPem: csrPEM})
	return err
}
