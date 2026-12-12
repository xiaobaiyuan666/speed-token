package payment

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"math/bits"
	"net/http"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/redis/go-redis/v9"

	"speedtoken/server/internal/account"
	"speedtoken/server/internal/account/signals"
	"speedtoken/server/internal/automation"
	"speedtoken/server/internal/notify"
	"speedtoken/server/internal/platform/approval"
	"speedtoken/server/internal/platform/audit"
	"speedtoken/server/internal/platform/clock"
	"speedtoken/server/internal/platform/crypto"
	"speedtoken/server/internal/platform/db"
	"speedtoken/server/internal/platform/enum"
	"speedtoken/server/internal/platform/httpx"
	"speedtoken/server/internal/platform/ids"
	"speedtoken/server/internal/platform/money"
	"speedtoken/server/internal/platform/paychan"
	"speedtoken/server/internal/platform/settings"
	"speedtoken/server/internal/wallet"
)

// 充值订单。
//
// 状态机（8.2）：
//
//	PENDING → PAID（回调验签通过且金额一致）| CLOSED（超时未付或买家取消）| ABNORMAL（回调金额与订单不一致）
//	CLOSED → ABNORMAL（关闭后收到支付成功回调）
//	ABNORMAL → PAID（财务补单）| REFUNDED（财务原路退回）
//	PAID / PART_REFUNDED → REFUNDING（有处理中的退款单）
//	REFUNDING → PART_REFUNDED | REFUNDED（退款成功）| PAID / PART_REFUNDED（退款单被驳回或取消，规则 7）
//
// 入账幂等：唯一键 (channel, channel_trade_no)；入账与订单状态变更在同一事务（规则 1）。
// 对公转账：仅企业实名用户；提交凭证 → 财务经办确认入账。单管理员模式下经办即入账（approval.OneStep，同一事务，
// 复核人记经办人，审计 approval.one_step；户名 = 企业实名、流水号唯一、金额不符须说明等硬校验照旧在提交时做）；
// 多人模式下仍是「经办提交复核 → 另一人复核后入账」。
// 存量「待复核」由 payment.ResolveLegacyOfflineReviews（随 payment.offline_expire）在单管理员模式下一次性收口。

// Service 是支付服务。
type Service struct {
	DB            *pgxpool.Pool
	Redis         *redis.Client
	Settings      *settings.Store
	Clock         clock.Clock
	Log           *slog.Logger
	Pay           *paychan.Registry
	Hasher        *crypto.Hasher
	Dev           bool          // 非生产环境：注册 mockpay 回调；渠道没有退款能力时模拟退款成功
	SettleWait    time.Duration // 退款等待：T_MAX + 落库退避 + 余量（≈ 15 分钟）
	TMax          time.Duration // 最长请求时长（对账水位须越过申请时刻 + T_MAX）
	SyncThreshold int64
}

func (s *Service) now() time.Time {
	if s.Clock == nil {
		return time.Now().UTC()
	}
	return s.Clock.Now()
}

func (s *Service) log() *slog.Logger {
	if s.Log == nil {
		return slog.Default()
	}
	return s.Log
}

func (s *Service) wdeps() wallet.Deps {
	return wallet.Deps{DB: s.DB, Redis: s.Redis, Settings: s.Settings, Clock: s.Clock, SyncThreshold: s.SyncThreshold}
}

// Order 是 recharge_orders 一行。
type Order struct {
	ID                 int64
	OrderNo            string
	UserID             int64
	Amount             int64
	GiftAmount         int64
	Channel            int16
	ChannelTradeNo     *string
	PayerAccountHash   *string
	VoucherKey         *string
	Status             int16
	RefundedAmount     int64
	ConfirmedBy        *int64
	ConfirmSubmittedAt *time.Time
	ConfirmReviewedBy  *int64
	PaidAt             *time.Time
	ExpiredAt          *time.Time
	ClientIP           *string
	Entry              int16
	CreatedAt          time.Time
	PaidAmount         *int64
	CloseReason        *string
	AbnormalReason     *string
	ConfirmPayload     []byte
	VoucherSubmittedAt *time.Time
	QueryCount         int16
	LastQueryAt        *time.Time
	RepairedBy         *int64
	RepairNote         *string
	VoucherKeys        []string
}

const orderCols = `id, order_no, user_id, amount, gift_amount, channel, channel_trade_no, payer_account_hash, voucher_key, status,
	refunded_amount, confirmed_by, confirm_submitted_at, confirm_reviewed_by, paid_at, expired_at, host(client_ip), entry, created_at,
	paid_amount, close_reason, abnormal_reason, confirm_payload, voucher_submitted_at, query_count, last_query_at, repaired_by, repair_note, voucher_keys`

func scanOrder(row pgx.Row, extra ...any) (*Order, error) {
	var o Order
	dst := []any{&o.ID, &o.OrderNo, &o.UserID, &o.Amount, &o.GiftAmount, &o.Channel, &o.ChannelTradeNo, &o.PayerAccountHash, &o.VoucherKey,
		&o.Status, &o.RefundedAmount, &o.ConfirmedBy, &o.ConfirmSubmittedAt, &o.ConfirmReviewedBy, &o.PaidAt, &o.ExpiredAt, &o.ClientIP,
		&o.Entry, &o.CreatedAt, &o.PaidAmount, &o.CloseReason, &o.AbnormalReason, &o.ConfirmPayload, &o.VoucherSubmittedAt, &o.QueryCount,
		&o.LastQueryAt, &o.RepairedBy, &o.RepairNote, &o.VoucherKeys}
	if err := row.Scan(append(dst, extra...)...); err != nil {
		return nil, err
	}
	return &o, nil
}

func lockOrderByNo(ctx context.Context, tx pgx.Tx, orderNo string) (*Order, error) {
	o, err := scanOrder(tx.QueryRow(ctx, `SELECT `+orderCols+` FROM recharge_orders WHERE order_no = $1 FOR UPDATE`, orderNo))
	if db.IsNoRows(err) {
		return nil, httpx.NotFound("充值订单不存在")
	}
	return o, err
}

func getOrderByNo(ctx context.Context, q db.Querier, orderNo string) (*Order, error) {
	o, err := scanOrder(q.QueryRow(ctx, `SELECT `+orderCols+` FROM recharge_orders WHERE order_no = $1`, orderNo))
	if db.IsNoRows(err) {
		return nil, httpx.NotFound("充值订单不存在")
	}
	return o, err
}

// ---- 下单 ----

// CreateRequest 是创建充值订单的参数。
type CreateRequest struct {
	UserID   int64
	Amount   int64
	Channel  int16
	Entry    int16
	ClientIP string
}

// CreateResult 是下单结果。
type CreateResult struct {
	Order  *Order
	PayURL string
}

type kycInfo struct {
	kycType    int16
	userStatus int16
}

func (s *Service) userKYC(ctx context.Context, q db.Querier, uid int64) (kycInfo, error) {
	var k kycInfo
	err := q.QueryRow(ctx, `SELECT kyc_type, status FROM users WHERE id = $1`, uid).Scan(&k.kycType, &k.userStatus)
	if db.IsNoRows(err) {
		return k, httpx.E(httpx.CodeUnauthorized, "账号不可用")
	}
	return k, err
}

