package wallet

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"time"

	"github.com/jackc/pgx/v5"

	"speedtoken/server/internal/platform/audit"
	"speedtoken/server/internal/platform/db"
	"speedtoken/server/internal/platform/enum"
	"speedtoken/server/internal/platform/httpx"
	"speedtoken/server/internal/platform/ids"
	"speedtoken/server/internal/platform/money"
	"speedtoken/server/internal/platform/settings"
)

// 余额不足时自动转入卖出收入。
//
//	卖家兼买家开启后，充值余额（cash_refundable + cash_transferred，与网关第三方挂牌口径一致，不含赠送）低于阈值时，
//	worker 任务 wallet.income_auto_transfer 每分钟扫一次，按「随时转」的同一套规则转入：前置校验（卖出能力、实名、
//	账号状态、欠款、平台采购逾期、认定程序）、关联方暂挂、集中度复核、单笔下限、平台单日上限 income_transfer_daily_max
//	（自动转入也占当日额度）。金额 = min(每次转入金额, 本人每天自动上限剩余, 平台当日剩余, 可转入金额)，向下取到分；
//	低于单笔下限不转（记「跳过」）。记账、通知、审计走 executeTransfer（cash_transferred，不可退，不可逆）。
//	触发不改网关：扣费只改 wallets 行，任务按 wallets.version 识别「新的余额状态」；幂等键 auto:<version>，
//	同一余额状态最多一笔。没转成（前置校验不过、无可转、到上限）只记在规则行的 last_*（页面展示），不发站内信；
//	这种情况 10 分钟后再试一次（不论余额是否变化：活跃买家每次扣费都会改 wallets.version，按版本立即重试会每分钟空跑）；
//	本人当日自动上限用完的不再选，等北京时间次日。每轮按 last_run_at 从早到晚（没跑过的在前）取，处理过的排到后面，
//	不会因为前 500 人一直卡着而饿死后面的人。平台总开关 income_auto_transfer_enabled 默认打开（
//	原默认关闭，功能装好后用不了；卖家逐人开启、规则与手动随时转相同，故默认开，保留为运营紧急关停开关）。
//	动账前在事务里锁规则行复核（AutoGuard）：用户中途关闭、改规则或平台关总开关后不再转。

// 规则行 last_result（迁移 20261122000501）。
const (
	autoResultAborted int16 = 0 // 不入库：动账前复核发现规则已关闭或改动，本轮放弃（不写 last_*）
	autoResultDone    int16 = 1 // 已转入
	autoResultReview  int16 = 2 // 转人工复核（集中度命中，与手动随时转相同）
	autoResultSkipped int16 = 3 // 跳过：没有可转收入、到本人或平台上限、低于单笔下限
	autoResultBlocked int16 = 4 // 不能转：前置校验不通过等
)

var autoResultCode = map[int16]string{autoResultDone: "done", autoResultReview: "review", autoResultSkipped: "skipped", autoResultBlocked: "blocked"}

// autoRetryAfter 是没转成（跳过、不能转、复核中）时的重试间隔（不论余额是否变化）。
const autoRetryAfter = 10 * time.Minute

// autoBatch 是每轮最多处理的规则数。
const autoBatch = 500

// 规则默认值（第一次打开设置时预填；自定：阈值 10 元、每次 50 元、每天 500 元，都远低于平台单日上限 5,000 元）。
const (
	autoDefaultThreshold int64 = 10_000_000
	autoDefaultAmount    int64 = 50_000_000
	autoDefaultDailyMax  int64 = 500_000_000
	autoValueMax         int64 = 1_000_000_000_000 // 单项上限 100 万元，防误填
)

// AutoRule 是一个用户的自动转入规则。
type AutoRule struct {
	UserID    int64
	Enabled   bool
	Threshold int64
	Amount    int64
	DailyMax  int64
}

// autoPlan 是按规则与当前额度算出的本次金额（纯函数，见 planAutoAmount）。
type autoPlan struct {
	Amount int64
	Reason string // Amount 为 0 时给用户看的原因
}

