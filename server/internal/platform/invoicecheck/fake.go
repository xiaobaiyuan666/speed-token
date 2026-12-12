package invoicecheck

import (
	"context"
	"strings"
)

// Fake 是开发环境的假查验：不发任何请求，按发票号码的末 4 位模拟结果（其余号码一律「正常」、票面与填写的一致）：
//
//	…0000  作废
//	…9999  红冲
//	…4444  查无此票
//	…5555  服务不可用（模拟渠道超时）
//	…8888  正常，但票面金额、价税合计各比填写的多 1 元（金额不符）
//	…7777  正常，但开票方是另一家公司（开票方不符）
//	…6666  正常，但购买方税号不同（购买方不符）
//
// 「正常」时开票方、购买方取 Query.HintSeller / HintBuyer（假实现没有外部数据）。
type Fake struct{}

// Name 实现 Verifier。
func (Fake) Name() string { return "fake" }

// FakeOtherSeller 是 …7777 返回的开票方。
var FakeOtherSeller = Party{Name: "某某其他科技有限公司", TaxID: "91110000000000777X"}

// Verify 实现 Verifier。
func (Fake) Verify(ctx context.Context, q Query) (Result, error) {
	if err := ctx.Err(); err != nil {
		return Result{Provider: "fake"}, Unavailable(err.Error())
	}
	num := strings.TrimSpace(q.Number)
	tail := num
	if len(num) > 4 {
		tail = num[len(num)-4:]
	}
	r := Result{Provider: "fake", Ref: "fake-" + num, Status: StatusNormal, Seller: q.HintSeller, Buyer: q.HintBuyer,
		Amount: q.Amount, Tax: q.Tax, Total: q.Total, Date: q.Date}
	switch tail {
	case "0000":
		r.Status = StatusVoid
	case "9999":
		r.Status = StatusRed
	case "4444":
		return Result{Provider: "fake", Ref: r.Ref, Status: StatusNotFound}, nil
	case "5555":
		return Result{Provider: "fake"}, Unavailable("模拟查验渠道超时（开发假实现，号码尾号 5555）")
	case "8888":
		r.Amount += 1_000_000
		r.Total += 1_000_000
	case "7777":
		r.Seller = FakeOtherSeller
	case "6666":
		r.Buyer.TaxID = "91110000000000666X"
	}
	return r, nil
}
