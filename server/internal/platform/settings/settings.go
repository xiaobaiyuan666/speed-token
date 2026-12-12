// Package settings 读取系统设置表 system_settings（管理端「系统设置」页签，/api/admin/settings，超管可改）。
//
// 每个键的值为 JSONB，初始值见 migrations/archive/0002_defaults.sql。键名常量在这里集中声明。
// 金额单位为微元，比例单位为 ppm，时长在键名中标明单位（_days、_hours、_seconds）。
// 读取带 30 秒进程内缓存；修改后最长 30 秒生效（需要立即生效的调用 Invalidate）。
package settings

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"sync"
	"time"

	"speedtoken/server/internal/platform/db"
)

// 系统设置的键名与默认值。
const (
	IndividualSettlementEnabled = "individual_settlement_enabled"    // false
	KYCRequiredAmount           = "kyc_required_amount"              // 1,000 元
	BuyRequiresKYC              = "buy_requires_kyc"                 // false
	MinBalance                  = "min_balance"                      // 0.01 元
	HoldDaysDefault             = "hold_days_default"                // 8 天（争议期 7 天 + 1 天）
	HoldDaysMax                 = "hold_days_max"                    // 15 天；调大前先调大 SpendLogs 等保留期
	IncomeTransferMin           = "income_transfer_min"              // 1 元
	IncomeTransferDailyMax      = "income_transfer_daily_max"        // 5,000 元，示例
	IncomeAutoTransferEnabled   = "income_auto_transfer_enabled"     // true（默认打开，原 false），余额不足时自动转入卖出收入的平台总开关，作运营紧急关停
	VerifyDailyMax              = "verify_daily_max"                 // 3
	ProbeDailyBudget            = "probe_daily_budget"               // 每 listing 每日 20 元
	VerifyTokenBudget           = "verify_token_budget"              // 200,000 token
	SelfTestDailyMax            = "self_test_daily_max"              // 20
	MarketMinSamples            = "market_min_samples"               // 50
	CompositePriceWeights       = "composite_price_weights"          // {"in":3,"out":1}，示意
	PricingFeaturedCount        = "pricing_featured_count"           // 6，实时价格页按 24 小时成交量展示的模型数
	PayoutAccountCooldownDays   = "payout_account_cooldown_days"     // 3 天
	CapGraceDays                = "cap_grace_days"                   // 7 天
	PriceRaiseNoticeHours       = "price_raise_notice_hours"         // 72 小时（原 24）
	PriceChangeDailyMax         = "price_change_daily_max"           // 3
	RechargeMin                 = "recharge_min"                     // 10 元
	RechargeMaxOnline           = "recharge_max_online"              // 5,000 元，示意
	FirstRechargeMax            = "first_recharge_max"               // 500 元，示意
	DisputeWindowDays           = "dispute_window_days"              // 7 天
	StatementDay                = "statement_day"                    // 每月 10 日
	SettleMin                   = "settle_min"                       // 100 元
	SettleReviewThreshold       = "settle_review_threshold"          // 50,000 元
	ConcentrationMinAmount      = "concentration_min_amount"         // 1,000 元
	BuyerConcentrationMaxPPM    = "buyer_concentration_max_ppm"      // 50%
	AllowedPorts                = "allowed_ports"                    // [443]
	DefaultListingRPM           = "default_listing_rpm"              // 60
	DefaultListingTPM           = "default_listing_tpm"              // 200,000
	OverheadMinTokens           = "overhead_min_tokens"              // 100 token，实测附加量低于它按 0（纯净）
	OverheadIncreasePausePPM    = "overhead_increase_pause_ppm"      // 200,000（20%），最近实测高于基线该比例且绝对差 > overhead_increase_abs 时暂停
	OverheadIncreaseAbs         = "overhead_increase_abs"            // 1,000 token，附加量变大判定的绝对下限
	OverheadRefRequestTokens    = "overhead_ref_request_tokens"      // 4,000 token，buyer 挂牌每次固定成本折入综合单价的参考请求规模
	OverheadUnstableAbs         = "overhead_unstable_abs"            // 1,000 token，max − min ≥ max(该值, 比例 × max) 判「附加量不固定」
	OverheadUnstablePPM         = "overhead_unstable_ppm"            // 100,000（10%），附加量不固定判定的比例
	OverheadCacheWindowDays     = "overhead_cache_window_days"       // 7 天，缓存命中比例与附加量分布的滚动窗口
	OverheadCacheMinSamples     = "overhead_cache_min_samples"       // 20 笔，买家流量样本不足时缓存命中比例取探活或验真值
	OverheadCacheLiveMinSamples = "overhead_cache_live_min_samples"  // 5 笔，流量不足时探活样本达到它才用探活中位数
	OverheadBuyerCheckMinSample = "overhead_buyer_check_min_samples" // 20 笔，buyer 承担挂牌整体核对的最少流量样本
	MeterUncalibratedSharePPM   = "meter_uncalibrated_share_ppm"     // 100,000（10%），请求里超出基线覆盖范围的没拟合内容占比上限，超过则该侧交叉校验只记录
	TrialCreditAmount           = "trial_credit_amount"              // 1 元，新用户体验额度（0 = 关闭）
	TrialCreditIPDaily          = "trial_credit_ip_daily"            // 3，同一注册 IP 每天最多发几次
	TrialCreditDailyTotal       = "trial_credit_daily_total"         // 300 元，全平台每天发放合计上限
	// 邀请奖励（一级；被邀请人首次实付后双方各得赠送余额；金额都填 0 关闭）
	ReferralInviterReward     = "referral_inviter_reward"      // 2 元，邀请人每邀请成功一人得到的赠送余额
	ReferralInviteeReward     = "referral_invitee_reward"      // 2 元，被邀请人首次实付后得到的赠送余额
	ReferralMinRecharge       = "referral_min_recharge"        // 10 元，算作「首次实付」的单笔充值到账下限
	ReferralInviterDailyMax   = "referral_inviter_daily_max"   // 5，同一邀请人每天（北京时间）最多得奖励的次数
	ReferralInviterMonthlyMax = "referral_inviter_monthly_max" // 30，同一邀请人每月（北京时间自然月）最多得奖励的次数
	ReferralDailyTotal        = "referral_daily_total"         // 500 元，全平台每天邀请奖励发放合计上限（邀请人 + 被邀请人）
	// 运营主体与协议补充条款（对象型，见 OperatorEntity / AgreementClauses 类型）
	OperatorEntityKey   = "operator_entity"   // 运营主体：示例网络科技有限公司（统一社会信用代码、住所、联系方式待填）
	AgreementClausesKey = "agreement_clauses" // 协议补充条款文案（AI 生成内容标识、涉税信息报送告知、敏感个人信息说明；待律师复核）
)

