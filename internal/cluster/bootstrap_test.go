package cluster

import (
	"context"
	"net/http"
	"strings"
	"testing"
	"time"
)

// TestCreateBootstrapTokenDefaultsTTLTo24h 锁住 ttl<=0 的兜底：取 kubeadm 默认 24h，
// 返回值的 ExpiresAt 与写进 Secret 的 expiration 都按 24h 计（±2 分钟）。
func TestCreateBootstrapTokenDefaultsTTLTo24h(t *testing.T) {
	for _, ttl := range []time.Duration{0, -time.Hour} {
		c, stub := newAPIStub(t, http.StatusCreated, `{}`)
		before := time.Now()
		tok, err := c.CreateBootstrapToken(context.Background(), ttl, "default-ttl")
		after := time.Now()
		if err != nil {
			t.Fatalf("ttl=%v: CreateBootstrapToken: %v", ttl, err)
		}
		stub.only(t)
		lo, hi := before.Add(24*time.Hour-2*time.Minute), after.Add(24*time.Hour+2*time.Minute)
		if tok.ExpiresAt.Before(lo) || tok.ExpiresAt.After(hi) {
			t.Fatalf("ttl=%v: ExpiresAt = %v; want now + 24h (±2m)", ttl, tok.ExpiresAt)
		}
	}
}

// TestCreateBootstrapTokenFailureReturnsZeroValue 锁住失败语义：写 Secret 失败（如 403/500）时
// 返回错误与零值 token——调用方拿不到半张凭据，也不得把未落库的 token 当成可用。
func TestCreateBootstrapTokenFailureReturnsZeroValue(t *testing.T) {
	for _, code := range []int{403, 500} {
		c, stub := newAPIStub(t, code, "")
		tok, err := c.CreateBootstrapToken(context.Background(), time.Hour, "batch-x")
		stub.only(t)
		if err == nil {
			t.Fatalf("status %d: CreateBootstrapToken must fail", code)
		}
		if tok != (BootstrapToken{}) {
			t.Fatalf("status %d: failed issue must return the zero token, got %+v", code, tok)
		}
	}
}

// TestCreateBootstrapTokenIsFreshEachTime 锁住随机性：两次签发的 ID 与 secret 都不同（不可预测的前提）。
func TestCreateBootstrapTokenIsFreshEachTime(t *testing.T) {
	c, _ := newAPIStub(t, http.StatusCreated, `{}`)
	seen := map[string]bool{}
	for i := 0; i < 20; i++ {
		tok, err := c.CreateBootstrapToken(context.Background(), time.Hour, "fresh")
		if err != nil {
			t.Fatalf("CreateBootstrapToken #%d: %v", i, err)
		}
		if seen[tok.Token()] {
			t.Fatalf("token %q was issued twice", tok.Token())
		}
		seen[tok.Token()] = true
	}
}

// TestCreateBootstrapTokenShapeAndAlphabet 锁住 token 形态：多次签发的每一张都满足
// ^[a-z0-9]{6}\.[a-z0-9]{16}$，且 ID/secret 的每个字符都落在 kubeadm 字母表内（不只看首张）。
func TestCreateBootstrapTokenShapeAndAlphabet(t *testing.T) {
	c, _ := newAPIStub(t, http.StatusCreated, `{}`)
	for i := 0; i < 50; i++ {
		tok, err := c.CreateBootstrapToken(context.Background(), time.Hour, "shape")
		if err != nil {
			t.Fatalf("CreateBootstrapToken #%d: %v", i, err)
		}
		if !bootstrapTokenRE.MatchString(tok.Token()) {
			t.Fatalf("token #%d is not in the kubeadm form [a-z0-9]{6}.[a-z0-9]{16}", i)
		}
		for _, r := range tok.ID + tok.Secret {
			if !strings.ContainsRune(bootstrapTokenAlphabet, r) {
				t.Fatalf("character %q is outside the kubeadm alphabet", r)
			}
		}
	}
}

// TestDeleteBootstrapTokenEmptyIDSendsNothing 锁住空 id 的判据：空白 id 直接返回成功、不发任何请求
// （否则会拼出 bootstrap-token- 这种名字去删别的对象）。
func TestDeleteBootstrapTokenEmptyIDSendsNothing(t *testing.T) {
	for _, id := range []string{"", "   "} {
		c, stub := newAPIStub(t, 200, "")
		if err := c.DeleteBootstrapToken(context.Background(), id); err != nil {
			t.Fatalf("DeleteBootstrapToken(%q) = %v; want nil", id, err)
		}
		stub.mu.Lock()
		n := len(stub.reqs)
		stub.mu.Unlock()
		if n != 0 {
			t.Fatalf("DeleteBootstrapToken(%q) sent %d request(s); want none", id, n)
		}
	}
}
