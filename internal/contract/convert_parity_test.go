package contract

import (
	"fmt"
	"reflect"
	"strings"
	"testing"
	"time"

	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/scclabs/nodeferry/internal/nodefacts"
	"github.com/scclabs/nodeferry/internal/wire"
)

// 本文件是"领域值类型 ↔ 线格式"的机械保障。
//
// 它回答的问题是：**两边还长得一样吗？** 加字段只加一边、改名、改类型、调顺序，都会红。
// 这是 U1 契约测试里最省人力的一条：不需要为每个字段写一条用例，却覆盖全部字段。

type parityPair struct {
	name   string
	domain any
	wire   any
}

func parityPairs() []parityPair {
	return []parityPair{
		{"Envelope", Envelope{}, wire.Envelope{}},
		{"RuntimeConfig", RuntimeConfig{}, wire.RuntimeConfig{}},
		{"PrepArgs", PrepArgs{}, wire.PrepArgs{}},
		{"PrepResult", PrepResult{}, wire.PrepResult{}},
		{"TargetRef", TargetRef{}, wire.TargetRef{}},
		{"JoinSpec", JoinSpec{}, wire.JoinSpec{}},
		{"CutoverArgs", CutoverArgs{}, wire.CutoverArgs{}},
		{"CutoverResult", CutoverResult{}, wire.CutoverResult{}},
		{"JoinArgs", JoinArgs{}, wire.JoinArgs{}},
		{"JoinResult", JoinResult{}, wire.JoinResult{}},
		{"VerifyExpect", VerifyExpect{}, wire.VerifyExpect{}},
		{"CheckResult", CheckResult{}, wire.CheckResult{}},
		{"VerifyArgs", VerifyArgs{}, wire.VerifyArgs{}},
		{"VerifyResult", VerifyResult{}, wire.VerifyResult{}},
		{"ResetArgs", ResetArgs{}, wire.ResetArgs{}},
		{"ResetResult", ResetResult{}, wire.ResetResult{}},
		{"ActionState", ActionState{}, wire.ActionState{}},
		{"FactsArgs", FactsArgs{}, wire.FactsArgs{}},
		{"Facts", nodefacts.Facts{}, wire.Facts{}},
		{"EnvFacts", nodefacts.EnvFacts{}, wire.EnvFacts{}},
		{"GPUFacts", nodefacts.GPUFacts{}, wire.GPUFacts{}},
	}
}

// TestFieldParity 逐对、逐字段断言两边一一对应。
func TestFieldParity(t *testing.T) {
	for _, p := range parityPairs() {
		t.Run(p.name, func(t *testing.T) {
			dt := reflect.TypeOf(p.domain)
			wt := reflect.TypeOf(p.wire)
			df := exportedFields(dt)
			wf := exportedFields(wt)
			if len(df) != len(wf) {
				t.Fatalf("field count mismatch: domain has %d (%s), wire format has %d (%s) — fields must be added on both sides together",
					len(df), fieldNames(df), len(wf), fieldNames(wf))
			}
			for i := range df {
				d, w := df[i], wf[i]
				if normName(d.Name) != normName(w.Name) {
					t.Errorf("field %d does not match: domain %s vs wire format %s", i+1, d.Name, w.Name)
					continue
				}
				if err := compatibleField(d.Type, w.Type); err != nil {
					t.Errorf("field %s: %v", d.Name, err)
				}
			}
		})
	}
}

// TestFieldParityCoversEveryAction 断言六个动作的参数/结果都被上面那张表覆盖了：
// 新增动作时忘了把新结构体加进来，会在这里红。
func TestFieldParityCoversEveryAction(t *testing.T) {
	covered := make(map[reflect.Type]bool)
	for _, p := range parityPairs() {
		covered[reflect.TypeOf(p.domain)] = true
	}
	for _, a := range AllActions {
		args := reflect.TypeOf(sampleArgs(a))
		if args == nil || !covered[args] {
			t.Errorf("action %s: argument type %v is not in the parallelism check table", a, args)
		}
		res := reflect.TypeOf(sampleResult(a))
		if res == nil || !covered[res] {
			t.Errorf("action %s: result type %v is not in the parallelism check table", a, res)
		}
	}
}

func exportedFields(t reflect.Type) []reflect.StructField {
	var out []reflect.StructField
	for i := 0; i < t.NumField(); i++ {
		f := t.Field(i)
		if f.PkgPath != "" { // 未导出字段：protobuf 运行时的 state/sizeCache/unknownFields
			continue
		}
		out = append(out, f)
	}
	return out
}

