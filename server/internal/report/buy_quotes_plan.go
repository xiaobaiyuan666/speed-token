package report

import (
	"context"
	"strconv"
	"time"

	"github.com/jackc/pgx/v5"

	"speedtoken/server/internal/platform/httpx"
	"speedtoken/server/internal/platform/ids"
)

type repeatPlan struct {
	Alerts       bool    `json:"alerts_enabled"`
	BudgetAlerts bool    `json:"budget_alerts_enabled"`
	Days         int16   `json:"days"`
	Budget       *string `json:"budget_micros,omitempty"`
	Change       string  `json:"change,omitempty"`
}

type repeatPlanInput struct {
	Alerts       bool    `json:"alerts_enabled"`
	BudgetAlerts bool    `json:"budget_alerts_enabled"`
	Days         int16   `json:"days"`
	Budget       *string `json:"budget_micros"`
	Price        string  `json:"reference_price_id"`
}

func (p *repeatPlanInput) validate() error {
	if p.Days != 7 && p.Days != 30 {
		return httpx.BadRequest("请选择 7 天或 30 天")
	}
	if p.BudgetAlerts && p.Budget == nil {
		return httpx.BadRequest("请先填写整批预算再开启预算提醒")
	}
	if p.Budget != nil {
		v, err := strconv.ParseInt(*p.Budget, 10, 64)
		if err != nil || v < 0 || strconv.FormatInt(v, 10) != *p.Budget {
			return httpx.BadRequest("预算应为非负的整数微元")
		}
	}
	if p.Price != "" {
		if id, err := ids.Parse(ids.ListingPrice, p.Price); err != nil || id == 0 {
			return httpx.BadRequest("报价版本无效")
		}
	}
	return nil
}

func repeatConflict() error {
	return httpx.Conflict("置顶或复购设置已变化，请刷新常用报价后重试")
}

// 在置顶事务内保存。原报价暂停时可以比较其他卖家，保存条件后恢复供给才提示。
// 客户端提交的参考版本必须与生效价格一致，避免在提交时把新价格误记为买家已查看。
func updateRepeatPlan(ctx context.Context, tx pgx.Tx, uid, lid int64, now time.Time, version string, plan *repeatPlanInput) error {
	if plan == nil {
		_, err := tx.Exec(ctx, `UPDATE buyer_quote_pins SET repeat_days=NULL,repeat_budget_micros=NULL,
   repeat_price_id=NULL,repeat_saved_at=NULL,repeat_version=$3,repeat_alerts_enabled=false,repeat_alert_price_id=NULL,repeat_alert_at=NULL,
   repeat_budget_alerts_enabled=false, repeat_budget_price_id=NULL WHERE user_id=$1 AND listing_id=$2`, uid, lid, version)
		return err
	}
	args := buyerSupplyArgs(uid, now)
	args["id"], args["days"], args["revision"] = lid, plan.Days, version
	args["budget"], args["price"] = nil, nil
	args["alerts"], args["budgetAlerts"] = plan.Alerts, plan.BudgetAlerts
	if plan.Budget != nil {
		args["budget"] = *plan.Budget
	}
	if plan.Price != "" {
		args["price"], _ = ids.Parse(ids.ListingPrice, plan.Price)
	}
	result, err := tx.Exec(ctx, `WITH `+buyerSupplySQL+`
   UPDATE buyer_quote_pins p SET repeat_days=@days, repeat_budget_micros=@budget::text::bigint,
     repeat_price_id=@price::bigint,repeat_saved_at=@now,repeat_version=@revision,
     repeat_alerts_enabled=@alerts, repeat_alert_price_id=CASE WHEN @alerts THEN @price::bigint END,
     repeat_alert_at=CASE WHEN @alerts THEN @now::timestamptz END,
     repeat_budget_alerts_enabled=@budgetAlerts, repeat_budget_price_id=CASE WHEN @budgetAlerts THEN @price::bigint END
   FROM supply s JOIN models_catalog m ON m.model_code=s.model_code AND m.status=@enabled
   WHERE p.user_id=@uid AND p.listing_id=@id AND p.listing_id=s.id
     AND p.model_code=s.model_code AND p.seller_id=s.seller_id
     AND (CASE WHEN s.reason IS NULL THEN s.price_id END) IS NOT DISTINCT FROM @price::bigint`, args)
	if err != nil {
		return err
	}
	if result.RowsAffected() != 1 {
		return httpx.Conflict("原报价或供应状态已变化，请刷新后再保存")
	}
	return nil
}
