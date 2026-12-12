package promo

import (
	"context"
	"encoding/json"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	"speedtoken/server/internal/market"
	"speedtoken/server/internal/notify"
	"speedtoken/server/internal/platform/audit"
	"speedtoken/server/internal/platform/clock"
	"speedtoken/server/internal/platform/db"
	"speedtoken/server/internal/platform/enum"
	"speedtoken/server/internal/platform/httpx"
	"speedtoken/server/internal/platform/ids"
	"speedtoken/server/internal/platform/money"
	"speedtoken/server/internal/platform/settings"
	"speedtoken/server/internal/risk/acctgroup"
	"speedtoken/server/internal/wallet"
)

// 邀请奖励。只做一级：A 邀请 B（B 注册时带 invite_code = A 的 usr_ ID，已有 users.invited_by）。
//  1. 触发：B 的第一笔「单笔到账 ≥ referral_min_recharge」的充值（状态已支付或部分退款）到账满 10 分钟——等关联识别的增量任务
//     （每分钟）把 B 的新信号算进组和疑似关联；只看到账 3 天内的单，开关从关到开时不给历史邀请补发。
//  2. 每个被邀请人只判断一次（referral_rewards.invitee_id 唯一），发了或没发都记。
//  3. 不发（整对）：两份金额都为 0（disabled）；A 或 B 账号不可用；A、B 相关（acctgroup 赠金拦截：同组、疑似关联、同设备、
//     现算弱信号 ≥ 60——邀请关系本身计 30 分，再叠一项同 IP、或同网段 + 同 UA 就达到）；A 当天 / 当月已得奖励次数到上限；
//     全平台当天合计（两份之和）会超过 referral_daily_total。
//  4. A 本人从没有过充值到账的，A 那份不发（inviter_unpaid），B 照发——第 5 条「赠送在首次实付后发放」对双方都适用。
//     A 的次数上限只数 A 实际拿到的。
//  5. 发放：双方各一条 gift 流水（ref_type referral，ref_id = referral_rewards.id），站内信告知；只能用于自营、不可退。
//     B 之后退款不收回奖励（赠送余额本来就不能退、不能提现，滥用成本由上限封住）。

// 未发原因（referral_rewards.skip_reason / inviter_skip_reason）。
const (
	SkipDisabled        = "disabled"
	SkipRelated         = "related"
	SkipInviterInactive = "inviter_inactive"
	SkipInviteeInactive = "invitee_inactive"
	SkipInviterDaily    = "inviter_daily"
	SkipInviterMonthly  = "inviter_monthly"
	SkipDailyTotal      = "daily_total"
	SkipInviterUnpaid   = "inviter_unpaid"
)

const (
	referralDelay    = 10 * time.Minute
	referralLookback = 3 * 24 * time.Hour
	referralLockKey  = int64(0x5245_4645_5200) // "REFER"
)

// ReferralConfig 是邀请奖励的设置。
type ReferralConfig struct {
	InviterReward int64 `json:"inviter_reward_micros"`
	InviteeReward int64 `json:"invitee_reward_micros"`
	MinRecharge   int64 `json:"min_recharge_micros"`
	InviterDaily  int64 `json:"inviter_daily_max"`
	InviterMonth  int64 `json:"inviter_monthly_max"`
	DailyTotal    int64 `json:"daily_total_micros"`
}

// Enabled 是否开启（两份金额有一份 > 0）。
func (c ReferralConfig) Enabled() bool { return c.InviterReward > 0 || c.InviteeReward > 0 }

