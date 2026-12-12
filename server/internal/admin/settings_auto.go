package admin

import (
	"net/http"

	"speedtoken/server/internal/automation"
	"speedtoken/server/internal/platform/httpx"
)

// 管理端的系统内置规则只读清单，GET /api/admin/settings/automation（仅超管）。
//
// 自动化是流程本身，不是开关。全部规则内置、默认执行，这里没有开关、不能改，只列出每条规则做了什么、
// 今天与近 7 天系统处理了多少件、因反复出现或单日熔断转人工多少件、最近一次在什么时候；另给三组资金类单日熔断当天的情况与
// 「反复出现」的判定口径。金额上限、天数等阈值仍是系统设置参数，在「业务规则」页签修改（必填原因、写审计）。

// builtinRules 是 GET /api/admin/settings/automation 的响应。
type builtinRules struct {
	Rules        []automation.RuleSummary  `json:"rules"`
	Breakers     []automation.BreakerState `json:"breakers"`
	RepeatWindow int64                     `json:"repeat_window_days"`
	RepeatMax    int64                     `json:"repeat_max"`
	DoneToday    int64                     `json:"done_today"`
	Done7d       int64                     `json:"done_7d"`
	Manual7d     int64                     `json:"manual_7d"`
}

func (h *handler) getAutomationPanel(w http.ResponseWriter, r *http.Request) error {
	ctx := r.Context()
	now := h.now()
	out := builtinRules{}
	var err error
	if out.Rules, err = automation.RuleSummaries(ctx, h.d.DB, now); err != nil {
		return err
	}
	if out.Breakers, err = automation.Breakers(ctx, h.d.DB, h.d.Settings, now); err != nil {
		return err
	}
	out.RepeatWindow, out.RepeatMax = automation.RepeatParams(ctx, h.d.Settings)
	for _, rl := range out.Rules {
		out.DoneToday += rl.DoneToday
		out.Done7d += rl.Done7d
		out.Manual7d += rl.Manual7d
	}
	httpx.OK(w, out)
	return nil
}