// userKYCForUpdate 同 userKYC，但锁住用户行，用于把同一用户的下单 / 入账限额校验串行化。
func (s *Service) userKYCForUpdate(ctx context.Context, tx pgx.Tx, uid int64) (kycInfo, error) {
	var k kycInfo
	err := tx.QueryRow(ctx, `SELECT kyc_type, status FROM users WHERE id = $1 FOR UPDATE`, uid).Scan(&k.kycType, &k.userStatus)
	if db.IsNoRows(err) {
		return k, httpx.E(httpx.CodeUnauthorized, "账号不可用")
	}
	return k, err
}

// rechargeCum 返回用户的已支付累计充值和未过期的待支付在线订单金额合计。
func (s *Service) rechargeCum(ctx context.Context, q db.Querier, uid int64, now time.Time) (paid, pending int64, err error) {
	return rechargeCum(ctx, q, uid, now)
}

// KYCCapUsage 返回未实名累计充值上限的占用：已支付累计 paid，和新下在线单时仍占额度的待支付金额 held
// （新单一律先关掉旧的未付在线单，held 为 0）。还能充 = 上限 − paid − held。
// 充值弹窗（kyc_remaining_micros）与买家待办「接近未实名上限」共用这一个口径（审查修正）。
func KYCCapUsage(ctx context.Context, q db.Querier, _ *settings.Store, uid int64, now time.Time) (paid, held int64, err error) {
	paid, _, err = rechargeCum(ctx, q, uid, now)
	if err != nil {
		return 0, 0, err
	}
	return paid, 0, nil
}

func rechargeCum(ctx context.Context, q db.Querier, uid int64, now time.Time) (paid, pending int64, err error) {
	err = q.QueryRow(ctx, `SELECT
			COALESCE(sum(COALESCE(paid_amount, amount)) FILTER (WHERE status = ANY($2)), 0),
			COALESCE(sum(amount) FILTER (WHERE status = $3 AND channel <> $4 AND expired_at > $5), 0)
		FROM recharge_orders WHERE user_id = $1`, uid, paidStatuses, enum.RechargePending, enum.ChannelOffline, now).Scan(&paid, &pending)
	return paid, pending, err
}

// paidStatuses 是计入「累计充值」的订单状态。
var paidStatuses = []int16{enum.RechargePaid, enum.RechargeRefunding, enum.RechargePartRefunded, enum.RechargeRefunded}

// WalletBalanceMax 是单用户余额上限（02 预收资金控制，数值与是否备案待律师确认）。
// 键还没在 settings 包登记（README「跨模块需求」）；未配置或 ≤ 0 表示不限。
const WalletBalanceMax = "wallet_balance_max"

// heldCash 是平台替该用户持有的现金余额（不含赠送）：可退现金 + 收入转入 + 冻结。
func heldCash(w *wallet.Wallet) int64 { return w.CashRefundable + w.CashTransferred + w.Frozen }

// paidTotal 是订单实收金额：入账或进入异常后以 paid_amount 为准（对公转账、异常补单可能与申报额不同），否则取申报额。
// 退款上限、赠送扣回比例、全额判定都按它算。
func (o *Order) paidTotal() int64 {
	if o.PaidAmount != nil {
		return *o.PaidAmount
	}
	return o.Amount
}

// recheckLimits 在入账事务里锁用户行复核充值限额（首充上限、未实名累计上限、单用户余额上限）：
// 下单时的预检挡不住并发建单或过期未关的订单被支付。返回非空表示超限，调用方转 ABNORMAL 由财务原路退回。
func (s *Service) recheckLimits(ctx context.Context, tx pgx.Tx, o *Order, amount int64) (string, error) {
	var kyc int16
	if err := tx.QueryRow(ctx, `SELECT kyc_type FROM users WHERE id = $1 FOR UPDATE`, o.UserID).Scan(&kyc); err != nil {
		return "", err
	}
	var cum int64
	if err := tx.QueryRow(ctx, `SELECT COALESCE(sum(COALESCE(paid_amount, amount)), 0) FROM recharge_orders
		WHERE user_id = $1 AND status = ANY($2) AND id <> $3`, o.UserID, paidStatuses, o.ID).Scan(&cum); err != nil {
		return "", err
	}
	if o.Channel != enum.ChannelOffline && cum == 0 && amount > s.setting(ctx, settings.FirstRechargeMax, 500_000_000) {
		return "first_recharge_max_exceeded", nil
	}
	if kyc == enum.KYCNone && cum+amount > s.setting(ctx, settings.KYCRequiredAmount, 1_000_000_000) {
		return "kyc_required_amount_exceeded", nil
	}
	if lim := s.setting(ctx, WalletBalanceMax, 0); lim > 0 {
		w, err := wallet.Get(ctx, tx, o.UserID)
		if err != nil {
			return "", err
		}
		if heldCash(w)+amount > lim {
			return "wallet_balance_max_exceeded", nil
		}
	}
	return "", nil
}

// mulDiv 计算 floor(a × b ÷ d)（a、b ≥ 0，d > 0，结果须 ≤ a 或 ≤ b 才不会溢出），中间积用 128 位。
func mulDiv(a, b, d int64) int64 {
	hi, lo := bits.Mul64(uint64(a), uint64(b))
	q, _ := bits.Div64(hi, lo, uint64(d))
	return int64(q)
}

// mulDivHalfUp 计算 round_half_up(a × b ÷ d)，约束同 mulDiv。
func mulDivHalfUp(a, b, d int64) int64 {
	hi, lo := bits.Mul64(uint64(a), uint64(b))
	q, r := bits.Div64(hi, lo, uint64(d))
	if r >= uint64(d)-r {
		q++
	}
	return int64(q)
}

func (s *Service) setting(ctx context.Context, key string, def int64) int64 {
	if s.Settings == nil {
		return def
	}
	v, err := s.Settings.Int64(ctx, key)
	if err != nil {
		return def
	}
	return v
}

// checkCreate 是下单的限额与实名门槛校验（8.2 规则 3），调用方须在事务里（锁用户行）。
// assumeSuperseded：顶替旧单之前的预检，按「旧的未付在线单都会被关掉」算待支付（审查修正：校验不过就不关旧单）。
func (s *Service) checkCreate(ctx context.Context, tx pgx.Tx, req CreateRequest, now time.Time, assumeSuperseded bool) error {
	k, err := s.userKYCForUpdate(ctx, tx, req.UserID)
	if err != nil {
		return err
	}
	if k.userStatus != enum.UserActive {
		return httpx.E(httpx.CodeForbidden, "账号不可用")
	}
	if req.Amount < s.setting(ctx, settings.RechargeMin, 10_000_000) {
		return httpx.BadRequest("充值金额低于单笔下限")
	}
	paidCum, pendingCum, err := s.rechargeCum(ctx, tx, req.UserID, now)
	if err != nil {
		return err
	}
	if assumeSuperseded {
		pendingCum = 0 // 预检：假定他之前未付的在线单都会被顶替关掉（rechargeCum 的待支付只算在线单）
	}
	cum := paidCum + pendingCum
	if req.Channel == enum.ChannelOffline {
		if k.kycType != enum.KYCEnterprise {
			return httpx.E(httpx.CodeKYCRequired, "对公转账充值需要先完成企业实名").WithNext("kyc")
		}
	} else {
		if req.Amount > s.setting(ctx, settings.RechargeMaxOnline, 5_000_000_000) {
			return httpx.BadRequest("超过在线充值单笔上限")
		}
		// 首充上限：还没有已支付订单时，待支付订单 + 本单合计不超过上限
		if paidCum == 0 && cum+req.Amount > s.setting(ctx, settings.FirstRechargeMax, 500_000_000) {
			if pendingCum > 0 {
				return httpx.BadRequest("超过首次充值上限（含待支付订单），请先完成或等待待支付订单关闭")
			}
			return httpx.BadRequest("超过首次充值上限")
		}
	}
	if k.kycType == enum.KYCNone {
		var requires bool
		if s.Settings != nil {
			requires, _ = s.Settings.Bool(ctx, settings.BuyRequiresKYC)
		}
		if requires {
			return httpx.E(httpx.CodeKYCRequired, "充值前需要先完成实名认证").WithNext("kyc")
		}
		if cum+req.Amount > s.setting(ctx, settings.KYCRequiredAmount, 1_000_000_000) {
			return httpx.E(httpx.CodeKYCRequired, "累计充值（含待支付订单）已达未实名上限，请先完成个人或企业实名").WithNext("kyc")
		}
	}
	// 单用户余额上限：持有现金 + 待支付在线订单 + 本单不超过上限（入账时 recheckLimits 再复核）
	if lim := s.setting(ctx, WalletBalanceMax, 0); lim > 0 {
		w, err := wallet.Get(ctx, tx, req.UserID)
		if err != nil {
			return err
		}
		if heldCash(w)+pendingCum+req.Amount > lim {
			return httpx.BadRequest("超过账户余额上限")
		}
	}
	return nil
}

