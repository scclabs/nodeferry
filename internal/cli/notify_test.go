package cli

import (
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// notifyHome 写一份只含 notify 段的执行机配置；reply 是假机器人的应答体。
func notifyHome(t *testing.T, reply string) *string {
	t.Helper()
	home := t.TempDir()
	t.Setenv("HOME", home)
	var body string
	bot := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		body = string(raw)
		_, _ = io.WriteString(w, reply)
	}))
	t.Cleanup(bot.Close)
	urlFile := filepath.Join(home, "url")
	cfg := filepath.Join(home, ".nodeferry", "nodeferry.yaml")
	if err := os.MkdirAll(filepath.Dir(cfg), 0o700); err != nil {
		t.Fatal(err)
	}
	for path, content := range map[string]string{
		urlFile: bot.URL + "/send?key=topsecret",
		cfg:     "notify:\n  channels:\n    - type: wecom\n      urlFile: " + urlFile + "\n",
	} {
		if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	return &body
}

func TestNotifyTestSendsToEveryChannel(t *testing.T) {
	body := notifyHome(t, `{"errcode":0}`)
	out, err := runCLI(t, "notify", "test")
	if err != nil {
		t.Fatalf("notify test: %v\n%s", err, out)
	}
	if !strings.Contains(out, "wecom: delivered") {
		t.Errorf("output = %q", out)
	}
	if !strings.Contains(*body, "test message") {
		t.Errorf("sent body = %q", *body)
	}
}

func TestNotifyTestReportsFailureWithoutLeakingURL(t *testing.T) {
	notifyHome(t, `{"errcode":93000,"errmsg":"invalid webhook url"}`)
	out, err := runCLI(t, "notify", "test")
	if err == nil {
		t.Fatal("a rejected message must fail the command")
	}
	if !strings.Contains(out, "93000") {
		t.Errorf("output = %q", out)
	}
	if strings.Contains(out+err.Error(), "topsecret") {
		t.Errorf("webhook URL leaked: %s %v", out, err)
	}
}

func TestNotifyTestWithoutChannelsFails(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	if _, err := runCLI(t, "notify", "test"); err == nil || !strings.Contains(err.Error(), "no notify.channels") {
		t.Fatalf("err = %v", err)
	}
}

func TestConfigCheckReportsNotifyCredentialFile(t *testing.T) {
	notifyHome(t, `{"errcode":0}`)
	if err := os.Chmod(filepath.Join(os.Getenv("HOME"), "url"), 0o644); err != nil {
		t.Fatal(err)
	}
	out, _ := runCLI(t, "config", "check", "--role", "hub")
	if !strings.Contains(out, "0600") {
		t.Errorf("output = %q", out)
	}
}
