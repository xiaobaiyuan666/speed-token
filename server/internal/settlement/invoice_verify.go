package settlement

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	"speedtoken/server/internal/automation"
	"speedtoken/server/internal/notify"
	"speedtoken/server/internal/platform/audit"
	"speedtoken/server/internal/platform/clock"
	"speedtoken/server/internal/platform/db"
	"speedtoken/server/internal/platform/enum"
	"speedtoken/server/internal/platform/httpx"
	"speedtoken/server/internal/platform/ids"
	"speedtoken/server/internal/platform/invoicecheck"
	"speedtoken/server/internal/platform/money"
)

// 结算发票查验。
//
// 卖家上传发票（UploadInvoice 进入待审核）后，事务外调 invoicecheck（与平台采购同一个适配器：开发 Fake，生产接入前一律服务不可用）：
//
//	期望票面：价税合计 = 申请金额；开票方 = 卖家实名主体（企业另比统一社会信用代码）；购买方 = 平台开票信息（platform_invoice_info）
//	查验一致                 → 系统过发票关（seller_invoices.verified_at，verified_by 为空，auto_rule = seller_invoice.auto_pass）
//	不符 / 作废 / 红冲 / 查无此票 → 系统退回发票并写原因（auto_rule = seller_invoice.auto_return，不利结论，可申请人工复核）；
//	                           待开票期限至少顺延到退回后第 7 天；卖家可重传，或认为查验有误时「申请人工查验」回到待审核（财务待办标「申请人工查验」）
//	服务不可用 / 缺比对依据     → 留在待审核，财务通过时必须勾「已人工查验」并写原因（同）
//
// 同一发票号跨结算申请、平台采购全局唯一（已做）。规则内置（不再有开关）；查验渠道没接入时财务在审核页一次点「已查验并通过」。

var (
	ruleInvoicePass = automation.Define(automation.Rule{Name: "seller_invoice.auto_pass", Version: 1, Desc: "卖家上传结算发票后系统自动查验：一致的通过发票审核，不符、作废、红冲或查无此票的自动退回并注明原因。",
		Label: "结算发票查验一致自动过发票关"})
	ruleInvoiceReturn = automation.Define(automation.Rule{Name: "seller_invoice.auto_return", Version: 1, Desc: "卖家上传结算发票后系统自动查验：一致的通过发票审核，不符、作废、红冲或查无此票的自动退回并注明原因。",
		Label: "结算发票查验不符自动退回", Adverse: true})
)

// invoiceReturnGraceDays 是被系统自动退回发票后，待开票期限至少顺延到的天数（退回后第 7 天）。
const invoiceReturnGraceDays = 7

var verifyOutcomeCodes = map[int16]string{1: "matched", 2: "mismatched", 3: "void", 4: "red", 5: "not_found", 6: "unavailable", 7: "unchecked"}

func ruleLabelPtr(rule *string) *string {
	if rule == nil {
		return nil
	}
	l := automation.Label(*rule)
	return &l
}

// InvoiceCheckDTO 是一次结算发票查验记录（管理端）。
type InvoiceCheckDTO struct {
	ID        string          `json:"id"`
	Provider  string          `json:"provider"`
	Outcome   string          `json:"outcome"`
	Text      string          `json:"outcome_text"`
	Reasons   []string        `json:"reasons"`
	Query     json.RawMessage `json:"query"`
	Result    json.RawMessage `json:"result"`
	Actor     *string         `json:"actor"`
	CreatedAt time.Time       `json:"created_at"`
}

