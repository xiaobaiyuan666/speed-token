package report

import (
	"context"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"

	"speedtoken/server/internal/app"
	"speedtoken/server/internal/market"
	"speedtoken/server/internal/notify"
	"speedtoken/server/internal/platform/clock"
	"speedtoken/server/internal/platform/db"
	"speedtoken/server/internal/platform/ids"
)

type repeatObservation struct {
	Buyer, Listing, Seller int64
	Model, Short           string
	Old, Current           *int64
	SupplyAlert            bool
	BudgetPrice, Budget    *int64
	Days                   int16
}

// RunRepeatAlerts 只为订阅预算提醒且生效价格版本已变的买家回查账单。
// 每批使用一致快照，锁定订阅后再比较，站内信与新的观察基准在同一事务内提交。
func RunRepeatAlerts(ctx context.Context, d *app.Deps) error {
	const batchSize = 25
	minSamples := market.MinSamples(ctx, d.Settings)
	var buyer, listing int64
	for {
		var items []repeatObservation
		err := db.InTxOpts(ctx, d.DB, pgx.TxOptions{IsoLevel: pgx.RepeatableRead}, func(tx pgx.Tx) error {
			now := (&handlers{d: d}).now()
			args := buyerSupplyArgs(0, now)
			args["buyer"], args["listing"], args["batch"] = buyer, listing, batchSize
			rows, err := tx.Query(ctx, `WITH `+buyerSupplySQL+`
    SELECT q.user_id,q.listing_id,q.seller_id,q.model_code,s.short_code,q.repeat_alert_price_id,current_price.id,
           observed.supply,q.repeat_budget_price_id,q.repeat_budget_micros,q.repeat_days
    FROM buyer_quote_pins q JOIN users b ON b.id=q.user_id AND b.status=@userActive
    JOIN supply s ON s.id=q.listing_id AND s.seller_id=q.seller_id AND s.model_code=q.model_code
      AND s.seller_id<>q.user_id AND s.asset_owner<>q.user_id
    JOIN models_catalog m ON m.model_code=q.model_code
    CROSS JOIN LATERAL (SELECT CASE WHEN s.reason IS NULL AND m.status=@enabled THEN s.price_id END AS id) current_price
    CROSS JOIN LATERAL (SELECT q.repeat_alerts_enabled AND q.repeat_alert_at<=@now AND
      (q.repeat_alert_price_id IS DISTINCT FROM current_price.id OR
       (current_price.id IS NOT NULL AND s.supply_changed_at>q.repeat_alert_at)) AS supply) observed
    WHERE (q.repeat_alerts_enabled OR q.repeat_budget_alerts_enabled) AND q.repeat_saved_at<=@now AND s.supply_changed_at<=@now
      AND (q.user_id,q.listing_id)>(@buyer,@listing)
      AND (observed.supply OR (q.repeat_budget_alerts_enabled AND current_price.id IS NOT NULL
        AND q.repeat_budget_price_id IS DISTINCT FROM current_price.id))
    ORDER BY q.user_id,q.listing_id LIMIT @batch FOR UPDATE OF q SKIP LOCKED`, args)
			if err != nil {
				return err
			}
			items, err = pgx.CollectRows(rows, pgx.RowToStructByPos[repeatObservation])
			if err != nil {
				return err
			}
			for _, x := range items {
				if err := x.notify(ctx, tx, now, minSamples); err != nil {
					return err
				}
				_, err := tx.Exec(ctx, `UPDATE buyer_quote_pins SET
      repeat_alert_price_id=CASE WHEN repeat_alerts_enabled THEN $3::bigint END,
      repeat_alert_at=CASE WHEN repeat_alerts_enabled THEN $4::timestamptz END,
      repeat_budget_price_id=CASE WHEN repeat_budget_alerts_enabled THEN coalesce($3::bigint,repeat_budget_price_id) END
     WHERE user_id=$1 AND listing_id=$2`, x.Buyer, x.Listing, x.Current, now)
				if err != nil {
					return err
				}
			}
			return nil
		})
		if err != nil {
			return err
		}
		if len(items) < batchSize {
			return nil
		}
		last := items[len(items)-1]
		buyer, listing = last.Buyer, last.Listing
	}
}

func (x repeatObservation) notify(ctx context.Context, tx pgx.Tx, now time.Time, minSamples int64) error {
	key, title, body, change := "", "", "", ""
	if x.SupplyAlert {
		key, title, body = "restored", "恢复供应", "已重新在售，请复查当前价格与交付表现。"
		switch {
		case x.Current == nil:
			key, title, body = "offline", "暂时缺货", "当前不可用，可查看其他卖家的同模型报价。"
		case x.Old != nil && *x.Current != *x.Old:
			key, title, body = "repriced", "价格版本更新", "已有新的生效价格版本，请重新核对整批预算。"
		}
	}
	// 只为购买者订阅过的价格变化检查预算。
	if x.BudgetPrice != nil && x.Current != nil && *x.Current != *x.BudgetPrice && x.Budget != nil {
		var err error
		change, err = x.budgetChange(ctx, tx, now, minSamples)
		if err != nil {
			return err
		}
	}
	if key == "" && change == "" {
		return nil
	}
	id := ids.Format(ids.Listing, x.Listing)
	date := now.In(clock.Shanghai).Format(time.DateOnly)
	dedupe := func(k string) string { return "repeat:" + id + ":" + k + ":" + date }

	// 同一条置顶已经 FOR UPDATE 锁定。合并消息同时占用两类的当日名额。
	// 只要其中一类尚未发过就保留它，例如超预算今天已提醒，恢复供应仍应通知。
	if key != "offline" {
		var supplyKeys, budgetKeys []string
		if key != "" {
			supplyKeys = []string{dedupe(key), dedupe(key + "+over_budget"), dedupe(key + "+within_budget")}
		}
		if change != "" {
			budgetKeys = []string{dedupe(change), dedupe("restored+" + change), dedupe("repriced+" + change)}
		}
		var supplySent, budgetSent bool
		if err := tx.QueryRow(ctx, `SELECT
          EXISTS (SELECT 1 FROM messages WHERE user_id=$1 AND dedupe_key=ANY($2::text[])),
          EXISTS (SELECT 1 FROM messages WHERE user_id=$1 AND dedupe_key=ANY($3::text[]))`,
			x.Buyer, supplyKeys, budgetKeys).Scan(&supplySent, &budgetSent); err != nil {
			return err
		}
		if supplySent {
			key = ""
		}
		if budgetSent {
			change = ""
		}
	}
	if change != "" {
		prefix := ""
		if key == "restored" {
			prefix = "已恢复供应。"
		}
		if key != "" {
			key += "+"
		}
		key += change
		title, body = "调价后超出预算", "可比较其他卖家的同量报价。"
		if change == "within_budget" {
			title, body = "调价后回到预算内", "请核对当前供应与交付表现。"
		}
		body = prefix + fmt.Sprintf("按 %d 天窗口内同一批完整用量试算，", x.Days) + title + "。" + body
	}
	if key == "" {
		return nil
	}
	_, err := notify.Send(ctx, tx, notify.Message{UserID: x.Buyer, Kind: notify.KindRepeatQuote, Title: "复购报价" + title,
		Body: fmt.Sprintf("%s@%s %s", x.Model, x.Short, body), Target: "/me?repeat=" + id,
		DedupeKey: dedupe(key)})
	return err
}
