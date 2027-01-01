package rolecfg

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"gopkg.in/yaml.v3"
)

func TestNotifyValidate(t *testing.T) {
	dir := t.TempDir()
	write := func(name string, mode os.FileMode) string {
		p := filepath.Join(dir, name)
		if err := os.WriteFile(p, []byte("x\n"), mode); err != nil {
			t.Fatal(err)
		}
		if err := os.Chmod(p, mode); err != nil {
			t.Fatal(err)
		}
		return p
	}
	good, open := write("good", 0o600), write("open", 0o644)

	ok := Notify{Channels: []NotifyChannel{
		{Type: "wecom", URLFile: good},
		{Type: "feishu", URLFile: good, SecretFile: good},
	}}
	if err := errors.Join(ok.Validate(), ok.CheckFiles()); err != nil {
		t.Fatal(err)
	}
	if err := (Notify{}).Validate(); err != nil {
		t.Fatalf("notify is optional: %v", err)
	}
	for name, tc := range map[string]struct {
		channels []NotifyChannel
		want     string
	}{
		"unknown type":   {[]NotifyChannel{{Type: "slack", URLFile: good}}, "wecom or feishu"},
		"duplicate":      {[]NotifyChannel{{Type: "wecom", URLFile: good}, {Type: "wecom", URLFile: good}}, "more than once"},
		"no url file":    {[]NotifyChannel{{Type: "wecom"}}, "urlFile"},
		"missing file":   {[]NotifyChannel{{Type: "wecom", URLFile: filepath.Join(dir, "nope")}}, "nope"},
		"world readable": {[]NotifyChannel{{Type: "wecom", URLFile: open}}, "0600"},
		"wecom secret":   {[]NotifyChannel{{Type: "wecom", URLFile: good, SecretFile: good}}, "only feishu"},
	} {
		n := Notify{Channels: tc.channels}
		err := errors.Join(n.Validate(), n.CheckFiles())
		if err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("%s: err = %v, want %q", name, err, tc.want)
		}
	}
}

// 不配置 notify 时整体回写不能多出这个键：旧版本是严格解析，多一个键就回退不了。
func TestEmptyNotifyIsNotSaved(t *testing.T) {
	h, err := DefaultHub()
	if err != nil {
		t.Fatal(err)
	}
	raw, err := yaml.Marshal(h)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(raw), "notify:") {
		t.Fatalf("empty notify section must be omitted:\n%s", raw)
	}
}

// 凭据文件出问题不能让整份配置加载失败：身份名单热加载与其它命令读的是同一份配置。
func TestBrokenNotifyCredentialDoesNotInvalidateConfig(t *testing.T) {
	n := Notify{Channels: []NotifyChannel{{Type: "wecom", URLFile: filepath.Join(t.TempDir(), "gone")}}}
	if err := n.Validate(); err != nil {
		t.Fatalf("Validate must not touch credential files: %v", err)
	}
	if err := n.CheckFiles(); err == nil {
		t.Fatal("CheckFiles must report the missing file")
	}
}
