package procurement

import (
	"context"
	"fmt"
	"math"
	"net/http"
	"regexp"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	"speedtoken/server/internal/automation"
	"speedtoken/server/internal/file"
	"speedtoken/server/internal/notify"
	"speedtoken/server/internal/platform/audit"
	"speedtoken/server/internal/platform/db"
	"speedtoken/server/internal/platform/enum"
	"speedtoken/server/internal/platform/httpx"
	"speedtoken/server/internal/platform/ids"
	"speedtoken/server/internal/platform/money"
	"speedtoken/server/internal/settlement"
)

// 供应商自助上传发票（照词元所「供应商寄对账单和增值税专用发票」改成线上上传）：
//
//	供应商在卖家中心对「已确认、应付净额 > 0」的采购对账单上传专票：附件、发票代码（数电票留空）、号码、金额（不含税）、税额、开票日期；
//	价税合计 = 金额 + 税额必须等于对账单应付净额（到分），不等拒绝提交。提交后「待财务核对」、查验状态「待查验」。
//	财务确认 = 视同 POST /api/admin/po-statements/{id}/invoice 的专票登记；驳回写理由，供应商可重新上传。
//	发票查验接口另一模块做：这里只留调用点 InvoiceVerifier（没接入时不发任何请求、保持待查验），查验结果用 RecordInvoiceVerify 回写。

// InvoiceQuery 是一次发票查验的输入。
type InvoiceQuery struct {
	InvoiceID int64
	Code      string
	Number    string
	Date      time.Time
	Amount    int64 // 金额（不含税），微元
	Tax       int64
	Total     int64
}

// InvoiceVerifyResult 是查验结果（Status 取 enum.POInvVerify*）。
type InvoiceVerifyResult struct {
	Status int16
	Note   string
}

// InvoiceVerifier 是发票查验适配器（生产接税务查验服务，另一模块实现；开发环境不接）。
type InvoiceVerifier interface {
	Verify(ctx context.Context, q InvoiceQuery) (InvoiceVerifyResult, error)
}

// invoiceVerifier 为 nil 时不查验（状态保持「待查验」，财务确认前须人工查验）。
var invoiceVerifier InvoiceVerifier

// SetInvoiceVerifier 装配发票查验适配器（启动时调用一次；nil 表示不接）。
func SetInvoiceVerifier(v InvoiceVerifier) { invoiceVerifier = v }

// RecordInvoiceVerify 回写查验结果（只改待财务核对的上传；已确认、已驳回的不动）。
func RecordInvoiceVerify(ctx context.Context, q db.Querier, id int64, res InvoiceVerifyResult, now time.Time) error {
	if !enum.POInvoiceVerify(res.Status).Valid() {
		return fmt.Errorf("procurement: 查验状态 %d 不对", res.Status)
	}
	_, err := q.Exec(ctx, `UPDATE po_supplier_invoices SET verify_status = $2, verify_note = NULLIF($3, ''), verified_at = $4, updated_at = now()
		WHERE id = $1 AND status = $5`, id, res.Status, res.Note, now, enum.POInvPending)
	return err
}

// verifyInvoice 是查验调用点：提交成功后调用（事务外）。装配了 SetInvoiceVerifier（测试替身）时用它；
// 否则走的查验渠道（checkUpload，写查验记录）；两者都没装配时什么都不做（保持待查验）。
func (s *Service) verifyInvoice(ctx context.Context, x *SupplierInvoice) {
	v := invoiceVerifier
	if v == nil {
		if err := s.checkUpload(ctx, x, nil); err != nil {
			s.log().Warn("procurement.invoice_check", "invoice", x.ID, "err", err)
			return
		}
		if invoiceChecker != nil {
			if err := s.autoDecideUpload(ctx, x.ID); err != nil { // 查验一致自动确认、不符自动驳回（失败的留给财务）
				s.log().Warn("procurement.invoice_auto_decide", "invoice", x.ID, "err", err)
			}
		}
		return
	}
	res, err := v.Verify(ctx, InvoiceQuery{InvoiceID: x.ID, Code: x.Code, Number: x.Number, Date: x.Date, Amount: x.Amount, Tax: x.Tax, Total: x.Total})
	if err != nil {
		res = InvoiceVerifyResult{Status: enum.POInvVerifyFailed, Note: "查验接口出错：" + err.Error()}
	}
	if err := RecordInvoiceVerify(ctx, s.d.DB, x.ID, res, s.now()); err != nil {
		s.log().Warn("procurement.invoice_verify", "invoice", x.ID, "err", err)
	}
}