// DefaultOperatorName 是境内站的默认经营者全称。未配置经营者或全称为空时使用。
const DefaultOperatorName = "示例网络科技有限公司"

// OperatorEntity 是运营主体：协议签约方、收款方、开票方、对账单抬头。
type OperatorEntity struct {
	Name    string `json:"name"`    // 全称
	USCC    string `json:"uscc"`    // 统一社会信用代码（待填为空串）
	Address string `json:"address"` // 住所
	Phone   string `json:"phone"`   // 联系电话（投诉电话）
	Email   string `json:"email"`   // 联系邮箱
}

// Operator 读运营主体；s 为 nil、键缺失或值不对时返回只有默认全称的结果（不报错：页面与协议渲染不能因此失败）。
func (s *Store) Operator(ctx context.Context) OperatorEntity {
	var v OperatorEntity
	if s != nil {
		_ = s.Get(ctx, OperatorEntityKey, &v)
	}
	v.Name, v.USCC, v.Address = strings.TrimSpace(v.Name), strings.TrimSpace(v.USCC), strings.TrimSpace(v.Address)
	v.Phone, v.Email = strings.TrimSpace(v.Phone), strings.TrimSpace(v.Email)
	if v.Name == "" {
		v.Name = DefaultOperatorName
	}
	return v
}

// OfflinePayeeKey 是平台对公收款账户 {"name","bank","account"}（与 payment.OfflinePayee 同一个键）。
const OfflinePayeeKey = "offline_payee"

// OfflinePayee 是平台对公收款账户。
type OfflinePayee struct {
	Name    string `json:"name"`
	Bank    string `json:"bank"`
	Account string `json:"account"`
}