// loadInvoice 读一张结算发票（admin 时带查验记录）。不存在返回 nil。
func loadInvoice(ctx context.Context, q db.Querier, id int64, admin bool) (*RequestInvoice, error) {
	var inv RequestInvoice
	var iid int64
	var date, returned *time.Time
	var outcome *int16
	var manualBy *int64
	err := q.QueryRow(ctx, `SELECT id, invoice_no, amount, file_key, invoice_date, verified_at, returned_at, return_reason, created_at, file_keys, tax_amount,
		verify_outcome, verify_note, verify_provider, checked_at, auto_rule, manual_checked_by, manual_check_note, recheck_requested_at, recheck_reason
		FROM seller_invoices WHERE id = $1`, id).Scan(&iid, &inv.InvoiceNo, &inv.AmountMicros, &inv.FileKey, &date, &inv.VerifiedAt,
		&returned, &inv.ReturnReason, &inv.CreatedAt, &inv.FileKeys, &inv.TaxMicros, &outcome, &inv.VerifyNote, &inv.VerifyProvider, &inv.CheckedAt,
		&inv.AutoRule, &manualBy, &inv.ManualCheckNote, &inv.RecheckAt, &inv.RecheckReason)
	if db.IsNoRows(err) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	if len(inv.FileKeys) == 0 {
		inv.FileKeys = normalizeKeys(inv.FileKey)
	}
	inv.ID = ids.Format(ids.SellerInvoice, iid)
	if date != nil {
		d := date.Format("2006-01-02")
		inv.InvoiceDate = &d
	}
	inv.State = "pending"
	switch {
	case returned != nil:
		inv.State = "returned"
	case inv.VerifiedAt != nil:
		inv.State = "verified"
	}
	if outcome != nil {
		c, t := verifyOutcomeCodes[*outcome], invoicecheck.Outcome(*outcome).Text()
		inv.VerifyOutcome, inv.VerifyText = &c, &t
	}
	inv.ManualChecked = manualBy != nil
	if admin {
		rows, err := q.Query(ctx, `SELECT id, provider, outcome, reasons, query, result, actor_id, created_at FROM seller_invoice_checks
			WHERE invoice_id = $1 ORDER BY created_at DESC, id DESC LIMIT 20`, iid)
		if err != nil {
			return nil, err
		}
		defer rows.Close()
		inv.Checks = []InvoiceCheckDTO{}
		for rows.Next() {
			var c InvoiceCheckDTO
			var cid int64
			var oc int16
			var reasons []byte
			var actor *int64
			if err := rows.Scan(&cid, &c.Provider, &oc, &reasons, &c.Query, &c.Result, &actor, &c.CreatedAt); err != nil {
				return nil, err
			}
			c.ID, c.Outcome, c.Text = ids.Format(ids.InvoiceCheck, cid), verifyOutcomeCodes[oc], invoicecheck.Outcome(oc).Text()
			_ = json.Unmarshal(reasons, &c.Reasons)
			if actor != nil {
				a := ids.Format(ids.Staff, *actor)
				c.Actor = &a
			}
			inv.Checks = append(inv.Checks, c)
		}
		if err := rows.Err(); err != nil {
			return nil, err
		}
	}
	return &inv, nil
}

// sellerInvoiceExpect 组装期望票面：开票方 = 卖家实名主体（企业比统一社会信用代码），购买方 = 平台开票信息。
func (s *Service) sellerInvoiceExpect(ctx context.Context, q db.Querier, sellerID, amount int64) (invoicecheck.Expect, error) {
	e := invoicecheck.Expect{Total: amount}
	name, kt, err := subject(ctx, q, sellerID)
	if err != nil {
		return e, err
	}
	if kt == enum.KYCEnterprise {
		e.SellerName = name
		var code *string
		if err := q.QueryRow(ctx, `SELECT org_code FROM identity_verifications WHERE user_id = $1 AND kind = $2 AND status = $3
			ORDER BY decided_at DESC NULLS LAST LIMIT 1`, sellerID, enum.IdentityEnterprise, enum.KYCApproved).Scan(&code); err != nil && !db.IsNoRows(err) {
			return e, err
		}
		if code != nil {
			e.SellerTaxID = strings.TrimSpace(*code)
		}
	}
	if info := s.platformInvoiceInfo(ctx); info != nil {
		e.BuyerName, e.BuyerTaxID = strings.TrimSpace(info.Name), strings.TrimSpace(info.TaxNo)
	}
	return e, nil
}

