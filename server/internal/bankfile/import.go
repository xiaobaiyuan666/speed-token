package bankfile

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	"speedtoken/server/internal/payment"
	"speedtoken/server/internal/platform/audit"
	"speedtoken/server/internal/platform/clock"
	"speedtoken/server/internal/platform/crypto"
	"speedtoken/server/internal/platform/db"
	"speedtoken/server/internal/platform/enum"
	"speedtoken/server/internal/platform/httpx"
	"speedtoken/server/internal/platform/ids"
	"speedtoken/server/internal/platform/money"
	"speedtoken/server/internal/procurement"
	"speedtoken/server/internal/risk/riskcore"
	"speedtoken/server/internal/settlement"
)

// 回单 / 代发结果导入与网银流水导入。
//
//	回单（付款）：每行按「单号（用途里的结算申请号 / 采购单号-批次）+ 金额 + 收款账号尾号」配对；三样都对上，再核收款户名与账号全号
//	（账号按哈希比对：导出过的用 worker 导出时算的哈希，没导出过的用收款账户的哈希），不一致的标「收款账号与记录不符」、不允许登记、
//	记风控告警（防导出的代发文件被改了收款账号再交给银行）。配上的预填流水号、日期（没有日期列的默认今天），财务核对后一次提交 =
//	逐笔走原有的登记（结算 MarkPaid、采购 RegisterFromBank）；代发结果里的失败行提交 = 登记付款失败，单子可重新导出。
//	流水（收款）：附言里的充值订单号 + 金额 + 付款户名（与企业实名一致）都对上的对公充值，导入即生成经办记录（单管理员模式下直接入账）；
//	关单后到账的，金额相同且是超期 / 买家取消关闭的系统直接补单，其余进「关单后到账」由财务补单经办或线下原路退回；
//	供应商的保证金、追偿、退还预付按附言采购单号 + 金额 + 户名配对，提交 = 登记到账。
//	导入后系统直接提交对公充值与平台采购（两个方向）配上的行（autoEntries），规则内置、没有开关；结算申请的回单仍由财务提交。
//	流水号在「已用于登记」的行上唯一（bank_import_rows_serial_uq），同一份文件（按 SHA-256）不能导入两次；文件「合计」行的笔数、金额与明细不符整份退回。

// 行状态（bank_import_rows.state）。
const (
	RowMatched   int16 = 1 // 配上，待提交
	RowUnmatched int16 = 2 // 配不上
	RowMismatch  int16 = 3 // 收款账号与记录不符
	RowDuplicate int16 = 4 // 重复
	RowDone      int16 = 5 // 已登记
	RowLate      int16 = 6 // 关单后到账，待处理
	RowLateDone  int16 = 7 // 关单后到账已处理
	RowSkipped   int16 = 8 // 不处理（支出、不是本平台的款）
	RowEntry     int16 = 9 // 已生成对公入账经办记录，等第二人复核
)

var rowCodes = map[int16]string{RowMatched: "matched", RowUnmatched: "unmatched", RowMismatch: "account_mismatch", RowDuplicate: "duplicate",
	RowDone: "done", RowLate: "late", RowLateDone: "late_handled", RowSkipped: "skipped", RowEntry: "entry_created"}

// RuleAccountMismatch 是回单里收款户名 / 账号与平台记录不符的风控告警规则码。
const RuleAccountMismatch = "bank_account_mismatch"

var (
	reSettle   = regexp.MustCompile(`SR\d{8}[0-9A-Z]{13}`)
	rePOBatch  = regexp.MustCompile(`(PO\d{8}[0-9A-Z]{13})-(\d{1,4})`)
	rePO       = regexp.MustCompile(`PO\d{8}[0-9A-Z]{13}`)
	reRecharge = regexp.MustCompile(`RC\d{8}[0-9A-Z]{13}`)
)

func normMemo(s string) string { return strings.ToUpper(strings.Join(strings.Fields(s), "")) }

func normName(s string) string {
	return strings.NewReplacer("（", "(", "）", ")").Replace(strings.Join(strings.Fields(s), ""))
}

// match 是一行的配对结果。
type match struct {
	state   int16
	reason  string
	refType string // settlement_request / po_payment / recharge_order
	refID   int64
	refNo   string
	alertTo int64 // 收款账号不符时告警的对象（卖家 / 供应商）
	hard    bool  // 账号全号或户名确实不符（不是「核对不了」）：这张单子在原页面也不能登记已付
	basis   map[string]any
}

func unmatched(why string) match { return match{state: RowUnmatched, reason: why} }

func yuan(v int64) string { return "¥" + money.FormatYuan(money.Micros(v), 2) }