// SupplierInvoice 是 po_supplier_invoices 的一行。
type SupplierInvoice struct {
	ID            int64
	StatementID   int64
	POID          int64
	SupplierID    int64
	Code          string
	Number        string
	Amount        int64
	Tax           int64
	Total         int64
	Date          time.Time
	FileKey       string
	FileName      string
	Status        int16
	VerifyStatus  int16
	VerifyNote    *string
	VerifiedAt    *time.Time
	ManualChecked bool
	CheckCode     *string
	ManualReason  *string
	LastCheckID   *int64
	ReviewedBy    *int64
	ReviewedAt    *time.Time
	ReviewNote    *string
	CreatedAt     time.Time
	AutoRule      *string    // 系统自动确认 / 驳回用的规则（为空 = 人工核对）
	RecheckAt     *time.Time // 被系统驳回后供应商申请人工查验的时间
	RecheckReason *string
}

const invCols = `id, statement_id, po_id, supplier_id, invoice_code, invoice_number, amount, tax, total, invoice_date, file_key, file_name, status,
	verify_status, verify_note, verified_at, manual_checked, check_code, manual_reason, last_check_id, reviewed_by, reviewed_at, review_note, created_at,
	auto_rule, recheck_requested_at, recheck_reason`

func scanInvoice(row scanner) (*SupplierInvoice, error) {
	var x SupplierInvoice
	err := row.Scan(&x.ID, &x.StatementID, &x.POID, &x.SupplierID, &x.Code, &x.Number, &x.Amount, &x.Tax, &x.Total, &x.Date, &x.FileKey, &x.FileName,
		&x.Status, &x.VerifyStatus, &x.VerifyNote, &x.VerifiedAt, &x.ManualChecked, &x.CheckCode, &x.ManualReason, &x.LastCheckID,
		&x.ReviewedBy, &x.ReviewedAt, &x.ReviewNote, &x.CreatedAt, &x.AutoRule, &x.RecheckAt, &x.RecheckReason)
	return &x, err
}

func getInvoice(ctx context.Context, q db.Querier, id int64, forUpdate bool) (*SupplierInvoice, error) {
	sql := `SELECT ` + invCols + ` FROM po_supplier_invoices WHERE id = $1`
	if forUpdate {
		sql += ` FOR UPDATE`
	}
	x, err := scanInvoice(q.QueryRow(ctx, sql, id))
	if db.IsNoRows(err) {
		return nil, httpx.NotFound("发票记录不存在")
	}
	return x, err
}

// SupplierInvoiceDTO 是供应商上传的一张发票。
type SupplierInvoiceDTO struct {
	ID              string               `json:"id"`
	StatementID     string               `json:"statement_id"`
	StatementNo     string               `json:"statement_no"`
	PurchaseOrderID string               `json:"purchase_order_id"`
	PONo            string               `json:"po_no"`
	Supplier        *SupplierBrief       `json:"supplier,omitempty"`
	InvoiceCode     string               `json:"invoice_code"`
	InvoiceNumber   string               `json:"invoice_number"`
	Amount          int64                `json:"amount_micros"`
	Tax             int64                `json:"tax_micros"`
	Total           int64                `json:"total_micros"`
	TaxRatePPM      int64                `json:"tax_rate_ppm"` // 税额 ÷ 金额，取到 0.1%
	InvoiceDate     string               `json:"invoice_date"`
	FileName        string               `json:"file_name"`
	FileURL         string               `json:"file_url"`
	FileKey         string               `json:"file_key,omitempty"` // 管理端
	Status          enum.POInvoiceStatus `json:"status"`
	VerifyStatus    enum.POInvoiceVerify `json:"verify_status"`
	VerifyNote      *string              `json:"verify_note"`
	ManualChecked   bool                 `json:"manual_checked"`
	ManualReason    *string              `json:"manual_reason,omitempty"` // 人工查验的原因（只给管理端）
	HasCheckCode    bool                 `json:"has_check_code"`          // 填了校验码（不回显）
	LastCheck       *InvoiceCheckDTO     `json:"last_check,omitempty"`    // 最近一次查验（管理端）
	ReviewedBy      *string              `json:"reviewed_by,omitempty"`
	ReviewedAt      *time.Time           `json:"reviewed_at"`
	ReviewNote      *string              `json:"review_note"`
	NetPayable      int64                `json:"statement_net_payable_micros"`
	TaxWarning      string               `json:"tax_warning,omitempty"` // 管理端：与档案税率算出的税额差超过 1 元
	CreatedAt       time.Time            `json:"created_at"`
	AutoRule        *string              `json:"auto_rule"` // 系统自动确认 / 驳回用的规则；为空 = 人工核对
	AutoLabel       string               `json:"auto_rule_label,omitempty"`
	RecheckAt       *time.Time           `json:"recheck_requested_at"` // 供应商申请人工查验的时间
	RecheckReason   *string              `json:"recheck_reason"`
	CanRecheck      bool                 `json:"can_recheck"` // 供应商端：被系统自动驳回、可以申请人工查验
}

// invTaxRate 是税额 ÷ 金额，取到 0.1%（1000 ppm）。
func invTaxRate(amount, tax int64) int64 {
	if amount <= 0 {
		return 0
	}
	return int64(math.Round(float64(tax)/float64(amount)*1000)) * 1000
}

