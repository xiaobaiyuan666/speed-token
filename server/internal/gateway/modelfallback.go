package gateway

import (
	"context"

	"speedtoken/server/internal/platform/settings"
)

// 跨模型回退链：并进 Key 级自定义路由，每个模型可配 1～2 个备用模型
// （apikey.RouteModel.FallbackModels，写入时已校验同类型、在 Key 的可用模型范围内）。
//
//   - 什么时候换：本模型一个可用候选都没有（任何一道硬约束、偏好、能力筛空），或者本模型的尝试都失败了且失败可重试
//     （与网关层切换挂牌同一套条件：还没向买家写出字节、请求体不超过 replay_max_bytes、首字节前累计不超过 20 秒）。
//   - 换过去的模型同样走完全部约束（Key 可用模型范围、只用官方直连 / 自营、赠金、路由偏好、能力、输出上限），
//     有它自己的自定义路由就按它，否则智能路由；中途换时重新做余额预检（rebudget）。备用模型自己的回退链不再展开（只一层）。
//   - 换了以后：响应头 X-ST-Model-Fallback 写实际模型，响应体里的 model 写实际模型，用量记录 model_code 是实际模型，
//     按实际命中的挂牌价格计费；平台计数按实际模型的分词口径重数。
//   - 「模型名@短码」指定挂牌的请求不走回退链（买家明确指定了挂牌）。

// modelState 是换模型前要保存、换不成时要恢复的状态。
type modelState struct {
	model                  *Model
	clean                  respCleaner
	inCount                int64
	inSkip, inUncal        bool
	affKey, affinity, from string
	affListing             int64
}

func (x *exchange) saveModel() modelState {
	return modelState{model: x.model, clean: x.clean, inCount: x.inCount, inSkip: x.inSkip, inUncal: x.inUncal,
		affKey: x.affKey, affinity: x.affinity, from: x.fbFrom, affListing: x.affListing}
}

func (x *exchange) restoreModel(s modelState) {
	x.model, x.clean, x.inCount, x.inSkip, x.inUncal = s.model, s.clean, s.inCount, s.inSkip, s.inUncal
	x.affKey, x.affinity, x.fbFrom, x.affListing = s.affKey, s.affinity, s.from, s.affListing
}

// nextModelPlan 按回退链顺序找下一个能出方案的备用模型，成功时 x.model 已换成它并返回它的方案。
// accept 非空时方案还要过它（中途换时的余额预检），不过就恢复原状态试下一个。
func (x *exchange) nextModelPlan(reason string, accept func(*plan) bool) (*plan, bool) {
	for x.fbIdx < len(x.fbModels) {
		code := x.fbModels[x.fbIdx]
		x.fbIdx++
		m := x.sn.models[code]
		switch {
		case m == nil, m.Code == x.model.Code, m.Kind != x.model.Kind, !x.c.allows(code):
			continue
		case x.reqMax > 0 && m.MaxOutput > 0 && x.reqMax > m.MaxOutput:
			continue // 买家要的输出上限超过备用模型的上限
		}
		saved := x.saveModel()
		from := x.fbFrom
		if from == "" {
			from = x.model.Code
		}
		x.model, x.clean, x.fbFrom = m, newRespCleaner(m.Code), from
		x.countInput()
		x.affKey, x.affinity, x.affListing = x.affinityKey(), "", 0
		pl, e := x.defaultPlan(nil)
		if e == nil && (accept == nil || accept(pl)) {
			if saved.from == "" {
				x.fbReason = reason
			}
			x.applyAffinity(pl)
			return pl, true
		}
		x.restoreModel(saved)
	}
	return nil, false
}

// compositeWeights 是「价格优先」排序用的综合单价权重（系统设置 composite_price_weights，默认 3:1，同市场比价口径）。
func (g *Gateway) compositeWeights(ctx context.Context) (in, out int64) {
	in, out = 3, 1
	if g.settings == nil {
		return
	}
	var w struct {
		In  int64 `json:"in"`
		Out int64 `json:"out"`
	}
	if err := g.settings.Get(ctx, settings.CompositePriceWeights, &w); err == nil && w.In >= 0 && w.Out >= 0 && w.In+w.Out > 0 && w.In <= 1000 && w.Out <= 1000 {
		in, out = w.In, w.Out
	}
	return
}
