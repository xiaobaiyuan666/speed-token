package procurement

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	"speedtoken/server/internal/automation"
	"speedtoken/server/internal/notify"
	"speedtoken/server/internal/platform/audit"
	"speedtoken/server/internal/platform/db"
	"speedtoken/server/internal/platform/enum"
	"speedtoken/server/internal/platform/httpx"
	"speedtoken/server/internal/platform/ids"
	"speedtoken/server/internal/platform/money"
)

// 平台采购的自动化。
//
//	供应商专票核对：上传后查验一致、价税合计等于应付净额、开票方 / 购买方都比对过、号码没被占用 → 系统自动确认（视同专票登记）；
//	    查验不符、作废、红冲、查无此票 → 系统自动驳回，查验结论作理由并通知供应商重传；供应商认为查验有误的可在对账单页点
//	    「申请人工查验」，这张上传回到待财务核对（标「申请人工查验」），财务到国税平台人工查验后可确认（必须勾选并写原因）。
//	    查验失败、服务不可用、缺比对依据、没接查验渠道 → 留给财务人工核对。内置，原开关 auto_po_invoice_check 已删除。
//	    同一张对账单 7 天内被系统自动驳回 3 次后，第 4 次起不再自动驳回、留给财务（第 2 节第 4 条「反复出现」）。
//	发票登记后生成付款：财务手工登记专票、财务确认供应商上传、系统自动确认，三条路径都在同一事务里建应付结清批次
//	    （校验同 POST …/pay：没有进行中的批次、合计不超过采购单应付余额）；超过应付余额的不建，记采购单事件，财务照旧手点「生成付款」。
//	    生成批次只是排计划，不出钱。内置，原开关 auto_po_payment_create 已删除。
//	入驻通过后生成采购单草稿：财务复核通过入驻申请的同一事务里，按申请生成草稿（与运营「生成采购单草稿」同一套预填），
//	    created_by 为空（= 系统起草），进运营待办「系统起草的采购单待核对提交」；没有能带进的资产时只记申请事件，运营照旧手点。内置，原开关 auto_po_draft 已删除。
//	    审批链不变：草稿要运营核对、提交，财务复核（超阈值再超管审批）；复核人、审批人仍不能是改过或提交过草稿的人。
var (
	rulePOInvoiceAccept = automation.Define(automation.Rule{Name: "po_invoice.auto_accept", Version: 1, Desc: "供应商上传的采购专票查验一致，且金额、开票方、购买方均相符的，系统自动确认；不符、作废、红冲或查无此票的自动驳回。",
		Label: "采购专票查验一致自动确认"})
	// 自动驳回的申诉途径是本条目专门的「申请人工查验」（回到财务待核对），不走通用的人工复核申请，所以不标 Adverse。
	rulePOInvoiceReject = automation.Define(automation.Rule{Name: "po_invoice.auto_reject", Version: 1, Desc: "供应商上传的采购专票查验一致，且金额、开票方、购买方均相符的，系统自动确认；不符、作废、红冲或查无此票的自动驳回。",
		Label: "采购专票查验不符自动驳回"})
	rulePOPayment = automation.Define(automation.Rule{Name: "po_statement.auto_payment", Version: 1, Desc: "采购专票登记或自动确认时，同步生成应付结清批次（仅生成付款计划，不付款）。",
		Label: "采购专票登记后自动生成付款批次"})
	rulePODraft = automation.Define(automation.Rule{Name: "supplier_application.auto_po_draft", Version: 1, Desc: "供应商入驻通过后，系统生成采购单草稿，由运营核对后提交审批。",
		Label: "入驻通过自动生成采购单草稿"})
)

// RecheckWindowDays 是系统自动驳回后可以申请人工查验的天数（与通用人工复核申请同为 30 天）。
const RecheckWindowDays = automation.ReviewWindowDays

// canRecheck：被系统自动驳回、还没申请过人工查验、在 30 天内。
func canRecheck(x *SupplierInvoice, now time.Time) bool {
	return x.Status == enum.POInvRejected && x.AutoRule != nil && *x.AutoRule == rulePOInvoiceReject.Name && x.RecheckAt == nil &&
		x.ReviewedAt != nil && now.Before(x.ReviewedAt.Add(RecheckWindowDays*24*time.Hour))
}

