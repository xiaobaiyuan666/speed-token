package pricing

import (
	"context"
	"fmt"
	"strings"
	"time"

	"speedtoken/server/internal/notify"
	"speedtoken/server/internal/platform/clock"
	"speedtoken/server/internal/platform/db"
	"speedtoken/server/internal/platform/ids"
	"speedtoken/server/internal/platform/money"
)

// notifyRaiseBuyers：排好一次涨价（任一项上涨，price_raise_notice_hours 后生效）时，
// 给近 7 天调用过该挂牌的买家发站内信（与邮件，按各人开关）。
// （实施细则 3.8）：站内信与邮件按挂牌 7 天合并——去重键 raise:<挂牌>:<unix(now) ÷ 604800>（同一挂牌对同一买家每个 7 天分桶只发一次，
// 上游反复改价不让买家反复收到通知）；买家 Webhook listing.price_raise 每个版本照发（EventKey raise:prc_xxx）。
// 公开的「即将涨价」列表不变。同一事务里执行，改价回滚则不发。
// 涨价被后来的改价作废时不另发「取消」通知：模型详情与 /price-changes 只列未作废的涨价。
func notifyRaiseBuyers(ctx context.Context, q db.Querier, listingID int64, cur *Version, next money.Prices, nextCache bool, priceID int64, from, now time.Time) error {
	var seller int64
	var code, short, name string
	if err := q.QueryRow(ctx, `SELECT l.seller_id, l.model_code, l.short_code, COALESCE(mc.display_name, l.model_code)
		FROM listings l LEFT JOIN models_catalog mc ON mc.model_code = l.model_code WHERE l.id = $1`, listingID).
		Scan(&seller, &code, &short, &name); err != nil {
		return err
	}
	body := fmt.Sprintf("你近 %d 天调用过的挂牌 %s（%s）将于 %s（北京时间）涨价：%s。生效前仍按原价计费；"+
		"如需更换，可在模型详情里看其他卖家的报价，或在路由配置里调整。",
		notify.RecentBuyerDays, short, name, from.In(clock.Shanghai).Format("2006-01-02 15:04"), priceDiffText(cur, next, nextCache))
	_, err := notify.SendToRecentBuyers(ctx, q, listingID, seller, now, notify.Message{
		Kind: notify.KindListingRaiseBuyer, Title: "在用挂牌涨价预告：" + name,
		Body: body, Target: "/hall/" + code, DedupeKey: fmt.Sprintf("raise:%s:%d", ids.Format(ids.Listing, listingID), now.Unix()/raiseMergeSeconds),
		EventKey: "raise:" + ids.Format(ids.ListingPrice, priceID),
		// 同时推买家 Webhook listing.price_raise（只带挂牌短码、模型、生效时间与新旧单价）
		Event: "listing.price_raise", EventData: raiseEventData(short, code, from, cur, next)})
	return err
}

// raiseMergeSeconds 是涨价站内信的合并分桶（7 天）。
const raiseMergeSeconds = 7 * 24 * 3600

// priceDiffText 列出上涨（及变化）的单价项，单位元 / 百万 token。
func priceDiffText(cur *Version, next money.Prices, nextCache bool) string {
	type item struct {
		label    string
		old, new money.UnitPrice
		show     bool
	}
	items := []item{
		{"输入", cur.Prices.In, next.In, true},
		{"输出", cur.Prices.Out, next.Out, true},
		{"缓存读", cur.Prices.CacheRead, next.CacheRead, cur.CacheSupported && nextCache},
		{"缓存写", cur.Prices.CacheWrite, next.CacheWrite, cur.CacheSupported && nextCache},
	}
	var parts []string
	for _, it := range items {
		if !it.show || it.old == it.new {
			continue
		}
		parts = append(parts, fmt.Sprintf("%s ¥%s → ¥%s", it.label, money.FormatUnitPrice(it.old), money.FormatUnitPrice(it.new)))
	}
	if len(parts) == 0 {
		return "价格调整"
	}
	return strings.Join(parts, "，") + "（元 / 百万 token）"
}

// raiseEventData 是买家 Webhook listing.price_raise 的数据：单价为微元 / 百万 token。
func raiseEventData(short, model string, from time.Time, cur *Version, next money.Prices) map[string]any {
	return map[string]any{"listing_short_code": short, "model": model, "effective_at": from.UTC(),
		"old_price_in_micros": int64(cur.Prices.In), "old_price_out_micros": int64(cur.Prices.Out),
		"new_price_in_micros": int64(next.In), "new_price_out_micros": int64(next.Out)}
}
