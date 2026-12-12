// Package invoicecheck 是增值税发票查验的适配器接口、开发环境假实现与生产配置位。
//
// 业务侧（procurement）只依赖 Verifier：输入发票代码 / 号码 / 开票日期 / 金额 / 税额 / 校验码，输出是否查到、发票状态
// （正常 / 作废 / 红冲 / 查无此票）、开票方、购买方、金额税额。比对（与对账单、供应商档案、平台开票信息是否一致）由调用方做。
//
// 实现：
//
//	Fake          开发环境假实现：不发请求，按号码尾号模拟各种结果（见 Fake 的注释），供 Go 测试与 e2e 用。
//	Unconfigured  没配置查验渠道：一律返回 ErrUnavailable（业务按「查验服务不可用」处理：财务人工核对后确认）。
//	ChinaTax      国家税务总局全国增值税发票查验平台（经授权的接口通道）配置位：凭据齐了也不发请求，返回 ErrUnavailable。
//	Vendor        第三方发票查验服务商配置位：同上。
//
// 生产接入（选定渠道、签约、拿到凭据与出口 IP 白名单）之前，ChinaTax / Vendor 的 Verify 不建任何网络连接；
// 接入时只改这两个类型的 Verify，接口与业务侧不变。
package invoicecheck

import (
	"context"
	"errors"
	"time"
)

// Status 是查到的发票状态。
type Status int16

const (
	StatusNormal   Status = 1 // 正常
	StatusVoid     Status = 2 // 作废
	StatusRed      Status = 3 // 红冲（已开红字发票全额冲销）
	StatusNotFound Status = 4 // 查无此票（假票或信息填错）
)

// Text 是中文名。
func (s Status) Text() string {
	switch s {
	case StatusNormal:
		return "正常"
	case StatusVoid:
		return "作废"
	case StatusRed:
		return "红冲"
	case StatusNotFound:
		return "查无此票"
	}
	return "未知"
}

// Query 是一次查验的输入。金额单位微元（与系统其他金额一致），适配器按渠道要求换算成元、两位小数。
type Query struct {
	Code      string    // 发票代码（10 或 12 位；数电票没有，留空）
	Number    string    // 发票号码（8 位，数电票 20 位）
	Date      time.Time // 开票日期（北京时间日期）
	Amount    int64     // 不含税金额
	Tax       int64     // 税额
	Total     int64     // 价税合计
	CheckCode string    // 校验码后 6 位（普票要；专票可空）

	// 以下两项只给开发假实现回显用（真实渠道按发票本身返回、忽略它们）：假实现没有外部数据，
	// 查验「正常」时开票方、购买方按调用方期望的值返回，让比对逻辑能走通。
	HintSeller Party
	HintBuyer  Party
}

// Party 是开票方或购买方。
type Party struct {
	Name  string `json:"name"`
	TaxID string `json:"tax_id"`
}

// Result 是查验结果（查到的发票票面信息）。Status = StatusNotFound 时其余字段为空。
type Result struct {
	Provider string    `json:"provider"` // 适配器名
	Ref      string    `json:"ref"`      // 渠道流水号（有的话）
	Status   Status    `json:"status"`
	Seller   Party     `json:"seller"`
	Buyer    Party     `json:"buyer"`
	Amount   int64     `json:"amount_micros"`
	Tax      int64     `json:"tax_micros"`
	Total    int64     `json:"total_micros"`
	Date     time.Time `json:"date"`
}

// ErrUnavailable 表示查验服务不可用（未配置、超时、渠道出错、额度用完）：业务允许财务人工核对后确认。
var ErrUnavailable = errors.New("发票查验服务不可用")

// UnavailableError 带原因的不可用错误（errors.Is(err, ErrUnavailable) 为真）。
type UnavailableError struct{ Reason string }

func (e *UnavailableError) Error() string { return "发票查验服务不可用：" + e.Reason }
func (e *UnavailableError) Unwrap() error { return ErrUnavailable }

// Unavailable 构造带原因的不可用错误。
func Unavailable(reason string) error { return &UnavailableError{Reason: reason} }

// Verifier 是发票查验渠道。实现须并发安全；Verify 返回的 error 一律按「服务不可用」处理
// （渠道明确告知查无此票的，返回 Status = StatusNotFound、err = nil）。
type Verifier interface {
	Name() string
	Verify(ctx context.Context, q Query) (Result, error)
}

// Unconfigured 是没配置查验渠道时的占位：不发请求，一律服务不可用。
type Unconfigured struct{}

// Name 实现 Verifier。
func (Unconfigured) Name() string { return "unconfigured" }

// Verify 实现 Verifier。
func (Unconfigured) Verify(context.Context, Query) (Result, error) {
	return Result{Provider: "unconfigured"}, Unavailable("未接入发票查验服务，请人工查验")
}
