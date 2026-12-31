package notify

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
	"unicode/utf8"
)

var t0 = time.Date(2026, 12, 31, 7, 3, 0, 0, time.UTC)

func sampleEvent() Event {
	return NewEvent(t0, Batch{
		ID: "b-1", From: "mlops", To: "maas", Trigger: TriggerScheduler,
		Nodes: []Node{
			{Name: "gpu-01", Result: Switched},
			{Name: "gpu-02", Result: Failed, Reason: "join failed"},
			{Name: "gpu-03", Result: Skipped, Reason: "workloads remain"},
		},
	})
}

// bot 是假的群机器人：记录请求体，按给定状态与响应体应答。
type bot struct {
	mu     sync.Mutex
	bodies [][]byte
	status int
	reply  string
}

func newBot(t *testing.T, reply string) (*bot, *httptest.Server) {
	t.Helper()
	b := &bot{status: http.StatusOK, reply: reply}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		b.mu.Lock()
		defer b.mu.Unlock()
		b.bodies = append(b.bodies, body)
		w.WriteHeader(b.status)
		_, _ = io.WriteString(w, b.reply)
	}))
	t.Cleanup(srv.Close)
	return b, srv
}

func (b *bot) set(status int, reply string) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.status, b.reply = status, reply
}

func (b *bot) requests() [][]byte {
	b.mu.Lock()
	defer b.mu.Unlock()
	return append([][]byte(nil), b.bodies...)
}

