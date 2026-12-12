package settings

import (
	"context"
	"time"
)

// 内容安全设置项，迁移 20261128000101_content_safety.sql 写入默认值。
// 管理端系统设置分组「内容安全」；content_safety_enabled、content_safety_output_enabled、content_safety_fail_mode
// 改动须另一名超管复核（admin settings_registry.go 的 Review）。取值范围在 admin settings_registry.go 的 Range / Enum，这里的 Clamp 是读取侧兜底。
const (
	ContentSafetyEnabled            = "content_safety_enabled"              // true；总开关（关掉 = 输入输出都不查）
	ContentSafetyFailMode           = "content_safety_fail_mode"            // "closed_input_open_output"；审核服务出错或超时时的策略
	ContentSafetyInputTimeoutMS     = "content_safety_input_timeout_ms"     // 2000；护栏一轮（4 路并发）送检的超时，分片多时按轮数放宽、最多 5 轮（输入与非流式输出共用）
	ContentSafetyInputMaxChars      = "content_safety_input_max_chars"      // 60000；单次请求未命中缓存部分的送检上限（超出优先查最新的消息）
	ContentSafetyOutputEnabled      = "content_safety_output_enabled"       // true；输出检查开关
	ContentSafetyStreamFirstChars   = "content_safety_stream_first_chars"   // 150；流式首段字数
	ContentSafetyStreamSegmentChars = "content_safety_stream_segment_chars" // 500；流式之后每段字数
	ContentSafetyStreamOverlapChars = "content_safety_stream_overlap_chars" // 50；相邻两段重叠字数
	ContentSafetyFinalTimeoutMS     = "content_safety_final_timeout_ms"     // 1500；结束前同步检查最后一段的超时
	ContentSafetyEmbedCheck         = "content_safety_embed_check"          // false；向量与重排是否查输入
	ContentSafetyImagePolicy        = "content_safety_image_policy"         // "allow_unchecked"；请求里有图片 / 文件时
	ContentSafetyQPSLimit           = "content_safety_qps_limit"            // 40；全平台每秒送检次数上限（低于服务商 50 QPS）
	ContentSafetyRepeatWindowHours  = "content_safety_repeat_window_hours"  // 24；重复命中统计窗口
	ContentSafetyRepeatMax          = "content_safety_repeat_max"           // 3；窗口内命中达到几次生成 L3 风控事件
	ContentSafetyViewTTLMinutes     = "content_safety_view_ttl_minutes"     // 30；查看正文审批通过后的有效期
	ContentSafetyBodyMaxKB          = "content_safety_body_max_kb"          // 64；留存正文（输入 + 截至命中的输出）上限
	ContentHitMetaDays              = "content_hit_meta_days"               // 365；命中处置元数据留存天数（不低于 190）

	// 两层审核与成本开关：第一层平台敏感词库始终开（只受总开关控制）；
	// 第二层阿里云 AI 安全护栏按次收费，由下面四项控制。改护栏模式写审计，不需要两人复核（登记表里不标 Review）。
	ContentSafetyGuardMode          = "content_safety_guard_mode"           // "off"；off / sample / always
	ContentSafetyGuardSamplePercent = "content_safety_guard_sample_percent" // 10；抽检比例（%）
	ContentSafetyGuardWatchDays     = "content_safety_guard_watch_days"     // 7；近几天有命中的用户全量送检（0 = 不设重点用户）
	ContentSafetyGuardPricePer10k   = "content_safety_guard_price_per_10k"  // 15；护栏单价（元 / 万次），只用于估算费用
)

// ContentSafetyKeys 是全部内容安全设置键（迁移、管理端分组与名称的单测按它核对）。
var ContentSafetyKeys = []string{
	ContentSafetyEnabled, ContentSafetyFailMode, ContentSafetyInputTimeoutMS, ContentSafetyInputMaxChars, ContentSafetyOutputEnabled,
	ContentSafetyStreamFirstChars, ContentSafetyStreamSegmentChars, ContentSafetyStreamOverlapChars, ContentSafetyFinalTimeoutMS,
	ContentSafetyEmbedCheck, ContentSafetyImagePolicy, ContentSafetyQPSLimit, ContentSafetyRepeatWindowHours, ContentSafetyRepeatMax,
	ContentSafetyViewTTLMinutes, ContentSafetyBodyMaxKB, ContentHitMetaDays,
	ContentSafetyGuardMode, ContentSafetyGuardSamplePercent, ContentSafetyGuardWatchDays, ContentSafetyGuardPricePer10k,
}

