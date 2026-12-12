package invoicecheck

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"
)

// Outcome 是一次查验的结论（invoice_checks.outcome）。
type Outcome int16

const (
	OutcomeMatched     Outcome = 1 // 查验一致
	OutcomeMismatched  Outcome = 2 // 查到、正常，但有项目不一致
	OutcomeVoid        Outcome = 3 // 作废
	OutcomeRed         Outcome = 4 // 红冲
	OutcomeNotFound    Outcome = 5 // 查无此票
	OutcomeUnavailable Outcome = 6 // 服务不可用
	OutcomeUnchecked   Outcome = 7 // 真票、金额一致，但缺开票方或购买方的比对依据（须人工核对）
)

// Text 是中文名。
func (o Outcome) Text() string {
	switch o {
	case OutcomeMatched:
		return "查验一致"
	case OutcomeMismatched:
		return "查验不符"
	case OutcomeVoid:
		return "发票已作废"
	case OutcomeRed:
		return "发票已红冲"
	case OutcomeNotFound:
		return "查无此票"
	case OutcomeUnavailable:
		return "查验服务不可用"
	case OutcomeUnchecked:
		return "需人工核对"
	}
	return "未知"
}

// Invalid 表示发票本身无效（作废、红冲、查无此票）。
func (o Outcome) Invalid() bool { return o == OutcomeVoid || o == OutcomeRed || o == OutcomeNotFound }

// Expect 是调用方期望的票面（来自对账单、供应商档案、平台开票信息）。开票方名称或购买方（名称、税号都空）没有比对依据时，
// 其余各项都一致也不算「查验一致」，结论是 OutcomeUnchecked（须人工核对）；Notes 里写没比的项。
type Expect struct {
	Total       int64  // 对账单应付净额（价税合计必须相等）
	SellerName  string // 供应商档案的企业名称
	SellerTaxID string // 供应商信用代码（可只给末几位，按后缀比）
	BuyerName   string // 平台开票名称
	BuyerTaxID  string // 平台纳税人识别号
}

// Verdict 是比对后的结论。
type Verdict struct {
	Outcome Outcome
	Reasons []string // 不一致项、无效原因、不可用原因
	Notes   []string // 没比的项（期望值为空）
	Result  Result
}

// Summary 是一句话结论（写 verify_note）。
func (v Verdict) Summary() string {
	s := v.Outcome.Text()
	if len(v.Reasons) > 0 {
		s += "：" + strings.Join(v.Reasons, "；")
	}
	if len(v.Notes) > 0 {
		s += "（" + strings.Join(v.Notes, "；") + "）"
	}
	return s
}

func yuan(m int64) string {
	neg := m < 0
	if neg {
		m = -m
	}
	fen := (m + 5_000) / 10_000
	s := fmt.Sprintf("%d.%02d", fen/100, fen%100)
	if neg {
		s = "-" + s
	}
	return s
}

func normName(s string) string {
	s = strings.TrimSpace(s)
	s = strings.NewReplacer("（", "(", "）", ")", " ", "", "　", "").Replace(s)
	return s
}

// Check 调查验接口并比对。ctx 超时按 DefaultTimeout 兜底。
func Check(ctx context.Context, v Verifier, q Query, e Expect) Verdict {
	if v == nil {
		v = Unconfigured{}
	}
	cctx, cancel := context.WithTimeout(ctx, DefaultTimeout)
	defer cancel()
	q.HintSeller = Party{Name: e.SellerName, TaxID: e.SellerTaxID}
	q.HintBuyer = Party{Name: e.BuyerName, TaxID: e.BuyerTaxID}
	r, err := v.Verify(cctx, q)
	if r.Provider == "" {
		r.Provider = v.Name()
	}
	if err != nil {
		reason := err.Error()
		var ue *UnavailableError
		if errors.As(err, &ue) {
			reason = ue.Reason
		}
		return Verdict{Outcome: OutcomeUnavailable, Reasons: []string{reason}, Result: r}
	}
	return Compare(q, e, r)
}

