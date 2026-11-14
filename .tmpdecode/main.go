package main

import (
	"bufio"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"os"

	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/proto"

	"github.com/scclabs/nodeferry/internal/wire"
)

// 一次性工具：把节点进度账里的 result（protobuf 的 base64）解成 protojson，供验收记录引用。
// 用完即删，不进版本库。
func main() {
	sc := bufio.NewScanner(os.Stdin)
	sc.Buffer(make([]byte, 1<<20), 1<<20)
	for sc.Scan() {
		var rec struct {
			ActionID string `json:"actionId"`
			Action   string `json:"action"`
			State    string `json:"state"`
			Result   string `json:"result"`
		}
		if err := json.Unmarshal(sc.Bytes(), &rec); err != nil {
			fmt.Fprintln(os.Stderr, "解析记录失败:", err)
			os.Exit(1)
		}
		if rec.Result == "" {
			continue
		}
		raw, err := base64.StdEncoding.DecodeString(rec.Result)
		if err != nil {
			fmt.Fprintln(os.Stderr, "base64 解码失败:", err)
			os.Exit(1)
		}
		if rec.State != "succeeded" {
			fmt.Printf("# %s %s %s: %s\n", rec.ActionID, rec.Action, rec.State, string(raw))
			continue
		}
		var m proto.Message
		switch rec.Action {
		case "facts":
			m = &wire.Facts{}
		case "prep":
			m = &wire.PrepResult{}
		case "cutover":
			m = &wire.CutoverResult{}
		case "join":
			m = &wire.JoinResult{}
		case "verify":
			m = &wire.VerifyResult{}
		case "reset":
			m = &wire.ResetResult{}
		default:
			fmt.Printf("# %s %s %s: %s\n", rec.ActionID, rec.Action, rec.State, string(raw))
			continue
		}
		if err := proto.Unmarshal(raw, m); err != nil {
			fmt.Fprintln(os.Stderr, "protobuf 解码失败:", err)
			os.Exit(1)
		}
		out, err := (protojson.MarshalOptions{Multiline: true, Indent: "  ", EmitUnpopulated: false}).Marshal(m)
		if err != nil {
			fmt.Fprintln(os.Stderr, "protojson 失败:", err)
			os.Exit(1)
		}
		fmt.Printf("# %s\n%s\n", rec.ActionID, out)
	}
}