// VerifySellerInvoice 查验结算申请当前的发票并按结论处理。actor 为触发的财务（重新查验），系统自动查为 nil。
// 没装配查验渠道时什么都不做。
func (s *Service) VerifySellerInvoice(ctx context.Context, reqID int64, actor *int64) error {
	if s.InvoiceCheck == nil {
		return nil
	}
	r, err := s.loadReq(ctx, s.DB, reqID, false)
	if err != nil {
		return err
	}
	if r.Status != enum.SettleReviewing || r.InvoiceID == nil || r.Reviewer != nil {
		return nil
	}
	var no string
	var date time.Time
	var total int64
	var tax *int64
	var recheck *time.Time
	if err := s.DB.QueryRow(ctx, `SELECT invoice_no, invoice_date, amount, tax_amount, recheck_requested_at FROM seller_invoices WHERE id = $1`, *r.InvoiceID).
		Scan(&no, &date, &total, &tax, &recheck); err != nil {
		return err
	}
	t := int64(0)
	if tax != nil {
		t = *tax
	}
	exp, err := s.sellerInvoiceExpect(ctx, s.DB, r.SellerID, r.Amount)
	if err != nil {
		return err
	}
	query := invoicecheck.Query{Number: no, Date: date.In(clock.Shanghai), Amount: total - t, Tax: t, Total: total}
	v := invoicecheck.Check(ctx, s.InvoiceCheck, query, exp) // 事务外调外部接口
	now := s.now()
	ext := ids.Format(ids.SettlementRequest, reqID)
	return db.InTx(ctx, s.DB, func(tx pgx.Tx) error {
		cur, err := s.loadReq(ctx, tx, reqID, true)
		if err != nil {
			return err
		}
		if cur.Status != enum.SettleReviewing || cur.InvoiceID == nil || *cur.InvoiceID != *r.InvoiceID || cur.Reviewer != nil {
			return nil // 查验期间状态变了（卖家取消、财务已审）
		}
		reasons := append(append([]string{}, v.Reasons...), v.Notes...)
		qj, _ := json.Marshal(map[string]any{"invoice_number": no, "invoice_date": date.Format(time.DateOnly), "amount_micros": total - t, "tax_micros": t, "total_micros": total})
		rj, _ := json.Marshal(v.Result)
		rs, _ := json.Marshal(reasons)
		if _, err := tx.Exec(ctx, `INSERT INTO seller_invoice_checks (id, invoice_id, provider, outcome, reasons, query, result, actor_id, created_at)
			VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9)`, ids.New(), *r.InvoiceID, v.Result.Provider, int16(v.Outcome), rs, qj, rj, actor, now); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `UPDATE seller_invoices SET verify_outcome = $2, verify_note = $3, verify_provider = $4, checked_at = $5 WHERE id = $1`,
			*r.InvoiceID, int16(v.Outcome), v.Summary(), v.Result.Provider, now); err != nil {
			return err
		}
		// 每次有新的查验结论（含财务「重新查验」），这张申请都按新结论重新系统初审一次
		if _, err := tx.Exec(ctx, `UPDATE settlement_requests SET auto_review_at = NULL, auto_review_note = NULL WHERE id = $1 AND auto_rule IS NULL`,
			reqID); err != nil {
			return err
		}
		basis := map[string]any{"outcome": verifyOutcomeCodes[int16(v.Outcome)], "reasons": reasons, "provider": v.Result.Provider, "invoice_no": no,
			"total_micros": total, "request_amount_micros": r.Amount, "expect_seller": exp.SellerName, "expect_buyer": exp.BuyerName}
		switch {
		case v.Outcome == invoicecheck.OutcomeMatched:
			if _, err := tx.Exec(ctx, `UPDATE seller_invoices SET verified_at = $2, verified_by = NULL, auto_rule = $3 WHERE id = $1`,
				*r.InvoiceID, now, ruleInvoicePass.Name); err != nil {
				return err
			}
			_, err := automation.Done(ctx, tx, automation.Action{Rule: ruleInvoicePass, ObjectType: "settlement_request", ObjectID: ext, UserID: r.SellerID,
				Amount: r.Amount, AuditAction: "settlement_request.invoice_verified", Basis: basis, After: map[string]any{"invoice_state": "verified"}}, now)
			return err
		case (v.Outcome == invoicecheck.OutcomeMismatched || v.Outcome.Invalid()) && recheck == nil:
			// 卖家已申请人工查验的不再自动退回（留给财务）
			reason := "系统查验发票：" + v.Summary()
			deadline := InvoiceDeadline(r.CreatedAt, InvoiceTimeoutDays(ctx, s.Settings))
			if r.InvoiceDeadline != nil && r.InvoiceDeadline.After(deadline) {
				deadline = *r.InvoiceDeadline
			}
			if grace := now.AddDate(0, 0, invoiceReturnGraceDays); grace.After(deadline) {
				deadline = grace
			}
			if _, err := tx.Exec(ctx, `UPDATE seller_invoices SET returned_at = $2, return_reason = $3, verified_at = NULL, verified_by = NULL, auto_rule = $4
				WHERE id = $1`, *r.InvoiceID, now, reason, ruleInvoiceReturn.Name); err != nil {
				return err
			}
			if _, err := tx.Exec(ctx, `UPDATE settlement_requests SET status = $2, invoice_id = NULL, invoice_return_reason = $3, reviewer_id = NULL,
				reviewed_at = NULL, invoice_deadline = $4 WHERE id = $1`, reqID, enum.SettleInvoicePending, reason, deadline); err != nil {
				return err
			}
			basis["invoice_deadline"] = deadline
			if _, err := automation.Done(ctx, tx, automation.Action{Rule: ruleInvoiceReturn, ObjectType: "settlement_request", ObjectID: ext, UserID: r.SellerID,
				Amount: r.Amount, AuditAction: "settlement_request.return_invoice", Basis: basis,
				Before: map[string]any{"status": "reviewing"}, After: map[string]any{"status": "invoice_pending", "reason": reason}}, now); err != nil {
				return err
			}
			msg := automation.WithReviewEntry(notify.Message{UserID: r.SellerID, Kind: notify.KindSettleRejected, Title: "发票被系统退回",
				Body: fmt.Sprintf("结算申请 %s（¥%s）的发票没通过系统查验：%s。请核对后重新开具上传（%s 前）；如果你认为查验结果有误，可以在结算申请里点「申请人工查验」。",
					r.No, money.FormatYuan(money.Micros(r.Amount), 2), v.Summary(), deadline.In(clock.Shanghai).Format("2006-01-02 15:04")),
				DedupeKey: "sr:" + ext + ":auto_return:" + ids.Format(ids.SellerInvoice, *r.InvoiceID)}, "settlement_request", ext)
			_, err := notify.Send(ctx, tx, msg)
			return err
		}
		// 服务不可用、缺比对依据、已申请人工查验的不符：留给财务（通过时须勾「已人工查验」）
		return audit.Write(ctx, tx, audit.Entry{ActorType: enum.ActorSystem, Action: "settlement_request.invoice_check", ObjectType: "settlement_request",
			ObjectID: ext, After: basis})
	})
}

