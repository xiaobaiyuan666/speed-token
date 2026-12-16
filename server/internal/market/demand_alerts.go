package market

import (
	"context"
	"fmt"
	"net/http"
	"time"

	"github.com/jackc/pgx/v5"

	"speedtoken/server/internal/notify"
	"speedtoken/server/internal/platform/db"
	"speedtoken/server/internal/platform/enum"
	"speedtoken/server/internal/platform/httpx"
)

// 每个卖家、每条需求只算一次。用同一批可选价格判断原回应是否有效，避免把未生效或已替换的版本推荐给卖家。
const demandAvailability = `WITH supply AS (
    SELECT d.id AS demand_id,l.seller_id,d.expires_at,
        coalesce(bool_or(sent.listing_id=l.id AND sent.price_id=p.id
                         AND sent.price_in=p.price_in AND sent.price_out=p.price_out),false) active` + demandSupplyFrom + `
    LEFT JOIN market_demand_offers sent ON sent.demand_id=d.id AND sent.seller_id=l.seller_id AND sent.superseded_at IS NULL
    WHERE l.seller_id=ANY(@sellers::bigint[]) AND ` + validDemandListing + " AND " + unusedDemandPrice + `
    GROUP BY d.id,l.seller_id
)`

// 失效的回应可能已经没有任何合格挂牌，必须从本人回应出发查找，不能只看可回应的求购。
// 没有供给时 s.active 为 NULL，和有候选但没有有效回应（false）区分开。
const sellerDemandStatus = demandAvailability + `, matches AS (
    SELECT d.*,o.id IS NOT NULL AS mine,s.active IS FALSE AS ready,
           o.id IS NOT NULL AND s.active IS NOT TRUE AS stale
    FROM market_demands d
    JOIN users b ON b.id=d.buyer_id AND b.status=@normal
    JOIN models_catalog m ON m.model_code=d.model_code AND m.kind=d.kind AND m.status=@enabled
    LEFT JOIN market_demand_offers o ON o.demand_id=d.id AND o.seller_id=@seller AND o.superseded_at IS NULL
    LEFT JOIN supply s ON s.demand_id=d.id AND s.seller_id=@seller
    WHERE d.buyer_id<>@seller AND ` + demandOpen + `
)`

func (h *handlers) setDemandAlerts(w http.ResponseWriter, r *http.Request) error {
	uid, err := demandUser(w, r)
	if err != nil {
		return err
	}
	ctx := r.Context()
	var req struct {
		Enabled *bool `json:"enabled"`
	}
	if err := httpx.ReadJSON(w, r, &req, 512); err != nil {
		return err
	}
	if req.Enabled == nil {
		return httpx.BadRequest("请选择是否接收求购提醒")
	}
	frozen, err := h.demandSeller(ctx, uid)
	if err != nil {
		return err
	}
	if frozen && *req.Enabled {
		return httpx.E(httpx.CodeForbidden, "卖出已冻结，无法开启求购提醒")
	}
	if _, err := h.d.DB.Exec(ctx, `INSERT INTO market_demand_alerts(seller_id,enabled) VALUES ($1,$2)
        ON CONFLICT (seller_id) DO UPDATE SET enabled=excluded.enabled`, uid, *req.Enabled); err != nil {
		return err
	}
	httpx.OK(w, req)
	return nil
}

// DemandAlertsJob 按卖家分页并锁定偏好。复查当前供给，补货或降价后首次符合条件也能通知。
// 去重记录、汇总消息和冷却时间同一事务提交。只发送合计数，点开后重新查询实时求购。
func (a *Aggregator) DemandAlertsJob(ctx context.Context) error {
	if _, err := a.Q.Exec(ctx, `DELETE FROM market_demand_notified WHERE expires_at<=$1`, a.now()); err != nil {
		return err
	}
	var after int64
	for {
		now := a.now().UTC()
		args := supplyArgs(ctx, a.Settings, now)
		var sellers []int64
		err := db.InTx(ctx, a.DB, func(tx pgx.Tx) error {
			rows, err := tx.Query(ctx, `SELECT seller_id FROM market_demand_alerts
                WHERE enabled AND seller_id>$1 AND (last_sent_at IS NULL OR last_sent_at<=$2)
                ORDER BY seller_id LIMIT 50 FOR UPDATE SKIP LOCKED`, after, now.Add(-time.Hour))
			if err != nil {
				return err
			}
			sellers, err = pgx.CollectRows(rows, pgx.RowTo[int64])
			if err != nil || len(sellers) == 0 {
				return err
			}
			args["sellers"] = sellers
			// 本人曾以该求购的任何一版回应成交后，不催促重报。其他卖家的成交不参与判断。
			// 保留卖家手动回应开放需求的能力，列表不暴露单条求购的扣费情况。
			args["start"], args["charged"] = now.Add(-demandLifetime), enum.BillingCharged
			rows, err = tx.Query(ctx, demandAvailability+`, fresh AS (
                INSERT INTO market_demand_notified(seller_id,demand_id,expires_at)
                SELECT r.seller_id,r.demand_id,r.expires_at FROM supply r
                WHERE NOT r.active AND NOT EXISTS (
                    SELECT 1 FROM market_demand_offers o
                    JOIN (SELECT id,buyer_id,model_code,created_at,least(closed_at,expires_at) until_at FROM market_demands) d ON d.id=o.demand_id
                    JOIN usage_records u ON `+DemandChargeWhere+`
                    WHERE o.demand_id=r.demand_id AND o.seller_id=r.seller_id AND o.created_at>=d.created_at
                )
                ON CONFLICT DO NOTHING RETURNING seller_id,demand_id
            ) SELECT f.seller_id,count(*),count(o.id) FROM fresh f
              LEFT JOIN market_demand_offers o ON o.demand_id=f.demand_id AND o.seller_id=f.seller_id AND o.superseded_at IS NULL
              GROUP BY f.seller_id`, args)
			if err != nil {
				return err
			}
			type summary struct {
				seller       int64
				count, stale int
			}
			summaries, err := pgx.CollectRows(rows, func(row pgx.CollectableRow) (summary, error) {
				var s summary
				err := row.Scan(&s.seller, &s.count, &s.stale)
				return s, err
			})
			if err != nil {
				return err
			}
			for _, s := range summaries {
				body := fmt.Sprintf("你的在售报价符合 %d 条求购的单价上限。", s.count)
				if s.stale > 0 {
					body += fmt.Sprintf("其中 %d 条的原报价已失效，可重新回应。", s.stale)
				}
				if _, err := notify.Send(ctx, tx, notify.Message{UserID: s.seller, Kind: notify.KindDemandReady,
					Title: "有求购可回应", Body: body + "请核对当前价格后确认。",
					Target: "/sell?demands=ready"}); err != nil {
					return err
				}
				if _, err := tx.Exec(ctx, `UPDATE market_demand_alerts SET last_sent_at=$2 WHERE seller_id=$1`, s.seller, now); err != nil {
					return err
				}
			}
			return nil
		})
		if err != nil || len(sellers) == 0 {
			return err
		}
		after = sellers[len(sellers)-1]
	}
}