// acceptUpload 确认一张供应商上传（视同专票登记），actor = 0 表示系统自动确认。调用方已锁采购单 → 对账单 → 发票并做完前置校验。
// 返回自动生成的付款批次 ID（没生成为 nil）。
func (s *Service) acceptUpload(ctx context.Context, tx pgx.Tx, p *PO, stmt *Statement, x *SupplierInvoice, actor int64, note string,
	manual bool, manualReason string, now time.Time) (*string, error) {
	rate := invTaxRate(x.Amount, x.Tax)
	var by, autoRule any
	actorType := enum.ActorStaff
	if actor != 0 {
		by = actor
	} else {
		autoRule, actorType = rulePOInvoiceAccept.Name, enum.ActorSystem
	}
	if _, err := tx.Exec(ctx, `UPDATE po_statements SET status = $2, invoice_no = $3, invoice_amount = $4, invoice_tax_rate_ppm = $5, invoice_date = $6,
		invoice_file_key = $7, invoice_registered_by = $8, invoice_registered_at = $9, supplier_invoice_id = $10,
		invoice_code = NULLIF($11, ''), invoice_tax = $12, invoice_verify_status = $13, invoice_verify_note = $14,
		invoice_manual_reason = NULLIF($15, ''), invoice_check_id = $16 WHERE id = $1`,
		stmt.ID, enum.POStmtInvoiced, x.Number, x.Total, rate, x.Date, x.FileKey, by, now, x.ID,
		x.Code, x.Tax, x.VerifyStatus, x.VerifyNote, manualReason, x.LastCheckID); err != nil {
		return nil, err
	}
	if _, err := tx.Exec(ctx, `UPDATE po_supplier_invoices SET status = $2, reviewed_by = $3, reviewed_at = $4, review_note = NULLIF($5, ''),
		manual_checked = $6, manual_reason = NULLIF($7, ''), auto_rule = $8, updated_at = now() WHERE id = $1`, x.ID, enum.POInvAccepted, by, now, note,
		manual, manualReason, autoRule); err != nil {
		return nil, err
	}
	who := "确认"
	if actor == 0 {
		who = "系统自动确认（查验一致）"
	}
	if err := event(ctx, tx, p.ID, 0, 0, "statement_invoiced", actorType, actor, stmt.No+" "+who+"供应商上传的发票 "+x.Number); err != nil {
		return nil, err
	}
	if _, err := notify.Send(ctx, tx, notify.Message{UserID: x.SupplierID, Kind: notify.KindPOInvoice, Title: "采购发票已确认",
		Body:   fmt.Sprintf("你为采购对账单 %s 上传的发票 %s 已核对确认，平台会按应付净额安排付款。", stmt.No, x.Number),
		Target: "/sell/po-statements/" + ids.Format(ids.POStatement, stmt.ID)}); err != nil {
		return nil, err
	}
	after := map[string]any{"statement_id": ids.Format(ids.POStatement, stmt.ID), "verify_status": enum.POInvoiceVerify(x.VerifyStatus),
		"manual_checked": manual, "manual_reason": manualReason, "tax_rate_ppm": rate, "total_micros": x.Total}
	oid := ids.Format(ids.POSupplierInvoice, x.ID)
	if actor == 0 {
		if _, err := automation.Done(ctx, tx, automation.Action{Rule: rulePOInvoiceAccept, ObjectType: "po_supplier_invoice", ObjectID: oid,
			UserID: x.SupplierID, Amount: x.Total, AuditAction: "po_supplier_invoice.accept", After: after,
			Basis: map[string]any{"verify_status": "matched", "verify_note": x.VerifyNote, "invoice_total_micros": x.Total,
				"statement_net_payable_micros": stmt.NetPayable, "invoice_no_taken": false}}, now); err != nil {
			return nil, err
		}
	} else if err := audit.Write(ctx, tx, audit.Entry{Action: "po_supplier_invoice.accept", ObjectType: "po_supplier_invoice", ObjectID: oid, After: after}); err != nil {
		return nil, err
	}
	return s.autoPayment(ctx, tx, p, stmt.ID, now)
}

