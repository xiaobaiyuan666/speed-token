package report

import (
	"context"
	"time"

	"speedtoken/server/internal/market"
)

// （kyc-billing 组）新增的员工待办：买家开票（财务）、买家发票需冲红 / 改开（财务）。
// 实名事后抽查（kyc_audits）已取消，不再生成待办。
// 员工通知标题在 init 里登记（与 todoTitles 同口径，分文件写，免得几组同时改一张表）。

// buyerInvoiceWorkdays 是买家开票申请的处理时限：已申请起 5 个工作日内开具（与钱包页「开票说明」默认文案一致）。
const buyerInvoiceWorkdays = 5

func init() {
	todoTitles["buyer_invoices"] = "买家开票待处理"
	todoTitles["buyer_invoices_red"] = "买家发票需冲红或改开"
}

func (h *handlers) kycBillingTodos(ctx context.Context, now time.Time, view roleView, add func(AdminTodo)) error {
	q := h.d.DB
	if !view.money {
		return nil
	}
	// 已申请（待导出）+ 已导出（待回填发票号）；时限从最早的申请算 5 个工作日
	var req, exp, amt int64
	var oldest *time.Time
	if err := q.QueryRow(ctx, `SELECT count(*) FILTER (WHERE invoice_status = 1), count(*) FILTER (WHERE invoice_status = 2),
			COALESCE(sum(invoice_amount), 0)::bigint, min(requested_at) FROM buyer_bills WHERE invoice_status IN (1, 2)`).Scan(&req, &exp, &amt, &oldest); err != nil {
		return err
	}
	t := AdminTodo{Type: "buyer_invoices", Count: req + exp, AmountMicros: &amt, OldestAt: oldest, Target: "/admin/buyer-invoices?tab=requested",
		Breakdown: map[string]int64{"requested": req, "exported": exp}}
	if req == 0 {
		t.Target = "/admin/buyer-invoices?tab=exported"
	}
	if oldest != nil {
		due := market.AddWorkdays(*oldest, buyerInvoiceWorkdays)
		t.DueAt, t.dueFrom = &due, oldest
	}
	add(t)
	var rn, ramt int64
	var rAt *time.Time
	if err := q.QueryRow(ctx, `SELECT count(*), COALESCE(sum(red_needed), 0)::bigint, min(red_flagged_at) FROM buyer_bills
		WHERE red_flagged_at IS NOT NULL AND red_done_at IS NULL`).Scan(&rn, &ramt, &rAt); err != nil {
		return err
	}
	add(AdminTodo{Type: "buyer_invoices_red", Count: rn, AmountMicros: &ramt, OldestAt: rAt, Target: "/admin/buyer-invoices?tab=red"})
	return nil
}