func fieldNames(fs []reflect.StructField) string {
	names := make([]string, 0, len(fs))
	for _, f := range fs {
		names = append(names, f.Name)
	}
	return strings.Join(names, ", ")
}

// normName 把两边的大小写差异归一：领域侧写 ActionID / ConfigTOML / CAFingerprint（契约里的 Go 速记），
// 线格式侧由 protoc 生成 ActionId / ConfigToml / CaFingerprint。只比小写形式，既能抓住"漏字段/改名"，
// 又不会因为 Go 命名惯例（首字母缩写）误报。
func normName(s string) string { return strings.ToLower(s) }

var timeType = reflect.TypeOf(time.Time{})

func compatibleField(dt, wt reflect.Type) error {
	switch dt.Kind() {
	case reflect.String:
		if wt == reflect.TypeOf(wire.Action(0)) {
			// 唯一的例外：动作在领域侧是可读字符串（prep），在线格式侧是 proto 枚举。
			return nil
		}
		if wt.Kind() != reflect.String {
			return fmt.Errorf("domain is string, wire format is %s", wt)
		}
	case reflect.Bool:
		if wt.Kind() != reflect.Bool {
			return fmt.Errorf("domain is bool, wire format is %s", wt)
		}
	case reflect.Int:
		if wt.Kind() != reflect.Int64 {
			return fmt.Errorf("domain is int, wire format is %s (proto side uses int64 uniformly)", wt)
		}
	case reflect.Slice:
		if wt.Kind() != reflect.Slice {
			return fmt.Errorf("domain is a slice, wire format is %s", wt)
		}
		return compatibleElem(dt.Elem(), wt.Elem())
	case reflect.Map:
		if wt.Kind() != reflect.Map {
			return fmt.Errorf("domain is a map, wire format is %s", wt)
		}
		if dt.Key().Kind() != reflect.String || wt.Key().Kind() != reflect.String {
			return fmt.Errorf("map keys must be string on both sides (domain %s, wire format %s)", dt.Key(), wt.Key())
		}
		return compatibleElem(dt.Elem(), wt.Elem())
	case reflect.Ptr:
		if dt.Elem().Kind() != reflect.Struct {
			return fmt.Errorf("domain is a pointer to %s (the contract only uses pointers for 'nullable structs')", dt.Elem())
		}
		if wt.Kind() != reflect.Ptr || wt.Elem().Kind() != reflect.Struct {
			return fmt.Errorf("domain is a struct pointer, wire format is %s", wt)
		}
	case reflect.Struct:
		if dt == timeType {
			if wt != reflect.TypeOf(&timestamppb.Timestamp{}) {
				return fmt.Errorf("domain is time.Time, wire format is %s (expected *timestamppb.Timestamp)", wt)
			}
			return nil
		}
		// 嵌套的结构体在线格式里一律是指针（proto3 的 message 语义）。
		if wt.Kind() != reflect.Ptr || wt.Elem().Kind() != reflect.Struct {
			return fmt.Errorf("domain is a nested struct, wire format is %s (expected a pointer to a struct)", wt)
		}
	default:
		return fmt.Errorf("uncovered domain type %s", dt)
	}
	return nil
}

func compatibleElem(de, we reflect.Type) error {
	switch de.Kind() {
	case reflect.String:
		if we.Kind() != reflect.String {
			return fmt.Errorf("element: domain is string, wire format is %s", we)
		}
	case reflect.Uint8: // []byte
		if we.Kind() != reflect.Uint8 {
			return fmt.Errorf("element: domain is byte, wire format is %s", we)
		}
	case reflect.Slice: // map[string][]byte 这类嵌套切片
		if we.Kind() != reflect.Slice {
			return fmt.Errorf("element: domain is a slice, wire format is %s", we)
		}
		return compatibleElem(de.Elem(), we.Elem())
	case reflect.Struct:
		if we.Kind() != reflect.Ptr || we.Elem().Kind() != reflect.Struct {
			return fmt.Errorf("element: domain is a struct, wire format is %s (expected struct pointer)", we)
		}
	case reflect.Ptr:
		if we.Kind() != reflect.Ptr {
			return fmt.Errorf("element: domain is a pointer, wire format is %s", we)
		}
	default:
		return fmt.Errorf("uncovered element type %s", de)
	}
	return nil
}
