package report

import (
	"context"
	"time"

	"speedtoken/server/internal/platform/enum"
	"speedtoken/server/internal/platform/ids"
)

// （seller 组）新增的待办。
//
//	员工（运营）：catalog_gaps 目录缺口（卖家检测发现 / 申请加入目录、目录里还没有的模型名）、
//	             contact_requests 用户留言待回复（「联系平台」，1 个工作日）。
//	卖家：listings_above_cap 挂牌价高于新的限价上限（一键「降到上限」；系统正在按规则代调的不出，规则没调成或总开关关着的照常出）、
//	      price_rule_attention 自动调价需要你确认（算出的价低于限价下限、7 天内已代调 3 次、底价高于新上限）。
func (h *handlers) sellerB3AdminTodos(ctx context.Context, view roleView, add func(AdminTodo)) error {
	if !view.ops {
		return nil
	}
	q := h.d.DB
	var n int64
	var oldest *time.Time
	var requested int64
	// 待办只计卖家申请收录的和近 7 天新出现的模型名（catalogGapTodoWindow，workbench.go），
	// 更早、没人申请的名字只在「模型与价格 › 待收录模型」里列出，不再常驻工作台与顶栏；上游出了新模型照样提醒。
	if err := q.QueryRow(ctx, `SELECT count(*), min(g.first_seen_at), count(*) FILTER (WHERE g.requested) FROM catalog_gaps g WHERE g.status = 1
		AND (g.requested OR g.first_seen_at >= $1)
		AND NOT EXISTS (SELECT 1 FROM models_catalog m WHERE m.model_code = g.name OR g.name = ANY (m.aliases))`, h.now().Add(-catalogGapTodoWindow)).Scan(&n, &oldest, &requested); err != nil {
		return err
	}
	t := AdminTodo{Type: "catalog_gaps", Count: n, OldestAt: oldest, Target: "/admin/models?tab=gaps"}
	if requested > 0 {
		t.Breakdown = map[string]int64{"seller_requested": requested} // 和买家开票的 requested（待导出）区分，前端中文名表是共用的
	}
	add(t)
	if err := q.QueryRow(ctx, `SELECT count(*), min(created_at) FROM contact_requests WHERE status = 1`).Scan(&n, &oldest); err != nil {
		return err
	}
	add(AdminTodo{Type: "contact_requests", Count: n, OldestAt: oldest, Target: "/admin/contacts"})
	return nil
}

func (h *handlers) sellerB3Todos(ctx context.Context, uid int64, now time.Time, add func(Todo)) error {
	q := h.d.DB
	grace := int64(7)
	if v, err := h.d.Settings.Int64(ctx, "cap_grace_days"); err == nil && v > 0 {
		grace = v
	}
	// 挂牌价高于新的限价上限：宽限期满会自动暂停。只有「系统确实会替你调」的挂牌不出这条待办——
	// 规则启用、并且超出上限以后规则还没执行过（等下一次执行）或最近一次已代调成功（自动调价是内置规则，没有平台总开关）。
	// 规则执行了却没调成（暂无指导价、改价次数用完、要你确认、你自己挂的改价还在公示等），照常出待办。
	ruleOn := true // 自动调价是内置规则，没有平台总开关
	var n, one, asset int64
	var since *time.Time
	if err := q.QueryRow(ctx, `SELECT count(*), min(l.price_cap_exceeded_since), COALESCE(min(l.id), 0), COALESCE(min(l.asset_id), 0) FROM listings l
		WHERE l.seller_id = $1 AND l.status = $2 AND l.price_cap_exceeded_since IS NOT NULL AND l.po_item_id IS NULL
		  AND NOT ($3 AND EXISTS (SELECT 1 FROM listing_price_rules r WHERE r.listing_id = l.id AND r.enabled
		    AND (r.last_run_at IS NULL OR r.last_run_at < l.price_cap_exceeded_since OR r.last_outcome = 1)))`, uid, enum.ListingListed, ruleOn).
		Scan(&n, &since, &one, &asset); err != nil {
		return err
	}
	t := Todo{Type: "listings_above_cap", Count: n, Target: "/sell/listings", Level: "warn"}
	if since != nil {
		due := since.Add(time.Duration(grace) * 24 * time.Hour)
		t.DueAt, t.DaysLeft = &due, daysLeft(now, due)
	}
	if n == 1 {
		t.Target = "/sell/assets/" + ids.Format(ids.Asset, asset)
	}
	add(t)
	// 自动调价需要你确认（近 2 天的结论、建议价和现价还不一样的）
	if err := q.QueryRow(ctx, `SELECT count(*), COALESCE(min(l.asset_id), 0) FROM listing_price_rules r JOIN listings l ON l.id = r.listing_id
		JOIN listing_prices p ON p.id = l.current_price_id
		WHERE r.seller_id = $1 AND r.enabled AND r.last_outcome IN (3, 5) AND r.last_run_at > $2 AND l.status IN ($3, $4)
		  AND (r.suggest_in IS NULL OR r.suggest_in <> p.price_in OR r.suggest_out <> p.price_out)`,
		uid, now.Add(-48*time.Hour), enum.ListingListed, enum.ListingPaused).Scan(&n, &asset); err != nil {
		return err
	}
	t = Todo{Type: "price_rule_attention", Count: n, Target: "/sell/listings"}
	if n == 1 {
		t.Target = "/sell/assets/" + ids.Format(ids.Asset, asset)
	}
	add(t)
	return nil
}
