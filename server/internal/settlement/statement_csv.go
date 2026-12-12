package settlement

// 导出对账单逐笔明细 CSV。
//   GET /api/console/sell/statements/{id}/entries.csv（卖家，只能下自己的；不含买家身份与支付来源，与 ?include=entries 同口径）
//   GET /api/admin/statements/{id}/entries.csv（财务；多买家 ID、买家请求 ID、支付构成三列）
// UTF-8 带 BOM（Excel 直接打开不乱码），不设条数上限（详情接口的 ?include=entries 最多 5000 条，这里逐行写出）。
// 文件开头是对账单抬头与合计，空一行后是逐笔明细表。PDF 版式未定，不做（页面可直接打印）。

import (
	"context"
	"encoding/csv"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"speedtoken/server/internal/platform/audit"
	"speedtoken/server/internal/platform/clock"
	"speedtoken/server/internal/platform/enum"
	"speedtoken/server/internal/platform/httpx"
	"speedtoken/server/internal/platform/ids"
	"speedtoken/server/internal/platform/money"
)

const csvBOM = "\xEF\xBB\xBF"

var entryTypeCN = map[enum.EntryType]string{
	enum.EntryType(enum.EntryDeal): "成交", enum.EntryType(enum.EntryProbe): "验真补偿", enum.EntryType(enum.EntryReversal): "冲正",
	enum.EntryType(enum.EntryRebate): "服务费返还", enum.EntryType(enum.EntryCompensation): "补偿", enum.EntryType(enum.EntryAdjustment): "调整",
}

// holdFlagCN 与前端 Statements/helpers.ts 的 HOLD_FLAG_LABEL 同一套文案（不显示买家身份）。
var holdFlagCN = []struct {
	bit   int16
	label string
}{
	{enum.HoldDispute, "争议处理中"}, {enum.HoldRelatedParty, "关联交易核查"}, {enum.HoldConcentration, "单一买家收入占比超过阈值"},
	{enum.HoldOverdraft, "买家欠费待补足"}, {enum.HoldInvestigation, "认定程序进行中"}, {enum.HoldMismatch, "计量差异核对"},
	{enum.HoldOrphan, "对账差异核对"}, {enum.HoldChargeback, "支付退单核查"}, {enum.HoldPORecovery, "平台采购追偿暂挂"},
}

var reversalReasonCN = map[int16]string{
	enum.ReverseRelatedParty: "关联交易", enum.ReverseSelfPurchase: "自买", enum.ReverseFinanceVoid: "判定不结算",
	enum.ReverseDispute: "争议退款", enum.ReverseChargeback: "支付争议", enum.ReverseOverdraft: "超支未补足不结算",
	enum.ReverseInvestigation: "认定程序成立", enum.ReverseOther: "其他",
}

var statementStatusCN = map[int16]string{
	enum.StatementPendingConfirm: "待确认", enum.StatementConfirmed: "已确认", enum.StatementDisputed: "有异议",
	enum.StatementLocked: "已锁定", enum.StatementPaid: "已结清", enum.StatementVoided: "已作废",
}

func holdLabels(h enum.HoldFlags) string {
	var out []string
	for _, f := range holdFlagCN {
		if int16(h)&f.bit != 0 {
			out = append(out, f.label)
		}
	}
	return strings.Join(out, "、")
}

// entryStateCN 与前端 entryLabel 同一顺序：已冲正 → 暂挂 → 已结清 / 已出对账单 → 可用 → 待结算。
func entryStateCN(e EntryDTO, statementPaid bool) string {
	switch {
	case e.Status == enum.EntryStatus(enum.EntryReversed):
		return "已冲正"
	case e.HoldFlags != 0:
		return "暂停结算·人工复核"
	case e.StatementID != nil && statementPaid:
		return "已结清"
	case e.StatementID != nil:
		return "已出对账单"
	case e.Status == enum.EntryStatus(enum.EntryReleased):
		return "可用"
	}
	return "待结算·观察期中"
}