// planAutoAmount 算本次自动转入金额：min(每次金额, 本人当日剩余, 平台当日剩余, 可转入)，向下取到分；低于单笔下限返回 0 和原因。
func planAutoAmount(r AutoRule, autoUsedToday, platformRemaining, transferable, minAmt int64) autoPlan {
	selfRemaining := r.DailyMax - autoUsedToday
	switch {
	case selfRemaining <= 0:
		return autoPlan{Reason: "已达今天的自动转入上限"}
	case platformRemaining <= 0 || platformRemaining < minAmt:
		return autoPlan{Reason: "已达平台单日转入上限"}
	case transferable <= 0:
		return autoPlan{Reason: "暂无可转入的卖出收入"}
	}
	amt := min(r.Amount, selfRemaining, platformRemaining, transferable)
	amt -= amt % 10_000
	if amt < minAmt || amt <= 0 {
		if transferable < minAmt {
			return autoPlan{Reason: fmt.Sprintf("可转入的卖出收入低于单笔下限 ¥%s", money.FormatYuan(money.Micros(minAmt), 2))}
		}
		return autoPlan{Reason: fmt.Sprintf("今天剩余的自动转入额度低于单笔下限 ¥%s", money.FormatYuan(money.Micros(minAmt), 2))}
	}
	return autoPlan{Amount: amt}
}

// validateAutoRule 校验设置（金额到分、为正；每次金额不低于单笔下限；每天上限不低于每次金额）。
func validateAutoRule(r AutoRule, minAmt int64) error {
	for _, v := range []struct {
		name string
		v    int64
	}{{"触发阈值", r.Threshold}, {"每次转入金额", r.Amount}, {"每天上限", r.DailyMax}} {
		if v.v <= 0 || v.v%10_000 != 0 {
			return httpx.BadRequest(v.name + "必须为正，且是 1 分的整数倍")
		}
		if v.v > autoValueMax {
			return httpx.BadRequest(v.name + "过大")
		}
	}
	if r.Amount < minAmt {
		return httpx.BadRequest(fmt.Sprintf("每次转入金额不能低于单笔下限 ¥%s", money.FormatYuan(money.Micros(minAmt), 2)))
	}
	if r.DailyMax < r.Amount {
		return httpx.BadRequest("每天上限不能低于每次转入金额")
	}
	return nil
}

// autoUsedToday 是本人今天（北京时间）自动转入的合计（含复核中）。
func autoUsedToday(ctx context.Context, q db.Querier, userID int64, now time.Time) (int64, error) {
	var v int64
	err := q.QueryRow(ctx, `SELECT COALESCE(sum(amount), 0) FROM income_transfers
		WHERE user_id = $1 AND auto AND status IN ($2, $3) AND created_at >= $4`,
		userID, enum.TransferDone, enum.TransferReview, dayStart(now)).Scan(&v)
	return v, err
}

// ---- 设置接口 ----

// AutoTransferView 是 GET/PUT /api/console/wallet/income-auto-transfer 的响应。
type AutoTransferView struct {
	PlatformEnabled  bool       `json:"platform_enabled"` // 平台总开关 income_auto_transfer_enabled
	Configured       bool       `json:"configured"`       // 保存过（否则下面三项是预填的默认值）
	Enabled          bool       `json:"enabled"`
	ThresholdMicros  int64      `json:"threshold_micros"`
	AmountMicros     int64      `json:"amount_micros"`
	DailyMaxMicros   int64      `json:"daily_max_micros"`
	TodayUsedMicros  int64      `json:"today_used_micros"` // 今天已自动转入（含复核中）
	MinMicros        int64      `json:"min_micros"`        // 单笔下限 income_transfer_min
	PlatformDailyMax int64      `json:"platform_daily_max_micros"`
	CashMicros       int64      `json:"cash_micros"` // 当前充值余额（判断口径）
	LastRunAt        *time.Time `json:"last_run_at"`
	LastResult       *string    `json:"last_result"` // done | review | skipped | blocked
	LastMessage      *string    `json:"last_message"`
	LastTransferNo   *string    `json:"last_transfer_no"`
	TransferBlocked  string     `json:"transfer_blocked,omitempty"` // 现在手动转入也不能转的原因（前置校验）
	UpdatedAt        *time.Time `json:"updated_at"`
}