func (s *Service) referralConfig(ctx context.Context) ReferralConfig {
	c := ReferralConfig{InviterReward: 2_000_000, InviteeReward: 2_000_000, MinRecharge: 10_000_000, InviterDaily: 5, InviterMonth: 30, DailyTotal: 500_000_000}
	if s.Settings == nil {
		return c
	}
	for _, x := range []struct {
		key string
		out *int64
	}{{settings.ReferralInviterReward, &c.InviterReward}, {settings.ReferralInviteeReward, &c.InviteeReward}, {settings.ReferralMinRecharge, &c.MinRecharge},
		{settings.ReferralInviterDailyMax, &c.InviterDaily}, {settings.ReferralInviterMonthlyMax, &c.InviterMonth}, {settings.ReferralDailyTotal, &c.DailyTotal}} {
		if v, err := s.Settings.Int64(ctx, x.key); err == nil {
			*x.out = v
		}
	}
	c.InviterReward, c.InviteeReward = max(0, c.InviterReward), max(0, c.InviteeReward)
	return c
}

// realPaidExists 返回「该用户有过一笔真实实付」的 SQL 片段：
// 只认已到账（Paid）或部分退款（PartRefunded）的订单，且实收减已退 >= 门槛；
// 退款中、已全额退款的不算，防「充 0.01 元再全退」骗赠送余额（赠送余额在首次实付后发放）。
// uid / minAmt / paid / partRefunded 是占位符（如 "$1"）。
func realPaidExists(uid, minAmt, paid, partRefunded string) string {
	return `EXISTS (SELECT 1 FROM recharge_orders o WHERE o.user_id = ` + uid + ` AND o.paid_at IS NOT NULL
		AND o.status IN (` + paid + `, ` + partRefunded + `) AND COALESCE(o.paid_amount, o.amount) - o.refunded_amount >= ` + minAmt + `)`
}

// Decision 是一对邀请关系的判断结果（纯函数 Decide 的输出）。
type Decision struct {
	Skip          string // 非空 = 整对不发
	InviterAmount int64
	InviteeAmount int64
	InviterSkip   string // 只是邀请人那份不发的原因
}

// Facts 是判断所需的事实（由 ProcessReferrals 从库里取）。
type Facts struct {
	InviterActive, InviteeActive bool
	Related                      bool
	InviterPaid                  bool  // 邀请人本人有过充值到账
	InviterToday, InviterMonth   int64 // 邀请人今天 / 本月已发放（status=1）的邀请对数，含邀请人那份降级为 0 的
	PlatformToday                int64 // 全平台今天已发合计（微元）
}

// Decide 按规则判断发不发、各发多少（纯函数）。
func Decide(c ReferralConfig, f Facts) Decision {
	switch {
	case !c.Enabled():
		return Decision{Skip: SkipDisabled}
	case !f.InviterActive:
		return Decision{Skip: SkipInviterInactive}
	case !f.InviteeActive:
		return Decision{Skip: SkipInviteeInactive}
	case f.Related:
		return Decision{Skip: SkipRelated}
	}
	// 邀请人每日 / 每月上限按「这条邀请链接促成的已发放对数」算，不论邀请人那份发没发：
	// 否则从不充值的邀请人（那份降级为 0）不受上限，一个链接就能刷光全平台每日预算。先查上限，再做未充值降级。
	switch {
	case f.InviterToday >= c.InviterDaily:
		return Decision{Skip: SkipInviterDaily}
	case f.InviterMonth >= c.InviterMonth:
		return Decision{Skip: SkipInviterMonthly}
	}
	d := Decision{InviterAmount: c.InviterReward, InviteeAmount: c.InviteeReward}
	if !f.InviterPaid && d.InviterAmount > 0 {
		d.InviterAmount, d.InviterSkip = 0, SkipInviterUnpaid
	}
	if f.PlatformToday+d.InviterAmount+d.InviteeAmount > c.DailyTotal {
		return Decision{Skip: SkipDailyTotal}
	}
	if d.InviterAmount == 0 && d.InviteeAmount == 0 {
		return Decision{Skip: SkipDisabled}
	}
	return d
}

// ReferralResult 是一轮任务的结果。
type ReferralResult struct {
	Rewarded int
	Skipped  int
}

type referralCand struct {
	invitee, inviter, order int64
}