// Create 创建充值订单：校验限额与实名门槛（8.2 规则 3），在线渠道调统一下单拿支付地址。
func (s *Service) Create(ctx context.Context, req CreateRequest) (*CreateResult, error) {
	switch req.Channel {
	case enum.ChannelWechat, enum.ChannelAlipay, enum.ChannelOffline:
	default:
		return nil, httpx.BadRequest("channel 取 wechat、alipay 或 offline")
	}
	// 精简上线：该在线渠道没接入时先拒绝，不建订单、不关旧单（充值弹窗按 online_channels 已置灰，这里兜底）
	if req.Channel != enum.ChannelOffline && !s.Pay.Has(req.Channel) {
		return nil, httpx.E(httpx.CodeUnavailable, OnlinePayUnavailableMessage)
	}
	if req.Entry == 0 {
		req.Entry = enum.EntryWallet
	}
	if req.Amount <= 0 || !money.IsFenMultiple(money.Micros(req.Amount)) {
		return nil, httpx.BadRequest("充值金额必须为正，且是 1 分的整数倍")
	}
	now := s.now()
	if req.Channel != enum.ChannelOffline {
		// 先关掉他之前未付的在线单（关不了的照旧计入限额）。关之前先按「旧单都关掉」预检一遍：
		// 新单本来就下不了（超单笔上限、首充上限、要实名、余额上限）时不关旧单，买家手里那张还能付（审查修正）。
		if err := db.InTx(ctx, s.DB, func(tx pgx.Tx) error { return s.checkCreate(ctx, tx, req, now, true) }); err != nil {
			return nil, err
		}
		if _, err := s.Pay.ForChannel(req.Channel); err != nil { // 这个支付方式没接好：不关旧单
			return nil, httpx.Wrap(httpx.CodeUnavailable, "该支付方式暂不可用", err)
		}
		s.supersedePending(ctx, req.UserID)
	}
	o := &Order{ID: ids.New(), OrderNo: ids.NewNo("RC"), UserID: req.UserID, Amount: req.Amount, Channel: req.Channel,
		Status: enum.RechargePending, Entry: req.Entry, CreatedAt: now}
	if req.Channel != enum.ChannelOffline {
		exp := now.Add(30 * time.Minute)
		o.ExpiredAt = &exp
	}
	var ip any
	if req.ClientIP != "" {
		ip = req.ClientIP
		o.ClientIP = &req.ClientIP
	}
	// 限额校验与插入在同一事务里，并锁用户行：同一用户并发下单串行化，
	// 否则多张待支付订单各自满足「累计 + 本单 ≤ 上限」，全部付款后绕过实名门槛。
	err := db.InTx(ctx, s.DB, func(tx pgx.Tx) error {
		if err := s.checkCreate(ctx, tx, req, now, false); err != nil {
			return err
		}
		_, err := tx.Exec(ctx, `INSERT INTO recharge_orders (id, order_no, user_id, amount, channel, status, expired_at, client_ip, entry, created_at)
			VALUES ($1, $2, $3, $4, $5, $6, $7, $8::inet, $9, $10)`, o.ID, o.OrderNo, o.UserID, o.Amount, o.Channel, o.Status, o.ExpiredAt, ip, o.Entry, o.CreatedAt)
		return err
	})
	if err != nil {
		return nil, err
	}
	res := &CreateResult{Order: o}
	if req.Channel == enum.ChannelOffline {
		return res, nil
	}
	ch, err := s.Pay.ForChannel(req.Channel)
	if err == nil {
		var p paychan.Payment
		p, err = ch.Create(ctx, paychan.CreateRequest{OrderNo: o.OrderNo, Amount: money.Micros(o.Amount), Subject: "SpeedToken 充值",
			ClientIP: req.ClientIP, ExpireAt: *o.ExpiredAt})
		res.PayURL = p.PayURL
	}
	if err != nil {
		_, _ = s.DB.Exec(ctx, `UPDATE recharge_orders SET status = $2, close_reason = 'create_failed' WHERE id = $1 AND status = $3`,
			o.ID, enum.RechargeClosed, enum.RechargePending)
		if errors.Is(err, paychan.ErrNotConfigured) {
			return nil, httpx.Wrap(httpx.CodeUnavailable, "该支付方式暂不可用", err)
		}
		return nil, httpx.Wrap(httpx.CodeUnavailable, "支付渠道下单失败，请稍后重试", err)
	}
	return res, nil
}

// PayURLFor 返回待支付在线订单的支付地址（「继续支付」）。
func (s *Service) PayURLFor(ctx context.Context, o *Order) string {
	if o.Status != enum.RechargePending || o.Channel == enum.ChannelOffline || o.ExpiredAt == nil {
		return ""
	}
	ch, err := s.Pay.ForChannel(o.Channel)
	if err != nil {
		return ""
	}
	p, err := ch.Create(ctx, paychan.CreateRequest{OrderNo: o.OrderNo, Amount: money.Micros(o.Amount), Subject: "SpeedToken 充值", ExpireAt: *o.ExpiredAt})
	if err != nil {
		return ""
	}
	return p.PayURL
}

// ---- 入账 ----

var channelName = map[int16]string{enum.ChannelWechat: "微信支付", enum.ChannelAlipay: "支付宝", enum.ChannelOffline: "对公转账"}

