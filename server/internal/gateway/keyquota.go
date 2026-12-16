package gateway

import (
	"context"
	"fmt"
	"net/http"
	"strconv"
	"time"

	"speedtoken/server/internal/keyquota"
	"speedtoken/server/internal/platform/clock"
	"speedtoken/server/internal/platform/httpx"
	"speedtoken/server/internal/platform/ids"
	"speedtoken/server/internal/platform/redisx"
)

// Key 周期额度、自定义 RPM / TPM 的网关执行。
//
// 周期额度：
//   - 周期起止与「已用」口径一律用 keyquota（K2 组的 Key 管理页、预算告警同一套）：北京时间自然日 / 周一起的自然周 / 自然月，
//     已用 = 本周期内这把 Key 已入账（billing_state = 1）的 buyer_cost 之和。
//   - 网关判断 = 已用 + 在途预留（keyres，与总额度共用同一个在途计数：同一批在途请求对两种额度都要算）≥ 周期上限 → 403 key_quota_exceeded，
//     文案写明周期与下次重置时间（北京时间）。
//   - 「已用」每次都 SUM usage_records 太重：按 Key + 周期起点缓存在 Redis（periodUsedTTL 秒），未命中从 usage_records 重算。
//     缓存期内新入账的费用要等缓存过期才计入；与总额度「请求结束释放在途预留、入账后才计入 quota_used」的缝隙同量级，
//     需要更紧时 billing 入账提交后调 InvalidatePeriodUsed 即可（不改口径）。Redis 不可用时直接查库。
//
// 自定义限速：
//   - RPM：与平台单 Key 默认限速共用同一个分钟计数，上限取两者更小（自定义只能更严，不能突破平台默认，Key 管理接口写入时也按此校验）。
//   - TPM：每分钟 token 计数，准入时计入本次平台计数的输入 token，「已计入 + 本次输入」超出上限即拒；每次尝试结束再计入输出 token
//     （上游 usage 优先，没有时用平台计数）。单次请求输入就超过 TPM 的永远过不了，按超限拒绝。
//     准入后、开始转发前被拒（无候选、余额不足、并发满、指定挂牌不可用等）的请求退回已计入的输入 token，
//     不让反复被拒的重试把自己的 TPM 用光。
//   - 都回 429 rate_limit_exceeded，Retry-After = 到下一分钟的秒数。

const periodUsedTTL = 5 * time.Second

var (
	errRateKeySpike  = newErr(httpx.CodeRateLimitExceeded, "该 API Key 因近期消费突增触发临时 RPM 上限，请核对用量或稍后重试")
	errRateKeyCustom = newErr(httpx.CodeRateLimitExceeded, "超过该 API Key 设置的每分钟请求数上限（RPM），请降低请求频率")
	errRateKeyTPM    = newErr(httpx.CodeRateLimitExceeded, "超过该 API Key 设置的每分钟 token 上限（TPM），请降低请求频率或稍后重试")
)

// periodLabel 是错误文案里的周期名。
func periodLabel(p int16) string {
	switch p {
	case keyquota.PeriodDay:
		return "今日"
	case keyquota.PeriodWeek:
		return "本周"
	case keyquota.PeriodMonth:
		return "本月"
	}
	return ""
}

// periodQuotaErr 是周期额度用尽的错误（与总额度同一个错误码 key_quota_exceeded，文案带周期与重置时间）。
func periodQuotaErr(p int16, reset time.Time) *apiErr {
	return newErr(httpx.CodeKeyQuotaExceeded, fmt.Sprintf("该 API Key %s的周期额度已用尽，将于北京时间 %s 重置：请调高周期额度、等待重置或换一个 Key",
		periodLabel(p), reset.In(clock.Shanghai).Format("2006-01-02 15:04")))
}

// periodActive：这把 Key 设了周期额度（周期非 0 且有上限）。
func (c *caller) periodActive() bool {
	return c.QuotaPeriod != keyquota.PeriodNone && c.PeriodLimit != nil
}

// reservesQuota：这把 Key 需要在途预留（设了总额度或周期额度）。
func (c *caller) reservesQuota() bool { return c.QuotaLimit != nil || c.periodActive() }

func periodUsedKey(keyID int64, period int16, start time.Time) string {
	return redisx.Key("gw", "kqused", ids.Encode(keyID), strconv.Itoa(int(period)), strconv.FormatInt(start.Unix(), 10))
}

// periodUsed 返回 Key 当前周期的已入账费用（keyquota 口径）与周期终点（下次重置时间）。先读 Redis 缓存，未命中从 usage_records 重算。
func (g *Gateway) periodUsed(ctx context.Context, keyID int64, period int16) (used int64, start, end time.Time, err error) {
	now := g.now()
	start, end = keyquota.PeriodBounds(period, now)
	if g.rdb != nil {
		if v, e := g.rdb.Get(ctx, periodUsedKey(keyID, period, start)).Int64(); e == nil {
			return v, start, end, nil
		}
	}
	used, err = keyquota.UsedBetween(ctx, g.db, keyID, start, now)
	if err != nil {
		return 0, start, end, err
	}
	if g.rdb != nil {
		if e := g.rdb.Set(ctx, periodUsedKey(keyID, period, start), used, periodUsedTTL).Err(); e != nil {
			g.log.Warn("gateway: period usage cache unavailable", "err", e)
		}
	}
	return used, start, end, nil
}