// RequestInvoiceRecheck 是卖家对系统自动退回的发票「申请人工查验」：把被退回的那张发票放回待审核，进财务待办（标「申请人工查验」）。
// 只对系统自动退回、还在开票期限内、没申请过的发票；原因必填。号码仍须没被别处占用。
func (s *Service) RequestInvoiceRecheck(ctx context.Context, sellerID, id int64, reason string) (*SettlementRequest, error) {
	reason = strings.TrimSpace(reason)
	if len([]rune(reason)) < 4 {
		return nil, httpx.BadRequest("请写明你认为查验结果有误的原因（至少 4 个字）")
	}
	return s.mutateReq(ctx, id, sellerID, func(tx pgx.Tx, r *reqRow) (string, error) {
		if r.Status != enum.SettleInvoicePending {
			return "", httpx.Conflict("只有待开票（发票被退回）的申请可以申请人工查验")
		}
		var iid int64
		var no string
		var rule *string
		var recheck *time.Time
		err := tx.QueryRow(ctx, `SELECT id, invoice_no, auto_rule, recheck_requested_at FROM seller_invoices WHERE settlement_request_id = $1 AND returned_at IS NOT NULL
			ORDER BY created_at DESC LIMIT 1 FOR UPDATE`, r.ID).Scan(&iid, &no, &rule, &recheck)
		if db.IsNoRows(err) {
			return "", httpx.Conflict("没有被退回的发票")
		}
		if err != nil {
			return "", err
		}
		if rule == nil || *rule != ruleInvoiceReturn.Name {
			return "", httpx.Conflict("这张发票是财务退回的，请按退回原因重新开具；有疑问请联系平台财务")
		}
		if recheck != nil {
			return "", httpx.Conflict("这张发票已经申请过人工查验")
		}
		if err := LockInvoiceNo(ctx, tx, no); err != nil {
			return "", err
		}
		if used, err := invoiceNoTaken(ctx, tx, no, r.ID); err != nil {
			return "", err
		} else if used != "" {
			return "", httpx.Conflict(fmt.Sprintf("发票号码 %s 已用于%s，不能再申请", no, used))
		}
		if _, err := tx.Exec(ctx, `UPDATE seller_invoices SET returned_at = NULL, recheck_requested_at = $2, recheck_reason = $3 WHERE id = $1`,
			iid, s.now(), reason); err != nil {
			return "", err
		}
		_, err = tx.Exec(ctx, `UPDATE settlement_requests SET status = $2, invoice_id = $3, invoice_return_reason = NULL, auto_review_at = NULL,
			auto_review_note = NULL WHERE id = $1`, r.ID, enum.SettleReviewing, iid)
		return "settlement_request.invoice_recheck", err
	})
}

