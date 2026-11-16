package contract

import (
	"fmt"

	"google.golang.org/protobuf/proto"

	"github.com/scclabs/nodeferry/internal/nodefacts"
	"github.com/scclabs/nodeferry/internal/wire"
)

// 本文件是"动作 + 结构体"与"动作 + 字节"之间的唯一翻译层：hub 下发前调 EncodeArgs，
// agent 收到后调 DecodeArgs；反过来一端 EncodeResult、另一端 DecodeResult。
//
// 类型不匹配一律报错、绝不"尽力而为"：把 reset 的结果当 prep 的结果解出来，在人家看着
// 报告说"prep 成功了"的时候，节点其实刚被清空——这类事故不需要恶意，只需要一次宽容。

// EncodeArgs 把某个动作的参数编码成 Envelope.Payload。
func EncodeArgs(a Action, args any) ([]byte, error) {
	msg, err := argsMessage(a, args)
	if err != nil {
		return nil, err
	}
	payload, err := proto.Marshal(msg)
	if err != nil {
		return nil, fmt.Errorf("action %s: failed to serialize arguments: %w", a, err)
	}
	return payload, nil
}

// DecodeArgs 把 Envelope.Payload 解回该动作的参数值。
func DecodeArgs(a Action, payload []byte) (any, error) {
	msg, err := newArgsMessage(a)
	if err != nil {
		return nil, err
	}
	if err := proto.Unmarshal(payload, msg); err != nil {
		return nil, fmt.Errorf("action %s: failed to deserialize arguments: %w", a, err)
	}
	return argsFromMessage(a, msg)
}

// EncodeResult 把某个动作的结果编码成 Envelope.Payload。
func EncodeResult(a Action, result any) ([]byte, error) {
	msg, err := resultMessage(a, result)
	if err != nil {
		return nil, err
	}
	payload, err := proto.Marshal(msg)
	if err != nil {
		return nil, fmt.Errorf("action %s: failed to serialize result: %w", a, err)
	}
	return payload, nil
}

// DecodeResult 把 Envelope.Payload 解回该动作的结果值。
func DecodeResult(a Action, payload []byte) (any, error) {
	msg, err := newResultMessage(a)
	if err != nil {
		return nil, err
	}
	if err := proto.Unmarshal(payload, msg); err != nil {
		return nil, fmt.Errorf("action %s: failed to deserialize result: %w", a, err)
	}
	return resultFromMessage(a, msg)
}

// ZeroResult 返回该动作结果类型的零值。
func ZeroResult(a Action) any {
	switch a {
	case ActionFacts:
		return nodefacts.Facts{}
	case ActionPrep:
		return PrepResult{}
	case ActionCutover:
		return CutoverResult{}
	case ActionJoin:
		return JoinResult{}
	case ActionVerify:
		return VerifyResult{}
	case ActionReset:
		return ResetResult{}
	default:
		return nil
	}
}

// argsMessage 把领域参数值转成线格式 message。
func argsMessage(a Action, args any) (proto.Message, error) {
	switch a {
	case ActionFacts:
		v, ok := args.(FactsArgs)
		if !ok {
			return nil, fmt.Errorf("action %s: argument type is %T, expected %T", a, args, v)
		}
		return &wire.FactsArgs{}, nil
	case ActionPrep:
		v, ok := args.(PrepArgs)
		if !ok {
			return nil, fmt.Errorf("action %s: argument type is %T, expected %T", a, args, v)
		}
		return prepArgsToWire(v), nil
	case ActionCutover:
		v, ok := args.(CutoverArgs)
		if !ok {
			return nil, fmt.Errorf("action %s: argument type is %T, expected %T", a, args, v)
		}
		return cutoverArgsToWire(v), nil
	case ActionJoin:
		v, ok := args.(JoinArgs)
		if !ok {
			return nil, fmt.Errorf("action %s: argument type is %T, expected %T", a, args, v)
		}
		return joinArgsToWire(v), nil
	case ActionVerify:
		v, ok := args.(VerifyArgs)
		if !ok {
			return nil, fmt.Errorf("action %s: argument type is %T, expected %T", a, args, v)
		}
		return verifyArgsToWire(v), nil
	case ActionReset:
		v, ok := args.(ResetArgs)
		if !ok {
			return nil, fmt.Errorf("action %s: argument type is %T, expected %T", a, args, v)
		}
		return resetArgsToWire(v), nil
	default:
		return nil, fmt.Errorf("action %q is not in the allowlist (%s)", a, actionList())
	}
}