func secretFile(t *testing.T, content string) string {
	t.Helper()
	p := filepath.Join(t.TempDir(), "f")
	if err := os.WriteFile(p, []byte(content+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	return p
}

const okWecom = `{"errcode":0,"errmsg":"ok"}`
const okFeishu = `{"code":0,"msg":"success"}`

func TestSendWecomMarkdown(t *testing.T) {
	b, srv := newBot(t, okWecom)
	ch := Channel{Type: Wecom, URLFile: secretFile(t, srv.URL)}
	if err := Send(context.Background(), ch, sampleEvent(), t0); err != nil {
		t.Fatal(err)
	}
	var got struct {
		MsgType  string `json:"msgtype"`
		Markdown struct {
			Content string `json:"content"`
		} `json:"markdown"`
	}
	if err := json.Unmarshal(b.requests()[0], &got); err != nil {
		t.Fatal(err)
	}
	if got.MsgType != "markdown" {
		t.Fatalf("msgtype = %q", got.MsgType)
	}
	for _, want := range []string{"nodeferry", "mlops → maas", "b-1", "已切换 1", "失败 1", "跳过 1", "gpu-01", "gpu-02", "join failed", "workloads remain"} {
		if !strings.Contains(got.Markdown.Content, want) {
			t.Errorf("content misses %q:\n%s", want, got.Markdown.Content)
		}
	}
}

func TestSendFeishuPostSigned(t *testing.T) {
	b, srv := newBot(t, okFeishu)
	ch := Channel{Type: Feishu, URLFile: secretFile(t, srv.URL), SecretFile: secretFile(t, "s3cret")}
	if err := Send(context.Background(), ch, sampleEvent(), t0); err != nil {
		t.Fatal(err)
	}
	var got struct {
		MsgType   string `json:"msg_type"`
		Timestamp string `json:"timestamp"`
		Sign      string `json:"sign"`
		Content   struct {
			Post struct {
				ZhCN struct {
					Title   string `json:"title"`
					Content [][]struct {
						Tag  string `json:"tag"`
						Text string `json:"text"`
					} `json:"content"`
				} `json:"zh_cn"`
			} `json:"post"`
		} `json:"content"`
	}
	if err := json.Unmarshal(b.requests()[0], &got); err != nil {
		t.Fatal(err)
	}
	if got.MsgType != "post" || !strings.Contains(got.Content.Post.ZhCN.Title, "nodeferry") {
		t.Fatalf("msg_type=%q title=%q", got.MsgType, got.Content.Post.ZhCN.Title)
	}
	ts := fmt.Sprint(t0.Unix())
	mac := hmac.New(sha256.New, []byte(ts+"\ns3cret"))
	if want := base64.StdEncoding.EncodeToString(mac.Sum(nil)); got.Timestamp != ts || got.Sign != want {
		t.Fatalf("timestamp=%q sign=%q want %q %q", got.Timestamp, got.Sign, ts, want)
	}
}

func TestSendRejectsErrorReplies(t *testing.T) {
	for _, tc := range []struct {
		name   string
		typ    string
		status int
		reply  string
	}{
		{"wecom errcode", Wecom, 200, `{"errcode":93000,"errmsg":"invalid webhook url"}`},
		{"feishu code", Feishu, 200, `{"code":19021,"msg":"sign match fail"}`},
		{"http 500", Wecom, 500, okWecom},
		{"not json", Wecom, 200, `<html>`},
		{"missing code", Feishu, 200, `{}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			b, srv := newBot(t, tc.reply)
			b.set(tc.status, tc.reply)
			err := Send(context.Background(), Channel{Type: tc.typ, URLFile: secretFile(t, srv.URL)}, sampleEvent(), t0)
			if err == nil {
				t.Fatal("want error")
			}
		})
	}
}

func TestSendDoesNotFollowRedirectsNorLeakURL(t *testing.T) {
	target, targetSrv := newBot(t, okWecom)
	redirect := httptest.NewServer(http.RedirectHandler(targetSrv.URL, http.StatusTemporaryRedirect))
	t.Cleanup(redirect.Close)
	ch := Channel{Type: Wecom, URLFile: secretFile(t, redirect.URL+"/send?key=TOPSECRET")}
	if err := Send(context.Background(), ch, sampleEvent(), t0); err == nil {
		t.Fatal("redirect must not count as delivered")
	}
	if n := len(target.requests()); n != 0 {
		t.Fatalf("redirect was followed (%d requests)", n)
	}
	redirect.Close()
	err := Send(context.Background(), ch, sampleEvent(), t0)
	if err == nil || strings.Contains(err.Error(), "TOPSECRET") {
		t.Fatalf("error must exist and must not contain the URL: %v", err)
	}
}

func TestLargeBatchFitsPlatformLimitsAndKeepsFailures(t *testing.T) {
	var nodes []Node
	for i := range 2000 {
		nodes = append(nodes, Node{Name: fmt.Sprintf("gpu-node-%04d", i), Result: Switched})
	}
	nodes = append(nodes, Node{Name: "broken-node", Result: Failed, Reason: strings.Repeat("很长的原因", 200)})
	e := NewEvent(t0, Batch{ID: "b-big", From: "a", To: "b", Nodes: nodes})

	wb, err := wecomBody(e)
	if err != nil {
		t.Fatal(err)
	}
	var w struct {
		Markdown struct {
			Content string `json:"content"`
		} `json:"markdown"`
	}
	if err := json.Unmarshal(wb, &w); err != nil {
		t.Fatal(err)
	}
	c := w.Markdown.Content
	if len(c) > wecomContentLimit || !utf8.ValidString(c) {
		t.Fatalf("wecom content %d bytes", len(c))
	}
	for _, want := range []string{"broken-node", "已切换 2000", "未列出"} {
		if !strings.Contains(c, want) {
			t.Errorf("wecom content misses %q", want)
		}
	}

	fb, err := feishuBody(e, "secret", t0)
	if err != nil {
		t.Fatal(err)
	}
	if len(fb) > feishuBodyLimit || !strings.Contains(string(fb), "broken-node") {
		t.Fatalf("feishu body %d bytes", len(fb))
	}
}

func TestOmittedCountIsExact(t *testing.T) {
	var nodes []Node
	for i := range 1000 {
		nodes = append(nodes, Node{Name: fmt.Sprintf("n%04d", i), Result: Failed, Reason: "x"})
	}
	lines := render(NewEvent(t0, Batch{ID: "b", From: "a", To: "b", Nodes: nodes}), 2000)
	text := strings.Join(lines, "\n")
	listed := strings.Count(text, "- n")
	if !strings.Contains(text, fmt.Sprintf("另有 %d 台未列出", 1000-listed)) {
		t.Fatalf("listed %d, text tail: %s", listed, lines[len(lines)-1])
	}
}

func newTestSender(t *testing.T, dir string, now *time.Time, chs ...Channel) *Sender {
	t.Helper()
	return NewSender(Options{Dir: dir, Channels: chs, Now: func() time.Time { return *now }})
}

func TestSenderRetriesAndSurvivesRestart(t *testing.T) {
	b, srv := newBot(t, `{"errcode":45009,"errmsg":"api freq out of limit"}`)
	ch := Channel{Type: Wecom, URLFile: secretFile(t, srv.URL)}
	dir, now := t.TempDir(), t0
	s := newTestSender(t, dir, &now, ch)
	if err := s.Enqueue(sampleEvent()); err != nil {
		t.Fatal(err)
	}
	s.Flush(context.Background())
	s.Flush(context.Background()) // 未到重试时刻
	if n := len(b.requests()); n != 1 {
		t.Fatalf("requests = %d, want 1 before backoff expires", n)
	}

	b.set(200, okWecom)
	now = now.Add(time.Minute)
	restarted := newTestSender(t, dir, &now, ch)
	restarted.Flush(context.Background())
	restarted.Flush(context.Background())
	if n := len(b.requests()); n != 2 {
		t.Fatalf("requests = %d, want 2", n)
	}
	if st := restarted.Stats()[Wecom]; st.Pending != 0 || st.Failed != 0 {
		t.Fatalf("stats = %+v", st)
	}
}

func TestSenderGivesUpAfterMaxAge(t *testing.T) {
	b, srv := newBot(t, `{"errcode":93000,"errmsg":"invalid"}`)
	ch := Channel{Type: Wecom, URLFile: secretFile(t, srv.URL)}
	now := t0
	s := newTestSender(t, t.TempDir(), &now, ch)
	if err := s.Enqueue(sampleEvent()); err != nil {
		t.Fatal(err)
	}
	s.Flush(context.Background())
	now = now.Add(maxAge + time.Minute)
	s.Flush(context.Background())
	if st := s.Stats()[Wecom]; st.Pending != 0 || st.Failed != 1 {
		t.Fatalf("stats = %+v", st)
	}
	if n := len(b.requests()); n != 2 {
		t.Fatalf("requests = %d, want one last attempt then give up", n)
	}
}

func TestSenderChannelsAreIndependent(t *testing.T) {
	_, bad := newBot(t, `{"errcode":1}`)
	good, goodSrv := newBot(t, okFeishu)
	now := t0
	s := newTestSender(t, t.TempDir(), &now,
		Channel{Type: Wecom, URLFile: secretFile(t, bad.URL)},
		Channel{Type: Feishu, URLFile: secretFile(t, goodSrv.URL)})
	if err := s.Enqueue(sampleEvent()); err != nil {
		t.Fatal(err)
	}
	s.Flush(context.Background())
	if len(good.requests()) != 1 || s.Stats()[Feishu].Pending != 0 || s.Stats()[Wecom].Pending != 1 {
		t.Fatalf("stats = %+v", s.Stats())
	}
}

func TestRunDeliversEnqueuedEventAndStops(t *testing.T) {
	b, srv := newBot(t, okWecom)
	now := t0
	s := newTestSender(t, t.TempDir(), &now, Channel{Type: Wecom, URLFile: secretFile(t, srv.URL)})
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { defer close(done); s.Run(ctx) }()
	if err := s.Enqueue(sampleEvent()); err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(5 * time.Second)
	for len(b.requests()) == 0 {
		if time.Now().After(deadline) {
			t.Fatal("not delivered")
		}
		time.Sleep(10 * time.Millisecond)
	}
	cancel()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("Run did not stop")
	}
}

func TestEventWorthSending(t *testing.T) {
	e := func(r ...Result) Event {
		var n []Node
		for _, x := range r {
			n = append(n, Node{Name: "n", Result: x})
		}
		return NewEvent(t0, Batch{ID: "b", Nodes: n})
	}
	if e(Unchanged, Unchanged).Notable() || e().Notable() {
		t.Error("all-unchanged batches must not notify")
	}
	for _, r := range []Result{Switched, Failed, Skipped, Unknown} {
		if !e(Unchanged, r).Notable() {
			t.Errorf("%s must notify", r)
		}
	}
	first, second := e(Switched).ID, e(Switched).ID
	if first == "" || first == second {
		t.Error("event IDs must be unique")
	}
}

func TestTestEventCannotBeMistakenForASwitch(t *testing.T) {
	now := time.Date(2026, 11, 17, 10, 0, 0, 0, time.UTC)
	for name, build := range map[string]func() ([]byte, error){
		"wecom":  func() ([]byte, error) { return wecomBody(NewTestEvent(now)) },
		"feishu": func() ([]byte, error) { return feishuBody(NewTestEvent(now), "", now) },
	} {
		body, err := build()
		if err != nil {
			t.Fatal(err)
		}
		for _, want := range []string{"nodeferry", "test message"} {
			if !strings.Contains(string(body), want) {
				t.Errorf("%s misses %q: %s", name, want, body)
			}
		}
		if strings.Contains(string(body), "节点切换结束") || strings.Contains(string(body), "已切换") {
			t.Errorf("%s reads like a real batch: %s", name, body)
		}
	}
}

func TestFailedEventsExpireWithoutAnotherFailure(t *testing.T) {
	_, srv := newBot(t, `{"errcode":1}`)
	now := t0
	dir := t.TempDir()
	s := newTestSender(t, dir, &now, Channel{Type: Wecom, URLFile: secretFile(t, srv.URL)})
	if err := s.Enqueue(sampleEvent()); err != nil {
		t.Fatal(err)
	}
	now = now.Add(maxAge)
	s.Flush(context.Background())
	if s.Stats()[Wecom].Failed != 1 {
		t.Fatalf("stats = %+v", s.Stats())
	}
	// 保留期从放弃时刻起算；之后通道一直空闲，也要清掉。
	now = now.Add(failedRetention + time.Minute)
	s.Flush(context.Background())
	if s.Stats()[Wecom].Failed != 0 {
		t.Fatalf("abandoned event still retained: %+v", s.Stats())
	}
}

func TestEnqueueFailureOnOneChannelKeepsTheOthers(t *testing.T) {
	now := t0
	dir := t.TempDir()
	// wecom 的目录位置被一个普通文件占住，写入必然失败。
	if err := os.WriteFile(filepath.Join(dir, Wecom), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	s := newTestSender(t, dir, &now, Channel{Type: Wecom}, Channel{Type: Feishu})
	err := s.Enqueue(sampleEvent())
	if err == nil || !strings.Contains(err.Error(), Wecom) {
		t.Fatalf("err = %v", err)
	}
	if s.Stats()[Feishu].Pending != 1 {
		t.Fatalf("feishu lost the event: %+v", s.Stats())
	}
}
