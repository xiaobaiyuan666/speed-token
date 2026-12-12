// Package upstream 是上游平台成本同步：
//
//	upstream.sync_poll（probe）：用分组 Key 只读上游倍率（/v1/sub2api/billing）、用量与余额（/v1/usage），只存数字；
//	upstream.cost_eval（worker）：改价判定与成本变动记录、自动跟随改价、亏损提醒与可选暂停 / 恢复、余额与额度提醒、开销系数刷新。
//
// 本模块不注册接口（卖家与超管接口在 asset 的 platform_*.go）。依赖方向 upcost ← pricing ← asset ← upstream。
package upstream

import (
	"context"
	"net/http"
	"time"

	"speedtoken/server/internal/app"
	"speedtoken/server/internal/automation"
	"speedtoken/server/internal/platform/outbox"
	"speedtoken/server/internal/platform/settings"
)

// 成本同步是内置规则，没有开关（原 auto_upstream_cost_sync 已删除）；卖家在分组上自己选同步方式。

// 实施细则 2.7 的三条自动化规则（都不是不利结论：规则是卖家开的，系统代执行，(3)）。
var (
	ruleSync = automation.Define(automation.Rule{Name: "upstream.cost_sync", Version: 1, Desc: "用上游平台各分组的 Key 只读上游倍率、用量与余额，发现上游改价后按卖家的设置提醒或自动跟随改价。",
		Label: "读取上游倍率、用量与余额"})
	ruleFollow = automation.Define(automation.Rule{Name: "listing_price.upstream_follow", Version: 1, Desc: "用上游平台各分组的 Key 只读上游倍率、用量与余额，发现上游改价后按卖家的设置提醒或自动跟随改价。",
		Label: "按上游成本自动跟随改价"})
	rulePause = automation.Define(automation.Rule{Name: "listing.upstream_cost_pause", Version: 1, Desc: "用上游平台各分组的 Key 只读上游倍率、用量与余额，发现上游改价后按卖家的设置提醒或自动跟随改价。",
		Label: "上游成本高于净收入时暂停挂牌（卖家开启）"})
)

// 系统设置键（迁移 20261201000101 写入默认值）。
const (
	setInterval     = "upstream_sync_interval_sec"
	setStableSec    = "upstream_follow_down_stable_sec"
	setStableReads  = "upstream_follow_down_stable_reads"
	setAlertMargin  = "upstream_loss_alert_margin_ppm"
	setPauseRatio   = "upstream_loss_pause_ratio_ppm"
	setResumeRatio  = "upstream_resume_ratio_ppm"
	resumeHold      = 30 * time.Minute // 恢复滞回：首次满足后再过 30 分钟（下一个评估窗口）仍满足
	buyerNotifyWait = time.Hour        // 暂停满 1 小时通知买家
	pauseMaxIn7d    = 2                // 7 天内自动暂停不到 2 次才暂停，第 3 次起只提醒
)

// Register 只为装配层占位：本模块没有接口。
func Register(mux *http.ServeMux, d *app.Deps) {}

// Jobs 返回本模块的定时任务（实施细则 2.6）。
func Jobs(d *app.Deps) []app.Job {
	poll, eval := time.Minute, 5*time.Minute
	if d.Config != nil && d.Config.IsDev() {
		poll, eval = 5*time.Second, 10*time.Second
	}
	return []app.Job{
		{Name: "upstream.sync_poll", Proc: app.ProcProbe, Every: poll,
			Doc: "D82：用分组 Key 只读上游倍率、用量与余额（经上游出站代理、不跟随重定向、只存数字；每个 Key 每 30 分钟一次，A19 D82 修订）",
			Run: func(ctx context.Context) error { return RunSyncPoll(ctx, d) }},
		{Name: "upstream.cost_eval", Proc: app.ProcWorker, Every: eval,
			Doc: "D82：上游改价判定与成本变动记录、自动跟随改价、亏损提醒与暂停恢复、余额与额度提醒（方案 3.7.3～3.7.7）",
			Run: func(ctx context.Context) error { return RunCostEval(ctx, d) }},
	}
}

// SyncHandlers 本模块不碰引擎。
func SyncHandlers(d *app.Deps) map[string]outbox.Handler { return nil }

func nowOf(d *app.Deps) time.Time {
	if d.Clock != nil {
		return d.Clock.Now().UTC()
	}
	return time.Now().UTC()
}

// intSetting 读整数设置；缺失、出错或 ≤ 0 时用默认值。
func intSetting(ctx context.Context, s *settings.Store, key string, def int64) int64 {
	if s == nil {
		return def
	}
	v, err := s.Int64(ctx, key)
	if err != nil || v <= 0 {
		return def
	}
	return v
}

// nonNegSetting 读可以为 0 的整数设置（如降价稳定时长：0 = 不等稳定时长，只看读取次数）；缺失、出错或 < 0 时用默认值。
// 不能用 intSetting：它把 0 当成未设置，管理员设成 0 会被悄悄换成 6 小时。
func nonNegSetting(ctx context.Context, s *settings.Store, key string, def int64) int64 {
	if s == nil {
		return def
	}
	v, err := s.Int64(ctx, key)
	if err != nil || v < 0 {
		return def
	}
	return v
}

// params 是一轮评估用到的阈值。
type params struct {
	stableSec, stableReads        int64
	alertPPM, pausePPM, resumePPM int64
	interval                      time.Duration
}

func loadParams(ctx context.Context, s *settings.Store) params {
	return params{
		stableSec:   nonNegSetting(ctx, s, setStableSec, 21600),
		stableReads: intSetting(ctx, s, setStableReads, 12),
		alertPPM:    intSetting(ctx, s, setAlertMargin, 20000),
		pausePPM:    intSetting(ctx, s, setPauseRatio, 950000),
		resumePPM:   intSetting(ctx, s, setResumeRatio, 1020000),
		interval:    time.Duration(intSetting(ctx, s, setInterval, 1800)) * time.Second,
	}
}