// Import 导入一份文件：解析、核对合计、存档、逐行配对；流水里配上的对公充值按开关自动生成经办记录。
func (s *Service) Import(ctx context.Context, staffID int64, kind int16, name string, data []byte) (*ImportDTO, error) {
	f := LoadImportFormat(ctx, s.Settings, kind)
	p, err := Parse(data, f, kind)
	if err != nil {
		return nil, httpx.BadRequest(err.Error())
	}
	if len(p.Rows) > 5000 {
		return nil, httpx.BadRequest("一份文件最多 5000 行，请分开导入")
	}
	var total int64
	for _, r := range p.Rows {
		total += r.Amount
	}
	if p.DeclaredCount != nil && *p.DeclaredCount != len(p.Rows) {
		return nil, httpx.BadRequest(fmt.Sprintf("文件「合计」行写的是 %d 笔，明细只有 %d 笔，请核对文件是否完整", *p.DeclaredCount, len(p.Rows)))
	}
	if p.DeclaredTotal != nil && *p.DeclaredTotal != total {
		return nil, httpx.BadRequest(fmt.Sprintf("文件「合计」行写的是 %s，明细加起来是 %s，请核对文件是否完整", yuan(*p.DeclaredTotal), yuan(total)))
	}
	sum := sha256Hex(data)
	var dupNo string
	if err := s.DB.QueryRow(ctx, `SELECT import_no FROM bank_imports WHERE kind = $1 AND file_sha256 = $2 AND status <> 3`, kind, sum).Scan(&dupNo); err == nil {
		return nil, httpx.Conflict("这份文件已经导入过（导入单号 " + dupNo + "），不用再导")
	} else if !db.IsNoRows(err) {
		return nil, err
	}
	if s.Storage == nil {
		return nil, httpx.E(httpx.CodeUnavailable, "文件存储未配置")
	}
	id, no, now := ids.New(), ids.NewNo("BI"), s.now()
	key := fmt.Sprintf("bank_file/%s/%s/%s.csv", kindCodes[kind], now.Format("2006/01"), ids.Format(ids.BankImport, id))
	if _, err := s.Storage.Put(ctx, key, bytes.NewReader(data), int64(len(data))+1); err != nil {
		return nil, httpx.Wrap(httpx.CodeUnavailable, "文件存储暂不可用", err)
	}
	err = db.InTx(ctx, s.DB, func(tx pgx.Tx) error {
		_, err := tx.Exec(ctx, `INSERT INTO bank_imports (id, import_no, kind, file_name, object_key, file_sha256, format_name, row_count, total_amount,
			declared_count, declared_total, uploaded_by, created_at) VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12, $13)`,
			id, no, kind, cleanName(name), key, sum, f.Name, len(p.Rows), total, p.DeclaredCount, p.DeclaredTotal, staffID, now)
		if db.IsUniqueViolation(err, "bank_imports_file_uq") {
			return httpx.Conflict("这份文件已经导入过，不用再导")
		}
		if err != nil {
			return err
		}
		seen := map[string]bool{}
		for _, r := range p.Rows {
			m, err := s.matchRow(ctx, tx, kind, r)
			if err != nil {
				return err
			}
			if seen[r.Serial] && m.state != RowSkipped {
				m = match{state: RowDuplicate, reason: "同一份文件里流水号重复"}
			}
			seen[r.Serial] = true
			rid := ids.New()
			var hash any
			if r.Account != "" {
				hash = s.Hasher.Hash(settlement.HashKindAccountNo, r.Account)
			}
			var ref any
			if m.refID != 0 {
				ref = m.refID
			}
			var fr any
			if r.FailReason != "" {
				fr = r.FailReason
			}
			if _, err := tx.Exec(ctx, `INSERT INTO bank_import_rows (id, import_id, kind, line_no, serial, txn_date, amount, account_tail, account_hash,
				counter_name, memo, result_ok, fail_reason, ref_type, ref_id, ref_no, state, reason, created_at, blocks_manual)
				VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12, $13, $14, $15, $16, $17, $18, $19, $20)`,
				rid, id, kind, r.Line, r.Serial, r.Date, r.Amount, crypto.Tail(r.Account, 4), hash, r.Name, r.Memo, r.OK, fr,
				nullIf(m.refType), ref, nullIf(m.refNo), m.state, nullIf(m.reason), now, m.state == RowMismatch && m.hard); err != nil {
				return err
			}
			if m.state == RowMismatch && m.alertTo != 0 {
				if _, _, err := riskcore.RecordEvent(ctx, tx, riskcore.Event{RuleCode: RuleAccountMismatch, SubjectType: enum.SubjectUser, SubjectID: m.alertTo,
					Action: enum.RiskAlert, DedupeKey: "bir:" + ids.Format(ids.BankRow, rid),
					Evidence: map[string]any{"import_no": no, "line": r.Line, "ref_no": m.refNo, "serial": r.Serial, "amount_micros": r.Amount,
						"file_account_tail": crypto.Tail(r.Account, 4), "file_name": r.Name, "detail": m.reason}}); err != nil {
					return err
				}
			}
		}
		return audit.Write(ctx, tx, audit.Entry{Action: "bank_import.create", ObjectType: "bank_import", ObjectID: ids.Format(ids.BankImport, id),
			After: map[string]any{"import_no": no, "kind": kindCodes[kind], "rows": len(p.Rows), "total_micros": total, "sha256": sum, "format": f.Name}})
	})
	if err != nil {
		_ = s.Storage.Delete(context.WithoutCancel(ctx), key)
		return nil, err
	}
	if err := s.autoEntries(ctx, id, staffID); err != nil {
		s.Log.Warn("bankfile.auto_entries", "import", no, "err", err)
	}
	return s.importDTO(ctx, id, true)
}

func cleanName(n string) string {
	n = strings.TrimSpace(n)
	if r := []rune(n); len(r) > 200 {
		n = string(r[:200])
	}
	return n
}

func nullIf(s string) any {
	if s == "" {
		return nil
	}
	return s
}