func loadAutoView(ctx context.Context, d Deps, uid int64) (AutoTransferView, error) {
	v := AutoTransferView{ThresholdMicros: autoDefaultThreshold, AmountMicros: autoDefaultAmount, DailyMaxMicros: autoDefaultDailyMax}
	var err error
	if v.PlatformEnabled, err = autoTransferOn(ctx, d); err != nil {
		return v, err
	}
	if v.MinMicros, err = d.Settings.Int64(ctx, settings.IncomeTransferMin); err != nil {
		return v, err
	}
	if v.PlatformDailyMax, err = d.Settings.Int64(ctx, settings.IncomeTransferDailyMax); err != nil {
		return v, err
	}
	var result *int16
	var updated time.Time
	err = d.DB.QueryRow(ctx, `SELECT r.enabled, r.threshold, r.amount, r.daily_max, r.last_run_at, r.last_result, r.last_message, t.transfer_no, r.updated_at
		FROM income_auto_transfer_rules r LEFT JOIN income_transfers t ON t.id = r.last_transfer_id WHERE r.user_id = $1`, uid).
		Scan(&v.Enabled, &v.ThresholdMicros, &v.AmountMicros, &v.DailyMaxMicros, &v.LastRunAt, &result, &v.LastMessage, &v.LastTransferNo, &updated)
	switch {
	case db.IsNoRows(err):
	case err != nil:
		return v, err
	default:
		v.Configured = true
		v.UpdatedAt = &updated
		if result != nil {
			s := autoResultCode[*result]
			v.LastResult = &s
		}
	}
	if v.TodayUsedMicros, err = autoUsedToday(ctx, d.DB, uid, d.Clock.Now()); err != nil {
		return v, err
	}
	w, err := Get(ctx, d.DB, uid)
	if err != nil {
		return v, err
	}
	v.CashMicros = w.Cash()
	inc, err := Income.Balances(ctx, d.DB, uid)
	if err != nil {
		return v, err
	}
	if v.TransferBlocked, err = precheck(ctx, d.DB, uid, inc); err != nil {
		return v, err
	}
	return v, nil
}

func (h *handlers) getAutoTransfer(w http.ResponseWriter, r *http.Request) error {
	uid, err := userID(r)
	if err != nil {
		return err
	}
	v, err := loadAutoView(r.Context(), h.d, uid)
	if err != nil {
		return err
	}
	httpx.OK(w, UTC(v))
	return nil
}