func invoiceDTO(ctx context.Context, q db.Querier, x *SupplierInvoice, admin bool) SupplierInvoiceDTO {
	o := SupplierInvoiceDTO{ID: ids.Format(ids.POSupplierInvoice, x.ID), StatementID: ids.Format(ids.POStatement, x.StatementID),
		PurchaseOrderID: ids.Format(ids.PurchaseOrder, x.POID), InvoiceCode: x.Code, InvoiceNumber: x.Number, Amount: x.Amount, Tax: x.Tax, Total: x.Total,
		TaxRatePPM: invTaxRate(x.Amount, x.Tax), InvoiceDate: x.Date.Format(time.DateOnly), FileName: x.FileName, Status: enum.POInvoiceStatus(x.Status),
		VerifyStatus: enum.POInvoiceVerify(x.VerifyStatus), VerifyNote: x.VerifyNote, ManualChecked: x.ManualChecked, ReviewedAt: x.ReviewedAt,
		ReviewNote: x.ReviewNote, CreatedAt: x.CreatedAt, HasCheckCode: x.CheckCode != nil && *x.CheckCode != "",
		AutoRule: x.AutoRule, RecheckAt: x.RecheckAt, RecheckReason: x.RecheckReason}
	if x.AutoRule != nil {
		o.AutoLabel = automation.Label(*x.AutoRule)
	}
	o.CanRecheck = canRecheck(x, time.Now())
	_ = q.QueryRow(ctx, `SELECT s.statement_no, s.net_payable, p.po_no FROM po_statements s JOIN purchase_orders p ON p.id = s.po_id WHERE s.id = $1`,
		x.StatementID).Scan(&o.StatementNo, &o.NetPayable, &o.PONo)
	if f, err := file.ByKey(ctx, q, x.FileKey); err == nil {
		if admin {
			o.FileURL = file.AdminURL(f.ID)
		} else {
			o.FileURL = file.ConsoleURL(f.ID)
		}
	}
	if admin {
		o.ManualReason = x.ManualReason // 财务内部写的人工查验原因只给管理端（同 stmtDTO 的 invoice_manual_reason）
	}
	if admin && x.LastCheckID != nil {
		if cs, err := listChecks(ctx, q, `id = $1`, *x.LastCheckID); err == nil && len(cs) == 1 {
			o.LastCheck = &cs[0]
		}
	}
	if admin {
		sb := supplierBrief(ctx, q, x.SupplierID)
		o.Supplier, o.FileKey, o.ReviewedBy = &sb, x.FileKey, staffRef(x.ReviewedBy)
		o.TaxWarning = taxWarning(ctx, q, x)
	}
	return o
}

// taxWarning：按供应商档案税率算的税额与发票税额相差超过 1 元时给提示（财务人工核对时显示；系统自动确认见到它就不确认）。
func taxWarning(ctx context.Context, q db.Querier, x *SupplierInvoice) string {
	// 票面税率不是 6%、3%、1%、免税的（含 9%、13%），转人工复核，系统不自动确认。
	// 同下面的档案税率核对一样容差 1 元：小额、多行逐行舍入的发票票面税率算出来会偏离零点几个百分点，属正常
	if r := invTaxRate(x.Amount, x.Tax); x.Amount > 0 && !nearStandardRate(x.Amount, x.Tax) {
		return fmt.Sprintf("票面税率约 %s，不在采购发票常规税率（6%%、3%%、1%%、免税）内：模型调用属于「信息技术服务」6%%，9%%、13%% 一般不适用，请人工核实", pctText(r))
	}
	var rate int64
	if err := q.QueryRow(ctx, `SELECT tax_rate_ppm FROM supplier_profiles WHERE user_id = $1`, x.SupplierID).Scan(&rate); err != nil {
		return ""
	}
	want := math.Round(float64(x.Amount) * float64(rate) / 1e6)
	if math.Abs(float64(x.Tax)-want) <= 1_000_000 {
		return ""
	}
	return fmt.Sprintf("按供应商档案税率 %s 算，税额应约为 ¥%s，发票税额 ¥%s，相差超过 1 元，请核对税率（多行发票逐行舍入会有几分钱差，属正常）",
		pctText(rate), money.FormatYuan(money.Micros(int64(want)), 2), money.FormatYuan(money.Micros(x.Tax), 2))
}

// nearStandardRate：发票税额与按某一档常规税率算的税额相差不超过 1 元。
func nearStandardRate(amount, tax int64) bool {
	for rate := range TaxRates {
		if math.Abs(float64(tax)-math.Round(float64(amount)*float64(rate)/1e6)) <= 1_000_000 {
			return true
		}
	}
	return false
}

func pctText(ppm int64) string {
	return strings.TrimRight(strings.TrimRight(fmt.Sprintf("%.1f", float64(ppm)/10_000), "0"), ".") + "%"
}

