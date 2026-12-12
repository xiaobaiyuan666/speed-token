package report

import (
	"context"
	"time"
)

// （finance 组）新增的财务待办：
//
//	statements_late_disputed   视为确认后卖家又提了异议，财务核实后调账更正滚入下期或维持
//	bank_rows_matched          导入的回单 / 流水里配上、等财务核对提交的行
//	bank_rows_unmatched        导入的回单 / 流水里配不上、收款账号与记录不符的行（单独列出，人工处理或标不处理）
//	bank_late_arrivals         对公订单关闭后银行流水里又出现能配上的到账（不自动入账，补单经办 + 第二人复核，或原路退回）
func (h *handlers) financeBatch3Todos(ctx context.Context, now time.Time, view roleView, add func(AdminTodo)) error {
	if !view.money {
		return nil
	}
	q := h.d.DB
	var n, amt int64
	var oldest *time.Time
	var err error
	if err = q.QueryRow(ctx, `SELECT count(*), COALESCE(sum(s.payable_amount), 0)::bigint, min(ld.created_at) FROM statement_late_disputes ld
		JOIN statements s ON s.id = ld.statement_id WHERE ld.status = 1`).Scan(&n, &amt, &oldest); err != nil {
		return err
	}
	a := amt
	add(AdminTodo{Type: "statements_late_disputed", Count: n, AmountMicros: &a, OldestAt: oldest, Target: "/admin/settlements?tab=statements&status=late_disputed"})
	// 银行文件导入的行（e2e 场景 r 从源码里按 Todo{Type: "…"} 扫待办类型，所以逐类写字面量）
	rows := func(states ...int16) (int64, int64, *time.Time, error) {
		var n, amt int64
		var oldest *time.Time
		err := q.QueryRow(ctx, `SELECT count(*), COALESCE(sum(r.amount), 0)::bigint, min(r.created_at) FROM bank_import_rows r
			JOIN bank_imports i ON i.id = r.import_id WHERE r.state = ANY($1) AND i.status <> 3`, states).Scan(&n, &amt, &oldest)
		return n, amt, oldest, err
	}
	if n, amt, oldest, err = rows(1); err != nil {
		return err
	}
	a1 := amt
	add(AdminTodo{Type: "bank_rows_matched", Count: n, AmountMicros: &a1, OldestAt: oldest, Target: "/admin/bank-files?tab=imports"})
	if n, amt, oldest, err = rows(2, 3); err != nil {
		return err
	}
	a2 := amt
	add(AdminTodo{Type: "bank_rows_unmatched", Count: n, AmountMicros: &a2, OldestAt: oldest, Target: "/admin/bank-files?tab=unmatched"})
	if n, amt, oldest, err = rows(6); err != nil {
		return err
	}
	a3 := amt
	add(AdminTodo{Type: "bank_late_arrivals", Count: n, AmountMicros: &a3, OldestAt: oldest, Target: "/admin/bank-files?tab=late"})
	// 上月集中度自动放行记录归入报表，可按 concentration.auto_clear 筛选。
	return nil
}