// matchRow 配对一行。
func (s *Service) matchRow(ctx context.Context, q db.Querier, kind int16, r Row) (match, error) {
	var used bool
	if err := q.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM bank_import_rows WHERE kind = $1 AND serial = $2 AND consumed)`, kind, r.Serial).Scan(&used); err != nil {
		return match{}, err
	}
	if used {
		return match{state: RowDuplicate, reason: "这个流水号之前已经登记过"}, nil
	}
	memo := normMemo(r.Memo)
	if kind == KindReceipt {
		return s.matchReceipt(ctx, q, r, memo)
	}
	if r.Amount == 0 {
		return match{state: RowSkipped, reason: "支出（借方）流水，不处理"}, nil
	}
	return s.matchStatement(ctx, q, r, memo)
}

func (s *Service) matchReceipt(ctx context.Context, q db.Querier, r Row, memo string) (match, error) {
	sr := reSettle.FindAllString(memo, -1)
	pb := rePOBatch.FindAllStringSubmatch(memo, -1)
	if len(sr)+len(pb) == 0 {
		return unmatched("用途里没有结算申请号或「采购单号-批次」"), nil
	}
	if len(sr)+len(pb) > 1 {
		return unmatched("用途里有多个单号，请手工登记"), nil
	}
	var (
		m                    match
		amount, srcID        int64
		tail, holder, expect string
		srcType              int16
		blocked              string
		owner                int64
		doneSerial           *string
	)
	if len(sr) == 1 {
		m.refType, m.refNo = "settlement_request", sr[0]
		list, err := settlement.LoadBankRequests(ctx, q, "r.request_no = $1", sr[0])
		if err != nil {
			return m, err
		}
		if len(list) == 0 {
			return unmatched("结算申请 " + sr[0] + " 不存在"), nil
		}
		b := list[0]
		srcType, srcID, amount, tail, holder, expect, owner = SourceSettlement, b.ID, b.Amount, b.AccountTail, b.Holder, b.AccountHash, b.SellerID
		if b.Status != enum.SettleApproved {
			blocked = "结算申请不在待付款状态（" + enum.SettlementStatus(b.Status).Code() + "）"
			if b.Status == enum.SettleDone {
				if err := q.QueryRow(ctx, `SELECT bank_serial FROM settlement_requests WHERE id = $1`, b.ID).Scan(&doneSerial); err != nil {
					return m, err
				}
			}
		}
	} else {
		poNo := pb[0][1]
		batch, _ := strconv.Atoi(pb[0][2])
		m.refType, m.refNo = "po_payment", procurement.BankRef(poNo, batch)
		list, err := procurement.LoadBankPayments(ctx, q, "p.po_no = $1 AND x.batch_no = $2", poNo, batch)
		if err != nil {
			return m, err
		}
		if len(list) == 0 {
			return unmatched("采购付款批次 " + m.refNo + " 不存在"), nil
		}
		b := list[0]
		if !b.Outgoing() {
			return unmatched(m.refNo + " 是供应商付给平台的批次，请用「导入银行流水」"), nil
		}
		srcType, srcID, amount, tail, holder, expect, owner = SourcePOPayment, b.ID, b.Amount, b.AccountTail, b.Holder, b.AccountHash, b.SupplierID
		blocked = b.Blocked
		if b.Status == enum.POPayDone || b.Status == enum.POPayPendingReview {
			if err := q.QueryRow(ctx, `SELECT bank_ref FROM po_payments WHERE id = $1`, b.ID).Scan(&doneSerial); err != nil {
				return m, err
			}
		}
	}
	m.refID = srcID
	if doneSerial != nil && *doneSerial == r.Serial {
		m.state, m.reason = RowDuplicate, "这笔已经按同一流水号登记过"
		return m, nil
	}
	if blocked != "" {
		m.state, m.reason = RowUnmatched, blocked
		return m, nil
	}
	if r.Amount != amount {
		m.state, m.reason = RowUnmatched, fmt.Sprintf("金额 %s 与单子 %s 不一致", yuan(r.Amount), yuan(amount))
		return m, nil
	}
	if crypto.Tail(r.Account, 4) != tail {
		m.state, m.reason = RowUnmatched, fmt.Sprintf("收款账号尾号 %s 与记录 %s 不一致", crypto.Tail(r.Account, 4), tail)
		return m, nil
	}
	// 三样都对上，再核全号与户名
	if h, err := exportedHash(ctx, q, srcType, srcID); err != nil {
		return m, err
	} else if h != "" {
		expect = h
	}
	got := s.Hasher.Hash(settlement.HashKindAccountNo, r.Account)
	switch {
	case expect == "":
		m.state, m.reason = RowMismatch, "收款账户在申请后改过，核对不了账号全号，请人工核对后在原页面登记"
	case got != expect:
		m.state, m.reason, m.hard = RowMismatch, "收款账号与记录不符（尾号相同、全号不同）：不允许登记（原页面也登记不了），请核对代发文件是否被改过", true
	case normName(r.Name) != normName(holder):
		m.state, m.reason, m.hard = RowMismatch, fmt.Sprintf("收款户名「%s」与记录「%s」不一致：不允许登记（原页面也登记不了）", r.Name, holder), true
	default:
		m.state = RowMatched
		if !r.OK {
			m.reason = "银行处理失败：" + r.FailReason + "（提交后登记为付款失败，可重新导出）"
		}
		return m, nil
	}
	m.alertTo = owner
	return m, nil
}

func (s *Service) matchStatement(ctx context.Context, q db.Querier, r Row, memo string) (match, error) {
	rc := reRecharge.FindAllString(memo, -1)
	po := rePO.FindAllString(memo, -1)
	if len(rc)+len(po) == 0 {
		return unmatched("附言里没有充值订单号或采购单号"), nil
	}
	if len(rc) > 1 || len(po) > 1 || (len(rc) == 1 && len(po) == 1) {
		return unmatched("附言里有多个单号，请手工处理"), nil
	}
	if len(rc) == 1 {
		m := match{refType: "recharge_order", refNo: rc[0]}
		o, err := payment.OfflineOrderForBank(ctx, q, rc[0])
		if err != nil {
			return m, err
		}
		if o == nil {
			return unmatched("充值订单 " + rc[0] + " 不存在"), nil
		}
		m.refID = o.ID
		switch {
		case o.Channel != enum.ChannelOffline:
			m.state, m.reason = RowUnmatched, "不是对公转账订单"
		case o.EnterpriseName == nil || normName(*o.EnterpriseName) != normName(r.Name):
			want := "（买家没有企业实名）"
			if o.EnterpriseName != nil {
				want = "「" + *o.EnterpriseName + "」"
			}
			m.state, m.reason = RowUnmatched, fmt.Sprintf("付款户名「%s」与企业实名%s不一致：不能入账，只能驳回并线下原路退回", r.Name, want)
		case o.Paid:
			if o.ChannelTradeNo != nil && *o.ChannelTradeNo == r.Serial {
				m.state, m.reason = RowDuplicate, "订单已按这笔流水入账"
			} else {
				m.state, m.reason = RowUnmatched, "订单已经入账，这笔可能是重复转账，请核对后原路退回"
			}
		case o.Status == enum.RechargeClosed:
			why := "订单已关闭"
			if o.CloseReason != nil {
				why += "（" + closeLabel(*o.CloseReason) + "）"
			}
			m.state, m.reason = RowLate, why+"后才到账：不自动入账，请补单经办（第二人复核）或线下原路退回"
			if r.Amount != o.Amount {
				// 关单后到账先于金额核对，金额不同的也进「关单后到账」（补单时按实际到账金额经办、说明必填），不再落进「配不上」走投无路
				m.reason += fmt.Sprintf("；到账 %s 与订单 %s 不一致，补单按实际到账金额经办", yuan(r.Amount), yuan(o.Amount))
			}
		case r.Amount != o.Amount:
			m.state, m.reason = RowUnmatched, fmt.Sprintf("到账 %s 与订单 %s 不一致，请在充值订单里人工经办（写说明）", yuan(r.Amount), yuan(o.Amount))
		case o.ConfirmPending:
			if o.ChannelTradeNo != nil && *o.ChannelTradeNo == r.Serial {
				m.state, m.reason = RowDuplicate, "这笔已有经办记录，等复核"
			} else {
				m.state, m.reason = RowUnmatched, "订单已有另一笔经办记录在等复核"
			}
		default:
			m.state = RowMatched
			m.basis = map[string]any{"order_amount_micros": o.Amount, "enterprise_name": *o.EnterpriseName}
		}
		return m, nil
	}
	m := match{refType: "po_payment"}
	list, err := procurement.LoadBankPayments(ctx, q, "p.po_no = $1 AND x.kind = ANY($2) AND x.status IN ($3, $4)", po[0], procurement.BankInKinds,
		enum.POPayDue, enum.POPayFailed)
	if err != nil {
		return m, err
	}
	var cands []*procurement.BankPayment
	for _, b := range list {
		if b.Amount == r.Amount {
			cands = append(cands, b)
		}
	}
	switch {
	case len(list) == 0:
		return unmatched("采购单 " + po[0] + " 没有待到账的批次（保证金、追偿、退还预付）"), nil
	case len(cands) == 0:
		return unmatched(fmt.Sprintf("采购单 %s 没有金额为 %s 的待到账批次", po[0], yuan(r.Amount))), nil
	case len(cands) > 1:
		return unmatched("采购单 " + po[0] + " 有多笔同金额的待到账批次，请手工登记"), nil
	}
	b := cands[0]
	m.refID, m.refNo = b.ID, b.Ref
	if normName(r.Name) != normName(b.SupplierName) && normName(r.Name) != normName(b.Holder) {
		m.state, m.reason = RowUnmatched, fmt.Sprintf("付款户名「%s」与供应商「%s」不一致", r.Name, b.SupplierName)
		return m, nil
	}
	if b.Blocked != "" {
		m.state, m.reason = RowUnmatched, b.Blocked
		return m, nil
	}
	m.state = RowMatched
	return m, nil
}

func closeLabel(r string) string {
	switch {
	case r == "offline_expired":
		return "7 天没上传凭证自动关闭"
	case strings.HasPrefix(r, "offline_rejected"):
		return "财务驳回"
	case r == "buyer_canceled" || r == "canceled":
		return "买家取消"
	}
	return r
}

// autoEntries：导入后由系统直接提交能配上的行（规则内置）。
//
//	对公充值（流水）：附言订单号 + 金额 + 付款户名都对上的，生成经办记录（单管理员模式下同一事务入账）；
//	  关单后到账的，金额 = 订单金额、订单是超期或买家取消关闭的（payment.LateAutoCreditable），系统直接补单入账，其余留「关单后到账」由人处理。
//	平台采购（回单与流水两个方向）：单号 + 金额 + 收款账号（付出去的）/ 付款户名（收进来的）都对上的批次，直接登记付款或到账
//	  （代发结果里的失败行登记为付款失败）。登记接口里的硬校验（批次状态、退还金额 = 当前余额、保证金未到账先登记预付、
//	  回单账号与记录不符）照常拦截：拦下的行留在「配上待提交」并写明原因，由人处理。
//	配不上、金额不一致、账号或户名不符、一笔对多批的行本来就不会是「配上」，照旧留给人。
func (s *Service) autoEntries(ctx context.Context, importID, staffID int64) error {
	rows, err := s.loadRows(ctx, s.DB, "r.import_id = $1 AND r.state = $2 AND r.ref_type IN ('recharge_order', 'po_payment')", importID, RowMatched)
	if err != nil {
		return err
	}
	for _, x := range rows {
		if *x.RefType == "recharge_order" && x.Kind != KindStatement {
			continue
		}
		_ = s.submitRow(ctx, x, staffID, enum.RoleFinance, true)
	}
	late, err := s.loadRows(ctx, s.DB, "r.import_id = $1 AND r.state = $2 AND r.ref_type = 'recharge_order'", importID, RowLate)
	if err != nil {
		return err
	}
	for _, x := range late {
		o, err := payment.OfflineOrderForBank(ctx, s.DB, deref(x.RefNo))
		if err != nil || !payment.LateAutoCreditable(o, x.Amount) {
			continue
		}
		_ = s.lateCredit(ctx, x, staffID, true, "金额与订单一致、订单超期或买家取消关闭，系统直接补单入账")
	}
	return nil
}

// row 是 bank_import_rows 一行（含导入单号）。
type row struct {
	ID, ImportID     int64
	ImportNo         string
	Kind             int16
	Line             int
	Serial           string
	Date             *time.Time
	Amount           int64
	Tail, Name, Memo string
	OK               bool
	FailReason       *string
	RefType, RefNo   *string
	RefID            *int64
	State            int16
	Reason, Error    *string
	HandleNote       *string
	HandledAt        *time.Time
	CreatedAt        time.Time
	BlocksManual     bool
}

const rowCols = `r.id, r.import_id, i.import_no, r.kind, r.line_no, r.serial, r.txn_date, r.amount, r.account_tail, r.counter_name, r.memo, r.result_ok,
	r.fail_reason, r.ref_type, r.ref_no, r.ref_id, r.state, r.reason, r.error, r.handle_note, r.handled_at, r.created_at, r.blocks_manual`

func (s *Service) loadRows(ctx context.Context, q db.Querier, where string, args ...any) ([]*row, error) {
	rs, err := q.Query(ctx, `SELECT `+rowCols+` FROM bank_import_rows r JOIN bank_imports i ON i.id = r.import_id WHERE `+where+` ORDER BY r.import_id, r.line_no`, args...)
	if err != nil {
		return nil, err
	}
	defer rs.Close()
	var out []*row
	for rs.Next() {
		var x row
		if err := rs.Scan(&x.ID, &x.ImportID, &x.ImportNo, &x.Kind, &x.Line, &x.Serial, &x.Date, &x.Amount, &x.Tail, &x.Name, &x.Memo, &x.OK,
			&x.FailReason, &x.RefType, &x.RefNo, &x.RefID, &x.State, &x.Reason, &x.Error, &x.HandleNote, &x.HandledAt, &x.CreatedAt, &x.BlocksManual); err != nil {
			return nil, err
		}
		out = append(out, &x)
	}
	return out, rs.Err()
}

func (x *row) voucher() string { return fmt.Sprintf("bank_import:%s#%d", x.ImportNo, x.Line) }

func (x *row) paidOn(now time.Time) string {
	if x.Date != nil {
		return x.Date.In(clock.Shanghai).Format(time.DateOnly)
	}
	return now.In(clock.Shanghai).Format(time.DateOnly) // 没有日期列：打款 / 到账日期默认今天
}

// claim 把一行占为「已用于登记」（流水号唯一）；返回 false 表示这行已不在可提交状态，或另一个请求正在提交它。
//
// 审查修正：只有 consumed=false 的行能被占用。占用期间 state 还是 from、consumed=true，第二个并发请求
// （双击「一次提交」、两人同时提交、导入后自动生成经办与手点提交同时跑）看到 consumed=true 就返回 false，不会再调一次登记；
// release 也只回退仍处在「state=from 且已占用」的行，不会把别人已登记成功的行的 consumed 清掉。
func (s *Service) claim(ctx context.Context, x *row, from int16) (bool, error) {
	ok := false
	err := db.InTx(ctx, s.DB, func(tx pgx.Tx) error {
		var st int16
		var consumed bool
		if err := tx.QueryRow(ctx, `SELECT state, consumed FROM bank_import_rows WHERE id = $1 FOR UPDATE`, x.ID).Scan(&st, &consumed); err != nil {
			return err
		}
		if st != from || consumed {
			return nil
		}
		_, err := tx.Exec(ctx, `UPDATE bank_import_rows SET consumed = true WHERE id = $1`, x.ID)
		if db.IsUniqueViolation(err, "bank_import_rows_serial_uq") {
			return errSerialUsed
		}
		ok = err == nil
		return err
	})
	if errors.Is(err, errSerialUsed) {
		_, err = s.DB.Exec(ctx, `UPDATE bank_import_rows SET state = $2, reason = '这个流水号已在别的导入里登记过' WHERE id = $1 AND state = $3`, x.ID, RowDuplicate, from)
		return false, err
	}
	return ok, err
}

var errSerialUsed = errors.New("serial used")

// release 回退本请求 claim 的行（登记失败时）：只动仍是「state=from 且已占用」的行。
// 同一时刻只有一个请求能占用一行（claim 要求 consumed=false），所以这样的行一定是本请求占的。
func (s *Service) release(ctx context.Context, x *row, from int16, err error) error {
	_, e := s.DB.Exec(ctx, `UPDATE bank_import_rows SET consumed = false, error = $2 WHERE id = $1 AND state = $3 AND consumed`, x.ID, errText(err), from)
	return e
}

var errBusy = httpx.Conflict("这一行正在提交或已经处理过，请刷新")

func (s *Service) finish(ctx context.Context, x *row, state int16, staffID int64, note string) error {
	_, err := s.DB.Exec(ctx, `UPDATE bank_import_rows SET state = $2, error = NULL, handled_by = $3, handled_at = $4, handle_note = $5 WHERE id = $1`,
		x.ID, state, staffID, s.now(), nullIf(note))
	return err
}

// submitRow 提交一行配上的记录：调原有的登记接口。auto = 系统按开关生成对公入账经办记录。
func (s *Service) submitRow(ctx context.Context, x *row, staffID int64, role int16, auto bool) error {
	if x.State != RowMatched || x.RefID == nil || x.RefType == nil {
		return httpx.Conflict("这一行不在「配上待提交」状态")
	}
	ok, err := s.claim(ctx, x, RowMatched)
	if err != nil {
		return err
	}
	if !ok {
		return errBusy
	}
	now := s.now()
	done, note := RowDone, ""
	switch {
	case x.Kind == KindReceipt && *x.RefType == "settlement_request":
		st := settlement.Staff{ID: staffID, Role: role}
		if x.OK {
			_, err = s.Settle.MarkPaid(ctx, st, *x.RefID, settlement.AdminRequestAction{BankSerial: x.Serial, PaidOn: x.paidOn(now), VoucherKey: x.voucher()})
			note = "已登记付款"
		} else {
			_, err = s.Settle.MarkFailed(ctx, st, *x.RefID, reasonOf(x))
			note = "已登记付款失败，可重新导出"
			if err == nil {
				err = deactivateSource(ctx, s.DB, SourceSettlement, *x.RefID)
			}
		}
	case *x.RefType == "po_payment":
		if x.Kind == KindReceipt && !x.OK {
			var basis map[string]any
			if auto {
				basis = map[string]any{"import_no": x.ImportNo, "line": x.Line, "serial": x.Serial, "amount_micros": x.Amount, "ref_no": deref(x.RefNo),
					"counter_name": x.Name, "account_tail": x.Tail, "matched_by": "单号 + 金额 + 收款账号（尾号、全号）+ 收款户名；代发结果银行处理失败"}
			}
			_, err = s.Proc.FailFromBank(ctx, staffID, role, *x.RefID, reasonOf(x), auto, basis)
			note = "已登记付款失败，可重新导出"
			if auto {
				note = "系统已按单号、金额、账号配上登记付款失败（代发结果），可重新导出"
			}
			if err == nil {
				err = deactivateSource(ctx, s.DB, SourcePOPayment, *x.RefID)
			}
		} else {
			var d procurement.PaymentDTO
			reg := procurement.BankRegister{StaffID: staffID, StaffRole: role, PaymentID: *x.RefID, BankRef: x.Serial,
				PaidOn: x.paidOn(now), Voucher: x.voucher(), Auto: auto}
			if auto {
				by := "单号 + 金额 + 收款账号（尾号、全号）+ 收款户名"
				if x.Kind == KindStatement {
					by = "附言采购单号 + 金额 + 付款户名"
				}
				reg.Basis = map[string]any{"import_no": x.ImportNo, "line": x.Line, "serial": x.Serial, "amount_micros": x.Amount, "ref_no": deref(x.RefNo),
					"counter_name": x.Name, "account_tail": x.Tail, "matched_by": by}
			}
			d, err = s.Proc.RegisterFromBank(ctx, reg)
			note = "已登记"
			if auto {
				note = "系统已按单号、金额、账号配上直接登记"
			}
			if err == nil && d.Status == enum.POPaymentStatus(enum.POPayPendingReview) {
				note = "已登记，超过复核门槛，等第二人复核"
			}
		}
	case x.Kind == KindStatement && *x.RefType == "recharge_order":
		var o *payment.BankOrder
		if o, err = payment.OfflineOrderForBank(ctx, s.DB, *x.RefNo); err == nil && (o == nil || o.EnterpriseName == nil) {
			err = httpx.Conflict("订单或企业实名已变，请到充值订单里人工经办")
		}
		var paid *payment.Order
		if err == nil {
			paid, err = s.Pay.SubmitOfflineFromBank(ctx, payment.BankSubmit{StaffID: staffID, OrderNo: *x.RefNo, Source: x.voucher(), Auto: auto,
				Confirm: payment.OfflineConfirm{BankTradeNo: x.Serial, AmountMicros: x.Amount, PayerName: *o.EnterpriseName, ArrivedOn: x.paidOn(now),
					Note: "按网银流水 " + x.voucher()},
				Basis: map[string]any{"import_no": x.ImportNo, "line": x.Line, "serial": x.Serial, "amount_micros": x.Amount, "order_amount_micros": o.Amount,
					"payer_name_in_file": x.Name, "enterprise_name": *o.EnterpriseName, "memo": x.Memo, "matched_by": "附言订单号 + 金额 + 付款户名"}})
		}
		done, note = RowEntry, "已生成经办记录，等第二个人复核"
		if auto {
			note = "系统已生成经办记录（经办人记导入的人），等第二个人复核"
		}
		if paid != nil && paid.Status == enum.RechargePaid {
			// 单管理员模式：经办即入账
			done, note = RowDone, "已入账"
			if auto {
				note = "系统已按附言订单号、金额、付款户名配上直接入账"
			}
		}
	default:
		err = httpx.Conflict("这一行没有可登记的单子")
	}
	if err != nil {
		return errors.Join(err, s.release(ctx, x, RowMatched, err))
	}
	return s.finish(ctx, x, done, staffID, note)
}

func reasonOf(x *row) string {
	if x.FailReason != nil && strings.TrimSpace(*x.FailReason) != "" {
		return "代发结果：" + strings.TrimSpace(*x.FailReason)
	}
	return "代发结果：银行处理失败"
}

// SubmitResult 是一次提交的逐条结果。
type SubmitResult struct {
	Done   int            `json:"done"`
	Failed int            `json:"failed"`
	Rows   []RowSubmitted `json:"rows"`
}

// RowSubmitted 是一行的提交结果。
type RowSubmitted struct {
	ID    string `json:"id"`
	Line  int    `json:"line"`
	RefNo string `json:"ref_no"`
	OK    bool   `json:"ok"`
	Note  string `json:"note"`
}

// Submit 财务核对后一次提交（rowIDs 为空 = 这份文件里全部「配上待提交」的行）。逐行各自走原有的登记，结果逐条返回。
func (s *Service) Submit(ctx context.Context, staffID int64, role int16, importID int64, rowIDs []int64) (*SubmitResult, error) {
	var st int16
	if err := s.DB.QueryRow(ctx, `SELECT status FROM bank_imports WHERE id = $1`, importID).Scan(&st); err != nil {
		if db.IsNoRows(err) {
			return nil, httpx.NotFound("导入记录不存在")
		}
		return nil, err
	}
	if st == 3 {
		return nil, httpx.Conflict("这份导入已作废")
	}
	where, args := "r.import_id = $1 AND r.state = $2", []any{importID, RowMatched}
	if len(rowIDs) > 0 {
		where, args = where+" AND r.id = ANY($3)", append(args, rowIDs)
	}
	list, err := s.loadRows(ctx, s.DB, where, args...)
	if err != nil {
		return nil, err
	}
	if len(list) == 0 {
		return nil, httpx.Conflict("没有「配上待提交」的行")
	}
	out := &SubmitResult{}
	for _, x := range list {
		r := RowSubmitted{ID: ids.Format(ids.BankRow, x.ID), Line: x.Line}
		if x.RefNo != nil {
			r.RefNo = *x.RefNo
		}
		if err := s.submitRow(ctx, x, staffID, role, false); err != nil {
			r.Note = errText(err)
			out.Failed++
		} else {
			r.OK, r.Note = true, "已提交"
			out.Done++
		}
		out.Rows = append(out.Rows, r)
	}
	if _, err := s.DB.Exec(ctx, `UPDATE bank_imports SET submitted_by = $2, submitted_at = $3,
		status = CASE WHEN EXISTS (SELECT 1 FROM bank_import_rows WHERE import_id = $1 AND state = 1) THEN 1 ELSE 2 END WHERE id = $1`,
		importID, staffID, s.now()); err != nil {
		return nil, err
	}
	if err := audit.Write(ctx, s.DB, audit.Entry{Action: "bank_import.submit", ObjectType: "bank_import", ObjectID: ids.Format(ids.BankImport, importID),
		After: map[string]any{"done": out.Done, "failed": out.Failed}}); err != nil {
		return nil, err
	}
	return out, nil
}

// HandleRow 处理一行：late_credit 关单后到账补单经办（等第二人复核）/ late_return 已线下原路退回 / dismiss 不处理（配不上、账号不符的写明原因）。
//
// 审查修正：收款账号全号或户名确实不符的行（blocks_manual）只能由超管核实后标「不处理」——它挡着这张单子在原页面登记已付，
// 标掉就等于放行，所以不能由经办财务自己标。
func (s *Service) HandleRow(ctx context.Context, staffID int64, role int16, rowID int64, action, note string) error {
	note = strings.TrimSpace(note)
	if note == "" {
		return httpx.BadRequest("请写处理说明")
	}
	list, err := s.loadRows(ctx, s.DB, "r.id = $1", rowID)
	if err != nil {
		return err
	}
	if len(list) == 0 {
		return httpx.NotFound("这一行不存在")
	}
	x := list[0]
	switch action {
	case "late_credit":
		if x.State != RowLate {
			return httpx.Conflict("只有「关单后到账」的行可以补单")
		}
		return s.lateCredit(ctx, x, staffID, false, note)
	case "late_return":
		if x.State != RowLate {
			return httpx.Conflict("只有「关单后到账」的行可以登记原路退回")
		}
		return s.finishWithAudit(ctx, x, RowLateDone, staffID, "已线下原路退回："+note, action)
	case "dismiss":
		if x.State != RowUnmatched && x.State != RowMismatch {
			return httpx.Conflict("只有配不上、账号不符的行可以标为不处理")
		}
		if x.State == RowMismatch && x.BlocksManual && role != enum.RoleSuper {
			return httpx.E(httpx.CodeForbidden, "收款账号或户名与记录不符的行要超管核实后才能标为不处理（标掉后原页面才能登记这张单子）")
		}
		return s.finishWithAudit(ctx, x, RowSkipped, staffID, "财务标为不处理："+note, action)
	}
	return httpx.BadRequest("action 取 late_credit、late_return 或 dismiss")
}

// lateCredit 关单后到账补单：恢复待支付 + 经办（单管理员模式下同一事务入账，多人模式等第二人复核）。
// auto = 系统按 payment.LateAutoCreditable 直接补单（导入时调；审计记规则 recharge.offline_late_credit）。
func (s *Service) lateCredit(ctx context.Context, x *row, staffID int64, auto bool, note string) error {
	ok, err := s.claim(ctx, x, RowLate)
	if err != nil {
		return err
	}
	if !ok {
		return errBusy
	}
	o, err := payment.OfflineOrderForBank(ctx, s.DB, deref(x.RefNo))
	if err == nil && (o == nil || o.EnterpriseName == nil) {
		err = httpx.Conflict("订单或企业实名不存在")
	}
	var paid *payment.Order
	if err == nil {
		b := payment.BankSubmit{StaffID: staffID, OrderNo: deref(x.RefNo), Source: x.voucher(), Reopen: true, Auto: auto,
			Confirm: payment.OfflineConfirm{BankTradeNo: x.Serial, AmountMicros: x.Amount, PayerName: *o.EnterpriseName, ArrivedOn: x.paidOn(s.now()),
				Note: "关单后到账补单：" + note}}
		if auto {
			b.Basis = map[string]any{"import_no": x.ImportNo, "line": x.Line, "serial": x.Serial, "amount_micros": x.Amount, "order_amount_micros": o.Amount,
				"payer_name_in_file": x.Name, "enterprise_name": *o.EnterpriseName, "memo": x.Memo, "matched_by": "附言订单号 + 金额 + 付款户名（关单后到账）"}
		}
		paid, err = s.Pay.SubmitOfflineFromBank(ctx, b)
	}
	if err != nil {
		return errors.Join(err, s.release(ctx, x, RowLate, err))
	}
	msg := "已补单经办，等第二个人复核：" + note
	if paid != nil && paid.Status == enum.RechargePaid {
		msg = "已补单入账：" + note
	}
	return s.finishWithAudit(ctx, x, RowLateDone, staffID, msg, "late_credit")
}

func (s *Service) finishWithAudit(ctx context.Context, x *row, state int16, staffID int64, note, action string) error {
	return db.InTx(ctx, s.DB, func(tx pgx.Tx) error {
		tag, err := tx.Exec(ctx, `UPDATE bank_import_rows SET state = $2, error = NULL, handled_by = $3, handled_at = $4, handle_note = $5 WHERE id = $1 AND state = $6`,
			x.ID, state, staffID, s.now(), note, x.State)
		if err != nil {
			return err
		}
		if tag.RowsAffected() == 0 {
			return httpx.Conflict("这一行已经处理过")
		}
		return audit.Write(ctx, tx, audit.Entry{Action: "bank_import.row_" + action, ObjectType: "bank_import_row", ObjectID: ids.Format(ids.BankRow, x.ID),
			Before: map[string]any{"state": rowCodes[x.State]}, After: map[string]any{"state": rowCodes[state], "note": note, "import_no": x.ImportNo, "line": x.Line}})
	})
}

// VoidImport 作废一份导入（还没有任何一行用于登记时）。
func (s *Service) VoidImport(ctx context.Context, staffID, importID int64) error {
	return db.InTx(ctx, s.DB, func(tx pgx.Tx) error {
		var used bool
		if err := tx.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM bank_import_rows WHERE import_id = $1 AND (consumed OR state IN (5, 7, 9)))`, importID).Scan(&used); err != nil {
			return err
		}
		if used {
			return httpx.Conflict("这份导入已有行用于登记，不能作废")
		}
		tag, err := tx.Exec(ctx, `UPDATE bank_imports SET status = 3 WHERE id = $1 AND status <> 3`, importID)
		if err != nil {
			return err
		}
		if tag.RowsAffected() == 0 {
			return httpx.Conflict("导入记录不存在或已作废")
		}
		if _, err := tx.Exec(ctx, `UPDATE bank_import_rows SET state = $2, reason = '导入已作废' WHERE import_id = $1 AND state IN (1, 2, 3, 6)`, importID, RowSkipped); err != nil {
			return err
		}
		return audit.Write(ctx, tx, audit.Entry{Action: "bank_import.void", ObjectType: "bank_import", ObjectID: ids.Format(ids.BankImport, importID),
			After: map[string]any{"status": "voided", "staff_id": ids.Format(ids.Staff, staffID)}})
	})
}

func deref(s *string) string {
	if s == nil {
		return ""
	}
	return *s
}

// errText 是逐条结果里显示的错误：业务错误给原文，其他给一句通用的。
func errText(err error) string {
	var he *httpx.Error
	if errors.As(err, &he) {
		return he.Message
	}
	return "系统出错，请稍后重试"
}
