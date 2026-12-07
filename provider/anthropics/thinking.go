package anthropics

import (
	"strings"

	"github.com/anthropics/anthropic-sdk-go"

	"github.com/cago-frame/agents/provider"
)

// claudeVersion 从模型 ID 里解析 Claude 的主/次版本号，用来决定思考参数的形态。
//
// 兼容的写法：claude-3-7-sonnet-20250219、claude-sonnet-4-20250514、claude-opus-4-1、
// claude-opus-4.7、claude-opus-5-5、anthropic/claude-sonnet-4-6（网关前缀）、
// us.anthropic.claude-sonnet-4-5-20250929-v1:0（Bedrock）、claude-sonnet-4-5@20250929（Vertex）。
// 日期段（8 位数字）不算版本号；解析不出时 ok=false。
func claudeVersion(model string) (major, minor int, ok bool) {
	m := strings.ToLower(model)
	idx := strings.Index(m, "claude-")
	if idx < 0 {
		return 0, 0, false
	}
	tokens := strings.FieldsFunc(m[idx+len("claude-"):], func(r rune) bool {
		return r == '-' || r == '.' || r == '@' || r == ':' || r == '_'
	})
	for i, tok := range tokens {
		n, short := smallNumber(tok)
		if !short {
			if isDigits(tok) {
				// 先遇到日期之类的长数字，说明这里没有版本号。
				return 0, 0, false
			}
			continue // opus / sonnet / haiku / fable 等家族名
		}
		major = n
		if i+1 < len(tokens) {
			if mn, ok := smallNumber(tokens[i+1]); ok {
				minor = mn
			}
		}
		return major, minor, true
	}
	return 0, 0, false
}

// smallNumber 只接受 1~2 位纯数字（版本号段）；日期等长数字返回 false。
func smallNumber(s string) (int, bool) {
	if len(s) == 0 || len(s) > 2 || !isDigits(s) {
		return 0, false
	}
	n := 0
	for _, r := range s {
		n = n*10 + int(r-'0')
	}
	return n, true
}

func isDigits(s string) bool {
	if s == "" {
		return false
	}
	for _, r := range s {
		if r < '0' || r > '9' {
			return false
		}
	}
	return true
}

func versionAtLeast(major, minor, wantMajor, wantMinor int) bool {
	return major > wantMajor || (major == wantMajor && minor >= wantMinor)
}

// applyThinking 把统一的 ThinkingConfig 翻译成 Anthropic 请求参数：
//   - Claude 4.6 及以后：thinking={type:"adaptive"} + output_config.effort。4.7 起
//     budget_tokens 会被 400 拒绝；xhigh 档 4.7 起才有，4.6 上降为 high；4.7 起思考内容
//     默认不回传（display=omitted），这里显式要摘要，否则流里只有空的 thinking 块。
//   - 4.6 之前的 Claude，以及解析不出版本的模型（Anthropic 兼容网关上的 GLM / Kimi /
//     DeepSeek 等，它们实现的是原始的 enabled+budget_tokens 形态）：沿用 budget_tokens。
func applyThinking(params *anthropic.MessageNewParams, cfg *provider.ThinkingConfig, model string, maxTokens int64) {
	major, minor, ok := claudeVersion(model)
	if !ok || !versionAtLeast(major, minor, 4, 6) {
		params.Thinking = buildThinking(cfg, maxTokens)
		return
	}
	adaptive := anthropic.ThinkingConfigAdaptiveParam{}
	if versionAtLeast(major, minor, 4, 7) {
		// SDK v1.26 还没有 Display 字段，按 API 字段名直接带上。
		adaptive.SetExtraFields(map[string]any{"display": "summarized"})
	}
	params.Thinking = anthropic.ThinkingConfigParamUnion{OfAdaptive: &adaptive}
	if effort := adaptiveEffort(cfg.Effort, versionAtLeast(major, minor, 4, 7)); effort != "" {
		params.OutputConfig.Effort = effort
	}
}

// adaptiveEffort 映射 output_config.effort。未知档位不发，交给服务端默认值。
func adaptiveEffort(e provider.ThinkingEffort, supportsXHigh bool) anthropic.OutputConfigEffort {
	switch e {
	case provider.ThinkingLow:
		return anthropic.OutputConfigEffortLow
	case provider.ThinkingMedium:
		return anthropic.OutputConfigEffortMedium
	case provider.ThinkingHigh:
		return anthropic.OutputConfigEffortHigh
	case provider.ThinkingXHigh:
		if !supportsXHigh {
			return anthropic.OutputConfigEffortHigh
		}
		return anthropic.OutputConfigEffort("xhigh")
	case provider.ThinkingMax:
		return anthropic.OutputConfigEffortMax
	default:
		return ""
	}
}