// rejectUpload 驳回一张供应商上传，actor = 0 表示系统按查验结论自动驳回（note 是查验结论）。
func (s *Service) rejectUpload(ctx context.Context, tx pgx.Tx, p *PO, stmt *Statement, x *SupplierInvoice, actor int64, note string, now time.Time) error {
	var by, autoRule any
	actorType := enum.ActorStaff
	if actor != 0 {
		by = actor
	} else {
		autoRule, actorType = rulePOInvoiceReject.Name, enum.ActorSystem
	}
	if _, err := tx.Exec(ctx, `UPDATE po_supplier_invoices SET status = $2, reviewed_by = $3, reviewed_at = $4, review_note = $5, auto_rule = $6, updated_at = now()
		WHERE id = $1`, x.ID, enum.POInvRejected, by, now, note, autoRule); err != nil {
		return err
	}
	prefix := "驳回"
	if actor == 0 {
		prefix = "系统按查验结论自动驳回"
	}
	if err := event(ctx, tx, p.ID, 0, 0, "statement_invoice_rejected", actorType, actor, stmt.No+" "+prefix+"供应商发票 "+x.Number+"："+note); err != nil {
		return err
	}
	body := fmt.Sprintf("你为采购对账单 %s 上传的发票 %s 未通过核对：%s。请修改后重新上传。", stmt.No, x.Number, note)
	if actor == 0 {
		body = fmt.Sprintf("你为采购对账单 %s 上传的发票 %s 经系统查验未通过：%s。请核对后重新开票上传；如果你确认这张发票没有问题、是查验结果有误，"+
			"可在这张对账单的发票记录里点「申请人工查验」（%d 天内），财务会到国家税务总局查验平台人工核对。", stmt.No, x.Number, note, RecheckWindowDays)
	}
	if _, err := notify.Send(ctx, tx, notify.Message{UserID: x.SupplierID, Kind: notify.KindPOInvoice, Title: "采购发票被退回", Body: body,
		Target: "/sell/po-statements/" + ids.Format(ids.POStatement, stmt.ID)}); err != nil {
		return err
	}
	oid := ids.Format(ids.POSupplierInvoice, x.ID)
	if actor == 0 {
		_, err := automation.Done(ctx, tx, automation.Action{Rule: rulePOInvoiceReject, ObjectType: "po_supplier_invoice", ObjectID: oid,
			RepeatKey: "po_statement:" + ids.Format(ids.POStatement, stmt.ID), UserID: x.SupplierID, AuditAction: "po_supplier_invoice.reject",
			After: map[string]any{"note": note},
			Basis: map[string]any{"verify_status": enum.POInvoiceVerify(x.VerifyStatus).Code(), "verify_note": note}}, now)
		return err
	}
	return audit.Write(ctx, tx, audit.Entry{Action: "po_supplier_invoice.reject", ObjectType: "po_supplier_invoice", ObjectID: oid,
		After: map[string]any{"note": note}})
}

// createStmtPayment 按已登记发票的对账单建应付结清批次（POST …/pay 与共用）。校验不过返回 httpx 错误且没有写任何东西，
// 调用方可以在同一事务里继续。actor = 0 表示系统。
func createStmtPayment(ctx context.Context, tx pgx.Tx, p *PO, x *Statement, actor int64, now time.Time) (int64, error) {
	if x.Status != enum.POStmtInvoiced {
		return 0, httpx.Conflict("只有已登记发票的对账单可以付款")
	}
	if x.PaymentID != nil {
		var st int16
		if err := tx.QueryRow(ctx, `SELECT status FROM po_payments WHERE id = $1`, *x.PaymentID).Scan(&st); err != nil {
			return 0, err
		}
		if st != enum.POPayCanceled {
			return 0, httpx.Conflict("这张对账单已有付款批次")
		}
	}
	if x.NetPayable <= 0 {
		return 0, httpx.Conflict("对账单应付净额为 0，不用付款")
	}
	var open int64
	if err := tx.QueryRow(ctx, `SELECT COALESCE(sum(amount), 0) FROM po_payments WHERE po_id = $1 AND kind = $2 AND status IN ($3, $4, $5)`,
		p.ID, enum.POPayPayableSettle, enum.POPayDue, enum.POPayPendingReview, enum.POPayFailed).Scan(&open); err != nil {
		return 0, err
	}
	if open+x.NetPayable > p.PayableBalance {
		return 0, httpx.Conflict(fmt.Sprintf("应付净额超过采购单当前应付余额 ¥%s（含已建未付的批次）", money.FormatYuan(money.Micros(p.PayableBalance-open), 2)))
	}
	pid, err := insertPaymentID(ctx, tx, p.ID, enum.POPayPayableSettle, x.NetPayable, enum.POPayDue, &now, "采购对账单 "+x.No+" 付款", 0)
	if err != nil {
		return 0, err
	}
	if _, err := tx.Exec(ctx, `UPDATE po_payments SET statement_id = $2 WHERE id = $1`, pid, x.ID); err != nil {
		return 0, err
	}
	if _, err := tx.Exec(ctx, `UPDATE po_statements SET payment_id = $2 WHERE id = $1`, x.ID, pid); err != nil {
		return 0, err
	}
	actorType, label := enum.ActorStaff, " 应付结清 ¥"
	if actor == 0 {
		actorType, label = enum.ActorSystem, " 系统自动生成应付结清批次 ¥"
	}
	return pid, event(ctx, tx, p.ID, 0, 0, "statement_payment_created", actorType, actor, x.No+label+money.FormatYuan(money.Micros(x.NetPayable), 2))
}