func yuan6(m int64) string { return money.FormatYuan(money.Micros(m), 6) }

func optStr(p *string) string {
	if p == nil {
		return ""
	}
	return *p
}

func csvTime(t *time.Time) string {
	if t == nil {
		return ""
	}
	return t.In(clock.Shanghai).Format("2006-01-02 15:04:05")
}

// writeStatementCSV 把对账单抬头、合计与逐笔明细写到 w。admin 为真时多出买家与支付构成列。
func (s *Service) writeStatementCSV(ctx context.Context, w io.Writer, st *Statement, admin bool) (int, error) {
	if _, err := io.WriteString(w, csvBOM); err != nil {
		return 0, err
	}
	cw := csv.NewWriter(w)
	t := st.Totals
	op := s.Settings.Operator(ctx) // 对账单抬头的出具方是运营主体（与页面「账单出具方」同源）
	head := [][]string{
		{"对账单号", st.No},
		{"出具方", op.Name},
		{"出具方统一社会信用代码", op.USCC},
		{"卖家 ID", ids.Format(ids.User, st.SellerID)},
		{"期间", st.PeriodStart.Format(time.DateOnly) + " 至 " + st.PeriodEnd.Format(time.DateOnly)},
		{"状态", statementStatusCN[st.Status]},
		{"导出时间", s.now().In(clock.Shanghai).Format("2006-01-02 15:04:05")},
		{"成交额（元）", yuan6(t.Gross)},
		{"平台服务费（元）", yuan6(t.Fee)},
		{"验真补偿（元）", yuan6(t.Probe)},
		{"冲正扣减（元）", yuan6(t.Reversal)},
		{"返还、补偿与调整（元）", yuan6(t.Adjustment)},
		{"已转入余额（元）", yuan6(t.Transferred)},
		{"上期尾差（元）", yuan6(t.CarryIn)},
		{"欠款抵扣（元）", yuan6(t.DebtOffset)},
		{"应结金额（元）", yuan6(t.Payable)},
		{"本期尾差（元）", yuan6(t.Carry)},
		{"明细条数", strconv.Itoa(t.Count)},
		{},
	}
	for _, row := range head {
		_ = cw.Write(row)
	}
	cols := []string{"明细 ID", "用量记录 ID", "类型", "状态", "暂挂原因", "挂牌 ID", "模型", "成交额（元）", "平台服务费（元）", "应结（元）",
		"服务费率", "冲正原明细", "冲正原因", "归属时间", "观察期届满", "转可用时间", "创建时间"}
	if admin {
		cols = append(cols, "挂牌短码", "买家 ID", "买家请求 ID", "可退现金支付（元）", "转入现金支付（元）", "赠送余额支付（元）")
	}
	_ = cw.Write(cols)
	rows, err := s.DB.Query(ctx, `SELECT `+entryListCols+entryListFrom+` WHERE e.statement_id = $1 ORDER BY e.id`, st.ID)
	if err != nil {
		return 0, err
	}
	defer rows.Close()
	paid := st.Status == enum.StatementPaid
	n := 0
	for rows.Next() {
		e, err := scanEntryDTO(rows, admin)
		if err != nil {
			return n, err
		}
		rate := ""
		if e.FeeRatePPM != nil {
			rate = strconv.FormatFloat(float64(*e.FeeRatePPM)/10000, 'f', -1, 64) + "%"
		}
		reason := ""
		if e.ReversalReason != nil {
			reason = reversalReasonCN[int16(*e.ReversalReason)]
		}
		rec := []string{e.ID, optStr(e.UsageRecordID), entryTypeCN[e.Type], entryStateCN(e, paid), holdLabels(e.HoldFlags), optStr(e.ListingID),
			optStr(e.ModelCode), yuan6(e.GrossMicros), yuan6(e.PlatformFeeMicros), yuan6(e.SellerIncomeMicros), rate, optStr(e.ReversesEntryID),
			reason, csvTime(e.SettleAt), csvTime(e.ReleaseAt), csvTime(e.ReleasedAt), csvTime(&e.CreatedAt)}
		if admin {
			pay := func(p *int64) string {
				if p == nil {
					return ""
				}
				return yuan6(*p)
			}
			rec = append(rec, optStr(e.ListingShortCode), optStr(e.BuyerID), optStr(e.RequestID),
				pay(e.PaidByCashRefundable), pay(e.PaidByCashTransfer), pay(e.PaidByGift))
		}
		if err := cw.Write(rec); err != nil {
			return n, err
		}
		n++
		if n%1000 == 0 {
			cw.Flush()
		}
	}
	if err := rows.Err(); err != nil {
		return n, err
	}
	cw.Flush()
	return n, cw.Error()
}

