package gateway

import (
	"encoding/json"
	"net/http"
	"net/url"
	"strconv"
	"strings"

	"speedtoken/server/internal/platform/auth"
	"speedtoken/server/internal/platform/enum"
	"speedtoken/server/internal/platform/httpx"
	"speedtoken/server/internal/platform/ids"
)

// 只公开本模型的即时汇总。候选卖家按买家路由可见身份去重，不能由计数推断上游是否独立。
type routeSummary struct {
	Listings            int        `json:"listings"`
	Sellers             int        `json:"sellers"`
	BackupListings      int        `json:"backup_listings"`
	OtherSellers        int        `json:"other_sellers"`
	Unconfirmed         int        `json:"unconfirmed,omitempty"`
	Cooling             int        `json:"cooling,omitempty"`      // 本次预检已避开
	CoolingKept         int        `json:"cooling_kept,omitempty"` // 唯一供给、全部冷却或自定义路由原样保留
	CoolingCheckSeconds int        `json:"cooling_check_seconds,omitempty"`
	Recovering          int        `json:"recovering,omitempty"`
	CoolingShared       bool       `json:"cooling_shared,omitempty"`
	CoolingMixed        bool       `json:"cooling_mixed,omitempty"`
	CoolingDue          int        `json:"cooling_due,omitempty"`
	CoolingProbation    int        `json:"cooling_probation,omitempty"`
	PinnedRecovery      string     `json:"pinned_recovery,omitempty"`
	PinnedCooling       bool       `json:"pinned_cooling,omitempty"`
	PinConflict         bool       `json:"pin_conflict,omitempty"`
	BackupError         string     `json:"backup_error,omitempty"`
	ErrorCode           httpx.Code `json:"error_code,omitempty"`
	Message             string     `json:"message,omitempty"`
	Help                string     `json:"help,omitempty"`
}

func previewError(e *apiErr) routeSummary {
	return routeSummary{ErrorCode: e.Code, Message: e.Message, Help: helpOf(e)}
}

// 预检只接收请求规模和能力开关，不接收提示词。留空表示不按该条件筛选。
func (x *exchange) previewRequirements(q url.Values) error {
	for name, values := range q {
		if len(values) != 1 {
			return httpx.BadRequest("请勿重复提交预检条件")
		}
		v := values[0]
		switch name {
		case "model", "call_type", "fallback":
			continue
		case "input_tokens", "max_tokens":
			n, err := strconv.ParseUint(v, 10, 31)
			if err != nil || n == 0 {
				return httpx.BadRequest("输入量和输出上限须为正整数")
			}
			if name == "input_tokens" {
				x.inCount = int64(n)
			} else {
				field := "max_tokens"
				if x.ct == enum.CallResponses {
					field = "max_output_tokens"
				}
				x.body[field] = json.RawMessage(strconv.FormatUint(n, 10))
				x.reqMax = int64(n)
			}
		case "tools", "vision", "json", "stream":
			if v != "1" {
				return httpx.BadRequest("请核对能力选项")
			}
		default:
			return httpx.BadRequest("未知的预检条件")
		}
		if enum.IsEmbedLike(x.ct) {
			return httpx.BadRequest("向量和重排接口不支持对话参数")
		}
	}
	x.stream = q.Has("stream")
	x.caps = needCaps{tools: q.Has("tools"), vision: q.Has("vision"), json: q.Has("json")}
	return nil
}

// 未核实的能力与未声明的长度仍可能入选，不能把它们描述为已确认支持。
func (x *exchange) unconfirmed(l *Listing) bool {
	return x.inCount > 0 && l.DeclaredCtx <= 0 || x.reqMax > 0 && l.DeclaredMaxOut <= 0 ||
		x.caps.tools && l.CapTools != capVerified || x.caps.vision && l.CapVision != capVerified ||
		x.caps.json && l.CapJSON != capVerified
}