// autoPayment：发票登记（或确认）的同一事务里建应付结清批次。开关关、校验不过（超应付余额等）时不建、转人工，
// 后者记一条采购单事件说明原因。返回批次对外 ID。
func (s *Service) autoPayment(ctx context.Context, tx pgx.Tx, p *PO, stmtID int64, now time.Time) (*string, error) {
	x, err := GetStatement(ctx, tx, stmtID, false)
	if err != nil {
		return nil, err
	}
	pid, err := createStmtPayment(ctx, tx, p, x, 0, now)
	var he *httpx.Error
	if errors.As(err, &he) {
		return nil, event(ctx, tx, p.ID, 0, 0, "statement_payment_manual", enum.ActorSystem, 0, x.No+" 没有自动生成付款批次："+he.Message+"，请财务核对后手动生成")
	}
	if err != nil {
		return nil, err
	}
	oid := ids.Format(ids.POPayment, pid)
	if _, err := automation.Done(ctx, tx, automation.Action{Rule: rulePOPayment, ObjectType: "po_statement", ObjectID: ids.Format(ids.POStatement, x.ID),
		UserID: x.SupplierID, AuditAction: "po_statement.pay",
		After: map[string]any{"payment_id": oid, "net_payable_micros": x.NetPayable},
		Basis: map[string]any{"net_payable_micros": x.NetPayable, "po_payable_balance_micros": p.PayableBalance}}, now); err != nil {
		return nil, err
	}
	return &oid, nil
}

// autoDecideUpload：查验回写之后（事务外调用），按查验结论自动确认或自动驳回；其余留给财务。
func (s *Service) autoDecideUpload(ctx context.Context, invID int64) error {
	now := s.now()
	return db.InTx(ctx, s.d.DB, func(tx pgx.Tx) error {
		x0, err := getInvoice(ctx, tx, invID, false)
		if err != nil {
			return err
		}
		if x0.Status != enum.POInvPending || x0.RecheckAt != nil {
			return nil // 已处理，或供应商申请了人工查验（必须由人看）
		}
		p, err := GetPO(ctx, tx, x0.POID, true)
		if err != nil {
			return err
		}
		stmt, err := GetStatement(ctx, tx, x0.StatementID, true)
		if err != nil {
			return err
		}
		x, err := getInvoice(ctx, tx, invID, true)
		if err != nil {
			return err
		}
		if x.Status != enum.POInvPending || x.RecheckAt != nil {
			return nil
		}
		switch x.VerifyStatus {
		case enum.POInvVerifyMatched:
			if stmt.Status != enum.POStmtConfirmed || stmt.NetPayable != x.Total {
				return nil // 对账单已变（作废重出、手工登记）或金额对不上：留给财务
			}
			if _, _, taken, err := invoiceTaken(ctx, tx, x.Code, x.Number, stmt.ID, x.ID); err != nil || taken {
				return err
			}
			if taxWarning(ctx, tx, x) != "" {
				return nil // 税额与供应商档案税率对不上（查验只管真伪与票面一致）：留给财务核对税率（审查修正）
			}
			_, err := s.acceptUpload(ctx, tx, p, stmt, x, 0, "", false, "", now)
			return err
		case enum.POInvVerifyMismatch, enum.POInvVerifyInvalid:
			key := "po_statement:" + ids.Format(ids.POStatement, stmt.ID)
			info, err := automation.Repeated(ctx, tx, s.settings(), rulePOInvoiceReject, key, now)
			if err != nil {
				return err
			}
			oid := ids.Format(ids.POSupplierInvoice, x.ID)
			if info.Over() {
				return automation.Escalate(ctx, tx, automation.Action{Rule: rulePOInvoiceReject, ObjectType: "po_supplier_invoice", ObjectID: oid,
					RepeatKey: key, UserID: x.SupplierID}, info, now)
			}
			note := "系统查验未通过"
			if x.VerifyNote != nil && strings.TrimSpace(*x.VerifyNote) != "" {
				note = "系统查验：" + strings.TrimSpace(*x.VerifyNote)
			}
			return s.rejectUpload(ctx, tx, p, stmt, x, 0, note, now)
		}
		return nil // 待查验、查验失败、需人工核对：财务人工
	})
}