// credit 订单入账：钱包 cash_refundable 入账（先抵欠款），随单赠送记 gift，同一事务改订单为 PAID 并入队 user.budget。
func (s *Service) credit(ctx context.Context, tx pgx.Tx, o *Order, amount int64, tradeNo string, paidAt time.Time, payerHash *string) error {
	b, err := wallet.Open(ctx, tx, o.UserID)
	if err != nil {
		return err
	}
	b.SetSyncThreshold(s.SyncThreshold)
	if _, _, err := b.CreditCash(enum.LedgerCashRefundable, enum.WTxRecharge, amount, enum.RefRechargeOrder, o.ID, channelName[o.Channel]); err != nil {
		return err
	}
	// 随单赠送按实收比例发放：少付（异常补单、对公到账少于申报）按 实收 ÷ 申报 向下取到分；多付不加送。
	// gift_amount 改写为实际发放额，退款扣回比例（gift_amount × 退款额 ÷ 实收）才对得上。
	gift := o.GiftAmount
	if gift > 0 && amount < o.Amount {
		gift = mulDiv(gift, amount, o.Amount)
		gift -= gift % int64(money.MicrosPerFen)
	}
	if gift > 0 {
		if err := b.Post(wallet.Posting{Ledger: enum.LedgerGift, Type: enum.WTxGift, Amount: gift, RefType: enum.RefRechargeOrder,
			RefID: o.ID, Remark: "充值赠送"}); err != nil {
			return err
		}
	}
	if _, err := b.Commit(ctx); err != nil {
		return err
	}
	var paid any = amount
	if _, err := tx.Exec(ctx, `UPDATE recharge_orders SET status = $2, channel_trade_no = $3, paid_amount = $4, paid_at = $5,
		payer_account_hash = COALESCE($6, payer_account_hash), gift_amount = $7 WHERE id = $1`, o.ID, enum.RechargePaid, tradeNo, paid, paidAt, payerHash, gift); err != nil {
		return err
	}
	o.Status, o.PaidAt, o.PaidAmount, o.GiftAmount = enum.RechargePaid, &paidAt, &amount, gift
	// 首次充值到账、余额预警从没设置过的，系统自动开启
	return s.autoAlertOnFirstRecharge(ctx, tx, o, amount)
}

func (s *Service) payerHash(account string) *string {
	if account == "" || s.Hasher == nil {
		return nil
	}
	// 与 identity_signals kind=3、payout_accounts.account_no_hash 同一个 kind，risk 才能跨列比出「买家付款账户 = 卖家收款账户」
	h := s.Hasher.Hash(signals.HashKindAccountNo, account)
	return &h
}

// errUnknownOrder 表示回调里的订单号不存在。
var errUnknownOrder = errors.New("payment: 订单不存在")

// ApplyNotify 处理一条验签通过的支付结果（回调或主动查单）：按渠道流水号幂等。
// 返回订单当前状态。
func (s *Service) ApplyNotify(ctx context.Context, channelName string, n paychan.Notify) (int16, error) {
	if !n.Paid {
		return 0, nil
	}
	var status int16
	var credited bool
	var uid int64
	err := db.InTx(ctx, s.DB, func(tx pgx.Tx) error {
		credited = false
		o, err := scanOrder(tx.QueryRow(ctx, `SELECT `+orderCols+` FROM recharge_orders WHERE order_no = $1 FOR UPDATE`, n.OrderNo))
		if db.IsNoRows(err) {
			return errUnknownOrder
		}
		if err != nil {
			return err
		}
		uid = o.UserID
		if ch, err := s.Pay.ForChannel(o.Channel); err != nil || ch.Name() != channelName {
			return fmt.Errorf("payment: 订单 %s 的渠道与回调渠道 %s 不符", o.OrderNo, channelName)
		}
		status = o.Status
		if o.ChannelTradeNo != nil && *o.ChannelTradeNo == n.ChannelTradeNo {
			return nil // 幂等：同一渠道流水号已处理
		}
		paidAt := n.PaidAt
		if paidAt.IsZero() {
			paidAt = s.now()
		}
		hash := s.payerHash(n.PayerAccount)
		switch o.Status {
		case enum.RechargePending:
			if int64(n.Amount) == o.Amount {
				reason, err := s.recheckLimits(ctx, tx, o, o.Amount)
				if err != nil {
					return err
				}
				if reason != "" {
					s.log().Warn("payment: 入账复核超限，转异常待财务原路退回", "order_no", o.OrderNo, "reason", reason)
					return s.markAbnormal(ctx, tx, o, n, reason, hash, &status)
				}
				if err := s.credit(ctx, tx, o, o.Amount, n.ChannelTradeNo, paidAt, hash); err != nil {
					return err
				}
				status, credited = enum.RechargePaid, true
				if err := account.RecordSignal(ctx, tx, s.Hasher, o.UserID, enum.SignalPayAccount, n.PayerAccount, s.now()); err != nil {
					return err
				}
				if err := notifyPaid(ctx, tx, o, o.Amount); err != nil {
					return err
				}
				return audit.Write(ctx, tx, audit.Entry{ActorType: enum.ActorSystem, Action: "recharge.paid", ObjectType: "recharge_order",
					ObjectID: o.OrderNo, After: map[string]any{"amount_micros": o.Amount, "channel_trade_no": n.ChannelTradeNo}})
			}
			return s.markAbnormal(ctx, tx, o, n, "amount_mismatch", hash, &status)
		case enum.RechargeClosed:
			return s.markAbnormal(ctx, tx, o, n, "paid_after_close", hash, &status)
		default:
			// 已支付（或异常）订单又收到另一笔渠道流水：重复支付。第一步：记一条「重复支付待退回」（按渠道流水号去重），
			// 进「异常」页与财务待办，财务一键原路退回这一笔（绝不退原订单那一笔）
			return s.recordDuplicate(ctx, tx, o, n, hash)
		}
	})
	if err != nil {
		return 0, err
	}
	if credited {
		wallet.NotifyChanged(ctx, s.Redis, uid)
	}
	return status, nil
}

func (s *Service) markAbnormal(ctx context.Context, tx pgx.Tx, o *Order, n paychan.Notify, reason string, hash *string, status *int16) error {
	paidAt := n.PaidAt
	if paidAt.IsZero() {
		paidAt = s.now()
	}
	if _, err := tx.Exec(ctx, `UPDATE recharge_orders SET status = $2, channel_trade_no = $3, paid_amount = $4, paid_at = $5, abnormal_reason = $6,
		payer_account_hash = COALESCE($7, payer_account_hash) WHERE id = $1`,
		o.ID, enum.RechargeAbnormal, n.ChannelTradeNo, int64(n.Amount), paidAt, reason, hash); err != nil {
		return err
	}
	*status = enum.RechargeAbnormal
	return audit.Write(ctx, tx, audit.Entry{ActorType: enum.ActorSystem, Action: "recharge.abnormal", ObjectType: "recharge_order", ObjectID: o.OrderNo,
		Before: map[string]any{"status": enum.RechargeStatus(o.Status)}, After: map[string]any{"status": "abnormal", "reason": reason,
			"paid_amount_micros": int64(n.Amount), "order_amount_micros": o.Amount}})
}