// POST /api/console/sell/settlement-requests/{id}/invoice-recheck
func (s *Service) handleInvoiceRecheck(w http.ResponseWriter, r *http.Request) error {
	uid, err := userOf(r)
	if err != nil {
		return err
	}
	id, err := httpx.PathID(r, "id", ids.SettlementRequest)
	if err != nil {
		return err
	}
	var b struct {
		Reason string `json:"reason"`
	}
	if err := httpx.ReadJSON(w, r, &b, 0); err != nil {
		return err
	}
	out, err := s.RequestInvoiceRecheck(r.Context(), uid, id, b.Reason)
	if err != nil {
		return err
	}
	httpx.OK(w, out)
	return nil
}

// POST /api/admin/settlement-requests/{id}/reverify（财务对待审核的发票重新查验；没接查验渠道时 409）
func (s *Service) handleAdminReverify(w http.ResponseWriter, r *http.Request) error {
	staff, err := StaffOf(r)
	if err != nil {
		return err
	}
	id, err := httpx.PathID(r, "id", ids.SettlementRequest)
	if err != nil {
		return err
	}
	if s.InvoiceCheck == nil {
		return httpx.Conflict("发票查验渠道未接入，请人工查验")
	}
	if err := s.VerifySellerInvoice(r.Context(), id, &staff.ID); err != nil {
		return err
	}
	rq, err := s.loadReq(r.Context(), s.DB, id, false)
	if err != nil {
		return err
	}
	out, err := s.reqDTO(r.Context(), s.DB, rq, true)
	if err != nil {
		return err
	}
	httpx.OK(w, out)
	return nil
}
