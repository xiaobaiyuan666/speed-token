package engine

import (
	"encoding/json"
	"math"
)

// 向量与重排响应的用量：网关入账与验真探针共用同一个读取口径。
//
//	/v1/embeddings：usage.prompt_tokens（没有时 input_tokens、total_tokens）
//	/v1/rerank：上游的 usage，或引擎（hosted_vllm 转换）给的 meta.tokens.input_tokens / meta.billed_units.total_tokens

// ReadEmbedUsage 读向量、重排响应里的输入 token 数（只取输入，输出与缓存为 0）。ok = false 表示响应里没有任何用量字段。
func ReadEmbedUsage(b []byte) (Usage, bool) {
	var env struct {
		Usage *struct {
			PromptTokens *float64 `json:"prompt_tokens"`
			InputTokens  *float64 `json:"input_tokens"`
			TotalTokens  *float64 `json:"total_tokens"`
		} `json:"usage"`
		Meta *struct {
			Tokens *struct {
				InputTokens *float64 `json:"input_tokens"`
			} `json:"tokens"`
			BilledUnits *struct {
				TotalTokens *float64 `json:"total_tokens"`
				InputTokens *float64 `json:"input_tokens"`
			} `json:"billed_units"`
		} `json:"meta"`
	}
	if json.Unmarshal(b, &env) != nil {
		return Usage{}, false
	}
	var cands []*float64
	if u := env.Usage; u != nil {
		cands = append(cands, u.PromptTokens, u.InputTokens, u.TotalTokens)
	}
	if m := env.Meta; m != nil {
		if m.Tokens != nil {
			cands = append(cands, m.Tokens.InputTokens)
		}
		if m.BilledUnits != nil {
			cands = append(cands, m.BilledUnits.InputTokens, m.BilledUnits.TotalTokens)
		}
	}
	for _, p := range cands {
		if p == nil || math.IsNaN(*p) || math.IsInf(*p, 0) || *p < 0 {
			continue
		}
		// 引擎把没有用量的上游补成 0（hosted_vllm 转换的 meta.tokens.input_tokens 缺省 0）：0 视为没报，继续找下一个来源
		if *p == 0 {
			continue
		}
		return Usage{InputTokens: int64(*p)}, true
	}
	return Usage{}, false
}
