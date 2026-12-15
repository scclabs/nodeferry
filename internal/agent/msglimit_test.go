package agent

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"net"
	"strings"
	"testing"
	"time"

	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials"
	"google.golang.org/grpc/status"

	"github.com/scclabs/nodeferry/internal/contract"
	"github.com/scclabs/nodeferry/internal/identity"
	"github.com/scclabs/nodeferry/internal/wire"
)

// 本文件验证 agent **接收**那一侧的消息大小上限：agent 经生产的 Dial 拨出的连接（真的 TLS、
// 真的 grpc.NewClient 选项），收到超过 contract.MaxNodeMessageBytes 的回包时被拒
// （ResourceExhausted），略小于上限的回包照常通过。
//
// 回包用 HelloResponse.reason：它是 proto 里现成的可变长字符串，不必为测试新增消息类型；
// 而 Hello 走的正是 Dial 返回的那条 Pipe，即生产路径上的客户端。

// bigReplyHub 是只会回一个指定大小 HelloResponse 的最小 hub。
type bigReplyHub struct {
	wire.UnimplementedNodeAgentServer
	reasonBytes int
}

func (h bigReplyHub) Hello(context.Context, *wire.HelloRequest) (*wire.HelloResponse, error) {
	return &wire.HelloResponse{Accepted: true, Reason: strings.Repeat("r", h.reasonBytes)}, nil
}

// startBigReplyHub 起一个真 TLS 的 hub（不要求客户端证书，与入网首跳形态一致），返回它的地址
// 与信任锚（CA 证书 PEM）。全部证书在内存中生成，不读任何磁盘密钥。
func startBigReplyHub(t *testing.T, reasonBytes int) (addr string, caPEM []byte) {
	t.Helper()
	ca, err := identity.NewCA("nodeferry-msglimit-test-ca")
	if err != nil {
		t.Fatal(err)
	}
	serverCertPEM, serverKeyPEM, err := ca.IssueServer([]string{"127.0.0.1"}, testLeafYear)
	if err != nil {
		t.Fatalf("issue test server certificate: %v", err)
	}
	serverCert, err := tls.X509KeyPair(serverCertPEM, serverKeyPEM)
	if err != nil {
		t.Fatalf("load test server certificate: %v", err)
	}
	pool := x509.NewCertPool()
	if !pool.AppendCertsFromPEM(ca.CertPEM) {
		t.Fatal("test CA certificate cannot be added to the cert pool")
	}
	srv := grpc.NewServer(grpc.Creds(credentials.NewTLS(&tls.Config{
		Certificates: []tls.Certificate{serverCert},
		MinVersion:   tls.VersionTLS13,
		ClientAuth:   tls.VerifyClientCertIfGiven,
		ClientCAs:    pool,
	})))
	wire.RegisterNodeAgentServer(srv, bigReplyHub{reasonBytes: reasonBytes})
	lis, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen on loopback address: %v", err)
	}
	go func() { _ = srv.Serve(lis) }()
	t.Cleanup(func() {
		srv.Stop()
		_ = lis.Close()
	})
	return lis.Addr().String(), ca.CertPEM
}

// dialTest 经生产的 Dial 拨到 addr，信任锚为 caPEM。
func dialTest(t *testing.T, addr string, caPEM []byte) Pipe {
	t.Helper()
	pipe, err := Dial(context.Background(), dialConfig{
		MachineID: testMachine,
		Hub:       addr,
		CACertPEM: caPEM,
		Timeout:   3 * time.Second,
	})
	if err != nil {
		t.Fatalf("dial failed (not a message-limit problem): %v", err)
	}
	t.Cleanup(func() { _ = pipe.Close() })
	return pipe
}

// TestAgentClientRejectsOversizedReply 是"客户端接收"那一侧的用例。
func TestAgentClientRejectsOversizedReply(t *testing.T) {
	// 1) 略小于上限的回包：必须通过（留 64 KiB 余量，不卡在边界上）。
	addr, caPEM := startBigReplyHub(t, contract.MaxNodeMessageBytes-64*1024)
	pipe := dialTest(t, addr, caPEM)
	resp, err := pipe.Hello(context.Background(), &wire.HelloRequest{MachineId: testMachine})
	if err != nil {
		t.Fatalf("a near-limit reply (limit %d bytes) must be received, got: %v", contract.MaxNodeMessageBytes, err)
	}
	if !resp.GetAccepted() {
		t.Fatalf("near-limit reply was not accepted: %+v", resp)
	}

	// 2) 超过上限的回包：客户端必须拒收。
	addr2, caPEM2 := startBigReplyHub(t, contract.MaxNodeMessageBytes+64*1024)
	pipe2 := dialTest(t, addr2, caPEM2)
	_, err = pipe2.Hello(context.Background(), &wire.HelloRequest{MachineId: testMachine})
	if code := status.Code(err); code != codes.ResourceExhausted {
		t.Fatalf("a reply larger than the limit (%d bytes) must be rejected with ResourceExhausted, got code %v (%v)",
			contract.MaxNodeMessageBytes, code, err)
	}
}