func listInvoices(ctx context.Context, q db.Querier, where string, args ...any) ([]*SupplierInvoice, error) {
	rows, err := q.Query(ctx, `SELECT `+invCols+` FROM po_supplier_invoices WHERE `+where+` ORDER BY created_at DESC, id DESC LIMIT 200`, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []*SupplierInvoice
	for rows.Next() {
		x, err := scanInvoice(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, x)
	}
	return out, rows.Err()
}

// StmtInvoiceBrief 是对账单上最近一次供应商上传的发票（列表、详情里显示「待核对」等）。
type StmtInvoiceBrief struct {
	ID           string               `json:"id"`
	Status       enum.POInvoiceStatus `json:"status"`
	VerifyStatus enum.POInvoiceVerify `json:"verify_status"`
	CreatedAt    time.Time            `json:"created_at"`
}

func stmtInvoiceBrief(ctx context.Context, q db.Querier, stmtID int64) *StmtInvoiceBrief {
	var b StmtInvoiceBrief
	var id int64
	var st, vs int16
	if err := q.QueryRow(ctx, `SELECT id, status, verify_status, created_at FROM po_supplier_invoices WHERE statement_id = $1
		ORDER BY created_at DESC, id DESC LIMIT 1`, stmtID).Scan(&id, &st, &vs, &b.CreatedAt); err != nil {
		return nil
	}
	b.ID, b.Status, b.VerifyStatus = ids.Format(ids.POSupplierInvoice, id), enum.POInvoiceStatus(st), enum.POInvoiceVerify(vs)
	return &b
}

var (
	reInvCode   = regexp.MustCompile(`^(\d{10}|\d{12})$`)
	reInvNo8    = regexp.MustCompile(`^\d{8}$`)
	reInvNoFull = regexp.MustCompile(`^\d{20}$`)
	reCheckCode = regexp.MustCompile(`^\d{6}$`)
)

type supplierInvoiceReq struct {
	Code    string `json:"invoice_code"`
	Number  string `json:"invoice_number"`
	Amount  int64  `json:"amount_micros"`
	Tax     int64  `json:"tax_micros"`
	Date    string `json:"invoice_date"` // YYYY-MM-DD
	FileKey string `json:"file_key"`
	// CheckCode 是校验码后 6 位（普票查验要，专票可不填）
	CheckCode string `json:"check_code"`
}

// beijingToday 返回北京时间今天（DATE 语义，UTC 零点表示）。
func beijingToday(now time.Time) time.Time {
	b := now.In(time.FixedZone("CST", 8*3600))
	return time.Date(b.Year(), b.Month(), b.Day(), 0, 0, 0, 0, time.UTC)
}

// checkInvoiceInput 校验供应商填写的发票（不查库）。
func checkInvoiceInput(req *supplierInvoiceReq, net int64, periodStart, now time.Time) (time.Time, error) {
	req.Code, req.Number, req.FileKey = strings.TrimSpace(req.Code), strings.TrimSpace(req.Number), strings.TrimSpace(req.FileKey)
	req.CheckCode = strings.TrimSpace(req.CheckCode)
	if req.CheckCode != "" && !reCheckCode.MatchString(req.CheckCode) {
		return time.Time{}, httpx.BadRequest("校验码填后 6 位数字（专票可不填）")
	}
	if req.Code != "" && !reInvCode.MatchString(req.Code) {
		return time.Time{}, httpx.BadRequest("发票代码是 10 位或 12 位数字（数电票没有代码，留空）")
	}
	if req.Code != "" && !reInvNo8.MatchString(req.Number) {
		return time.Time{}, httpx.BadRequest("有发票代码的专票，发票号码是 8 位数字")
	}
	if req.Code == "" && !reInvNoFull.MatchString(req.Number) {
		return time.Time{}, httpx.BadRequest("数电票（没有发票代码）的发票号码是 20 位数字")
	}
	if req.FileKey == "" || len(req.FileKey) > 256 {
		return time.Time{}, httpx.BadRequest("请上传发票附件（图片或 PDF）")
	}
	if req.Amount <= 0 || req.Tax < 0 || !money.IsFenMultiple(money.Micros(req.Amount)) || !money.IsFenMultiple(money.Micros(req.Tax)) {
		return time.Time{}, httpx.BadRequest("金额必须大于 0、税额不能为负，都精确到分")
	}
	if total := req.Amount + req.Tax; total != net {
		diff := total - net
		sign := "多"
		if diff < 0 {
			sign, diff = "少", -diff
		}
		return time.Time{}, httpx.BadRequest(fmt.Sprintf("发票价税合计 ¥%s（金额 ¥%s + 税额 ¥%s）与对账单应付净额 ¥%s 不符，%s ¥%s，请核对后再提交",
			money.FormatYuan(money.Micros(total), 2), money.FormatYuan(money.Micros(req.Amount), 2), money.FormatYuan(money.Micros(req.Tax), 2),
			money.FormatYuan(money.Micros(net), 2), sign, money.FormatYuan(money.Micros(diff), 2)))
	}
	d, err := time.Parse(time.DateOnly, req.Date)
	if err != nil {
		return time.Time{}, httpx.BadRequest("开票日期格式为 YYYY-MM-DD")
	}
	if d.After(beijingToday(now)) {
		return time.Time{}, httpx.BadRequest("开票日期不能晚于今天")
	}
	if d.Before(periodStart) {
		return time.Time{}, httpx.BadRequest("开票日期不能早于对账期开始（" + periodStart.Format(time.DateOnly) + "）")
	}
	return d, nil
}

// ---- 卖家中心 ----

// GET /api/console/sell/po-statements/{id}/invoices
func (s *Service) handleSellerInvoiceList(w http.ResponseWriter, r *http.Request) error {
	uid, err := userOf(r)
	if err != nil {
		return err
	}
	id, err := httpx.PathID(r, "id", ids.POStatement)
	if err != nil {
		return err
	}
	ctx := r.Context()
	x, err := GetStatement(ctx, s.d.DB, id, false)
	if err != nil {
		return err
	}
	if x.SupplierID != uid {
		return httpx.NotFound("采购对账单不存在")
	}
	list, err := listInvoices(ctx, s.d.DB, `statement_id = $1`, id)
	if err != nil {
		return err
	}
	out := make([]SupplierInvoiceDTO, 0, len(list))
	for _, v := range list {
		out = append(out, invoiceDTO(ctx, s.d.DB, v, false))
	}
	httpx.OK(w, map[string]any{"items": out})
	return nil
}

// POST /api/console/sell/po-statements/{id}/invoices（供应商上传专票）
func (s *Service) handleSellerInvoiceSubmit(w http.ResponseWriter, r *http.Request) error {
	uid, err := userOf(r)
	if err != nil {
		return err
	}
	id, err := httpx.PathID(r, "id", ids.POStatement)
	if err != nil {
		return err
	}
	var req supplierInvoiceReq
	if err := httpx.ReadJSON(w, r, &req, 8<<10); err != nil {
		return err
	}
	ctx := r.Context()
	now := s.now()
	var inv *SupplierInvoice
	err = db.InTx(ctx, s.d.DB, func(tx pgx.Tx) error {
		x0, err := GetStatement(ctx, tx, id, false)
		if err != nil {
			return err
		}
		if x0.SupplierID != uid {
			return httpx.NotFound("采购对账单不存在")
		}
		p, err := GetPO(ctx, tx, x0.POID, true)
		if err != nil {
			return err
		}
		x, err := GetStatement(ctx, tx, id, true)
		if err != nil {
			return err
		}
		if x.Status != enum.POStmtConfirmed || x.NetPayable <= 0 {
			return httpx.Conflict("只有已确认、应付净额大于 0、还没登记发票的对账单可以上传发票")
		}
		var pending int64
		if err := tx.QueryRow(ctx, `SELECT count(*) FROM po_supplier_invoices WHERE statement_id = $1 AND status = $2`, x.ID, enum.POInvPending).Scan(&pending); err != nil {
			return err
		}
		if pending > 0 {
			return httpx.Conflict("这张对账单已有一张待财务核对的发票，要换请先撤回")
		}
		d, err := checkInvoiceInput(&req, x.NetPayable, x.PeriodStart, now)
		if err != nil {
			return err
		}
		fs, err := file.RequireOwned(ctx, tx, uid, enum.FileInvoice, []string{req.FileKey})
		if err != nil {
			return err
		}
		other, otherSup, taken, err := invoiceTaken(ctx, tx, req.Code, req.Number, x.ID, 0)
		if err != nil {
			return err
		}
		if taken {
			if otherSup == uid {
				return httpx.Conflict("这张发票（代码 + 号码）已用在" + other + " 上，同一张发票不能用两次")
			}
			return httpx.Conflict("这个发票号码已在平台登记过，同一张发票不能用两次；如确属不同发票，请联系平台财务核实")
		}
		inv = &SupplierInvoice{ID: ids.New(), StatementID: x.ID, POID: p.ID, SupplierID: uid, Code: req.Code, Number: req.Number, Amount: req.Amount,
			Tax: req.Tax, Total: req.Amount + req.Tax, Date: d, FileKey: req.FileKey, FileName: fs[0].Name}
		if _, err := tx.Exec(ctx, `INSERT INTO po_supplier_invoices (id, statement_id, po_id, supplier_id, invoice_code, invoice_number, amount, tax, total,
			invoice_date, file_key, file_name, status, verify_status, check_code) VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,$12,$13,$14,NULLIF($15, ''))`,
			inv.ID, inv.StatementID, inv.POID, uid, inv.Code, inv.Number, inv.Amount, inv.Tax, inv.Total, d, inv.FileKey, inv.FileName,
			enum.POInvPending, enum.POInvVerifyPending, req.CheckCode); err != nil {
			if db.IsUniqueViolation(err, "") {
				return httpx.Conflict("这张发票已提交过，或这张对账单已有待核对的发票")
			}
			return err
		}
		if err := event(ctx, tx, p.ID, 0, 0, "statement_invoice_uploaded", enum.ActorUser, uid, x.No+" 供应商上传发票 "+req.Number); err != nil {
			return err
		}
		return audit.Write(ctx, tx, audit.Entry{Action: "po_supplier_invoice.submit", ObjectType: "po_supplier_invoice", ObjectID: ids.Format(ids.POSupplierInvoice, inv.ID),
			After: map[string]any{"statement_id": ids.Format(ids.POStatement, x.ID), "invoice_code": req.Code, "invoice_number": req.Number,
				"amount_micros": req.Amount, "tax_micros": req.Tax, "invoice_date": req.Date, "file_key": req.FileKey}})
	})
	if err != nil {
		return mapErr(err)
	}
	s.verifyInvoice(ctx, inv) // 查验调用点：没接查验渠道时不做任何事
	x, err := getInvoice(ctx, s.d.DB, inv.ID, false)
	if err != nil {
		return err
	}
	httpx.WriteJSON(w, http.StatusCreated, invoiceDTO(ctx, s.d.DB, x, false))
	return nil
}

// POST /api/console/sell/po-supplier-invoices/{id}/withdraw（撤回待核对的上传）
func (s *Service) handleSellerInvoiceWithdraw(w http.ResponseWriter, r *http.Request) error {
	uid, err := userOf(r)
	if err != nil {
		return err
	}
	id, err := httpx.PathID(r, "id", ids.POSupplierInvoice)
	if err != nil {
		return err
	}
	ctx := r.Context()
	err = db.InTx(ctx, s.d.DB, func(tx pgx.Tx) error {
		// 加锁顺序与财务核对、上传一致：采购单 → 对账单 → 发票（写 po_events 要对采购单加 KEY SHARE 锁，反过来会死锁）
		x0, err := getInvoice(ctx, tx, id, false)
		if err != nil {
			return err
		}
		if x0.SupplierID != uid {
			return httpx.NotFound("发票记录不存在")
		}
		if _, err := GetPO(ctx, tx, x0.POID, true); err != nil {
			return err
		}
		if _, err := GetStatement(ctx, tx, x0.StatementID, true); err != nil {
			return err
		}
		x, err := getInvoice(ctx, tx, id, true)
		if err != nil {
			return err
		}
		if x.SupplierID != uid {
			return httpx.NotFound("发票记录不存在")
		}
		if x.Status != enum.POInvPending {
			return httpx.Conflict("只有待财务核对的发票可以撤回")
		}
		if _, err := tx.Exec(ctx, `UPDATE po_supplier_invoices SET status = $2, updated_at = now() WHERE id = $1`, id, enum.POInvWithdrawn); err != nil {
			return err
		}
		if err := event(ctx, tx, x.POID, 0, 0, "statement_invoice_withdrawn", enum.ActorUser, uid, "供应商撤回发票 "+x.Number); err != nil {
			return err
		}
		return audit.Write(ctx, tx, audit.Entry{Action: "po_supplier_invoice.withdraw", ObjectType: "po_supplier_invoice", ObjectID: ids.Format(ids.POSupplierInvoice, id)})
	})
	if err != nil {
		return err
	}
	x, err := getInvoice(ctx, s.d.DB, id, false)
	if err != nil {
		return err
	}
	httpx.OK(w, invoiceDTO(ctx, s.d.DB, x, false))
	return nil
}

// ---- 管理端 ----

// GET /api/admin/po-supplier-invoices?status=&statement_id=&po_id=
func (s *Service) handleAdminInvoiceList(w http.ResponseWriter, r *http.Request) error {
	q := r.URL.Query()
	conds := []string{"true"}
	var args []any
	add := func(cond string, v any) {
		args = append(args, v)
		conds = append(conds, strings.ReplaceAll(cond, "?", fmt.Sprintf("$%d", len(args))))
	}
	if v := q.Get("status"); v != "" {
		st, err := enum.ParsePOInvoiceStatus(v)
		if err != nil {
			return httpx.BadRequest("status 取 pending、accepted、rejected、withdrawn")
		}
		add("status = ?", st)
	}
	if v := q.Get("statement_id"); v != "" {
		id, err := ids.Parse(ids.POStatement, v)
		if err != nil {
			return httpx.BadRequest("statement_id 格式不对")
		}
		add("statement_id = ?", id)
	}
	if v := q.Get("po_id"); v != "" {
		id, err := ids.Parse(ids.PurchaseOrder, v)
		if err != nil {
			return httpx.BadRequest("po_id 格式不对")
		}
		add("po_id = ?", id)
	}
	ctx := r.Context()
	list, err := listInvoices(ctx, s.d.DB, strings.Join(conds, " AND "), args...)
	if err != nil {
		return err
	}
	out := make([]SupplierInvoiceDTO, 0, len(list))
	for _, v := range list {
		out = append(out, invoiceDTO(ctx, s.d.DB, v, true))
	}
	httpx.OK(w, map[string]any{"items": out})
	return nil
}

type invoiceReviewReq struct {
	Approve       bool   `json:"approve"`
	Note          string `json:"note"`
	ManualChecked bool   `json:"manual_checked"` // 查验服务不可用或没接入时：已在国家税务总局全国增值税发票查验平台人工查验一致
	ManualReason  string `json:"manual_reason"`  // 人工查验的原因（5～200 字），勾选 manual_checked 时必填
}

// POST /api/admin/po-supplier-invoices/{id}/review（财务核对：确认 = 视同专票登记；驳回写理由）
func (s *Service) handleAdminInvoiceReview(w http.ResponseWriter, r *http.Request) error {
	st, err := staffOf(r)
	if err != nil {
		return err
	}
	id, err := httpx.PathID(r, "id", ids.POSupplierInvoice)
	if err != nil {
		return err
	}
	var req invoiceReviewReq
	if err := httpx.ReadJSON(w, r, &req, 8<<10); err != nil {
		return err
	}
	req.Note = strings.TrimSpace(req.Note)
	ctx := r.Context()
	now := s.now()
	var payCreated *string
	err = db.InTx(ctx, s.d.DB, func(tx pgx.Tx) error {
		payCreated = nil
		x0, err := getInvoice(ctx, tx, id, false)
		if err != nil {
			return err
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
		if x.Status != enum.POInvPending {
			return httpx.Conflict("这张发票不在待财务核对")
		}
		if !req.Approve {
			if n := runeLen(req.Note); n < 5 || n > 500 {
				return httpx.BadRequest("请写驳回理由（5～500 字，供应商可见）")
			}
			return s.rejectUpload(ctx, tx, p, stmt, x, st.ID, req.Note, now)
		}
		if runeLen(req.Note) > 500 {
			return httpx.BadRequest("意见最多 500 字")
		}
		if stmt.Status != enum.POStmtConfirmed {
			return httpx.Conflict("对账单已不在「已确认」（可能已手工登记发票或作废），请驳回这张上传")
		}
		if stmt.NetPayable != x.Total {
			return httpx.Conflict(fmt.Sprintf("发票价税合计 ¥%s 与对账单当前应付净额 ¥%s 不符，请驳回让供应商重开",
				money.FormatYuan(money.Micros(x.Total), 2), money.FormatYuan(money.Micros(stmt.NetPayable), 2)))
		}
		manual := false
		switch x.VerifyStatus {
		case enum.POInvVerifyMismatch, enum.POInvVerifyInvalid:
			note := ""
			if x.VerifyNote != nil {
				note = *x.VerifyNote
			}
			if x.RecheckAt == nil {
				return blockedVerifyErr(x.VerifyStatus, note+"。请驳回，让供应商重新开票上传", "确认")
			}
			// 供应商认为查验结果有误、申请了人工查验，财务到国税平台人工查验无误后可以确认（必须勾选并写原因）
			if err := manualReasonErr(req.ManualChecked, req.ManualReason); err != nil {
				return httpx.BadRequest("系统查验结论：" + note + "。供应商申请了人工查验，人工查验无误才能确认：" + err.Error())
			}
			manual = true
		case enum.POInvVerifyMatched:
		default: // 待查验、查验失败、需人工核对（缺开票方或购买方的比对依据）：只有查验一致能直接确认
			if err := manualReasonErr(req.ManualChecked, req.ManualReason); err != nil {
				if x.VerifyStatus == enum.POInvVerifyUnchecked && x.VerifyNote != nil {
					return httpx.BadRequest(*x.VerifyNote + "。" + err.Error())
				}
				return err
			}
			manual = true
		}
		if other, _, taken, err := invoiceTaken(ctx, tx, x.Code, x.Number, stmt.ID, x.ID); err != nil {
			return err
		} else if taken {
			return httpx.Conflict("这张发票号码已用在" + other + " 上（同一张发票不能用两次），请驳回")
		}
		manualReason := ""
		if manual {
			manualReason = strings.TrimSpace(req.ManualReason)
		}
		created, err := s.acceptUpload(ctx, tx, p, stmt, x, st.ID, req.Note, manual, manualReason, now)
		payCreated = created
		return err
	})
	if err != nil {
		return mapErr(err)
	}
	x, err := getInvoice(ctx, s.d.DB, id, false)
	if err != nil {
		return err
	}
	out := invoiceDTO(ctx, s.d.DB, x, true)
	httpx.OK(w, struct {
		SupplierInvoiceDTO
		PaymentID *string `json:"payment_id,omitempty"` // 确认时系统生成的应付结清批次（「去登记付款」直达）
	}{out, payCreated})
	return nil
}

// invoiceTaken 查同一张发票是否已用在别的对账单上（两条登记路径互查）：
//   - 对账单表：已开票/已付款的单子登记的号码（财务手工登记与确认过的供应商上传都写在这里）；
//   - 供应商上传：待核对或已确认的记录。
//
// code 为空表示不知道发票代码（财务手工登记只记号码），此时只按号码比；
// code 非空（供应商上传）时，供应商上传之间按代码 + 号码比，对手工登记过的号码仍按号码比（手工登记没记代码，保守拦下由财务核实）。
// 另查结算申请里卖家上传的发票（平台供应商就是卖家，同一张票不能在两条路径各报一次，审查修正）。
// 号码按大写比（与结算侧一致）。返回的 no 带来源：「对账单 POS…」或「结算申请 SR…」。
// 先按号码取事务级咨询锁（与结算侧共用 settlement.LockInvoiceNo），并发登记同一号码时串行化。exceptStmt/exceptInv 为本次涉及的对账单与上传，不算重复。
func invoiceTaken(ctx context.Context, tx pgx.Tx, code, number string, exceptStmt, exceptInv int64) (no string, supplier int64, found bool, err error) {
	if err = settlement.LockInvoiceNo(ctx, tx, number); err != nil {
		return
	}
	err = tx.QueryRow(ctx, `SELECT s.statement_no, s.supplier_id FROM po_statements s
		WHERE upper(s.invoice_no) = upper($1) AND s.status IN ($2, $3) AND s.id <> $4
		  AND ($5 = '' OR s.supplier_invoice_id IS NULL
		       OR EXISTS (SELECT 1 FROM po_supplier_invoices i WHERE i.id = s.supplier_invoice_id AND i.invoice_code = $5))
		LIMIT 1`, number, enum.POStmtInvoiced, enum.POStmtPaid, exceptStmt, code).Scan(&no, &supplier)
	if err == nil {
		return "对账单 " + no, supplier, true, nil
	}
	if !db.IsNoRows(err) {
		return
	}
	err = tx.QueryRow(ctx, `SELECT s.statement_no, s.supplier_id FROM po_supplier_invoices i JOIN po_statements s ON s.id = i.statement_id
		WHERE upper(i.invoice_number) = upper($1) AND ($2 = '' OR i.invoice_code = $2) AND i.status IN ($3, $4) AND i.id <> $5 AND i.statement_id <> $6
		LIMIT 1`, number, code, enum.POInvPending, enum.POInvAccepted, exceptInv, exceptStmt).Scan(&no, &supplier)
	if err == nil {
		return "对账单 " + no, supplier, true, nil
	}
	if !db.IsNoRows(err) {
		return
	}
	ref, seller, ok, err := settlement.SellerInvoiceTaken(ctx, tx, number, 0)
	if err != nil || !ok {
		return "", 0, false, err
	}
	return "结算申请 " + ref, seller, true, nil
}

// closePendingUploads 在对账单作废时把挂在上面的待核对上传自动退回（审查修正）：
// 状态改为已驳回、理由写明作废原因，释放发票号，并站内信告诉供应商去新单重新上传。
func closePendingUploads(ctx context.Context, tx pgx.Tx, x *Statement, reason string, now time.Time) error {
	list, err := listInvoices(ctx, tx, "statement_id = $1 AND status = $2", x.ID, enum.POInvPending)
	if err != nil {
		return err
	}
	for _, v := range list {
		note := "对账单 " + x.No + " 已作废重出（" + reason + "），这张上传自动退回"
		if _, err := tx.Exec(ctx, `UPDATE po_supplier_invoices SET status = $2, reviewed_at = $3, review_note = $4, updated_at = now() WHERE id = $1`,
			v.ID, enum.POInvRejected, now, note); err != nil {
			return err
		}
		if err := event(ctx, tx, x.POID, 0, 0, "statement_invoice_rejected", enum.ActorSystem, 0, x.No+" 作废，自动退回供应商发票 "+v.Number); err != nil {
			return err
		}
		if _, err := notify.Send(ctx, tx, notify.Message{UserID: v.SupplierID, Kind: notify.KindPOInvoice, Title: "采购发票已自动退回",
			Body: fmt.Sprintf("采购对账单 %s 已作废并重出新单，你上传的发票 %s 已自动退回、发票号已释放。请到新对账单核对金额后重新上传（金额没变可以用同一张发票）。",
				x.No, v.Number),
			Target: "/sell/po-statements"}); err != nil {
			return err
		}
		if err := audit.Write(ctx, tx, audit.Entry{Action: "po_supplier_invoice.auto_reject", ObjectType: "po_supplier_invoice",
			ObjectID: ids.Format(ids.POSupplierInvoice, v.ID), After: map[string]any{"note": note}}); err != nil {
			return err
		}
	}
	return nil
}