// 护栏模式（content_safety_guard_mode）。
const (
	GuardOff    = "off"    // 默认：只用平台敏感词库，不调阿里云
	GuardSample = "sample" // 按 content_safety_guard_sample_percent 抽检请求；近 watch_days 天有命中的用户全量
	GuardAlways = "always" // 全部请求送护栏
)

// 失败策略（content_safety_fail_mode）。
const (
	FailClosedInputOpenOutput = "closed_input_open_output" // 默认：输入拦截（503 content_check_unavailable），输出放行并计指标
	FailClosed                = "closed"                   // 输入拦截；输出也中断（content_blocked 之外按 content_check_unavailable 中断）
	FailOpen                  = "open"                     // 都放行（只计指标告警）
)

// 图片与文件策略（content_safety_image_policy）。
const (
	ImageAllowUnchecked = "allow_unchecked" // 默认：第一版只查文本，图片 / 文件放行不查
	ImageReject         = "reject"          // 请求里有图片 / 文件直接拒绝（content_blocked）
)

// ContentSafety 是一次读出的内容安全参数（网关每个请求读一次；Store 自带 30 秒缓存）。
type ContentSafety struct {
	Enabled            bool
	FailMode           string
	InputTimeout       time.Duration
	InputMaxChars      int
	OutputEnabled      bool
	StreamFirstChars   int
	StreamSegmentChars int
	StreamOverlapChars int
	FinalTimeout       time.Duration
	EmbedCheck         bool
	ImagePolicy        string
	QPSLimit           int
	RepeatWindow       time.Duration
	RepeatMax          int
	ViewTTL            time.Duration
	BodyMaxBytes       int
	MetaDays           int

	GuardMode          string // GuardOff / GuardSample / GuardAlways
	GuardSamplePercent int    // 0～100
	GuardWatchDays     int    // 0～90；0 = 不设重点用户
	GuardPricePer10k   int    // 元 / 万次，0～100000
}

// DefaultContentSafety 是代码里的默认值（与迁移一致；键缺失时用）。
func DefaultContentSafety() ContentSafety {
	return ContentSafety{
		Enabled: true, FailMode: FailClosedInputOpenOutput, InputTimeout: 2000 * time.Millisecond, InputMaxChars: 60000,
		OutputEnabled: true, StreamFirstChars: 150, StreamSegmentChars: 500, StreamOverlapChars: 50, FinalTimeout: 1500 * time.Millisecond,
		EmbedCheck: false, ImagePolicy: ImageAllowUnchecked, QPSLimit: 40, RepeatWindow: 24 * time.Hour, RepeatMax: 3,
		ViewTTL: 30 * time.Minute, BodyMaxBytes: 64 << 10, MetaDays: 365,
		GuardMode: GuardOff, GuardSamplePercent: 10, GuardWatchDays: 7, GuardPricePer10k: 15,
	}
}

// UseGuard 判断这一次请求要不要送阿里云 AI 安全护栏（词库层不看它，总开关开着就查）：
//
//	总开关关 / 护栏没配置（configured=false） → 不送
//	always                                  → 送
//	sample                                  → 抽中（moderation.GuardSampled）或该用户是重点用户（近 watch_days 天有命中）时送
//	off                                     → 不送
//
// 同一请求的输入与全部输出分段用同一个结论（网关在输入检查前算一次，存在请求上下文里）。
func (c ContentSafety) UseGuard(configured, sampled, watched bool) bool {
	if !c.Enabled || !configured {
		return false
	}
	switch c.GuardMode {
	case GuardAlways:
		return true
	case GuardSample:
		return sampled || (watched && c.GuardWatchDays > 0)
	}
	return false
}