// ProcessReferrals 判断并发放待处理的邀请奖励（定时任务）。
func (s *Service) ProcessReferrals(ctx context.Context) (*ReferralResult, error) {
	now := s.now()
	cfg := s.referralConfig(ctx)
	rows, err := s.DB.Query(ctx, `SELECT u.id, u.invited_by, o.id FROM users u
		JOIN LATERAL (SELECT ro.id, ro.paid_at FROM recharge_orders ro
		               WHERE ro.user_id = u.id AND ro.paid_at IS NOT NULL AND ro.status IN ($4, $5) AND COALESCE(ro.paid_amount, ro.amount) >= $1
		               ORDER BY ro.paid_at, ro.id LIMIT 1) o ON true
		WHERE u.invited_by IS NOT NULL AND u.invited_by <> u.id
		  AND NOT EXISTS (SELECT 1 FROM referral_rewards r WHERE r.invitee_id = u.id)
		  AND o.paid_at <= $2 AND o.paid_at >= $3
		ORDER BY o.paid_at, u.id LIMIT 500`, max(cfg.MinRecharge, 1), now.Add(-referralDelay), now.Add(-referralLookback),
		enum.RechargePaid, enum.RechargePartRefunded)
	if err != nil {
		return nil, err
	}
	var cands []referralCand
	for rows.Next() {
		var c referralCand
		if err := rows.Scan(&c.invitee, &c.inviter, &c.order); err != nil {
			rows.Close()
			return nil, err
		}
		cands = append(cands, c)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, err
	}
	res := &ReferralResult{}
	for _, c := range cands {
		granted, err := s.processReferral(ctx, cfg, c, now)
		if err != nil {
			return res, err
		}
		if granted {
			res.Rewarded++
		} else {
			res.Skipped++
		}
	}
	return res, nil
}

