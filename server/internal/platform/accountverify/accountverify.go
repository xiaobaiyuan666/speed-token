// Package accountverify 是收款账户核验渠道的适配器接口、开发环境假实现与生产占位。
//
// 个人卡走银行卡要素核验（户名 + 卡号 + 证件号由渠道比对），企业对公走小额打款回填（渠道向对公账户打一笔随机小额，卖家回填金额）。
// 业务侧（settlement）只依赖 Verifier；比对户名与实名主体（checkHolder）仍由业务侧先做。
//
// 实现：
//
//	Fake          开发环境假实现：不发请求，按账号末 4 位模拟（见 Fake 注释）；企业小额打款视为已回填成功，供 Go 测试与 e2e 用。
//	Unconfigured  生产没接核验渠道：一律「服务不可用」，账户留给财务人工核验（凭证 / 电话）。渠道签约、拿到凭据前生产只用它。
//
// 外部服务不可用一律转人工、绝不默认放行（方案第 2 节第 3 条）。
package accountverify

import (
	"context"
	"errors"
	"strings"
)

// Kind 是账户类型。
type Kind int16

const (
	KindPersonal  Kind = 1 // 个人银行卡：银行卡要素核验
	KindCorporate Kind = 2 // 企业对公账户：小额打款回填
)

// Query 是一次核验的输入。
type Query struct {
	Kind      Kind
	Holder    string // 户名（已与实名主体一致）
	AccountNo string // 账号明文（只在调用时用，不落库、不写日志）
	Bank      string
}

// Outcome 是核验结论（payout_accounts.channel_outcome）。
type Outcome int16

const (
	OutcomeMatched     Outcome = 1 // 一致
	OutcomeMismatched  Outcome = 2 // 户名与账号不一致
	OutcomeBounced     Outcome = 3 // 小额打款退票 / 卡状态异常
	OutcomeUnavailable Outcome = 4 // 服务不可用（未接入、超时、渠道出错）
)

// Text 是中文名。
func (o Outcome) Text() string {
	switch o {
	case OutcomeMatched:
		return "核验一致"
	case OutcomeMismatched:
		return "户名与账号不一致"
	case OutcomeBounced:
		return "打款退票或卡状态异常"
	case OutcomeUnavailable:
		return "核验服务不可用"
	}
	return "未知"
}

// Result 是核验结果。
type Result struct {
	Provider string
	Outcome  Outcome
	Note     string
}

// ErrUnavailable 表示核验服务不可用。
var ErrUnavailable = errors.New("账户核验服务不可用")

// Verifier 是账户核验渠道。Verify 返回 error 一律按「服务不可用」处理。
type Verifier interface {
	Name() string
	Verify(ctx context.Context, q Query) (Result, error)
}

// Check 调核验渠道，把错误归成「服务不可用」。v 为 nil 按未接入处理。
func Check(ctx context.Context, v Verifier, q Query) Result {
	if v == nil {
		v = Unconfigured{}
	}
	r, err := v.Verify(ctx, q)
	if r.Provider == "" {
		r.Provider = v.Name()
	}
	if err != nil {
		note := err.Error()
		return Result{Provider: r.Provider, Outcome: OutcomeUnavailable, Note: note}
	}
	if r.Outcome < OutcomeMatched || r.Outcome > OutcomeUnavailable {
		return Result{Provider: r.Provider, Outcome: OutcomeUnavailable, Note: "核验渠道返回了无法识别的结果"}
	}
	return r
}

// Unconfigured 是生产没接核验渠道时的占位：不发请求，一律服务不可用。
type Unconfigured struct{}

// Name 实现 Verifier。
func (Unconfigured) Name() string { return "unconfigured" }

// Verify 实现 Verifier。
func (Unconfigured) Verify(context.Context, Query) (Result, error) {
	return Result{Provider: "unconfigured"}, errors.New("账户核验渠道还没接入，由财务人工核验")
}

// Fake 是开发环境的假核验：不发任何请求，按账号末 4 位模拟：
//
//	…0000  户名与账号不一致
//	…4444  打款退票（卡状态异常）
//	…5555  服务不可用（模拟渠道超时）
//	其余   一致（企业对公视为小额打款已回填成功）
type Fake struct{}

// Name 实现 Verifier。
func (Fake) Name() string { return "fake" }

// Verify 实现 Verifier。
func (Fake) Verify(ctx context.Context, q Query) (Result, error) {
	if err := ctx.Err(); err != nil {
		return Result{Provider: "fake"}, err
	}
	no := strings.ReplaceAll(strings.TrimSpace(q.AccountNo), " ", "")
	tail := no
	if len(no) > 4 {
		tail = no[len(no)-4:]
	}
	switch tail {
	case "0000":
		return Result{Provider: "fake", Outcome: OutcomeMismatched, Note: "模拟：户名与账号不一致（开发假实现，账号尾号 0000）"}, nil
	case "4444":
		return Result{Provider: "fake", Outcome: OutcomeBounced, Note: "模拟：小额打款退票（开发假实现，账号尾号 4444）"}, nil
	case "5555":
		return Result{Provider: "fake"}, errors.New("模拟：核验渠道超时（开发假实现，账号尾号 5555）")
	}
	note := "模拟：银行卡要素核验一致"
	if q.Kind == KindCorporate {
		note = "模拟：对公小额打款已回填一致"
	}
	return Result{Provider: "fake", Outcome: OutcomeMatched, Note: note}, nil
}
