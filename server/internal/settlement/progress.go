package settlement

import (
	"context"
	"encoding/json"
	"fmt"
	"time"

	"speedtoken/server/internal/platform/clock"
	"speedtoken/server/internal/platform/db"
	"speedtoken/server/internal/platform/enum"
)

// ProgressStep 是对账单详情顶部进度条的一步（方案 6.4）：确认 → 锁定 → 开票 → 审核 → 付款，当前步写清在等谁。
type ProgressStep struct {
	Key     string     `json:"key"`   // confirm / lock / invoice / review / pay
	Label   string     `json:"label"` // 确认 / 锁定 / 开票 / 审核 / 付款
	State   string     `json:"state"` // done 已完成 / current 进行中 / todo 未到 / skipped 不需要
	At      *time.Time `json:"at"`    // 完成时间
	By      string     `json:"by,omitempty"`
	Waiting string     `json:"waiting,omitempty"` // 当前步在等谁、等什么
}

var progressLabels = []struct{ key, label string }{{"confirm", "确认"}, {"lock", "锁定"}, {"invoice", "开票"}, {"review", "审核"}, {"pay", "付款"}}

func (s *Service) statementProgress(ctx context.Context, q db.Querier, st *Statement, activeReq int64) ([]ProgressStep, error) {
	if st.Status == enum.StatementVoided {
		return nil, nil
	}
	steps := make([]ProgressStep, len(progressLabels))
	for i, x := range progressLabels {
		steps[i] = ProgressStep{Key: x.key, Label: x.label, State: "todo"}
	}
	done := func(i int, at *time.Time, by string) { steps[i].State, steps[i].At, steps[i].By = "done", at, by }
	cur := func(i int, waiting string) { steps[i].State, steps[i].Waiting = "current", waiting }
	switch st.Status {
	case enum.StatementPendingConfirm:
		cur(0, "等你确认对账单（确认时可以选锁定后自动申请结算或自动转入余额）")
		return steps, nil
	case enum.StatementDisputed:
		cur(0, "你提了异议，等平台答复")
		return steps, nil
	}
	done(0, st.ConfirmedAt, "你")
	if st.Status == enum.StatementConfirmed {
		var lc struct {
			Blocked bool   `json:"blocked"`
			Reason  string `json:"blocked_reason"`
		}
		_ = json.Unmarshal(st.LockCheck, &lc)
		if lc.Blocked {
			cur(1, "系统检查没通过，等财务复核："+lc.Reason)
		} else {
			cur(1, "等系统检查后锁定（通常几分钟内）")
		}
		return steps, nil
	}
	lockBy := "财务"
	if st.LockedBy == nil {
		lockBy = "系统"
	}
	done(1, st.LockedAt, lockBy)
	if st.Status == enum.StatementPaid && st.PaidVia != nil && *st.PaidVia == enum.PaidViaTransfer {
		steps[2].State, steps[3].State = "skipped", "skipped"
		done(4, &st.UpdatedAt, "转入余额")
		steps[4].Waiting = ""
		return steps, nil
	}
	reqID := activeReq
	if reqID == 0 && st.Status == enum.StatementPaid {
		if err := q.QueryRow(ctx, `SELECT id FROM settlement_requests WHERE seller_id = $1 AND $2 = ANY(statement_ids) AND status = $3 ORDER BY paid_at DESC LIMIT 1`,
			st.SellerID, st.ID, enum.SettleDone).Scan(&reqID); err != nil && !db.IsNoRows(err) {
			return nil, err
		}
	}
	if reqID == 0 {
		w := "等你申请结算或整单转入余额"
		if st.AfterLock != nil {
			switch *st.AfterLock {
			case AfterLockSettle:
				w = "系统将按你的选择自动申请结算"
			case AfterLockTransfer:
				w = "系统将按你的选择自动整单转入余额"
			}
			if st.AfterLockNote != nil {
				w += "：" + *st.AfterLockNote
			}
		}
		cur(2, w)
		return steps, nil
	}
	r, err := s.loadReq(ctx, q, reqID, false)
	if err != nil {
		return nil, err
	}
	var invAt *time.Time
	var outcome *int16
	if r.InvoiceID != nil {
		if err := q.QueryRow(ctx, `SELECT created_at, verify_outcome FROM seller_invoices WHERE id = $1`, *r.InvoiceID).Scan(&invAt, &outcome); err != nil && !db.IsNoRows(err) {
			return nil, err
		}
	}
	if r.Status == enum.SettleInvoicePending {
		dl := InvoiceDeadline(r.CreatedAt, InvoiceTimeoutDays(ctx, s.Settings))
		if r.InvoiceDeadline != nil && r.InvoiceDeadline.After(dl) {
			dl = *r.InvoiceDeadline
		}
		left := int((dl.Sub(s.now()) + 24*time.Hour - 1) / (24 * time.Hour))
		w := fmt.Sprintf("等你上传发票（%s 前，还剩 %d 天）", dl.In(clock.Shanghai).Format("01-02 15:04"), max(left, 0))
		if r.InvoiceReturn != nil {
			w = "发票被退回：" + *r.InvoiceReturn + "；" + w
		}
		cur(2, w)
		return steps, nil
	}
	if r.InvoiceID != nil {
		done(2, invAt, "你")
	} else {
		steps[2].State = "skipped" // 个人卖家不用发票
	}
	switch r.Status {
	case enum.SettleReviewing:
		w := "等财务审核"
		switch {
		case r.Reviewer != nil:
			w = "首审已通过，等第二名财务复核（大额两人复核）"
		case outcome != nil && *outcome == 1:
			w = "发票已通过系统查验，等审核"
		case outcome != nil:
			w = "发票等财务人工查验后审核"
		}
		cur(3, w)
		return steps, nil
	case enum.SettleRejected, enum.SettleCanceled:
		cur(3, "结算申请已结束，可以重新申请")
		return steps, nil
	}
	reviewBy := "财务"
	if r.AutoRule != nil {
		reviewBy = "系统初审"
	}
	done(3, r.ReviewedAt, reviewBy)
	switch r.Status {
	case enum.SettleApproved:
		cur(4, "等财务付款（网银转账）")
	case enum.SettleFailed:
		w := "付款失败，等财务重试"
		if r.FailReason != nil {
			w = "付款失败：" + *r.FailReason + "，等财务重试"
		}
		cur(4, w)
	case enum.SettleDone:
		done(4, r.PaidAt, "财务")
	}
	return steps, nil
}