func (s *Service) processReferral(ctx context.Context, cfg ReferralConfig, c referralCand, now time.Time) (bool, error) {
	var granted bool
	err := db.InTx(ctx, s.DB, func(tx pgx.Tx) error {
		granted = false
		if _, err := tx.Exec(ctx, `SELECT pg_advisory_xact_lock($1)`, referralLockKey); err != nil {
			return err
		}
		var done bool
		if err := tx.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM referral_rewards WHERE invitee_id = $1)`, c.invitee).Scan(&done); err != nil {
			return err
		}
		if done {
			return nil
		}
		var f Facts
		dayStart := startOfDay(now)
		monthStart := time.Date(dayStart.Year(), dayStart.Month(), 1, 0, 0, 0, 0, clock.Shanghai)
		if err := tx.QueryRow(ctx, `SELECT
			  COALESCE((SELECT status = $3 FROM users WHERE id = $1), false),
			  COALESCE((SELECT status = $3 FROM users WHERE id = $2), false),
			  `+realPaidExists("$1", "$6", "$7", "$8")+`,
			  (SELECT count(*) FROM referral_rewards WHERE inviter_id = $1 AND status = 1 AND created_at >= $4),
			  (SELECT count(*) FROM referral_rewards WHERE inviter_id = $1 AND status = 1 AND created_at >= $5),
			  (SELECT COALESCE(sum(inviter_amount + invitee_amount), 0)::bigint FROM referral_rewards WHERE created_at >= $4)`,
			c.inviter, c.invitee, enum.UserActive, dayStart, monthStart, max(cfg.MinRecharge, 1), enum.RechargePaid, enum.RechargePartRefunded).
			Scan(&f.InviterActive, &f.InviteeActive, &f.InviterPaid, &f.InviterToday, &f.InviterMonth, &f.PlatformToday); err != nil {
			return err
		}
		var hit *acctgroup.GiftHit
		if cfg.Enabled() && f.InviterActive && f.InviteeActive {
			h, err := acctgroup.PairGiftHit(ctx, tx, c.inviter, c.invitee)
			if err != nil {
				return err
			}
			hit, f.Related = h, h != nil
		}
		d := Decide(cfg, f)
		rid := ids.New()
		status := int16(1)
		var skip, invSkip, ev any
		if d.Skip != "" {
			status, skip = 2, d.Skip
		}
		if d.InviterSkip != "" {
			invSkip = d.InviterSkip
		}
		if hit != nil {
			ev = hit.JSON()
		}
		if _, err := tx.Exec(ctx, `INSERT INTO referral_rewards (id, inviter_id, invitee_id, order_id, status, skip_reason, inviter_amount, invitee_amount,
			inviter_skip_reason, evidence, created_at) VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11)`,
			rid, c.inviter, c.invitee, c.order, status, skip, d.InviterAmount, d.InviteeAmount, invSkip, ev, now); err != nil {
			return err
		}
		if d.Skip != "" {
			return nil
		}
		ext := ids.Format(ids.ReferralReward, rid)
		for _, g := range []struct {
			uid    int64
			amount int64
			remark string
			title  string
			body   string
			target string
		}{
			{c.inviter, d.InviterAmount, "邀请奖励（邀请的好友首次充值）", "邀请奖励已到账",
				"你邀请的好友完成了首次充值，奖励 " + money.FormatYuan(money.Micros(d.InviterAmount), 2) + " 元赠送余额已到账，可用于平台自营模型，不可退。", "/invite"},
			{c.invitee, d.InviteeAmount, "受邀奖励（首次充值）", "受邀奖励已到账",
				"感谢通过好友邀请注册并完成首次充值，奖励 " + money.FormatYuan(money.Micros(d.InviteeAmount), 2) + " 元赠送余额已到账，可用于平台自营模型，不可退。", "/wallet"},
		} {
			if g.amount <= 0 {
				continue
			}
			b, err := wallet.Open(ctx, tx, g.uid)
			if err != nil {
				return err
			}
			if err := b.Post(wallet.Posting{Ledger: enum.LedgerGift, Type: enum.WTxGift, Amount: g.amount, RefType: enum.RefReferral, RefID: rid, Remark: g.remark}); err != nil {
				return err
			}
			if _, err := b.Commit(ctx); err != nil {
				return err
			}
			if _, err := notify.Send(ctx, tx, notify.Message{UserID: g.uid, Kind: notify.KindSystemNotice, Title: g.title, Body: g.body, Target: g.target,
				DedupeKey: ext + ":" + ids.Format(ids.User, g.uid)}); err != nil {
				return err
			}
		}
		granted = true
		return audit.Write(ctx, tx, audit.Entry{ActorType: enum.ActorSystem, Action: "referral.reward", ObjectType: "referral_reward", ObjectID: ext,
			After: map[string]any{"inviter": ids.Format(ids.User, c.inviter), "invitee": ids.Format(ids.User, c.invitee),
				"inviter_micros": d.InviterAmount, "invitee_micros": d.InviteeAmount, "inviter_skip": d.InviterSkip,
				"order": ids.Format(ids.RechargeOrder, c.order)}})
	})
	if err == nil && granted {
		wallet.NotifyChanged(ctx, s.Redis, c.inviter, c.invitee)
	}
	return granted, err
}

// startOfDay 返回 now 所在北京时间自然日的 0 点。
func startOfDay(now time.Time) time.Time {
	t := now.In(clock.Shanghai)
	return time.Date(t.Year(), t.Month(), t.Day(), 0, 0, 0, 0, clock.Shanghai)
}

// ---- 买家：我的邀请 ----

// InviteRecord 是我邀请的一个人（手机号脱敏）。
type InviteRecord struct {
	Phone         string     `json:"phone_masked"`
	RegisteredAt  time.Time  `json:"registered_at"`
	Status        string     `json:"status"` // pending（等待首次充值）/ rewarded / skipped
	Reason        string     `json:"reason,omitempty"`
	InviterMicros int64      `json:"my_reward_micros"`
	RewardedAt    *time.Time `json:"rewarded_at"`
}

// BuyerReason 是给邀请人看的未发原因（关联类不细说，统一「不符合活动规则」，与体验额度同口径）。
func BuyerReason(skip, inviterSkip string) string {
	switch skip {
	case "":
		if inviterSkip == SkipInviterUnpaid {
			return "你还没有充值到账，这次只给好友发了奖励（你首次充值后邀请的好友才给你发）"
		}
		return ""
	case SkipInviterDaily:
		return "超过每天邀请奖励次数上限"
	case SkipInviterMonthly:
		return "超过每月邀请奖励次数上限"
	case SkipDailyTotal:
		return "当天活动名额已发完"
	case SkipDisabled:
		return "活动未开启"
	}
	return "不符合活动规则"
}

func maskPhone(p string) string {
	if len(p) < 7 {
		return "****"
	}
	return p[:3] + "****" + p[len(p)-4:]
}

func (s *Service) handleInvite(w http.ResponseWriter, r *http.Request) error {
	uid, err := userID(r)
	if err != nil {
		return err
	}
	ctx := r.Context()
	cfg := s.referralConfig(ctx)
	rows, err := s.DB.Query(ctx, `SELECT u.phone, u.created_at, r.status, r.skip_reason, r.inviter_skip_reason, COALESCE(r.inviter_amount, 0), r.created_at
		FROM users u LEFT JOIN referral_rewards r ON r.invitee_id = u.id
		WHERE u.invited_by = $1 ORDER BY u.created_at DESC LIMIT 200`, uid)
	if err != nil {
		return err
	}
	defer rows.Close()
	recs := []InviteRecord{}
	var invited, rewarded int64
	var earned int64
	for rows.Next() {
		var x InviteRecord
		var phone string
		var st *int16
		var skip, invSkip *string
		var at *time.Time
		if err := rows.Scan(&phone, &x.RegisteredAt, &st, &skip, &invSkip, &x.InviterMicros, &at); err != nil {
			return err
		}
		x.Phone = maskPhone(phone)
		invited++
		switch {
		case st == nil:
			x.Status = "pending"
		case *st == 1:
			x.Status, x.RewardedAt = "rewarded", at
			rewarded++
			earned += x.InviterMicros
			x.Reason = BuyerReason("", deref(invSkip))
		default:
			x.Status, x.RewardedAt = "skipped", at
			x.Reason = BuyerReason(deref(skip), "")
		}
		recs = append(recs, x)
	}
	if err := rows.Err(); err != nil {
		return err
	}
	httpx.OK(w, map[string]any{
		"invite_code": ids.Format(ids.User, uid),
		"invite_path": "/register?invite=" + ids.Format(ids.User, uid),
		"enabled":     cfg.Enabled(),
		"rules":       cfg,
		"stats":       map[string]int64{"invited": invited, "rewarded": rewarded, "earned_micros": earned},
		"records":     recs,
	})
	return nil
}

func deref(p *string) string {
	if p == nil {
		return ""
	}
	return *p
}

// ---- 管理端：邀请奖励记录 ----

// RewardRow 是管理端的一条邀请奖励记录。
type RewardRow struct {
	ID            string          `json:"id"`
	InviterID     string          `json:"inviter_id"`
	InviterName   *string         `json:"inviter_name"`
	InviteeID     string          `json:"invitee_id"`
	InviteeName   *string         `json:"invitee_name"`
	OrderID       *string         `json:"order_id"`
	Status        string          `json:"status"` // rewarded / skipped
	SkipReason    *string         `json:"skip_reason"`
	InviterSkip   *string         `json:"inviter_skip_reason"`
	InviterMicros int64           `json:"inviter_amount_micros"`
	InviteeMicros int64           `json:"invitee_amount_micros"`
	Evidence      json.RawMessage `json:"evidence"`
	CreatedAt     time.Time       `json:"created_at"`
}

func (s *Service) handleReferralRewards(w http.ResponseWriter, r *http.Request) error {
	p, err := httpx.ParsePage(r)
	if err != nil {
		return err
	}
	conds, args := []string{"true"}, []any{}
	arg := func(v any) string {
		args = append(args, v)
		return "$" + itoa(len(args))
	}
	q := r.URL.Query()
	switch q.Get("status") {
	case "", "all":
	case "rewarded":
		conds = append(conds, "r.status = 1")
	case "skipped":
		conds = append(conds, "r.status = 2")
	default:
		return httpx.BadRequest("status 取 rewarded、skipped 或 all")
	}
	if v := strings.TrimSpace(q.Get("reason")); v != "" {
		conds = append(conds, "r.skip_reason = "+arg(v))
	}
	if v := strings.TrimSpace(q.Get("user_id")); v != "" {
		id, err := ids.Parse(ids.User, v)
		if err != nil {
			return httpx.BadRequest("user_id 不对")
		}
		a := arg(id)
		conds = append(conds, "(r.inviter_id = "+a+" OR r.invitee_id = "+a+")")
	}
	where := strings.Join(conds, " AND ")
	ctx := r.Context()
	var total int64
	if err := s.DB.QueryRow(ctx, `SELECT count(*) FROM referral_rewards r WHERE `+where, args...).Scan(&total); err != nil {
		return err
	}
	rows, err := s.DB.Query(ctx, `SELECT r.id, r.inviter_id, `+market.AdminAccountNameSQL("r.inviter_id")+`, r.invitee_id, `+market.AdminAccountNameSQL("r.invitee_id")+`,
		r.order_id, r.status, r.skip_reason, r.inviter_skip_reason, r.inviter_amount, r.invitee_amount, r.evidence, r.created_at
		FROM referral_rewards r WHERE `+where+` ORDER BY r.created_at DESC LIMIT `+arg(p.PageSize)+` OFFSET `+arg(p.Offset()), args...)
	if err != nil {
		return err
	}
	defer rows.Close()
	out := []RewardRow{}
	for rows.Next() {
		var x RewardRow
		var id, a, b int64
		var order *int64
		var st int16
		var ev []byte
		if err := rows.Scan(&id, &a, &x.InviterName, &b, &x.InviteeName, &order, &st, &x.SkipReason, &x.InviterSkip, &x.InviterMicros, &x.InviteeMicros, &ev, &x.CreatedAt); err != nil {
			return err
		}
		x.ID, x.InviterID, x.InviteeID = ids.Format(ids.ReferralReward, id), ids.Format(ids.User, a), ids.Format(ids.User, b)
		if order != nil {
			o := ids.Format(ids.RechargeOrder, *order)
			x.OrderID = &o
		}
		x.Status = map[int16]string{1: "rewarded", 2: "skipped"}[st]
		if len(ev) > 0 && string(ev) != "null" {
			x.Evidence = ev
		}
		out = append(out, x)
	}
	if err := rows.Err(); err != nil {
		return err
	}
	// 今天（北京时间）合计，给页头用
	var today struct {
		Rewarded int64 `json:"rewarded"`
		Skipped  int64 `json:"skipped"`
		Micros   int64 `json:"micros"`
	}
	if err := s.DB.QueryRow(ctx, `SELECT count(*) FILTER (WHERE status = 1), count(*) FILTER (WHERE status = 2), COALESCE(sum(inviter_amount + invitee_amount), 0)::bigint
		FROM referral_rewards WHERE created_at >= $1`, startOfDay(s.now())).Scan(&today.Rewarded, &today.Skipped, &today.Micros); err != nil {
		return err
	}
	list := httpx.NewList(out, total, p)
	httpx.OK(w, map[string]any{"items": list.Items, "total": list.Total, "page": list.Page, "page_size": list.PageSize,
		"today": today, "rules": s.referralConfig(ctx), "reason_labels": acctgroup.GiftReasonLabel})
	return nil
}

func itoa(n int) string { return strconv.Itoa(n) }