// resultMessage 把领域结果值转成线格式 message。
func resultMessage(a Action, result any) (proto.Message, error) {
	switch a {
	case ActionFacts:
		v, ok := result.(nodefacts.Facts)
		if !ok {
			return nil, fmt.Errorf("action %s: result type is %T, expected %T", a, result, v)
		}
		return factsToWire(v), nil
	case ActionPrep:
		v, ok := result.(PrepResult)
		if !ok {
			return nil, fmt.Errorf("action %s: result type is %T, expected %T", a, result, v)
		}
		return prepResultToWire(v), nil
	case ActionCutover:
		v, ok := result.(CutoverResult)
		if !ok {
			return nil, fmt.Errorf("action %s: result type is %T, expected %T", a, result, v)
		}
		return cutoverResultToWire(v), nil
	case ActionJoin:
		v, ok := result.(JoinResult)
		if !ok {
			return nil, fmt.Errorf("action %s: result type is %T, expected %T", a, result, v)
		}
		return joinResultToWire(v), nil
	case ActionVerify:
		v, ok := result.(VerifyResult)
		if !ok {
			return nil, fmt.Errorf("action %s: result type is %T, expected %T", a, result, v)
		}
		return verifyResultToWire(v), nil
	case ActionReset:
		v, ok := result.(ResetResult)
		if !ok {
			return nil, fmt.Errorf("action %s: result type is %T, expected %T", a, result, v)
		}
		return resetResultToWire(v), nil
	default:
		return nil, fmt.Errorf("action %q is not in the allowlist (%s)", a, actionList())
	}
}

// newArgsMessage 返回该动作参数的空 message（解码入口）。
func newArgsMessage(a Action) (proto.Message, error) {
	switch a {
	case ActionFacts:
		return &wire.FactsArgs{}, nil
	case ActionPrep:
		return &wire.PrepArgs{}, nil
	case ActionCutover:
		return &wire.CutoverArgs{}, nil
	case ActionJoin:
		return &wire.JoinArgs{}, nil
	case ActionVerify:
		return &wire.VerifyArgs{}, nil
	case ActionReset:
		return &wire.ResetArgs{}, nil
	default:
		return nil, fmt.Errorf("action %q is not in the allowlist (%s)", a, actionList())
	}
}

// newResultMessage 返回该动作结果的空 message（解码入口）。
func newResultMessage(a Action) (proto.Message, error) {
	switch a {
	case ActionFacts:
		return &wire.Facts{}, nil
	case ActionPrep:
		return &wire.PrepResult{}, nil
	case ActionCutover:
		return &wire.CutoverResult{}, nil
	case ActionJoin:
		return &wire.JoinResult{}, nil
	case ActionVerify:
		return &wire.VerifyResult{}, nil
	case ActionReset:
		return &wire.ResetResult{}, nil
	default:
		return nil, fmt.Errorf("action %q is not in the allowlist (%s)", a, actionList())
	}
}

func argsFromMessage(a Action, msg proto.Message) (any, error) {
	switch a {
	case ActionFacts:
		return FactsArgs{}, nil
	case ActionPrep:
		return prepArgsFromWire(msg.(*wire.PrepArgs)), nil
	case ActionCutover:
		return cutoverArgsFromWire(msg.(*wire.CutoverArgs)), nil
	case ActionJoin:
		return joinArgsFromWire(msg.(*wire.JoinArgs)), nil
	case ActionVerify:
		return verifyArgsFromWire(msg.(*wire.VerifyArgs)), nil
	case ActionReset:
		return resetArgsFromWire(msg.(*wire.ResetArgs)), nil
	default:
		return nil, fmt.Errorf("action %q is not in the allowlist (%s)", a, actionList())
	}
}

func resultFromMessage(a Action, msg proto.Message) (any, error) {
	switch a {
	case ActionFacts:
		return factsFromWire(msg.(*wire.Facts)), nil
	case ActionPrep:
		return prepResultFromWire(msg.(*wire.PrepResult)), nil
	case ActionCutover:
		return cutoverResultFromWire(msg.(*wire.CutoverResult)), nil
	case ActionJoin:
		return joinResultFromWire(msg.(*wire.JoinResult)), nil
	case ActionVerify:
		return verifyResultFromWire(msg.(*wire.VerifyResult)), nil
	case ActionReset:
		return resetResultFromWire(msg.(*wire.ResetResult)), nil
	default:
		return nil, fmt.Errorf("action %q is not in the allowlist (%s)", a, actionList())
	}
}
