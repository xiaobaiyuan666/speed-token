package payment

import (
	"context"
	"net/http"
	"strings"

	"speedtoken/server/internal/platform/db"
	"speedtoken/server/internal/platform/enum"
	"speedtoken/server/internal/platform/httpx"
	"speedtoken/server/internal/platform/settings"
)

// OfflinePayee 是系统设置键：平台对公收款账户 {"name","bank","account"}（对公转账展示；迁移给空值，运营在 「系统设置」填写）。
const OfflinePayee = "offline_payee"

// Payee 是平台对公收款账户。
type Payee struct {
	Name    string `json:"name"`
	Bank    string `json:"bank"`
	Account string `json:"account"`
}

// offlinePayee 读平台对公收款账户；未配置（任一项为空）返回 nil。
func (s *Service) offlinePayee(ctx context.Context) *Payee {
	if s.Settings == nil {
		return nil
	}
	var p Payee
	if err := s.Settings.Get(ctx, OfflinePayee, &p); err != nil {
		return nil
	}
	p.Name, p.Bank, p.Account = strings.TrimSpace(p.Name), strings.TrimSpace(p.Bank), strings.TrimSpace(p.Account)
	if p.Name == "" || p.Bank == "" || p.Account == "" {
		return nil
	}
	return &p
}

// OnlinePayUnavailableMessage 是在线渠道没接入时下单的提示。
const OnlinePayUnavailableMessage = "在线支付暂未开通，请使用对公转账充值"

// onlineChannels 返回已接入的在线支付渠道（wechat、alipay 的子集，可以为空）。
func (s *Service) onlineChannels() []string {
	out := []string{}
	for _, ch := range []int16{enum.ChannelWechat, enum.ChannelAlipay} {
		if s.Pay.Has(ch) {
			out = append(out, enum.PayChannel(ch).String())
		}
	}
	return out
}

// rechargeLimits 是 GET /api/console/wallet/recharge-limits：充值弹窗展示的限额（与下单校验同一组设置，最终以下单结果为准）。
type rechargeLimits struct {
	MinMicros               int64  `json:"min_micros"`                 // 单笔下限
	MaxOnlineMicros         int64  `json:"max_online_micros"`          // 在线支付单笔上限
	FirstRecharge           bool   `json:"first_recharge"`             // 还没有已支付订单（首充上限生效）
	FirstRechargeMaxMicros  int64  `json:"first_recharge_max_micros"`  // 首充上限（在线；含待支付订单）
	KYCType                 string `json:"kyc_type"`                   // none / individual / enterprise
	BuyRequiresKYC          bool   `json:"buy_requires_kyc"`           // 充值前必须实名
	KYCRequiredAmountMicros int64  `json:"kyc_required_amount_micros"` // 未实名累计充值上限
	CumulativeMicros        int64  `json:"cumulative_micros"`          // 已支付 + 待支付在线订单累计
	KYCRemainingMicros      *int64 `json:"kyc_remaining_micros"`       // 未实名时还能充多少；已实名为 null
	BalanceMaxMicros        *int64 `json:"balance_max_micros"`         // 单用户余额上限；未设置为 null
	OfflineRequiresKYC      string `json:"offline_requires_kyc"`       // 对公转账要求的实名类型：enterprise
	OfflinePayee            *Payee `json:"offline_payee"`              // 平台对公收款账户；未配置为 null
	// 这一次在线下单最多能充多少（单笔上限、首充上限、未实名剩余额度取最小；新下在线单会先关掉之前未付的在线单时，
	// 那些待支付金额不再占额度）。快速买入与钱包共用的充值弹窗按它截预设金额、提示「首次最多充 ¥500」。余额上限仍以下单校验为准。
	OnlineMaxMicros     int64 `json:"online_max_micros"`
	PendingOnlineMicros int64 `json:"pending_online_micros"` // 待支付的在线单合计
	SupersedePending    bool  `json:"supersede_pending"`     // 新下在线单会先关掉之前未付的在线单（auto_recharge_supersede）
	// OnlineChannels 是已接入的在线支付渠道（精简上线：可以为空数组，此时只能对公转账；充值弹窗按它置灰、给提示）
	OnlineChannels []string `json:"online_channels"`
}

func (h *handlers) getRechargeLimits(w http.ResponseWriter, r *http.Request) error {
	uid, err := userID(r)
	if err != nil {
		return err
	}
	ctx := r.Context()
	s := h.s
	var kyc int16
	if err := s.DB.QueryRow(ctx, `SELECT kyc_type FROM users WHERE id = $1`, uid).Scan(&kyc); db.IsNoRows(err) {
		return httpx.E(httpx.CodeUnauthorized, "账号不可用")
	} else if err != nil {
		return err
	}
	paid, pending, err := s.rechargeCum(ctx, s.DB, uid, s.now())
	if err != nil {
		return err
	}
	out := rechargeLimits{
		MinMicros:               s.setting(ctx, settings.RechargeMin, 10_000_000),
		MaxOnlineMicros:         s.setting(ctx, settings.RechargeMaxOnline, 5_000_000_000),
		FirstRecharge:           paid == 0,
		FirstRechargeMaxMicros:  s.setting(ctx, settings.FirstRechargeMax, 500_000_000),
		KYCType:                 enum.KYCType(kyc).Code(),
		KYCRequiredAmountMicros: s.setting(ctx, settings.KYCRequiredAmount, 1_000_000_000),
		CumulativeMicros:        paid + pending,
		OfflineRequiresKYC:      enum.KYCType(enum.KYCEnterprise).Code(),
		OfflinePayee:            s.offlinePayee(ctx),
		OnlineChannels:          s.onlineChannels(),
	}
	if s.Settings != nil {
		out.BuyRequiresKYC, _ = s.Settings.Bool(ctx, settings.BuyRequiresKYC)
	}
	out.PendingOnlineMicros = pending
	out.SupersedePending = true // 规则内置，新单一律先关掉旧的未付在线单
	held := pending             // 新单下单时仍占额度的待支付金额
	if out.SupersedePending {
		held = 0
	}
	if kyc == enum.KYCNone {
		// 与 online_max_micros 同口径（审查修正）：新下在线单会先关掉旧的未付单时，旧单不占「还可充」
		v := max(0, out.KYCRequiredAmountMicros-paid-held)
		out.KYCRemainingMicros = &v
	}
	out.OnlineMaxMicros = out.MaxOnlineMicros
	if out.FirstRecharge {
		out.OnlineMaxMicros = min(out.OnlineMaxMicros, out.FirstRechargeMaxMicros-held)
	}
	if kyc == enum.KYCNone {
		out.OnlineMaxMicros = min(out.OnlineMaxMicros, out.KYCRequiredAmountMicros-paid-held)
	}
	out.OnlineMaxMicros = max(0, out.OnlineMaxMicros)
	if lim := s.setting(ctx, WalletBalanceMax, 0); lim > 0 {
		out.BalanceMaxMicros = &lim
	}
	httpx.OK(w, out)
	return nil
}