// HandlePayCallback 是 /api/callback/pay/{name} 的通用处理：验签 → 入账 → 渠道要求的成功应答。
// 渠道未接入 503；验签失败 401（不入账）；入账失败 5xx（让渠道重试）。
func (s *Service) HandlePayCallback(name string) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		ch, ok := s.Pay.ByName(name)
		if !ok {
			httpx.WriteError(w, r, httpx.E(httpx.CodeUnavailable, "支付渠道尚未接入"))
			return
		}
		body, err := readBody(w, r)
		if err != nil {
			httpx.WriteError(w, r, err)
			return
		}
		n, err := ch.ParseNotify(r, body)
		if errors.Is(err, paychan.ErrBadSignature) {
			// 计数在渠道适配器里（st_payment_callback_verify_failed_total{channel,kind,reason}），这里只留一条日志便于对时间
			s.log().Warn("payment: 支付回调验签失败", "channel", name)
			httpx.WriteError(w, r, httpx.E(httpx.CodeUnauthorized, "验签失败"))
			return
		}
		if err != nil {
			httpx.WriteError(w, r, httpx.Wrap(httpx.CodeInvalidRequest, "回调载荷格式不对", err))
			return
		}
		if _, err := s.ApplyNotify(r.Context(), name, n); err != nil {
			if errors.Is(err, errUnknownOrder) {
				httpx.WriteError(w, r, httpx.NotFound("订单不存在"))
				return
			}
			httpx.WriteError(w, r, httpx.Wrap(httpx.CodeUnavailable, "入账失败，请重试", err))
			return
		}
		ch.AckNotify(w)
	})
}

func readBody(w http.ResponseWriter, r *http.Request) ([]byte, error) {
	b, err := io.ReadAll(http.MaxBytesReader(w, r.Body, 256<<10))
	if err != nil {
		var mbe *http.MaxBytesError
		if errors.As(err, &mbe) {
			return nil, httpx.E(httpx.CodeRequestTooLarge, "回调载荷过大")
		}
		return nil, httpx.Wrap(httpx.CodeInvalidRequest, "读取回调载荷失败", err)
	}
	return b, nil
}

// ---- 主动查单（8.2 规则 2：下单后第 1、5、15、30 分钟；30 分钟未付关闭）----

var querySchedule = []time.Duration{time.Minute, 5 * time.Minute, 15 * time.Minute, 30 * time.Minute}

// QueryResult 是一次查单的结果（补单弹窗右侧「实时查单结果」）。
type QueryResult struct {
	Paid           bool       `json:"paid"`
	AmountMicros   int64      `json:"amount_micros"`
	ChannelTradeNo string     `json:"channel_trade_no,omitempty"`
	PaidAt         *time.Time `json:"paid_at"`
}

// QueryOrder 向渠道查单；查到已支付按回调同一流程入账。
func (s *Service) QueryOrder(ctx context.Context, o *Order) (QueryResult, error) {
	var qr QueryResult
	ch, err := s.Pay.ForChannel(o.Channel)
	if err != nil {
		return qr, err
	}
	n, err := ch.Query(ctx, o.OrderNo)
	if err != nil {
		return qr, err
	}
	qr.Paid, qr.AmountMicros, qr.ChannelTradeNo = n.Paid, int64(n.Amount), n.ChannelTradeNo
	if !n.PaidAt.IsZero() {
		t := n.PaidAt
		qr.PaidAt = &t
	}
	if n.Paid {
		if n.OrderNo == "" {
			n.OrderNo = o.OrderNo
		}
		if _, err := s.ApplyNotify(ctx, ch.Name(), n); err != nil {
			return qr, err
		}
	}
	return qr, nil
}

// QueryPending 是 payment.query_pending 任务的一轮。
func (s *Service) QueryPending(ctx context.Context) error {
	rows, err := s.DB.Query(ctx, `SELECT `+orderCols+` FROM recharge_orders WHERE status = $1 AND channel IN ($2, $3) ORDER BY created_at LIMIT 500`,
		enum.RechargePending, enum.ChannelWechat, enum.ChannelAlipay)
	if err != nil {
		return err
	}
	orders, err := pgx.CollectRows(rows, func(r pgx.CollectableRow) (*Order, error) { return scanOrder(r) })
	if err != nil {
		return err
	}
	now := s.now()
	for _, o := range orders {
		qc := int(o.QueryCount)
		if qc < len(querySchedule) && !now.Before(o.CreatedAt.Add(querySchedule[qc])) {
			qr, err := s.QueryOrder(ctx, o)
			if _, uerr := s.DB.Exec(ctx, `UPDATE recharge_orders SET query_count = query_count + 1, last_query_at = $2 WHERE id = $1`, o.ID, now); uerr != nil {
				return uerr
			}
			if err != nil {
				s.log().Warn("payment: 查单失败", "order_no", o.OrderNo, "err", err)
				continue
			}
			if qr.Paid {
				continue
			}
			qc++
		}
		// 第 30 分钟那次查单之后仍未支付：先向渠道关单，成功后再关本地订单
		if qc >= len(querySchedule) && o.ExpiredAt != nil && !now.Before(*o.ExpiredAt) {
			if !s.closeAtChannel(ctx, o, now) {
				continue
			}
			if err := s.closeOrder(ctx, o.OrderNo, "timeout"); err != nil {
				return err
			}
		}
	}
	return nil
}

// ChannelCloseGrace 是渠道关单一直失败时、本地仍保持待支付的最长时间（从订单过期算起）。下单时已带 time_expire，
// 过期后渠道本来就不让付；超过它就只关本地订单，之后万一到账按「关闭后到账」转异常单人工处理（ApplyNotify）。
const ChannelCloseGrace = time.Hour

// closeAtChannel 在本地关单前调渠道关单（paychan.Closer），返回本地是否可以关单：
//   - 渠道没有关单能力（mockpay）或关单成功（含渠道侧没有这笔订单）→ true；
//   - 关单失败（含「已支付不能关」）→ 先查单，查到已付就按回调同一流程入账、不关；否则这一轮不关，下一轮再试；
//     超过过期时间 + ChannelCloseGrace 仍失败就只关本地（记 Warn）。
func (s *Service) closeAtChannel(ctx context.Context, o *Order, now time.Time) bool {
	ch, err := s.Pay.ForChannel(o.Channel)
	if err != nil {
		return true
	}
	cl, ok := ch.(paychan.Closer)
	if !ok {
		return true
	}
	cerr := cl.CloseOrder(ctx, o.OrderNo)
	if cerr == nil {
		return true
	}
	qr, qerr := s.QueryOrder(ctx, o)
	if qerr == nil && qr.Paid {
		s.log().Info("payment: 关单时发现已支付，已按查单入账", "order_no", o.OrderNo)
		return false
	}
	if o.ExpiredAt != nil && !now.Before(o.ExpiredAt.Add(ChannelCloseGrace)) {
		s.log().Warn("payment: 渠道关单持续失败，只关闭本地订单", "order_no", o.OrderNo, "err", cerr)
		return true
	}
	s.log().Warn("payment: 渠道关单失败，下一轮再试", "order_no", o.OrderNo, "err", cerr, "query_err", qerr)
	return false
}

func (s *Service) closeOrder(ctx context.Context, orderNo, reason string) error {
	return db.InTx(ctx, s.DB, func(tx pgx.Tx) error {
		tag, err := tx.Exec(ctx, `UPDATE recharge_orders SET status = $2, close_reason = $3 WHERE order_no = $1 AND status = $4`,
			orderNo, enum.RechargeClosed, reason, enum.RechargePending)
		if err != nil || tag.RowsAffected() == 0 {
			return err
		}
		return audit.Write(ctx, tx, audit.Entry{ActorType: enum.ActorSystem, Action: "recharge.close", ObjectType: "recharge_order", ObjectID: orderNo,
			After: map[string]any{"reason": reason}})
	})
}

// ---- 对公转账 ----

// MaxVouchers 是一次提交的对公转账凭证文件个数上限。
const MaxVouchers = 3

