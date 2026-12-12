package procurement

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	"speedtoken/server/internal/platform/audit"
	"speedtoken/server/internal/platform/db"
	"speedtoken/server/internal/platform/enum"
	"speedtoken/server/internal/platform/httpx"
	"speedtoken/server/internal/platform/ids"
	"speedtoken/server/internal/platform/invoicecheck"
	"speedtoken/server/internal/platform/settings"
)

// 采购发票查验。
//
// 查验渠道是 platform/invoicecheck.Verifier（开发环境 Fake，生产按 ST_INVOICE_VERIFY_PROVIDER；未接入时一律「服务不可用」）。
// 两处调用：供应商上传专票提交后（verifyInvoice → checkUpload）、财务手工登记专票前（handleStatementInvoice）；
// 财务可对待查验 / 查验失败的上传「重新查验」。每次查验写一行 invoice_checks。
//
// 结论 → 查验状态：一致 → matched；不一致 → mismatched；作废 / 红冲 / 查无此票 → invalid；服务不可用 → failed；
// 真票、金额一致但没有开票方或购买方的比对依据 → unchecked。
// mismatched、invalid 拦截确认 / 登记；只有 matched 可直接确认，其余（failed、unchecked、没装配渠道时的 pending）须财务勾选「已人工查验」并写原因。

// invoiceChecker 是装配的查验渠道（Register 时从 Deps 取；nil 表示不查，状态保持待查验）。
var invoiceChecker invoicecheck.Verifier

// SetInvoiceChecker 装配发票查验渠道（启动时调用一次；nil 表示不接）。
func SetInvoiceChecker(v invoicecheck.Verifier) { invoiceChecker = v }

// 查验对象（invoice_checks.target）。
const (
	checkTargetUpload   int16 = 1 // 供应商上传（po_supplier_invoices）
	checkTargetRegister int16 = 2 // 财务手工登记（po_statements）
)

// verifyStatusOf 把查验结论换成 po_supplier_invoices.verify_status / po_statements.invoice_verify_status。
func verifyStatusOf(o invoicecheck.Outcome) int16 {
	switch {
	case o == invoicecheck.OutcomeMatched:
		return enum.POInvVerifyMatched
	case o == invoicecheck.OutcomeMismatched:
		return enum.POInvVerifyMismatch
	case o.Invalid():
		return enum.POInvVerifyInvalid
	case o == invoicecheck.OutcomeUnchecked:
		return enum.POInvVerifyUnchecked
	}
	return enum.POInvVerifyFailed
}

// invoiceExpect 组装期望的票面：价税合计 = 对账单应付净额；开票方 = 供应商档案；购买方 = 系统设置的平台开票信息。
func invoiceExpect(ctx context.Context, q db.Querier, st *settings.Store, supplierID, net int64) invoicecheck.Expect {
	e := invoicecheck.Expect{Total: net}
	var tail *string
	if err := q.QueryRow(ctx, `SELECT company_name, uscc_tail FROM supplier_profiles WHERE user_id = $1`, supplierID).Scan(&e.SellerName, &tail); err == nil && tail != nil {
		e.SellerTaxID = *tail
	}
	if st != nil {
		_ = st.Get(ctx, "invoice_buyer_name", &e.BuyerName)
		_ = st.Get(ctx, "invoice_buyer_tax_id", &e.BuyerTaxID)
	}
	e.SellerName, e.BuyerName, e.BuyerTaxID = strings.TrimSpace(e.SellerName), strings.TrimSpace(e.BuyerName), strings.TrimSpace(e.BuyerTaxID)
	// 采购发票的购买方是运营主体示例公司；两项都没单独填、运营主体的统一社会信用代码已填时取运营主体
	if op := st.Operator(ctx); e.BuyerName == "" && e.BuyerTaxID == "" && op.USCC != "" {
		e.BuyerName, e.BuyerTaxID = op.Name, op.USCC
	}
	return e
}

// checkQueryJSON 是写进 invoice_checks.query 的输入（校验码只留后 2 位）。
func checkQueryJSON(q invoicecheck.Query) map[string]any {
	cc := ""
	if n := len(q.CheckCode); n > 0 {
		cc = strings.Repeat("*", max(0, n-2)) + q.CheckCode[max(0, n-2):]
	}
	return map[string]any{"invoice_code": q.Code, "invoice_number": q.Number, "invoice_date": q.Date.Format(time.DateOnly),
		"amount_micros": q.Amount, "tax_micros": q.Tax, "total_micros": q.Total, "check_code": cc}
}

