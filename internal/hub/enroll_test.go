package hub

import (
	"strings"
	"testing"

	"github.com/scclabs/nodeferry/internal/identity"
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
