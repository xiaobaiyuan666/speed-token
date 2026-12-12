package gateway

import (
	"fmt"

	"speedtoken/server/internal/platform/enum"
	"speedtoken/server/internal/platform/httpx"
)

// 按卖家声明的上下文长度 / 最大输出排除挂牌。
//
// listings.declared_context_len / declared_max_output 是卖家承诺值（可空 = 没声明、不限）。平台不单独实测这两项，
// 但路由时按它执行：请求里给了输出上限（max_tokens / max_completion_tokens / Responses 的 max_output_tokens）且超过某挂牌声明的
// 最大输出时不选它；平台计数的输入 token 超过某挂牌声明的上下文长度时不选它（计数被跳过时 inCount 是已计入的下限，超了一定超）。
// 位置与按能力路由相同（smartPlanEx 里能力那一道之后；自定义路由逐个跳过）；筛空时 503 写明是哪一项限制，不悄悄放宽。
// 「模型名@短码」指定的挂牌装不下时直接 400 invalid_request 说明该挂牌的声明值，不转发（改小请求或换挂牌）。
// 没给输出上限的请求不按声明最大输出筛（上游按自己的默认值截断）。
// 向量、重排（enum.IsEmbedLike）不按声明上下文长度筛：它们声明的上下文长度是「单条输入」上限，
// 而平台计数 inCount 是整批 input[]（重排为 query + 全部 documents）的合计，拿合计比单条上限会把正常的批量调用误排除；
// 单条超长由上游自己报错。

// limitOK 判断挂牌声明的上限能否装下本次请求（没声明的一律能）。
func limitOK(l *Listing, inCount, reqMax int64) bool {
	return (l.DeclaredCtx <= 0 || inCount <= l.DeclaredCtx) && (l.DeclaredMaxOut <= 0 || reqMax <= 0 || reqMax <= l.DeclaredMaxOut)
}

// maxTokensField 是本接口的输出上限字段名（文案用）。
func maxTokensField(ct int16) string {
	switch ct {
	case enum.CallResponses:
		return "max_output_tokens"
	case enum.CallMessages:
		return "max_tokens"
	}
	return "max_tokens / max_completion_tokens"
}

// limitFilter 按声明上限筛候选集；先看上下文、再看最大输出，筛空时返回是哪一项（写明请求值与候选里最大的声明值）。
func limitFilter(c []*Listing, ct int16, inCount, reqMax int64) ([]*Listing, *apiErr) {
	var maxCtx int64
	embed := enum.IsEmbedLike(ct)
	ctxOK := keepL(c, func(l *Listing) bool {
		maxCtx = max(maxCtx, l.DeclaredCtx)
		return embed || l.DeclaredCtx <= 0 || inCount <= l.DeclaredCtx
	})
	if len(ctxOK) == 0 {
		return nil, newErr(httpx.CodeNoAvailableChannel, fmt.Sprintf(
			"请求输入约 %d token，超过该模型所有可用挂牌声明的上下文长度（最大 %d）：请缩短输入；不会改走其他挂牌", inCount, maxCtx))
	}
	if reqMax <= 0 {
		return ctxOK, nil
	}
	var maxOut int64
	out := keepL(ctxOK, func(l *Listing) bool {
		maxOut = max(maxOut, l.DeclaredMaxOut)
		return l.DeclaredMaxOut <= 0 || reqMax <= l.DeclaredMaxOut
	})
	if len(out) == 0 {
		return nil, newErr(httpx.CodeNoAvailableChannel, fmt.Sprintf(
			"请求的 %s = %d 超过该模型所有可用挂牌声明的最大输出（最大 %d）：请调小输出上限；不会改走其他挂牌", maxTokensField(ct), reqMax, maxOut))
	}
	return out, nil
}

// pinnedLimitErr 是「模型名@短码」指定的挂牌装不下本次请求时的 400（不转发）。
func pinnedLimitErr(l *Listing, ct int16, inCount, reqMax int64) *apiErr {
	if !enum.IsEmbedLike(ct) && l.DeclaredCtx > 0 && inCount > l.DeclaredCtx {
		return newErr(httpx.CodeInvalidRequest, fmt.Sprintf(
			"指定的挂牌 %s 声明的上下文长度为 %d，本次请求输入约 %d token，超出：请缩短输入或改用其他挂牌", l.ShortCode, l.DeclaredCtx, inCount))
	}
	if l.DeclaredMaxOut > 0 && reqMax > l.DeclaredMaxOut {
		return newErr(httpx.CodeInvalidRequest, fmt.Sprintf(
			"指定的挂牌 %s 声明的最大输出为 %d，请求的 %s = %d 超出：请调小输出上限或改用其他挂牌", l.ShortCode, l.DeclaredMaxOut, maxTokensField(ct), reqMax))
	}
	return nil
}
