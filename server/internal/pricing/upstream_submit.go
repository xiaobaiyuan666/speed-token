package pricing

import (
	"context"
	"time"

	"github.com/jackc/pgx/v5"

	"speedtoken/server/internal/app"
)

// SubmitBy 是一次对外改价入口的发起方（实施细则 2.4）。
type SubmitBy struct {
	Seller           int64 // 挂牌所属卖家（必填，核对归属）
	System           bool  // 系统代提交（自动跟随）：created_by 留空、不写 listing.price_change 审计（由 automation.Done 写）
	UpstreamChangeID int64 // 非 0 时卖家提交的 listing.price_change 审计 After 里带 upstream_change_id
}

// ChangeResult 是一次改价的结果（ListingID、Version、Current、ChangesLeft、BelowFloor）。
type ChangeResult = priceChangeResp

// SubmitChange 就是卖家改价的同一套规则（02 §6.3 全部规则不变：只对已上架、已暂停的挂牌；降价下一个整分钟生效、涨价公示后生效；
// 每 24 小时次数上限；按限价上限校验；作废尚未生效的旧改价），供 asset（按建议价改价、平台批量改价）与 upstream（自动跟随）调用。
// tx 内执行；业务错误是 *httpx.Error，调用方需要时自行用 SAVEPOINT 隔离。
func SubmitChange(ctx context.Context, tx pgx.Tx, d *app.Deps, lid int64, by SubmitBy, in PriceInput, now time.Time) (ChangeResult, error) {
	return submitChange(ctx, tx, d, lid, changeBy{seller: by.Seller, system: by.System, upstreamChange: by.UpstreamChangeID}, in, now)
}