// recordCheck 写一行查验记录，返回 ID。
func recordCheck(ctx context.Context, q db.Querier, target int16, targetID, stmtID int64, query invoicecheck.Query, v invoicecheck.Verdict,
	actor *int64, now time.Time) (int64, error) {
	reasons := append(append([]string{}, v.Reasons...), v.Notes...)
	qj, _ := json.Marshal(checkQueryJSON(query))
	rj, _ := json.Marshal(v.Result)
	rs, _ := json.Marshal(reasons)
	id := ids.New()
	_, err := q.Exec(ctx, `INSERT INTO invoice_checks (id, target, target_id, statement_id, provider, outcome, reasons, query, result, actor_id, created_at)
		VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11)`, id, target, targetID, stmtID, v.Result.Provider, int16(v.Outcome), rs, qj, rj, actor, now)
	return id, err
}

// checkUpload 查验一张供应商上传的发票并回写（事务外调用查验接口；只改仍在待财务核对的上传）。
func (s *Service) checkUpload(ctx context.Context, x *SupplierInvoice, actor *int64) error {
	v := invoiceChecker
	if v == nil {
		return nil
	}
	x0, err := GetStatement(ctx, s.d.DB, x.StatementID, false)
	if err != nil {
		return err
	}
	var cc string
	_ = s.d.DB.QueryRow(ctx, `SELECT COALESCE(check_code, '') FROM po_supplier_invoices WHERE id = $1`, x.ID).Scan(&cc)
	q := invoicecheck.Query{Code: x.Code, Number: x.Number, Date: x.Date, Amount: x.Amount, Tax: x.Tax, Total: x.Total, CheckCode: cc}
	verdict := invoicecheck.Check(ctx, v, q, invoiceExpect(ctx, s.d.DB, s.settings(), x.SupplierID, x0.NetPayable))
	now := s.now()
	return db.InTx(ctx, s.d.DB, func(tx pgx.Tx) error {
		cid, err := recordCheck(ctx, tx, checkTargetUpload, x.ID, x.StatementID, q, verdict, actor, now)
		if err != nil {
			return err
		}
		_, err = tx.Exec(ctx, `UPDATE po_supplier_invoices SET verify_status = $2, verify_note = NULLIF($3, ''), verified_at = $4, last_check_id = $5,
			updated_at = now() WHERE id = $1 AND status = $6`, x.ID, verifyStatusOf(verdict.Outcome), verdict.Summary(), now, cid, enum.POInvPending)
		return err
	})
}

func (s *Service) settings() *settings.Store {
	if s.d == nil {
		return nil
	}
	return s.d.Settings
}

// InvoiceCheckDTO 是一次查验记录。
type InvoiceCheckDTO struct {
	ID        string          `json:"id"`
	Target    string          `json:"target"` // supplier_upload | admin_register
	TargetID  string          `json:"target_id"`
	Provider  string          `json:"provider"`
	Outcome   string          `json:"outcome"` // matched | mismatched | void | red | not_found | unavailable
	Text      string          `json:"outcome_text"`
	Reasons   []string        `json:"reasons"`
	Query     json.RawMessage `json:"query"`
	Result    json.RawMessage `json:"result"`
	Actor     *string         `json:"actor"`
	CreatedAt time.Time       `json:"created_at"`
}

var outcomeCode = map[invoicecheck.Outcome]string{invoicecheck.OutcomeMatched: "matched", invoicecheck.OutcomeMismatched: "mismatched",
	invoicecheck.OutcomeVoid: "void", invoicecheck.OutcomeRed: "red", invoicecheck.OutcomeNotFound: "not_found", invoicecheck.OutcomeUnavailable: "unavailable",
	invoicecheck.OutcomeUnchecked: "unchecked"}