// InputFailClosed 表示输入检查出错时拦截（closed_input_open_output、closed）。
func (c ContentSafety) InputFailClosed() bool { return c.FailMode != FailOpen }

// OutputFailClosed 表示输出检查出错时中断（只有 closed）。
func (c ContentSafety) OutputFailClosed() bool { return c.FailMode == FailClosed }

// ContentSafety 读内容安全参数。s 为 nil、键缺失或值不对（类型错、超出范围）时该项用默认值，不报错：
// 读设置失败不能让网关放过检查（总开关读不到按默认「开」）。
func (s *Store) ContentSafety(ctx context.Context) ContentSafety {
	c := DefaultContentSafety()
	if s == nil {
		return c
	}
	b := func(key string, dst *bool) {
		var v bool
		if s.Get(ctx, key, &v) == nil {
			*dst = v
		}
	}
	i := func(key string, lo, hi int, dst *int) {
		var v int
		if s.Get(ctx, key, &v) == nil && v >= lo && v <= hi {
			*dst = v
		}
	}
	str := func(key string, dst *string, allowed ...string) {
		var v string
		if s.Get(ctx, key, &v) != nil {
			return
		}
		for _, a := range allowed {
			if v == a {
				*dst = v
			}
		}
	}
	// 整数项读成 int（单位见键名），再换成 Duration / 字节
	num := func(key string, lo, hi, def int) int {
		v := def
		i(key, lo, hi, &v)
		return v
	}
	b(ContentSafetyEnabled, &c.Enabled)
	str(ContentSafetyFailMode, &c.FailMode, FailClosedInputOpenOutput, FailClosed, FailOpen)
	c.InputTimeout = time.Duration(num(ContentSafetyInputTimeoutMS, 200, 10000, 2000)) * time.Millisecond
	i(ContentSafetyInputMaxChars, 2000, 1_000_000, &c.InputMaxChars)
	b(ContentSafetyOutputEnabled, &c.OutputEnabled)
	i(ContentSafetyStreamFirstChars, 20, 2000, &c.StreamFirstChars)
	i(ContentSafetyStreamSegmentChars, 50, 2000, &c.StreamSegmentChars)
	i(ContentSafetyStreamOverlapChars, 0, 500, &c.StreamOverlapChars)
	c.FinalTimeout = time.Duration(num(ContentSafetyFinalTimeoutMS, 200, 10000, 1500)) * time.Millisecond
	b(ContentSafetyEmbedCheck, &c.EmbedCheck)
	str(ContentSafetyImagePolicy, &c.ImagePolicy, ImageAllowUnchecked, ImageReject)
	i(ContentSafetyQPSLimit, 1, 10000, &c.QPSLimit)
	c.RepeatWindow = time.Duration(num(ContentSafetyRepeatWindowHours, 1, 720, 24)) * time.Hour
	i(ContentSafetyRepeatMax, 1, 100, &c.RepeatMax)
	c.ViewTTL = time.Duration(num(ContentSafetyViewTTLMinutes, 5, 1440, 30)) * time.Minute
	c.BodyMaxBytes = num(ContentSafetyBodyMaxKB, 4, 1024, 64) << 10
	i(ContentHitMetaDays, 190, 3650, &c.MetaDays)
	str(ContentSafetyGuardMode, &c.GuardMode, GuardOff, GuardSample, GuardAlways)
	i(ContentSafetyGuardSamplePercent, 0, 100, &c.GuardSamplePercent)
	i(ContentSafetyGuardWatchDays, 0, 90, &c.GuardWatchDays)
	i(ContentSafetyGuardPricePer10k, 0, 100000, &c.GuardPricePer10k)
	// 重叠必须小于首段与每段，且每段加重叠不超过单次送检上限 2000 字；不满足时三项回到默认
	if c.StreamOverlapChars >= c.StreamFirstChars || c.StreamOverlapChars >= c.StreamSegmentChars || c.StreamSegmentChars+c.StreamOverlapChars > 2000 {
		d := DefaultContentSafety()
		c.StreamFirstChars, c.StreamSegmentChars, c.StreamOverlapChars = d.StreamFirstChars, d.StreamSegmentChars, d.StreamOverlapChars
	}
	return c
}