// InvalidatePeriodUsed 删掉 Key 当前各周期的「已用」缓存（入账提交后可调，让下一次网关判断立即按最新入账算）。rdb 为 nil 时什么都不做。
func InvalidatePeriodUsed(ctx context.Context, g *Gateway, keyID int64) {
	if g == nil || g.rdb == nil {
		return
	}
	now := g.now()
	keys := make([]string, 0, 3)
	for _, p := range []int16{keyquota.PeriodDay, keyquota.PeriodWeek, keyquota.PeriodMonth} {
		s, _ := keyquota.PeriodBounds(p, now)
		keys = append(keys, periodUsedKey(keyID, p, s))
	}
	g.rdb.Del(ctx, keys...)
}

// checkPeriodQuota 是链路第 6 步的周期额度判断（与总额度紧挨着）。
func (x *exchange) checkPeriodQuota() *apiErr {
	c := x.c
	if !c.periodActive() {
		return nil
	}
	used, _, end, err := x.g.periodUsed(x.ctx, c.KeyID, c.QuotaPeriod)
	if err != nil {
		x.g.log.Error("gateway: period usage failed", "key_id", ids.Format(ids.APIKey, c.KeyID), "err", err)
		return errUnavailable
	}
	if used+x.g.peek(x.ctx, "keyres:"+ids.Encode(c.KeyID)) >= *c.PeriodLimit {
		return periodQuotaErr(c.QuotaPeriod, end)
	}
	return nil
}

// minuteSlot 是分钟计数的槽位与到下一分钟的秒数（Retry-After）。
func (g *Gateway) minuteSlot() (string, int64) {
	sec := g.now().Unix()
	return strconv.FormatInt(sec/60, 10), 60 - sec%60
}

// keyRPM 返回单 Key 生效的每分钟请求上限与超限时的错误：平台、用户和临时上限取最小正值。
func (g *Gateway) keyRPM(ctx context.Context, c *caller) (int64, *apiErr) {
	limit := g.setInt(ctx, "gateway_key_rpm", defaultKeyRPM)
	reason := errRateKey
	if c.RPMLimit != nil && *c.RPMLimit > 0 && (limit <= 0 || int64(*c.RPMLimit) < limit) {
		limit, reason = int64(*c.RPMLimit), errRateKeyCustom
	}
	if c.SpikeRPM > 0 {
		// 管理员可提前关掉或收紧限速。已生效的一小时内，即使调高阈值也不放宽原临时上限。
		cap := min(c.SpikeRPM, g.setInt(ctx, "key_spike_rpm", c.SpikeRPM))
		if cap > 0 && (limit <= 0 || cap < limit) {
			return cap, errRateKeySpike
		}
	}
	return limit, reason
}

// setRetryAfter 写 Retry-After（到下一分钟的秒数），writeErr 看到已有值就不再写默认的 1。
func (x *exchange) setRetryAfter() {
	_, wait := x.g.minuteSlot()
	x.w.Header().Set("Retry-After", strconv.FormatInt(max(1, wait), 10))
}

func tpmKey(keyID int64, slot string) string { return "tpm:" + ids.Encode(keyID) + ":" + slot }

// admitTPM 在平台计数（输入）之后做 TPM 准入：本分钟已计入 + 本次输入 > 上限即拒；放行时把输入 token 计入本分钟。
func (x *exchange) admitTPM() *apiErr {
	c := x.c
	if c.TPMLimit == nil || *c.TPMLimit <= 0 || x.g.rdb == nil {
		return nil
	}
	limit := int64(*c.TPMLimit)
	slot, _ := x.g.minuteSlot()
	k := tpmKey(c.KeyID, slot)
	in := max(x.inCount, 0)
	if in == 0 {
		if x.g.peek(x.ctx, k) >= limit {
			return errRateKeyTPM
		}
		return nil
	}
	if in > limit {
		return errRateKeyTPM
	}
	ok, release := x.g.acquire(x.ctx, k, in, limit)
	if !ok {
		return errRateKeyTPM
	}
	// 开始转发后计数不释放（分钟槽位随 TTL 过期）；转发前就被拒时由 proxy 调 tpmRelease 退回
	x.tpmRelease = release
	return nil
}

// noteTPMOutput 在一次尝试结束后把输出 token 计入本分钟（只对设了 TPM 的 Key）。
func (x *exchange) noteTPMOutput(m *Meter) {
	c := x.c
	if c == nil || c.TPMLimit == nil || x.g.rdb == nil || m == nil {
		return
	}
	var out int64
	switch {
	case m.UpstreamOut != nil:
		out = *m.UpstreamOut
	case m.OutCount != nil:
		out = *m.OutCount
	}
	if out <= 0 {
		return
	}
	slot, _ := x.g.minuteSlot()
	x.g.acquire(context.WithoutCancel(x.ctx), tpmKey(c.KeyID, slot), out, 0)
}

// retryAfterHeader 给非 exchange 的处理函数（Key 查询接口）写 Retry-After。
func (g *Gateway) retryAfterHeader(w http.ResponseWriter) {
	_, wait := g.minuteSlot()
	w.Header().Set("Retry-After", strconv.FormatInt(max(1, wait), 10))
}
