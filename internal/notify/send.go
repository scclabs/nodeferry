package notify

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"strconv"
	"strings"
	"time"
)

// 支持的通道类型。
const (
	Wecom  = "wecom"
	Feishu = "feishu"
)

// Channel 是一个通知通道。webhook 地址本身即凭据，因此只从文件读，
// 每次投递现读（换地址不用重启 hub）。
type Channel struct {
	Type       string
	URLFile    string
	SecretFile string // 仅飞书启用签名校验时
}

const sendTimeout = 15 * time.Second

var httpClient = &http.Client{
	Timeout: sendTimeout,
	// 重定向不算送达：跟过去等于把消息发给一个没有配置过的地址。
	CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
}

// Send 投递一次。返回的错误不含 webhook 地址。
func Send(ctx context.Context, ch Channel, e Event, now time.Time) error {
	target, err := readSecret(ch.URLFile)
	if err != nil {
		return fmt.Errorf("read webhook url: %w", err)
	}
	var body []byte
	switch ch.Type {
	case Wecom:
		body, err = wecomBody(e)
	case Feishu:
		secret := ""
		if ch.SecretFile != "" {
			if secret, err = readSecret(ch.SecretFile); err != nil {
				return fmt.Errorf("read signing secret: %w", err)
			}
		}
		body, err = feishuBody(e, secret, now)
	default:
		return fmt.Errorf("unsupported channel type %q", ch.Type)
	}
	if err != nil {
		return fmt.Errorf("encode message: %w", err)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, target, bytes.NewReader(body))
	if err != nil {
		return errors.New("webhook url is not a valid URL") // 原错误带 URL
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := httpClient.Do(req)
	if err != nil {
		var ue *url.Error
		if errors.As(err, &ue) {
			err = ue.Err // url.Error 的文本带完整 URL
		}
		return fmt.Errorf("post webhook: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()
	reply, err := io.ReadAll(io.LimitReader(resp.Body, 64<<10))
	if err != nil {
		return fmt.Errorf("read reply: %w", err)
	}
	if resp.StatusCode < 200 || resp.StatusCode > 299 {
		return fmt.Errorf("webhook replied HTTP %d", resp.StatusCode)
	}
	return checkReply(ch.Type, reply)
}

// checkReply 判响应体：两家出错时仍回 HTTP 200，错误码在正文里。取不到即失败。
func checkReply(typ string, reply []byte) error {
	var r struct {
		ErrCode *int   `json:"errcode"`
		ErrMsg  string `json:"errmsg"`
		Code    *int   `json:"code"`
		Msg     string `json:"msg"`
	}
	if err := json.Unmarshal(reply, &r); err != nil {
		return fmt.Errorf("reply is not JSON: %w", err)
	}
	code, msg := r.ErrCode, r.ErrMsg
	if typ == Feishu {
		code, msg = r.Code, r.Msg
	}
	if code == nil {
		return errors.New("reply carries no error code")
	}
	if *code != 0 {
		return fmt.Errorf("%s rejected the message: code %d: %s", typ, *code, msg)
	}
	return nil
}

func readSecret(path string) (string, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return "", err
	}
	v := strings.TrimSpace(string(raw))
	if v == "" {
		return "", fmt.Errorf("%s is empty", path)
	}
	return v, nil
}

// feishuSign 是飞书自定义机器人的签名：以 "timestamp\nsecret" 为密钥对空串做 HMAC-SHA256。
// 时间戳超过一小时即失效，因此每次投递重算。
func feishuSign(secret string, ts int64) (string, string) {
	stamp := strconv.FormatInt(ts, 10)
	mac := hmac.New(sha256.New, []byte(stamp+"\n"+secret))
	return stamp, base64.StdEncoding.EncodeToString(mac.Sum(nil))
}