// SubmitVoucher 买家提交对公转账凭证（files 模块上传，用途 = 对公转账凭证）：1–3 个文件，整组替换上次提交的。
func (s *Service) SubmitVoucher(ctx context.Context, uid int64, orderNo string, fileIDs ...int64) (*Order, error) {
	seen := map[int64]bool{}
	var uniq []int64
	for _, id := range fileIDs {
		if !seen[id] {
			seen[id] = true
			uniq = append(uniq, id)
		}
	}
	if len(uniq) == 0 {
		return nil, httpx.BadRequest("请上传转账凭证")
	}
	if len(uniq) > MaxVouchers {
		return nil, httpx.BadRequest("转账凭证最多 3 个文件")
	}
	keys := make([]string, 0, len(uniq))
	for _, fileID := range uniq {
		var key string
		var ownerType int16
		var owner int64
		var purpose int16
		err := s.DB.QueryRow(ctx, `SELECT key, owner_type, owner_id, purpose FROM files WHERE id = $1`, fileID).Scan(&key, &ownerType, &owner, &purpose)
		if db.IsNoRows(err) || (err == nil && (ownerType != enum.FileOwnerUser || owner != uid)) {
			return nil, httpx.NotFound("凭证文件不存在")
		}
		if err != nil {
			return nil, err
		}
		if purpose != enum.FileTransferVchr {
			return nil, httpx.BadRequest("文件用途不是对公转账凭证")
		}
		keys = append(keys, key)
	}
	key := keys[0]
	var out *Order
	err := db.InTx(ctx, s.DB, func(tx pgx.Tx) error {
		o, err := lockOrderByNo(ctx, tx, orderNo)
		if err != nil {
			return err
		}
		if o.UserID != uid {
			return httpx.NotFound("充值订单不存在")
		}
		if o.Channel != enum.ChannelOffline {
			return httpx.BadRequest("只有对公转账订单需要上传凭证")
		}
		if o.Status != enum.RechargePending || o.ConfirmSubmittedAt != nil {
			return httpx.Conflict("订单已进入财务处理，不能再改凭证")
		}
		now := s.now()
		if _, err := tx.Exec(ctx, `UPDATE recharge_orders SET voucher_key = $2, voucher_submitted_at = $3, voucher_keys = $4 WHERE id = $1`,
			o.ID, key, now, keys); err != nil {
			return err
		}
		o.VoucherKey, o.VoucherSubmittedAt, o.VoucherKeys = &key, &now, keys
		out = o
		return nil
	})
	return out, err
}

// OfflineConfirm 是对公入账第一步的参数（确认入账弹窗）。
type OfflineConfirm struct {
	BankTradeNo   string `json:"bank_trade_no"`
	AmountMicros  int64  `json:"amount_micros"` // 实际到账金额
	PayerName     string `json:"payer_name"`
	ArrivedOn     string `json:"arrived_on"` // 2026-11-12
	ReceiptFileID string `json:"receipt_file_id,omitempty"`
	Note          string `json:"note,omitempty"`
}

// SubmitOfflineConfirm 财务经办提交复核：只写待复核参数，不入账（README「待复核类操作的存放」）。
func (s *Service) SubmitOfflineConfirm(ctx context.Context, staff int64, orderNo string, c OfflineConfirm) (*Order, error) {
	return s.submitOffline(ctx, staff, orderNo, c, offlineSubmitOpt{})
}

// offlineSubmitOpt 是导入网银流水生成经办记录时的附加参数（bank_offline.go）。
type offlineSubmitOpt struct {
	source string             // recharge_orders.confirm_source：bank_import:<导入单号>#<行号>
	auto   *automation.Action // 非空 = 系统按导入的流水生成（auto_actions + 审计 actor=系统，替代员工审计）；经办人仍记导入流水的员工
	reopen bool               // 关单后到账补单：已关闭、从没付过的对公订单先恢复待支付再经办
	// manualLate：充值订单页手工「关单后到账补单」。只接系统 7 天自动关闭（close_reason=offline_expired）的订单，说明必填；
	// 财务驳回、买家取消的单子不能这样重开（仍可经导入流水的「关单后到账」行补单）。
	manualLate bool
}

// SubmitLateOffline 充值订单页手工「关单后到账补单」：系统 7 天自动关闭的对公订单关单后才到账，财务在网银核对到这笔钱后
// 直接在充值订单里经办（恢复待支付 + 写经办记录，等第二个人复核），不必先拼一份银行流水文件导入。
func (s *Service) SubmitLateOffline(ctx context.Context, staff int64, orderNo string, c OfflineConfirm) (*Order, error) {
	if strings.TrimSpace(c.Note) == "" {
		return nil, httpx.BadRequest("关单后到账补单要写说明（例如：周末转账，第 8 天到账）")
	}
	return s.submitOffline(ctx, staff, orderNo, c, offlineSubmitOpt{reopen: true, manualLate: true})
}