// Payee 读平台对公收款账户；户名、开户行、账号任一为空返回 nil（与充值弹窗 payment.offlinePayee 同口径）。
// 公开在计费细则与对公转账说明里，企业买家实名前也能先看到收款信息。
func (s *Store) Payee(ctx context.Context) *OfflinePayee {
	if s == nil {
		return nil
	}
	var p OfflinePayee
	if err := s.Get(ctx, OfflinePayeeKey, &p); err != nil {
		return nil
	}
	p.Name, p.Bank, p.Account = strings.TrimSpace(p.Name), strings.TrimSpace(p.Bank), strings.TrimSpace(p.Account)
	if p.Name == "" || p.Bank == "" || p.Account == "" {
		return nil
	}
	return &p
}

// AgreementClauses 读协议补充条款（键 → 文案）；缺失时返回空 map。
func (s *Store) AgreementClauses(ctx context.Context) map[string]string {
	out := map[string]string{}
	if s != nil {
		_ = s.Get(ctx, AgreementClausesKey, &out)
	}
	return out
}

// Store 读取系统设置。
type Store struct {
	q   db.Querier
	ttl time.Duration

	mu     sync.Mutex
	cache  map[string]json.RawMessage
	loaded time.Time
}

// New 创建 Store。
func New(q db.Querier) *Store { return &Store{q: q, ttl: 30 * time.Second} }

// Invalidate 清缓存。
func (s *Store) Invalidate() {
	s.mu.Lock()
	s.loaded = time.Time{}
	s.mu.Unlock()
}

func (s *Store) raw(ctx context.Context, key string) (json.RawMessage, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.cache == nil || time.Since(s.loaded) > s.ttl {
		rows, err := s.q.Query(ctx, `SELECT key, value FROM system_settings`)
		if err != nil {
			return nil, err
		}
		m := map[string]json.RawMessage{}
		for rows.Next() {
			var k string
			var v []byte
			if err := rows.Scan(&k, &v); err != nil {
				rows.Close()
				return nil, err
			}
			m[k] = v
		}
		rows.Close()
		if err := rows.Err(); err != nil {
			return nil, err
		}
		s.cache, s.loaded = m, time.Now()
	}
	v, ok := s.cache[key]
	if !ok {
		return nil, missingKeyError(key)
	}
	return v, nil
}

// Get 把设置解码到 out。
func (s *Store) Get(ctx context.Context, key string, out any) error {
	v, err := s.raw(ctx, key)
	if err != nil {
		return err
	}
	if err := json.Unmarshal(v, out); err != nil {
		return fmt.Errorf("settings: %s 的值类型不对: %w", key, err)
	}
	return nil
}

// Int64 读整数设置（金额微元、次数、天数）。
func (s *Store) Int64(ctx context.Context, key string) (int64, error) {
	var v int64
	return v, s.Get(ctx, key, &v)
}

// Bool 读布尔设置。
func (s *Store) Bool(ctx context.Context, key string) (bool, error) {
	var v bool
	return v, s.Get(ctx, key, &v)
}

// missingKeyError 是设置表里没有该键（迁移未执行）时 raw 返回的错误，BoolOr 据此回落到代码默认值。
type missingKeyError string

func (k missingKeyError) Error() string {
	return fmt.Sprintf("settings: 缺少系统设置 %s（检查 0002_defaults.sql 是否已执行）", string(k))
}

// BoolOr 读布尔设置；键不存在时返回 def（其他错误照常返回）。给默认打开的开关一个代码兜底。
func (s *Store) BoolOr(ctx context.Context, key string, def bool) (bool, error) {
	v, err := s.Bool(ctx, key)
	var mk missingKeyError
	if errors.As(err, &mk) {
		return def, nil
	}
	return v, err
}

// OverheadUnstableParams 读「附加量不固定」判定参数：overhead_unstable_abs（默认 1000）、overhead_unstable_ppm（默认 100,000）。
// s 为 nil 或键缺失时用默认值；asset / market / verification 共用这一份默认，免得三处各写一遍。
func (s *Store) OverheadUnstableParams(ctx context.Context) (abs, ppm int64) {
	abs, ppm = 1000, 100_000
	if s == nil {
		return
	}
	if v, err := s.Int64(ctx, OverheadUnstableAbs); err == nil && v >= 0 {
		abs = v
	}
	if v, err := s.Int64(ctx, OverheadUnstablePPM); err == nil && v >= 0 {
		ppm = v
	}
	return
}