type recheckReq struct {
	Reason string `json:"reason"`
}

// POST /api/console/sell/po-supplier-invoices/{id}/recheck（被系统按查验结论自动驳回后，供应商认为查验有误，申请人工查验）
// 这张上传回到「待财务核对」并标「申请人工查验」，进财务待办；同一张对账单同时只能有一张待核对的上传。
func (s *Service) handleSellerInvoiceRecheck(w http.ResponseWriter, r *http.Request) error {
	uid, err := userOf(r)
	if err != nil {
		return err
	}
	id, err := httpx.PathID(r, "id", ids.POSupplierInvoice)
	if err != nil {
		return err
	}
	var req recheckReq
	if err := httpx.ReadJSON(w, r, &req, 8<<10); err != nil {
		return err
	}
	req.Reason = strings.TrimSpace(req.Reason)
	if n := runeLen(req.Reason); n < 5 || n > 500 {
		return httpx.BadRequest("请写明为什么认为查验结果有误（5～500 字），财务人工查验时会看")
	}
	ctx := r.Context()
	now := s.now()
	err = db.InTx(ctx, s.d.DB, func(tx pgx.Tx) error {
		x0, err := getInvoice(ctx, tx, id, false)
		if err != nil {
			return err
		}
		if x0.SupplierID != uid {
			return httpx.NotFound("发票记录不存在")
		}
		p, err := GetPO(ctx, tx, x0.POID, true)
		if err != nil {
			return err
		}
		stmt, err := GetStatement(ctx, tx, x0.StatementID, true)
		if err != nil {
			return err
		}
		x, err := getInvoice(ctx, tx, id, true)
		if err != nil {
			return err
		}
		if !canRecheck(x, now) {
			return httpx.Conflict(fmt.Sprintf("只有被系统按查验结论自动退回、%d 天内、还没申请过的发票可以申请人工查验", RecheckWindowDays))
		}
		if stmt.Status != enum.POStmtConfirmed {
			return httpx.Conflict("这张对账单已不在待开票（可能已登记了别的发票或已作废），不能再用这张发票")
		}
		var pending int64
		if err := tx.QueryRow(ctx, `SELECT count(*) FROM po_supplier_invoices WHERE statement_id = $1 AND status = $2`, stmt.ID, enum.POInvPending).Scan(&pending); err != nil {
			return err
		}
		if pending > 0 {
			return httpx.Conflict("这张对账单已有一张待财务核对的发票，请先撤回那张再申请")
		}
		if other, _, taken, err := invoiceTaken(ctx, tx, x.Code, x.Number, stmt.ID, x.ID); err != nil {
			return err
		} else if taken {
			return httpx.Conflict("这张发票号码已用在" + other + " 上，不能再用")
		}
		if _, err := tx.Exec(ctx, `UPDATE po_supplier_invoices SET status = $2, recheck_requested_at = $3, recheck_reason = $4, auto_rule = NULL,
			reviewed_by = NULL, reviewed_at = NULL, updated_at = now() WHERE id = $1`, x.ID, enum.POInvPending, now, req.Reason); err != nil {
			return err
		}
		if err := event(ctx, tx, p.ID, 0, 0, "statement_invoice_recheck", enum.ActorUser, uid, stmt.No+" 供应商对系统查验结论申请人工查验：发票 "+x.Number); err != nil {
			return err
		}
		return audit.Write(ctx, tx, audit.Entry{Action: "po_supplier_invoice.recheck", ObjectType: "po_supplier_invoice", ObjectID: ids.Format(ids.POSupplierInvoice, x.ID),
			Before: map[string]any{"status": "rejected", "auto_rule": rulePOInvoiceReject.Name, "review_note": x.ReviewNote},
			After:  map[string]any{"status": "pending", "recheck_reason": req.Reason}})
	})
	if err != nil {
		return mapErr(err)
	}
	x, err := getInvoice(ctx, s.d.DB, id, false)
	if err != nil {
		return err
	}
	httpx.OK(w, invoiceDTO(ctx, s.d.DB, x, false))
	return nil
}