// SaveAutoRule 保存规则（开启时要求平台总开关已打开、本人已开通卖出能力）。保存即清掉上次结果，下一轮立即按新规则判断。
func SaveAutoRule(ctx context.Context, d Deps, r AutoRule) error {
	minAmt, err := d.Settings.Int64(ctx, settings.IncomeTransferMin)
	if err != nil {
		return err
	}
	if err := validateAutoRule(r, minAmt); err != nil {
		return err
	}
	if r.Enabled {
		on, err := autoTransferOn(ctx, d)
		if err != nil {
			return err
		}
		if !on {
			return httpx.Conflict("平台已暂停自动转入")
		}
		var seller bool
		if err := d.DB.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM seller_profiles WHERE user_id = $1)`, r.UserID).Scan(&seller); err != nil {
			return err
		}
		if !seller {
			return httpx.Conflict("尚未开通卖出能力，没有可转入的卖出收入")
		}
	}
	return db.InTx(ctx, d.DB, func(tx pgx.Tx) error {
		var before map[string]any
		var en bool
		var th, am, dm int64
		err := tx.QueryRow(ctx, `SELECT enabled, threshold, amount, daily_max FROM income_auto_transfer_rules WHERE user_id = $1 FOR UPDATE`, r.UserID).
			Scan(&en, &th, &am, &dm)
		if err != nil && !db.IsNoRows(err) {
			return err
		}
		if err == nil {
			before = map[string]any{"enabled": en, "threshold_micros": th, "amount_micros": am, "daily_max_micros": dm}
		}
		if _, err := tx.Exec(ctx, `INSERT INTO income_auto_transfer_rules (user_id, enabled, threshold, amount, daily_max)
			VALUES ($1, $2, $3, $4, $5)
			ON CONFLICT (user_id) DO UPDATE SET enabled = $2, threshold = $3, amount = $4, daily_max = $5,
			  last_version = NULL, last_result = NULL, last_message = NULL, last_run_at = NULL, last_transfer_id = NULL, updated_at = now()`,
			r.UserID, r.Enabled, r.Threshold, r.Amount, r.DailyMax); err != nil {
			return err
		}
		return audit.Write(ctx, tx, audit.Entry{Action: "income_auto_transfer.update", ObjectType: "user", ObjectID: ids.Format(ids.User, r.UserID),
			Before: before, After: map[string]any{"enabled": r.Enabled, "threshold_micros": r.Threshold, "amount_micros": r.Amount, "daily_max_micros": r.DailyMax}})
	})
}

func (h *handlers) putAutoTransfer(w http.ResponseWriter, r *http.Request) error {
	uid, err := userID(r)
	if err != nil {
		return err
	}
	var body struct {
		Enabled         bool  `json:"enabled"`
		ThresholdMicros int64 `json:"threshold_micros"`
		AmountMicros    int64 `json:"amount_micros"`
		DailyMaxMicros  int64 `json:"daily_max_micros"`
	}
	if err := httpx.ReadJSON(w, r, &body, 0); err != nil {
		return err
	}
	if err := SaveAutoRule(r.Context(), h.d, AutoRule{UserID: uid, Enabled: body.Enabled, Threshold: body.ThresholdMicros,
		Amount: body.AmountMicros, DailyMax: body.DailyMaxMicros}); err != nil {
		return err
	}
	v, err := loadAutoView(r.Context(), h.d, uid)
	if err != nil {
		return err
	}
	httpx.OK(w, UTC(v))
	return nil
}

// ---- 定时任务 ----

// AutoRunStats 是一轮的结果计数。
type AutoRunStats struct {
	Checked, Done, Review, Skipped, Blocked, Failed int
}

type autoCandidate struct {
	rule    AutoRule
	version int64
	cash    int64
}

// RunAutoTransfers 是任务 wallet.income_auto_transfer：找出开了规则、充值余额低于阈值、余额状态有变化（或上次没转成已过
// autoRetryAfter）的用户，逐个按规则转入。单个用户出错只记日志、不影响其他人。
func RunAutoTransfers(ctx context.Context, d Deps, log *slog.Logger) (AutoRunStats, error) {
	var st AutoRunStats
	on, err := autoTransferOn(ctx, d)
	if err != nil || !on {
		return st, err
	}
	now := d.Clock.Now()
	// 选人：开着、余额低于阈值；且（没跑过 / 上次转成了且余额状态变了 / 上次没转成且已过 autoRetryAfter）；
	// 本人今天的自动转入（含复核中）已到每天上限的不选（等北京时间次日）。按 last_run_at 轮转，避免饿死。
	rows, err := d.DB.Query(ctx, `SELECT r.user_id, r.threshold, r.amount, r.daily_max, w.version, w.cash_refundable + w.cash_transferred
		FROM income_auto_transfer_rules r JOIN wallets w ON w.user_id = r.user_id
		WHERE r.enabled AND w.cash_refundable + w.cash_transferred < r.threshold
		  AND (r.last_result IS NULL OR r.last_run_at IS NULL
		       OR (r.last_result = $1 AND r.last_version IS DISTINCT FROM w.version)
		       OR (r.last_result <> $1 AND r.last_run_at < $2))
		  AND COALESCE((SELECT sum(t.amount) FROM income_transfers t
		       WHERE t.user_id = r.user_id AND t.auto AND t.status IN ($3, $4) AND t.created_at >= $5), 0) < r.daily_max
		ORDER BY r.last_run_at NULLS FIRST, r.user_id LIMIT $6`,
		autoResultDone, now.Add(-autoRetryAfter), enum.TransferDone, enum.TransferReview, dayStart(now), autoBatch)
	if err != nil {
		return st, err
	}
	cands, err := pgx.CollectRows(rows, func(r pgx.CollectableRow) (autoCandidate, error) {
		var c autoCandidate
		c.rule.Enabled = true
		return c, r.Scan(&c.rule.UserID, &c.rule.Threshold, &c.rule.Amount, &c.rule.DailyMax, &c.version, &c.cash)
	})
	if err != nil {
		return st, err
	}
	for _, c := range cands {
		st.Checked++
		res, err := runAutoOne(ctx, d, c)
		if err != nil {
			st.Failed++
			if log != nil {
				log.Error("wallet.income_auto_transfer", "user", ids.Format(ids.User, c.rule.UserID), "err", err)
			}
			continue
		}
		switch res {
		case autoResultAborted:
			st.Skipped++
		case autoResultDone:
			st.Done++
		case autoResultReview:
			st.Review++
		case autoResultSkipped:
			st.Skipped++
		case autoResultBlocked:
			st.Blocked++
		}
	}
	return st, nil
}

// errAutoRuleChanged：动账前复核发现规则已关闭、改动，或平台总开关已关。
var errAutoRuleChanged = errors.New("wallet: income auto transfer rule changed")

// autoGuard 在转入事务里锁住规则行（与 SaveAutoRule 的 FOR UPDATE 是同一把锁），复核规则仍开着且与选人时一致、平台总开关仍开着、
// 充值余额仍低于阈值。任何一项不符返回 errAutoRuleChanged，整笔不转（转入记 cash_transferred，不可退不可逆）。
func autoGuard(ctx context.Context, d Deps, tx pgx.Tx, want AutoRule) error {
	var en bool
	var th, am, dm int64
	err := tx.QueryRow(ctx, `SELECT enabled, threshold, amount, daily_max FROM income_auto_transfer_rules WHERE user_id = $1 FOR UPDATE`, want.UserID).
		Scan(&en, &th, &am, &dm)
	if db.IsNoRows(err) {
		return errAutoRuleChanged
	}
	if err != nil {
		return err
	}
	if !en || th != want.Threshold || am != want.Amount || dm != want.DailyMax {
		return errAutoRuleChanged
	}
	on, err := autoTransferOn(ctx, d)
	if err != nil {
		return err
	}
	if !on {
		return errAutoRuleChanged
	}
	var cash int64
	if err := tx.QueryRow(ctx, `SELECT cash_refundable + cash_transferred FROM wallets WHERE user_id = $1`, want.UserID).Scan(&cash); err != nil {
		return err
	}
	if cash >= want.Threshold {
		return errAutoRuleChanged
	}
	return nil
}

// autoTransferOn 读平台总开关；键缺失时按默认打开（与迁移 20261124000301 的默认值一致）。
func autoTransferOn(ctx context.Context, d Deps) (bool, error) {
	return d.Settings.BoolOr(ctx, settings.IncomeAutoTransferEnabled, true)
}

func autoKey(version int64) string { return fmt.Sprintf("auto:%d", version) }

// runAutoOne 处理一个用户，返回结果并写回规则行。
func runAutoOne(ctx context.Context, d Deps, c autoCandidate) (int16, error) {
	uid := c.rule.UserID
	record := func(res int16, msg string, transferID *int64) (int16, error) {
		_, err := d.DB.Exec(ctx, `UPDATE income_auto_transfer_rules SET last_version = $2, last_run_at = $3, last_result = $4,
			last_message = NULLIF($5, ''), last_transfer_id = COALESCE($6, last_transfer_id) WHERE user_id = $1`,
			uid, c.version, d.Clock.Now(), res, msg, transferID)
		return res, err
	}
	fromTransfer := func(t *Transfer) (int16, error) {
		if t.Status == enum.TransferReview {
			return record(autoResultReview, "单一买方占本次转入金额的比例超过阈值，转人工复核", &t.ID)
		}
		if t.Status == enum.TransferRejected {
			return record(autoResultBlocked, "该笔自动转入未通过复核", &t.ID)
		}
		return record(autoResultDone, "", &t.ID)
	}
	key := autoKey(c.version)
	// 幂等：同一余额状态已经转过（或在复核），不再转
	if t, err := findTransferByKey(ctx, d.DB, uid, key); err != nil {
		return 0, err
	} else if t != nil {
		return fromTransfer(t)
	}
	// 与 CreateTransfer 相同：先做关联方比对打暂挂，再算可转金额（否则算出的金额会被随后打的暂挂顶掉）
	if _, err := markRelatedHolds(ctx, d, uid); err != nil {
		return 0, err
	}
	tr, err := TransferableFor(ctx, d, uid)
	if err != nil {
		return 0, err
	}
	if tr.BlockedReason != "" {
		return record(autoResultBlocked, tr.BlockedReason, nil)
	}
	used, err := autoUsedToday(ctx, d.DB, uid, d.Clock.Now())
	if err != nil {
		return 0, err
	}
	plan := planAutoAmount(c.rule, used, tr.DailyRemaining, tr.Available, tr.Min)
	if plan.Amount == 0 {
		return record(autoResultSkipped, plan.Reason, nil)
	}
	t, err := CreateTransfer(ctx, d, TransferRequest{UserID: uid, Mode: enum.TransferAnytime, Amount: plan.Amount, IdempotencyKey: key, Auto: true,
		AutoBasis: map[string]any{"rule": "income_auto_transfer", "threshold_micros": c.rule.Threshold, "cash_before_micros": c.cash,
			"wallet_version": c.version, "rule_amount_micros": c.rule.Amount, "daily_max_micros": c.rule.DailyMax, "auto_used_today_micros": used},
		AutoGuard: func(ctx context.Context, tx pgx.Tx) error { return autoGuard(ctx, d, tx, c.rule) }})
	if errors.Is(err, errAutoRuleChanged) {
		return autoResultAborted, nil // 规则已关闭或改动（SaveAutoRule 已清掉 last_*），不记结果，下一轮按新规则判断
	}
	if err != nil {
		// 规则层面的拒绝（4xx：前置校验、额度、复核占用等）记为不能转；其余是系统错误
		if he := httpx.AsError(err); he != nil && he.Code != httpx.CodeInternal {
			res := autoResultBlocked
			if he.Code == httpx.CodeInvalidRequest {
				res = autoResultSkipped
			}
			return record(res, he.Message, nil)
		}
		return 0, err
	}
	return fromTransfer(t)
}
