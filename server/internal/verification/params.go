package verification

import (
	"context"
	"encoding/json"

	"speedtoken/server/internal/platform/settings"
)

// params 是本模块用到的系统设置。键缺失时用默认值（不让一个缺失的键拖垮探针进程）。
type params struct {
	VerifyDailyMax        int64 // 卖家申请重新验真，每 listing 每 24 小时
	SelfTestDailyMax      int64
	ProbeDailyBudget      int64 // 微元，每 listing 每日例行探针预算
	VerifyTokenBudget     int64 // 单次验真 token 上限
	FingerprintDaily      int64 // 每日指纹抽检次数
	TolInPPM, TolOutPPM   int64
	TolRatioExtraPPM      int64
	AbsFloor              int64
	TTFTMaxMs             int64
	AllowedPorts          []int
	LowPriceWatchDays     int64
	SuspiciousDiscountPPM int64
	DNSChangeAlert        int64

	SpeedOutlierPPM    int64
	IDUniquenessN      int64
	RateProbeSeconds   int64
	ChannelWaitMinutes int64
	FullIntervalDays   int64
	LivenessMinutes    int64
	RetestMaxMinutes   int64
	LongCtxMaxTokens   int64
	TokenizerTolPPM    int64
	FingerprintWeights map[string]int64
	ConnectTimeoutSecs int64
	StreamTimeoutSecs  int64

	// 附加提示词
	OverheadMinTokens        int64 // 实测附加量低于它按 0（纯净）
	OverheadIncreasePausePPM int64 // 最近实测高于基线该比例（20%）
	OverheadIncreaseAbs      int64 // 且多出至少这么多 token，判「明显变大」
	// 附加量分布与缓存折算
	OverheadUnstableAbs int64 // max − min ≥ max(abs, ppm × max) 判「附加量不固定」
	OverheadUnstablePPM int64
	OverheadWindowDays  int64 // 探活观测、买家流量缓存命中的滚动窗口
	OverheadCacheMinN   int64 // 买家流量样本少于它时缓存命中比例取探活或验真值
	OverheadCacheLiveN  int64 // 流量不足时探活样本达到它才用探活中位数
	OverheadBuyerCheckN int64 // buyer 承担挂牌整体核对的最少流量样本
	MeterUncalSharePPM  int64 // 没拟合内容占比上限（拟合时记进 fit.share_limit_ppm，网关按它逐请求降级）
}

func defaultParams() params {
	return params{
		VerifyDailyMax: 3, SelfTestDailyMax: 20, ProbeDailyBudget: 20_000_000, VerifyTokenBudget: 200_000, FingerprintDaily: 2,
		TolInPPM: 50_000, TolOutPPM: 100_000, TolRatioExtraPPM: 50_000, AbsFloor: 50, TTFTMaxMs: 10_000,
		AllowedPorts: []int{443}, LowPriceWatchDays: 14, SuspiciousDiscountPPM: 500_000, DNSChangeAlert: 5,
		SpeedOutlierPPM: 2_000_000, IDUniquenessN: 5, RateProbeSeconds: 30, ChannelWaitMinutes: 15, FullIntervalDays: 30,
		LivenessMinutes: 5, RetestMaxMinutes: 120, LongCtxMaxTokens: 120_000, TokenizerTolPPM: 30_000,
		FingerprintWeights: map[string]int64{CheckTokenizer: 30, CheckQuestions: 25, CheckIntegrity: 15, CheckProtocol: 10, CheckSpeed: 20},
		ConnectTimeoutSecs: 10, StreamTimeoutSecs: 60,
		OverheadMinTokens: 100, OverheadIncreasePausePPM: 200_000, OverheadIncreaseAbs: 1_000,
		OverheadUnstableAbs: 1_000, OverheadUnstablePPM: 100_000, OverheadWindowDays: 7, OverheadCacheMinN: 20,
		OverheadCacheLiveN: 5, OverheadBuyerCheckN: 20,
		MeterUncalSharePPM: 100_000,
	}
}

func loadParams(ctx context.Context, s *settings.Store) params {
	p := defaultParams()
	if s == nil {
		return p
	}
	i := func(key string, dst *int64) {
		var v int64
		if err := s.Get(ctx, key, &v); err == nil {
			*dst = v
		}
	}
	i(settings.VerifyDailyMax, &p.VerifyDailyMax)
	i(settings.SelfTestDailyMax, &p.SelfTestDailyMax)
	i(settings.ProbeDailyBudget, &p.ProbeDailyBudget)
	i(settings.VerifyTokenBudget, &p.VerifyTokenBudget)
	i("fingerprint_daily", &p.FingerprintDaily)
	i("usage_tolerance_in_ppm", &p.TolInPPM)
	i("usage_tolerance_out_ppm", &p.TolOutPPM)
	i("usage_tolerance_ratio_extra_ppm", &p.TolRatioExtraPPM)
	i("usage_abs_floor", &p.AbsFloor)
	i("ttft_max_ms", &p.TTFTMaxMs)
	i("low_price_watch_days", &p.LowPriceWatchDays)
	i("suspicious_discount_ppm", &p.SuspiciousDiscountPPM)
	i("dns_change_alert", &p.DNSChangeAlert)
	i("speed_outlier_ratio_ppm", &p.SpeedOutlierPPM)
	i("verify_id_uniqueness_n", &p.IDUniquenessN)
	i("verify_rate_probe_seconds", &p.RateProbeSeconds)
	i("verify_channel_wait_minutes", &p.ChannelWaitMinutes)
	i("verify_full_interval_days", &p.FullIntervalDays)
	i("verify_liveness_minutes", &p.LivenessMinutes)
	i("verify_retest_max_minutes", &p.RetestMaxMinutes)
	i("verify_long_context_max_tokens", &p.LongCtxMaxTokens)
	i("tokenizer_tolerance_ppm", &p.TokenizerTolPPM)
	i("connect_timeout_seconds", &p.ConnectTimeoutSecs)
	i("stream_timeout_seconds", &p.StreamTimeoutSecs)
	i(settings.OverheadMinTokens, &p.OverheadMinTokens)
	i(settings.OverheadIncreasePausePPM, &p.OverheadIncreasePausePPM)
	i(settings.OverheadIncreaseAbs, &p.OverheadIncreaseAbs)
	i(settings.OverheadUnstableAbs, &p.OverheadUnstableAbs)
	i(settings.OverheadUnstablePPM, &p.OverheadUnstablePPM)
	i(settings.OverheadCacheWindowDays, &p.OverheadWindowDays)
	i(settings.OverheadCacheMinSamples, &p.OverheadCacheMinN)
	i(settings.OverheadCacheLiveMinSamples, &p.OverheadCacheLiveN)
	i(settings.OverheadBuyerCheckMinSample, &p.OverheadBuyerCheckN)
	i(settings.MeterUncalibratedSharePPM, &p.MeterUncalSharePPM)
	var ports []int
	if err := s.Get(ctx, settings.AllowedPorts, &ports); err == nil && len(ports) > 0 {
		p.AllowedPorts = ports
	}
	var raw json.RawMessage
	if err := s.Get(ctx, "fingerprint_weights", &raw); err == nil {
		w := map[string]int64{}
		if json.Unmarshal(raw, &w) == nil && len(w) > 0 {
			p.FingerprintWeights = w
		}
	}
	if p.IDUniquenessN < 2 {
		p.IDUniquenessN = 2
	}
	if p.OverheadWindowDays < 1 {
		p.OverheadWindowDays = 1
	}
	if p.FingerprintDaily < 1 {
		p.FingerprintDaily = 1
	}
	return p
}
