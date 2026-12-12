package payment

import (
	"context"
	"fmt"

	"github.com/jackc/pgx/v5"

	"speedtoken/server/internal/automation"
	"speedtoken/server/internal/notify"
	"speedtoken/server/internal/platform/db"
	"speedtoken/server/internal/platform/enum"
	"speedtoken/server/internal/platform/ids"
	"speedtoken/server/internal/platform/money"
)

// ruleAlertDefault 是方案：首次充值到账时，余额预警从没设置过的，系统自动开启。
// 有利于买家的提醒设置，不是不利结论，不开放「申请人工复核」；买家可在钱包页随时改或关。
var ruleAlertDefault = automation.Define(automation.Rule{Name: "wallet.alert_auto_default", Version: 1, Desc: "用户首次充值到账且未设置余额预警时，系统按充值金额的 20% 与常用模型低余额阈值中的较大者开启预警，并站内信告知用户。",
	Label: "首次充值自动开启余额预警"})

// AlertDefaultPPM：自动预警线取充值金额的 20%（与常用模型低余额阈值取较大者）。
// 依据：大多数新买家首充后先小量试用，剩两成时提醒，按首充上限 500 元算是 100 元，够补充值的时间又不会一充值就响。
const AlertDefaultPPM = 200_000

// commonModelThreshold 是「常用模型」的低余额阈值（models_catalog.low_balance_threshold = 16,384 × 在售最高输出价）：
// 本人近 30 天调用最多的模型，没有调用记录时取在售挂牌最多的模型（与 API Key 弹窗示例选模型同口径）。都没有时为 0。
func commonModelThreshold(ctx context.Context, q db.Querier, uid int64) (string, int64, error) {
	var code string
	var th int64
	err := q.QueryRow(ctx, `SELECT c.model_code, c.low_balance_threshold FROM usage_daily d JOIN models_catalog c ON c.model_code = d.model_code AND c.status = $2
		WHERE d.user_id = $1 AND d.day >= (now() AT TIME ZONE 'Asia/Shanghai')::date - 30
		GROUP BY c.model_code, c.low_balance_threshold ORDER BY sum(d.req_n) DESC, c.model_code LIMIT 1`, uid, enum.CatalogEnabled).Scan(&code, &th)
	if err == nil || !db.IsNoRows(err) {
		return code, th, err
	}
	err = q.QueryRow(ctx, `SELECT c.model_code, c.low_balance_threshold FROM listings l JOIN models_catalog c ON c.model_code = l.model_code AND c.status = $2
		WHERE l.status = $1 GROUP BY c.model_code, c.low_balance_threshold ORDER BY count(*) DESC, c.model_code LIMIT 1`, enum.ListingListed, enum.CatalogEnabled).Scan(&code, &th)
	if db.IsNoRows(err) {
		return "", 0, nil
	}
	return code, th, err
}

// autoAlertOnFirstRecharge 在入账事务里调用（credit 之后）：这是该用户第一笔到账的充值订单、
// 余额预警从没设置过（alert_threshold 与 alert_configured_at 都为空），就把预警线设为
// max(到账金额 × 20%, 常用模型低余额阈值)，向上取整到元、不超过到账金额；记系统审计并发站内信。
func (s *Service) autoAlertOnFirstRecharge(ctx context.Context, tx pgx.Tx, o *Order, amount int64) error {
	if amount <= 0 {
		return nil
	}
	var first bool
	if err := tx.QueryRow(ctx, `SELECT NOT EXISTS (SELECT 1 FROM recharge_orders WHERE user_id = $1 AND id <> $2 AND status = ANY($3))`,
		o.UserID, o.ID, paidStatuses).Scan(&first); err != nil || !first {
		return err
	}
	model, modelTh, err := commonModelThreshold(ctx, tx, o.UserID)
	if err != nil {
		return err
	}
	pct := amount * AlertDefaultPPM / 1_000_000
	th := max(pct, modelTh)
	const yuan = 1_000_000
	th = (th + yuan - 1) / yuan * yuan
	if capAmt := amount - amount%10_000; th > capAmt {
		th = capAmt
	}
	if th <= 0 {
		return nil
	}
	tag, err := tx.Exec(ctx, `UPDATE wallets SET alert_threshold = $2, alert_notified_at = NULL, alert_configured_at = $3, alert_auto = true
		WHERE user_id = $1 AND alert_threshold IS NULL AND alert_configured_at IS NULL`, o.UserID, th, s.now())
	if err != nil || tag.RowsAffected() == 0 {
		return err
	}
	basis := map[string]any{"order_no": o.OrderNo, "recharge_micros": amount, "ratio_ppm": AlertDefaultPPM, "ratio_micros": pct,
		"model": model, "model_threshold_micros": modelTh, "threshold_micros": th}
	if _, err := automation.Done(ctx, tx, automation.Action{Rule: ruleAlertDefault, ObjectType: "wallet", ObjectID: ids.Format(ids.User, o.UserID),
		UserID: o.UserID, Basis: basis, AuditAction: "wallet.alert_auto_set", After: map[string]any{"alert_threshold_micros": th}}, s.now()); err != nil {
		return err
	}
	why := fmt.Sprintf("充值金额 ¥%s 的 20%%", money.FormatYuan(money.Micros(amount), 2))
	if modelTh > pct && model != "" {
		why = fmt.Sprintf("常用模型 %s 一次长请求大约要的余额（比充值金额的 20%% 多）", model)
	}
	_, err = notify.Send(ctx, tx, notify.Message{UserID: o.UserID, Kind: notify.KindBalanceAlertAuto, Title: "已为你开启余额预警",
		Body: fmt.Sprintf("首次充值已到账。系统已为你开启余额预警：充值余额低于 ¥%s 时发站内信提醒（按%s，取整到元）。可在钱包页修改或关闭，关闭后不会再自动打开。",
			money.FormatYuan(money.Micros(th), 2), why), Target: "/wallet", DedupeKey: "alert_auto:" + o.OrderNo})
	return err
}