func listChecks(ctx context.Context, q db.Querier, where string, args ...any) ([]InvoiceCheckDTO, error) {
	rows, err := q.Query(ctx, `SELECT id, target, target_id, provider, outcome, reasons, query, result, actor_id, created_at FROM invoice_checks
		WHERE `+where+` ORDER BY created_at DESC, id DESC LIMIT 50`, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []InvoiceCheckDTO{}
	for rows.Next() {
		var c InvoiceCheckDTO
		var id, tid int64
		var target, outcome int16
		var reasons []byte
		var actor *int64
		if err := rows.Scan(&id, &target, &tid, &c.Provider, &outcome, &reasons, &c.Query, &c.Result, &actor, &c.CreatedAt); err != nil {
			return nil, err
		}
		c.ID = ids.Format(ids.InvoiceCheck, id)
		if target == checkTargetUpload {
			c.Target, c.TargetID = "supplier_upload", ids.Format(ids.POSupplierInvoice, tid)
		} else {
			c.Target, c.TargetID = "admin_register", ids.Format(ids.POStatement, tid)
		}
		c.Outcome, c.Text = outcomeCode[invoicecheck.Outcome(outcome)], invoicecheck.Outcome(outcome).Text()
		_ = json.Unmarshal(reasons, &c.Reasons)
		c.Actor = staffRef(actor)
		out = append(out, c)
	}
	return out, rows.Err()
}

// GET /api/admin/po-statements/{id}/invoice-checks（这张对账单的全部查验记录，新的在前，最多 50 条）
func (s *Service) handleStatementChecks(w http.ResponseWriter, r *http.Request) error {
	id, err := httpx.PathID(r, "id", ids.POStatement)
	if err != nil {
		return err
	}
	list, err := listChecks(r.Context(), s.d.DB, `statement_id = $1`, id)
	if err != nil {
		return err
	}
	httpx.OK(w, map[string]any{"items": list})
	return nil
}

// POST /api/admin/po-supplier-invoices/{id}/reverify（财务对待查验、查验失败的上传重新查验；没接查验渠道时 409）
func (s *Service) handleAdminInvoiceReverify(w http.ResponseWriter, r *http.Request) error {
	st, err := staffOf(r)
	if err != nil {
		return err
	}
	id, err := httpx.PathID(r, "id", ids.POSupplierInvoice)
	if err != nil {
		return err
	}
	ctx := r.Context()
	x, err := getInvoice(ctx, s.d.DB, id, false)
	if err != nil {
		return err
	}
	if x.Status != enum.POInvPending {
		return httpx.Conflict("这张发票不在待财务核对，不能重新查验")
	}
	if x.VerifyStatus != enum.POInvVerifyPending && x.VerifyStatus != enum.POInvVerifyFailed && x.VerifyStatus != enum.POInvVerifyUnchecked {
		return httpx.Conflict("已有明确的查验结论（一致、不符或无效），不用重新查验")
	}
	if invoiceChecker == nil {
		return httpx.Conflict("没有接入发票查验渠道，请在国家税务总局全国增值税发票查验平台人工查验")
	}
	actor := st.ID
	if err := s.checkUpload(ctx, x, &actor); err != nil {
		return err
	}
	if err := s.autoDecideUpload(ctx, x.ID); err != nil { // 重新查验有了明确结论时同样自动确认或驳回
		return err
	}
	x, err = getInvoice(ctx, s.d.DB, id, false)
	if err != nil {
		return err
	}
	if err := audit.Write(ctx, s.d.DB, audit.Entry{Action: "po_supplier_invoice.reverify", ObjectType: "po_supplier_invoice",
		ObjectID: ids.Format(ids.POSupplierInvoice, x.ID), After: map[string]any{"verify_status": enum.POInvoiceVerify(x.VerifyStatus), "verify_note": x.VerifyNote}}); err != nil {
		return err
	}
	httpx.OK(w, invoiceDTO(ctx, s.d.DB, x, true))
	return nil
}

// manualReasonErr 校验人工查验的勾选与原因（查验服务不可用、或没接查验渠道时确认 / 登记用）。
func manualReasonErr(checked bool, reason string) error {
	if !checked {
		return httpx.BadRequest("发票还没有可用的自动查验结论：请先在国家税务总局全国增值税发票查验平台人工查验，一致后勾选「已人工查验」并写原因再确认")
	}
	if n := runeLen(strings.TrimSpace(reason)); n < 5 || n > 200 {
		return httpx.BadRequest("请写人工查验的原因（5～200 字，例如「查验服务超时，已在税务总局查验平台核对一致」）")
	}
	return nil
}

// blockedVerifyErr 是查验不符、发票无效时的拦截错误；act 是被拦的动作（确认 / 登记）。
func blockedVerifyErr(status int16, note, act string) error {
	n := strings.TrimSpace(note)
	switch status {
	case enum.POInvVerifyMismatch:
		return httpx.Conflict(fmt.Sprintf("发票查验结果与填写的不符，不能%s：%s", act, n))
	case enum.POInvVerifyInvalid:
		return httpx.Conflict(fmt.Sprintf("发票无效，不能%s：%s", act, n))
	}
	return nil
}