// GET 不发试调，不触碰 Key 最后使用时间、限流、预算预留、计量和切换记录。
func (g *Gateway) routePreview(w http.ResponseWriter, r *http.Request) error {
	w.Header().Set("Cache-Control", "private, no-store")
	uid, ok := auth.UserID(r.Context())
	if !ok {
		return httpx.E(httpx.CodeUnauthorized, "请先登录")
	}
	kid, err := ids.Parse(ids.APIKey, r.PathValue("id"))
	if err != nil {
		return httpx.NotFound("未找到该 Key")
	}
	q, err := url.ParseQuery(r.URL.RawQuery)
	if err != nil {
		return httpx.BadRequest("请核对预检条件")
	}
	name := strings.TrimSpace(q.Get("model"))
	ct, err := enum.ParseCallType(q.Get("call_type"))
	fallback := q.Get("fallback")
	if name == "" || len(name) > 200 || err != nil || (fallback != "" && fallback != "smart") {
		return httpx.BadRequest("请核对模型名、接口和备选方式")
	}
	c, e := g.readCaller(r.Context(), nil, uid, kid)
	if e == errKeyInvalid {
		return httpx.NotFound("未找到该 Key")
	}
	if e != nil {
		httpx.OK(w, previewError(e))
		return nil
	}
	raw, _ := json.Marshal(name)
	x := &exchange{ctx: r.Context(), g: g, c: c, ct: ct, start: g.now(), officialOnly: c.officialOnly(),
		body: map[string]json.RawMessage{"model": raw}, fallbackSmart: fallback == "smart"}
	if err := x.previewRequirements(q); err != nil {
		return err
	}
	httpx.OK(w, x.supplySummary())
	return nil
}

// 与首次转发使用同一套输入成本预估。只读取预算，不预留额度、占并发或发起上游调用。
func (x *exchange) previewPlan(p *plan, out *routeSummary) *apiErr {
	if _, e := x.budgetFor(p); e != nil {
		return e
	}
	if e := x.checkLiveListings(p); e != nil {
		return e
	}
	x.selectLine(p, out)
	return nil
}

func (x *exchange) supplySummary() routeSummary {
	if e := x.prepareModel(); e != nil {
		return previewError(e)
	}
	if e := x.checkModelKind(); e != nil {
		return previewError(e)
	}
	if _, _, e := x.checkAllowance(); e != nil {
		return previewError(e)
	}
	if x.reqMax > 0 {
		if _, e := x.requestedMaxTokens(); e != nil {
			return previewError(e)
		}
	}
	var out routeSummary
	var exclude map[int64]bool
	if l := x.pinned; l != nil {
		if e := x.checkPinned(); e != nil {
			return previewError(e)
		}
		if e := x.previewPlan(&plan{pinned: l, prices: []*Listing{l}}, &out); e != nil {
			return previewError(e)
		}
		out.Listings, out.Sellers = 1, 1
		// 指定挂牌的真实调用跳过能力偏好，预检单独提示冲突，不擅自更换报价。
		out.PinConflict = x.caps.unsupported(l) != nil
		if !out.PinConflict && x.unconfirmed(l) {
			out.Unconfirmed++
		}
		if !x.fallbackSmart {
			return out
		}
		exclude = map[int64]bool{l.ID: true}
	}

	p, e := x.defaultPlan(exclude)
	if e == nil {
		e = x.previewPlan(p, &out)
		// 与 forwardLoop 一致，指定报价已切换过一次时不再切换方案。
		for e == errAllBlocked && x.pinned == nil && p.canReplan() {
			next, err := x.remainingPlan(p)
			if err != nil {
				break
			}
			p = next
			e = x.previewPlan(p, &out)
		}
	}
	if e != nil {
		if x.pinned == nil {
			return previewError(e)
		}
		// 此处的错误仅针对已排除指定报价的候选集，不能提示整个模型停售。
		switch e {
		case errNoListing, errAllBlocked:
			out.BackupError = "除指定报价外，当前条件下没有其他可用报价"
		case errNoNative:
			out.BackupError = "其他报价不支持所选的原生协议"
		default:
			out.BackupError = e.Message
		}
		return out
	}
	sellers := make(map[int64]bool)
	for _, l := range p.cands {
		sellers[l.RouteSellerID] = true
		if x.unconfirmed(l) {
			out.Unconfirmed++
		}
	}
	if x.pinned == nil {
		out.Listings, out.Sellers = len(p.cands), len(sellers)
	} else {
		delete(sellers, x.pinned.RouteSellerID)
		out.BackupListings, out.OtherSellers = len(p.cands), len(sellers)
	}
	return out
}