func (s *Service) submitOffline(ctx context.Context, staff int64, orderNo string, c OfflineConfirm, opt offlineSubmitOpt) (*Order, error) {
	if c.BankTradeNo == "" || c.PayerName == "" || c.ArrivedOn == "" {
		return nil, httpx.BadRequest("银行流水号、付款户名、到账日期必填")
	}
	if _, err := time.Parse("2006-01-02", c.ArrivedOn); err != nil {
		return nil, httpx.BadRequest("到账日期格式为 YYYY-MM-DD")
	}
	if c.AmountMicros <= 0 || !money.IsFenMultiple(money.Micros(c.AmountMicros)) {
		return nil, httpx.BadRequest("实际到账金额必须为正，且到分")
	}
	var out *Order
	var credited bool
	err := db.InTx(ctx, s.DB, func(tx pgx.Tx) error {
		credited = false
		o, err := lockOrderByNo(ctx, tx, orderNo)
		if err != nil {
			return err
		}
		if opt.manualLate && (o.CloseReason == nil || *o.CloseReason != "offline_expired") {
			return httpx.Conflict("只有系统 7 天自动关闭的对公订单可以在这里补单；财务驳回、买家取消的订单请经「银行文件」导入流水处理或线下原路退回")
		}
		if opt.reopen {
			if err := reopenClosedOffline(ctx, tx, o); err != nil {
				return err
			}
		}
		if o.Channel != enum.ChannelOffline || o.Status != enum.RechargePending {
			return httpx.Conflict("只有待支付的对公转账订单可以确认入账")
		}
		if o.ConfirmSubmittedAt != nil {
			return httpx.Conflict("该订单已提交复核")
		}
		if c.AmountMicros != o.Amount && c.Note == "" {
			return httpx.BadRequest("实际到账金额与申报金额不一致，需要填写说明")
		}
		var name *string
		if err := tx.QueryRow(ctx, `SELECT real_name FROM identity_verifications WHERE user_id = $1 AND kind = $2 AND status = $3
			ORDER BY decided_at DESC NULLS LAST LIMIT 1`, o.UserID, enum.IdentityEnterprise, enum.KYCApproved).Scan(&name); err != nil && !db.IsNoRows(err) {
			return err
		}
		if name == nil || *name != c.PayerName {
			return httpx.Conflict("付款户名与企业实名主体不一致，不能确认，只能驳回并线下原路退回")
		}
		var used bool
		if err := tx.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM recharge_orders WHERE channel = $1 AND channel_trade_no = $2 AND id <> $3)`,
			enum.ChannelOffline, c.BankTradeNo, o.ID).Scan(&used); err != nil {
			return err
		}
		if used {
			return httpx.Conflict("该银行流水号已被其他订单使用")
		}
		payload, _ := json.Marshal(c)
		now := s.now()
		var src any
		if opt.source != "" {
			src = opt.source
		}
		if _, err := tx.Exec(ctx, `UPDATE recharge_orders SET confirm_payload = $2, confirmed_by = $3, confirm_submitted_at = $4, channel_trade_no = $5,
			confirm_source = $6 WHERE id = $1`, o.ID, payload, staff, now, c.BankTradeNo, src); err != nil {
			return err
		}
		o.ConfirmPayload, o.ConfirmedBy, o.ConfirmSubmittedAt, o.ChannelTradeNo = payload, &staff, &now, &c.BankTradeNo
		out = o
		after := map[string]any{"bank_trade_no": c.BankTradeNo, "amount_micros": c.AmountMicros, "payer_name": c.PayerName, "arrived_on": c.ArrivedOn}
		if opt.source != "" {
			after["source"], after["handled_by"] = opt.source, ids.Format(ids.Staff, staff)
		}
		if opt.auto != nil {
			a := *opt.auto
			a.ObjectType, a.ObjectID, a.UserID, a.Amount, a.AuditAction, a.After = "recharge_order", o.OrderNo, o.UserID, c.AmountMicros,
				"recharge.offline_confirm.submit", after
			if _, err := automation.Done(ctx, tx, a, now); err != nil {
				return err
			}
		} else if err := audit.Write(ctx, tx, audit.Entry{Action: "recharge.offline_confirm.submit", ObjectType: "recharge_order", ObjectID: o.OrderNo, After: after}); err != nil {
			return err
		}
		// 单管理员模式下经办即入账（省掉「待复核」那一步），硬校验（户名 = 企业实名、流水号未被用过、金额不符须说明）已在上面做过
		credited, err = approval.Submit(ctx, tx, "recharge.offline_confirm.review", "recharge_order", o.OrderNo, func() (e error) {
			if opt.reopen {
				// 关单后到账：距下单已过了一段时间，入账前按到账金额再核一次限额（与异常单自动补单同口径）；不通过的不入账，钱由财务网银退回
				lim, err := s.recheckLimits(ctx, tx, o, c.AmountMicros)
				if err != nil {
					return err
				}
				if lim != "" {
					return httpx.Conflict("关单后到账的这笔超出充值限额（" + abnormalReasonText[lim] + "），不能入账，请网银原路退回并驳回订单")
				}
			}
			out, e = s.approveOfflineTx(ctx, tx, o, staff, c.Note, nil)
			return e
		})
		return err
	})
	if db.IsUniqueViolation(err, "recharge_orders_trade_uq") {
		return nil, httpx.Conflict("该银行流水号已被其他订单使用")
	}
	if err == nil && credited {
		wallet.NotifyChanged(ctx, s.Redis, out.UserID)
	}
	return out, err
}

// ReviewOfflineConfirm 复核：approve 按实际到账金额入账；reject 清空待复核参数。复核人不能是经办人。
func (s *Service) ReviewOfflineConfirm(ctx context.Context, reviewer int64, orderNo string, approve bool, note string) (*Order, error) {
	return s.reviewOfflineConfirm(ctx, reviewer, orderNo, approve, note, nil)
}

// reviewOfflineConfirm 同 ReviewOfflineConfirm；guard 不为空时在行锁内、入账前再查一次（批量复核用：登记内容在预检后变了就让这一笔失败）。
func (s *Service) reviewOfflineConfirm(ctx context.Context, reviewer int64, orderNo string, approve bool, note string,
	guard func(o *Order, c OfflineConfirm) error) (*Order, error) {
	if !approve && note == "" {
		return nil, httpx.BadRequest("驳回复核需要填写意见")
	}
	var out *Order
	var uid int64
	err := db.InTx(ctx, s.DB, func(tx pgx.Tx) error {
		o, err := lockOrderByNo(ctx, tx, orderNo)
		if err != nil {
			return err
		}
		if o.Channel != enum.ChannelOffline || o.Status != enum.RechargePending || o.ConfirmSubmittedAt == nil {
			return httpx.Conflict("该订单没有待复核的入账")
		}
		if o.ConfirmedBy != nil && *o.ConfirmedBy == reviewer {
			if err := approval.Self(ctx, tx, httpx.E(httpx.CodeForbidden, "复核人不能是经办人"), "recharge.offline_confirm.review", "recharge_order", o.OrderNo); err != nil {
				return err
			}
		}
		uid = o.UserID
		if !approve {
			if _, err := tx.Exec(ctx, `UPDATE recharge_orders SET confirm_payload = NULL, confirmed_by = NULL, confirm_submitted_at = NULL,
				channel_trade_no = NULL WHERE id = $1`, o.ID); err != nil {
				return err
			}
			out, err = scanOrder(tx.QueryRow(ctx, `SELECT `+orderCols+` FROM recharge_orders WHERE id = $1`, o.ID))
			if err != nil {
				return err
			}
			return audit.Write(ctx, tx, audit.Entry{Action: "recharge.offline_confirm.reject", ObjectType: "recharge_order", ObjectID: o.OrderNo,
				Before: json.RawMessage(o.ConfirmPayload), After: map[string]any{"note": note}})
		}
		out, err = s.approveOfflineTx(ctx, tx, o, reviewer, note, guard)
		return err
	})
	if db.IsCheckViolation(err) {
		return nil, httpx.E(httpx.CodeForbidden, "复核人不能是经办人")
	}
	if err == nil && approve {
		wallet.NotifyChanged(ctx, s.Redis, uid)
	}
	return out, err
}

// approveOfflineTx 是对公入账复核通过的动作（订单已锁、待复核参数已写）：按登记的到账金额入账、记复核人、站内信、审计。
// 两步模式下由复核人调用；单管理员模式下由 submitOffline 在经办的同一事务里直接调用（复核人 = 经办人）。
func (s *Service) approveOfflineTx(ctx context.Context, tx pgx.Tx, o *Order, reviewer int64, note string, guard func(o *Order, c OfflineConfirm) error) (*Order, error) {
	var c OfflineConfirm
	if err := json.Unmarshal(o.ConfirmPayload, &c); err != nil {
		return nil, err
	}
	if guard != nil {
		if err := guard(o, c); err != nil {
			return nil, err
		}
	}
	arrived, _ := time.ParseInLocation("2006-01-02", c.ArrivedOn, clock.Shanghai)
	before, _ := wallet.Get(ctx, tx, o.UserID)
	if err := s.credit(ctx, tx, o, c.AmountMicros, c.BankTradeNo, arrived.UTC(), nil); err != nil {
		return nil, err
	}
	if _, err := tx.Exec(ctx, `UPDATE recharge_orders SET confirm_reviewed_by = $2 WHERE id = $1`, o.ID, reviewer); err != nil {
		return nil, err
	}
	after, _ := wallet.Get(ctx, tx, o.UserID)
	if err := notifyPaid(ctx, tx, o, c.AmountMicros); err != nil {
		return nil, err
	}
	out, err := scanOrder(tx.QueryRow(ctx, `SELECT `+orderCols+` FROM recharge_orders WHERE id = $1`, o.ID))
	if err != nil {
		return nil, err
	}
	return out, audit.Write(ctx, tx, audit.Entry{Action: "recharge.offline_confirm.approve", ObjectType: "recharge_order", ObjectID: o.OrderNo,
		Before: map[string]any{"cash_refundable": before.CashRefundable}, After: map[string]any{"cash_refundable": after.CashRefundable,
			"amount_micros": c.AmountMicros, "confirmed_by": ids.Format(ids.Staff, *o.ConfirmedBy), "note": note}})
}

// RejectOffline 驳回对公转账（付款户名不一致原路退回时也用它）：PENDING → CLOSED，原因必填。
func (s *Service) RejectOffline(ctx context.Context, orderNo, reason string) (*Order, error) {
	if reason == "" {
		return nil, httpx.BadRequest("驳回原因必填")
	}
	var out *Order
	err := db.InTx(ctx, s.DB, func(tx pgx.Tx) error {
		o, err := lockOrderByNo(ctx, tx, orderNo)
		if err != nil {
			return err
		}
		if o.Channel != enum.ChannelOffline || o.Status != enum.RechargePending {
			return httpx.Conflict("只有待支付的对公转账订单可以驳回")
		}
		if _, err := tx.Exec(ctx, `UPDATE recharge_orders SET status = $2, close_reason = $3, confirm_payload = NULL, confirmed_by = NULL,
			confirm_submitted_at = NULL, channel_trade_no = NULL WHERE id = $1`, o.ID, enum.RechargeClosed, "offline_rejected: "+reason); err != nil {
			return err
		}
		out, err = scanOrder(tx.QueryRow(ctx, `SELECT `+orderCols+` FROM recharge_orders WHERE id = $1`, o.ID))
		if err != nil {
			return err
		}
		return audit.Write(ctx, tx, audit.Entry{Action: "recharge.offline_reject", ObjectType: "recharge_order", ObjectID: o.OrderNo,
			Before: map[string]any{"status": "pending"}, After: map[string]any{"status": "closed", "reason": reason}})
	})
	return out, err
}

// Repair 是财务对异常订单的处理（「补单」）：
//
//	query：向渠道实时查单（PENDING、CLOSED 的在线订单；查到已支付按回调流程处理），返回查单结果
//	credit：ABNORMAL → PAID，按渠道实收金额入账（按渠道流水号幂等，重复点击不重复入账）
//	return / return_manual：见 returns.go（调渠道原路退回；或已在商户后台退回、人工登记）
func (s *Service) Repair(ctx context.Context, staff int64, orderNo, action, note string) (*Order, *QueryResult, error) {
	if action == "query" {
		o, err := getOrderByNo(ctx, s.DB, orderNo)
		if err != nil {
			return nil, nil, err
		}
		if o.Channel == enum.ChannelOffline {
			return nil, nil, httpx.BadRequest("对公转账订单不能查单")
		}
		qr, err := s.QueryOrder(ctx, o)
		if err != nil {
			return nil, nil, httpx.Wrap(httpx.CodeUnavailable, "渠道查单失败", err)
		}
		o, err = getOrderByNo(ctx, s.DB, orderNo)
		return o, &qr, err
	}
	if note == "" {
		return nil, nil, httpx.BadRequest("补单说明必填")
	}
	var out *Order
	var uid int64
	err := db.InTx(ctx, s.DB, func(tx pgx.Tx) error {
		o, err := lockOrderByNo(ctx, tx, orderNo)
		if err != nil {
			return err
		}
		uid = o.UserID
		if o.Status != enum.RechargeAbnormal {
			return httpx.Conflict("只有异常待处理的订单可以补单或退回")
		}
		switch action {
		case "credit":
			// 审查修正：这张单已经发起过原路退回（退回中、退回失败）时不能补入账，
			// 否则渠道之后报退款成功（退回失败也可能转成功），同一笔钱会既进钱包又退回买家。
			var returning int16
			if err := tx.QueryRow(ctx, `SELECT COALESCE(max(status), 0) FROM recharge_returns WHERE order_id = $1 AND kind = $2 AND status IN ($3, $4)`,
				o.ID, ReturnKindAbnormal, ReturnProcessing, ReturnFailed).Scan(&returning); err != nil {
				return err
			}
			if returning == ReturnProcessing {
				return httpx.Conflict("这张订单正在原路退回，不能补入账；请等渠道退款结果")
			}
			if returning == ReturnFailed {
				return httpx.Conflict("这张订单发起过原路退回（退回失败），不能再补入账；请重试退回，或在商户后台退回后登记")
			}
			amount := o.Amount
			if o.PaidAmount != nil {
				amount = *o.PaidAmount
			}
			if !money.IsFenMultiple(money.Micros(amount)) {
				return httpx.Conflict("渠道实收金额不是 1 分的整数倍，请转人工")
			}
			// 与自动补单（auto.go）一样，入账前锁用户行复核充值限额（首充上限、未实名累计上限、
			// 单用户余额上限）；不通过的只能原路退回，一个财务点「补单」不能越过限额。
			lim, err := s.recheckLimits(ctx, tx, o, amount)
			if err != nil {
				return err
			}
			if lim != "" {
				return httpx.Conflict("限额复核不通过（" + abnormalReasonText[lim] + "），不能补单入账，请原路退回")
			}
			trade := ""
			if o.ChannelTradeNo != nil {
				trade = *o.ChannelTradeNo
			}
			paidAt := s.now()
			if o.PaidAt != nil {
				paidAt = *o.PaidAt
			}
			if err := s.credit(ctx, tx, o, amount, trade, paidAt, nil); err != nil {
				return err
			}
		default:
			return httpx.BadRequest("action 取 query、credit、return 或 return_manual")
		}
		if _, err := tx.Exec(ctx, `UPDATE recharge_orders SET repaired_by = $2, repair_note = $3 WHERE id = $1`, o.ID, staff, note); err != nil {
			return err
		}
		out, err = scanOrder(tx.QueryRow(ctx, `SELECT `+orderCols+` FROM recharge_orders WHERE id = $1`, o.ID))
		if err != nil {
			return err
		}
		return audit.Write(ctx, tx, audit.Entry{Action: "recharge.repair." + action, ObjectType: "recharge_order", ObjectID: o.OrderNo,
			Before: map[string]any{"status": "abnormal", "abnormal_reason": o.AbnormalReason}, After: map[string]any{"status": enum.RechargeStatus(out.Status), "note": note}})
	})
	if err == nil && action == "credit" {
		wallet.NotifyChanged(ctx, s.Redis, uid)
	}
	return out, nil, err
}

// notifyPaid 发「充值到账」站内信（附 A）。
func notifyPaid(ctx context.Context, q db.Querier, o *Order, amount int64) error {
	_, err := notify.Send(ctx, q, notify.Message{UserID: o.UserID, Kind: notify.KindRechargePaid, Title: "充值到账",
		Body: fmt.Sprintf("订单 %s 充值 ¥%s 已到账。", o.OrderNo, money.FormatYuan(money.Micros(amount), 2)), Target: "/wallet",
		DedupeKey: "recharge_paid:" + o.OrderNo})
	return err
}

// notifyRefund 发退款进度 / 完成站内信。
func notifyRefund(ctx context.Context, q db.Querier, uid int64, kind notify.Kind, refundNo, body string) error {
	_, err := notify.Send(ctx, q, notify.Message{UserID: uid, Kind: kind, Body: body, Target: "/wallet",
		DedupeKey: fmt.Sprintf("refund:%s:%d", refundNo, kind)})
	return err
}
