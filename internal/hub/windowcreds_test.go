package hub

import (
	"errors"
	"strings"
	"sync"
	"testing"

	"github.com/scclabs/nodeferry/internal/contract"
)

// 窗口凭据的两个"出事就不可见"的点：整批必须用**同一张** token（否则批次结束没人知道
// 该删哪张），以及签发竞态里多签的那张必须被删掉（否则它成为一条没人记得、
// 却能被用来接入集群的凭据）。两条都钉在这里。

func TestBatchCredsIssuesOnce(t *testing.T) {
	c := newBatchCreds()
	var (
		mu    sync.Mutex
		calls int
	)
	issue := func() (issuedCred, error) {
		mu.Lock()
		calls++
		n := calls
		mu.Unlock()
		return issuedCred{Cluster: "cluster-b", TokenID: "tok", Spec: contract.JoinSpec{Token: "t" + string(rune('0'+n))}}, nil
	}

	var wg sync.WaitGroup
	results := make([]issuedCred, 8)
	for i := range results {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			got, err := c.getOrIssue(issue, nil)
			if err != nil {
				t.Errorf("issuance failed: %v", err)
				return
			}
			results[i] = got
		}(i)
	}
	wg.Wait()

	// 并发下可能有多签（缓存会丢弃多余的），但**落定的那张必须唯一**。
	for _, c := range results {
		if c.TokenID != results[0].TokenID || c.Spec.Token != results[0].Spec.Token {
			t.Fatalf("same batch got different credentials: %+v vs %+v", c, results[0])
		}
	}
	if _, ok := c.release(); !ok {
		t.Fatal("release should return the batch's credentials")
	}
	if _, ok := c.release(); ok {
		t.Fatal("release must take the record; a second call must not return it")
	}
}

func TestBatchCredsDiscardsLoserToken(t *testing.T) {
	c := newBatchCreds()
	var discarded []issuedCred
	// 模拟"另一个 goroutine 在本次签发期间先落地了"：签发回调里把胜者写进缓存。
	got, err := c.getOrIssue(func() (issuedCred, error) {
		c.cred = &issuedCred{Cluster: "cluster-b", TokenID: "winner", Spec: contract.JoinSpec{Token: "winner"}}
		return issuedCred{Cluster: "cluster-b", TokenID: "loser", Spec: contract.JoinSpec{Token: "loser"}}, nil
	}, func(ic issuedCred) { discarded = append(discarded, ic) })
	if err != nil {
		t.Fatalf("should not fail: %v", err)
	}
	if got.TokenID != "winner" {
		t.Fatalf("should keep the first-arrived one, got %q", got.TokenID)
	}
	if len(discarded) != 1 || discarded[0].TokenID != "loser" {
		t.Fatalf("the extra issued credential must be discarded (handed to the caller to delete), got %+v", discarded)
	}
}

func TestBatchCredsDoesNotCacheFailure(t *testing.T) {
	c := newBatchCreds()
	fail := true
	issue := func() (issuedCred, error) {
		if fail {
			return issuedCred{}, errors.New("cluster API hiccuped")
		}
		return issuedCred{TokenID: "tok-2", Spec: contract.JoinSpec{Token: "ok"}}, nil
	}
	if _, err := c.getOrIssue(issue, nil); err == nil {
		t.Fatal("first call should fail")
	}
	fail = false
	if _, err := c.getOrIssue(issue, nil); err != nil {
		t.Fatalf("failures must not be cached: the second call should retry and succeed, got %v", err)
	}
}

func TestJoinSpecSummaryHidesToken(t *testing.T) {
	summary := joinSpecSummary(contract.JoinSpec{
		URL: "https://10.0.0.11:6443", Token: "abc123.0123456789abcdef",
		CACertHash: "sha256:ff", ServerOverride: "localhost:6443",
	})
	if strings.Contains(summary, "abc123") || strings.Contains(summary, "0123456789abcdef") {
		t.Fatalf("summary leaked the token: %q", summary)
	}
	for _, want := range []string{"https://10.0.0.11:6443", "sha256:ff", "localhost:6443", "redacted"} {
		if !strings.Contains(summary, want) {
			t.Fatalf("summary is missing %q: %q", want, summary)
		}
	}
}