func (s *Service) serveStatementCSV(w http.ResponseWriter, r *http.Request, st *Statement, admin bool) error {
	sid := ids.Format(ids.Statement, st.ID)
	if admin {
		// 复核：管理端导出含买家 ID、请求 ID，先留审计再出文件；审计写不进去就不导出（返回 500，响应体一个字节都没写）
		if err := audit.Write(r.Context(), s.DB, audit.Entry{Action: "statement.export_entries", ObjectType: "statement",
			ObjectID: sid, After: map[string]any{"expected_rows": st.Totals.Count}}); err != nil {
			return fmt.Errorf("settlement: 导出审计写入失败: %w", err)
		}
	}
	name := st.No + "-明细.csv"
	w.Header().Set("Content-Type", "text/csv; charset=utf-8")
	w.Header().Set("Content-Disposition", fmt.Sprintf(`attachment; filename="%s.csv"; filename*=UTF-8''%s`, st.No, url.PathEscape(name)))
	w.Header().Set("Cache-Control", "no-store")
	n, err := s.writeStatementCSV(r.Context(), w, st, admin)
	if err != nil {
		// 已开始写响应体，不能再改状态码；记日志即可（客户端拿到的是截断的文件）
		s.Log.Error("settlement: statement csv failed", "statement", st.ID, "rows", n, "err", err)
	}
	if admin {
		// 第二条记实际写出的行数与是否完整（尽力而为：文件已发出，失败只记日志）
		after := map[string]any{"rows": n, "complete": err == nil}
		if aerr := audit.Write(context.WithoutCancel(r.Context()), s.DB, audit.Entry{Action: "statement.export_entries_done", ObjectType: "statement",
			ObjectID: sid, After: after}); aerr != nil {
			s.Log.Error("settlement: statement csv audit (done) failed", "statement", st.ID, "err", aerr)
		}
	}
	return nil
}

// handleSellerStatementCSV 是 GET /api/console/sell/statements/{id}/entries.csv（对账单明细导出）。
func (s *Service) handleSellerStatementCSV(w http.ResponseWriter, r *http.Request) error {
	uid, err := userOf(r)
	if err != nil {
		return err
	}
	id, err := httpx.PathID(r, "id", ids.Statement)
	if err != nil {
		return err
	}
	st, err := getStmt(r.Context(), s.DB, id, false)
	if err != nil {
		return err
	}
	if st.SellerID != uid {
		return httpx.NotFound("对账单不存在")
	}
	return s.serveStatementCSV(w, r, st, false)
}

// handleAdminStatementCSV 是 GET /api/admin/statements/{id}/entries.csv（对账单明细导出）。
func (s *Service) handleAdminStatementCSV(w http.ResponseWriter, r *http.Request) error {
	if _, err := StaffOf(r); err != nil {
		return err
	}
	id, err := httpx.PathID(r, "id", ids.Statement)
	if err != nil {
		return err
	}
	st, err := getStmt(r.Context(), s.DB, id, false)
	if err != nil {
		return err
	}
	return s.serveStatementCSV(w, r, st, true)
}