// Compare 比对查验结果与填写值、期望值。
func Compare(q Query, e Expect, r Result) Verdict {
	out := Verdict{Result: r}
	switch r.Status {
	case StatusVoid:
		out.Outcome, out.Reasons = OutcomeVoid, []string{"税务系统显示这张发票已作废"}
		return out
	case StatusRed:
		out.Outcome, out.Reasons = OutcomeRed, []string{"税务系统显示这张发票已开红字发票冲销"}
		return out
	case StatusNotFound:
		out.Outcome, out.Reasons = OutcomeNotFound, []string{"税务系统查无此票（发票代码、号码、日期或金额填错，或不是真票）"}
		return out
	case StatusNormal:
	default:
		out.Outcome, out.Reasons = OutcomeUnavailable, []string{fmt.Sprintf("查验接口返回了无法识别的状态 %d", r.Status)}
		return out
	}
	var bad []string
	if r.Total != q.Total {
		bad = append(bad, fmt.Sprintf("价税合计：填写 ¥%s，票面 ¥%s", yuan(q.Total), yuan(r.Total)))
	}
	if r.Amount != q.Amount {
		bad = append(bad, fmt.Sprintf("金额：填写 ¥%s，票面 ¥%s", yuan(q.Amount), yuan(r.Amount)))
	}
	if r.Tax != q.Tax {
		bad = append(bad, fmt.Sprintf("税额：填写 ¥%s，票面 ¥%s", yuan(q.Tax), yuan(r.Tax)))
	}
	if e.Total != 0 && r.Total != e.Total {
		bad = append(bad, fmt.Sprintf("票面价税合计 ¥%s 不等于对账单应付净额 ¥%s", yuan(r.Total), yuan(e.Total)))
	}
	if !r.Date.IsZero() && !q.Date.IsZero() && r.Date.Format(time.DateOnly) != q.Date.Format(time.DateOnly) {
		bad = append(bad, fmt.Sprintf("开票日期：填写 %s，票面 %s", q.Date.Format(time.DateOnly), r.Date.Format(time.DateOnly)))
	}
	if e.SellerName == "" {
		out.Notes = append(out.Notes, "没有供应商档案，未比开票方名称，请人工核对")
	} else if normName(r.Seller.Name) != normName(e.SellerName) {
		bad = append(bad, fmt.Sprintf("开票方：应为「%s」，票面「%s」", e.SellerName, r.Seller.Name))
	}
	if t := strings.ToUpper(strings.TrimSpace(e.SellerTaxID)); t != "" && !strings.HasSuffix(strings.ToUpper(strings.TrimSpace(r.Seller.TaxID)), t) {
		bad = append(bad, fmt.Sprintf("开票方税号：档案末位为 %s，票面 %s", t, r.Seller.TaxID))
	}
	if e.BuyerName == "" && e.BuyerTaxID == "" {
		out.Notes = append(out.Notes, "没有设置平台开票信息，未比购买方")
	}
	if e.BuyerName != "" && normName(r.Buyer.Name) != normName(e.BuyerName) {
		bad = append(bad, fmt.Sprintf("购买方：应为「%s」，票面「%s」", e.BuyerName, r.Buyer.Name))
	}
	if t := strings.ToUpper(strings.TrimSpace(e.BuyerTaxID)); t != "" && strings.ToUpper(strings.TrimSpace(r.Buyer.TaxID)) != t {
		bad = append(bad, fmt.Sprintf("购买方税号：应为 %s，票面 %s", t, r.Buyer.TaxID))
	}
	if len(bad) > 0 {
		out.Outcome, out.Reasons = OutcomeMismatched, bad
		return out
	}
	if len(out.Notes) > 0 {
		out.Outcome = OutcomeUnchecked // 缺比对依据：不能当作查验一致直接确认
		return out
	}
	out.Outcome = OutcomeMatched
	return out
}
