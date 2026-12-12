// Package kycprovider 是实名核验渠道的接口、开发环境假实现与生产配置位。
//
// 个人实名走姓名 + 身份证号一致性核验（二要素）；企业实名走工商信息比对（企业名称、统一社会信用代码、法定代表人、登记状态）。
// 业务侧（kyc）只依赖 Verifier；关联检查、同主体多账号拦截、经办人是否法定代表人本人由业务侧判断。
//
// 实现：
//
//	ManualOnly    旧的开发替身：不调用第三方，结果「未调用」（留给测试回调与人工流程用）。
//	Fake          开发环境假实现：不发任何请求，按证件号第 15～17 位模拟结果（见 Fake 注释），返回逐项比对。
//	Vendor        生产配置位（ST_KYC_PROVIDER=vendor）：渠道选定、签约、拿到凭据前 Verify 不建任何网络连接，一律「服务不可用」。
//	Unconfigured  生产没配渠道：一律「服务不可用」，转人工。
//
// 外部服务不可用一律转人工、绝不默认放行（方案第 2 节第 3 条）。
package kycprovider

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"strings"
	"time"

	"speedtoken/server/internal/platform/enum"
)

// Request 是一次核验请求。明文证件号只在内存里传给渠道，不落盘、不写日志。
type Request struct {
	Kind            int16  // enum.IdentityIndividual / enum.IdentityEnterprise
	RealName        string // 个人姓名或企业名称
	IDNo            string // 证件号或统一社会信用代码（明文）
	LegalPerson     string // 企业法定代表人姓名（企业时）
	LegalPersonIDNo string // 企业法定代表人身份证号（企业时，可空；空时法定代表人只比姓名）
	Ref             string // 业务侧对外 ID（kyc_…），渠道回调时带回
}

// Check 是一项比对。Submitted / Registered 只放脱敏值或公开信息（企业名称、登记状态），不放完整证件号。
type Check struct {
	Item       string `json:"item"`  // name / id_no / uscc / legal_person / legal_person_id / reg_status
	Label      string `json:"label"` // 中文名
	Match      bool   `json:"match"`
	Submitted  string `json:"submitted,omitempty"`
	Registered string `json:"registered,omitempty"`
}

// Result 是核验结果。
type Result struct {
	Provider    string  // 渠道名，写 identity_verifications.provider
	ProviderRef string  // 渠道流水号，写 provider_ref
	Outcome     int16   // enum.ProviderNotCalled / ProviderPassed / ProviderFailed，写 provider_result
	Checks      []Check // 逐项比对（企业四项、个人两项）；Outcome 为 Passed 时应全部一致
	Note        string  // 渠道给的说明
}

// AllMatch 表示每一项都一致且至少有一项。
func (r Result) AllMatch() bool {
	if len(r.Checks) == 0 {
		return false
	}
	for _, c := range r.Checks {
		if !c.Match {
			return false
		}
	}
	return true
}

// Verifier 是实名核验渠道。Verify 返回 error 一律按「服务不可用」处理（转人工）。
type Verifier interface {
	Name() string
	Verify(ctx context.Context, req Request) (Result, error)
}

// ErrUnavailable 表示核验服务不可用（未接入、超时、渠道出错）。
var ErrUnavailable = errors.New("kycprovider: 实名核验服务不可用")

// ErrNotConfigured 表示生产环境没有配置实名渠道（也算服务不可用）。
var ErrNotConfigured = fmt.Errorf("%w：生产实名核验渠道尚未接入", ErrUnavailable)

func validKind(k int16) error {
	if k != enum.IdentityIndividual && k != enum.IdentityEnterprise {
		return errors.New("kycprovider: 未知的实名类型")
	}
	return nil
}

// ManualOnly 是旧的开发替身：不调用第三方，结果为「未调用」，交给人工审核。
type ManualOnly struct{}

// Name 实现 Verifier。
func (ManualOnly) Name() string { return "manual" }

// Verify 实现 Verifier。
func (ManualOnly) Verify(_ context.Context, req Request) (Result, error) {
	if err := validKind(req.Kind); err != nil {
		return Result{}, err
	}
	return Result{Provider: "manual", Outcome: enum.ProviderNotCalled}, nil
}

// Unconfigured 是生产没配渠道时的占位：不发请求，一律服务不可用。
type Unconfigured struct{}

// Name 实现 Verifier。
func (Unconfigured) Name() string { return "unconfigured" }

// Verify 实现 Verifier。
func (Unconfigured) Verify(context.Context, Request) (Result, error) {
	return Result{Provider: "unconfigured"}, ErrNotConfigured
}

// Fake 是开发环境的假核验：不发任何请求，按证件号第 15～17 位（身份证顺序码、统一社会信用代码主体码末三位）模拟：
//
//	个人  000 姓名与证件号不一致；555 服务不可用（模拟超时）；其余一致
//	企业  000 企业名称不一致；111 法定代表人不一致；222 登记状态不是存续（注销）；555 服务不可用；其余四项一致
//
// 企业带了法定代表人证件号时多比一项「法定代表人证件号」，按法定代表人证件号同样位置 000 判不一致。
type Fake struct{}

// Name 实现 Verifier。
func (Fake) Name() string { return "fake" }

func seg(s string) string {
	s = strings.ToUpper(strings.TrimSpace(s))
	if len(s) < 17 {
		return ""
	}
	return s[14:17]
}

// Mask 给证件号打码（只留后 4 位），比对项里用。
func Mask(s string) string {
	s = strings.TrimSpace(s)
	if len(s) <= 4 {
		return strings.Repeat("*", len(s))
	}
	return strings.Repeat("*", len(s)-4) + s[len(s)-4:]
}

// Verify 实现 Verifier。
func (Fake) Verify(ctx context.Context, req Request) (Result, error) {
	if err := ctx.Err(); err != nil {
		return Result{Provider: "fake"}, err
	}
	if err := validKind(req.Kind); err != nil {
		return Result{}, err
	}
	code := seg(req.IDNo)
	if code == "555" {
		return Result{Provider: "fake"}, fmt.Errorf("%w（模拟：核验渠道超时，开发假实现，证件号第 15～17 位 555）", ErrUnavailable)
	}
	ref := "fake-" + req.Ref
	if req.Kind == enum.IdentityIndividual {
		ok := code != "000"
		reg := req.RealName
		if !ok {
			reg = "（与证件号登记的姓名不一致）"
		}
		r := Result{Provider: "fake", ProviderRef: ref, Outcome: enum.ProviderPassed, Note: "模拟：姓名与身份证号一致",
			Checks: []Check{
				{Item: "name", Label: "姓名", Match: ok, Submitted: req.RealName, Registered: reg},
				{Item: "id_no", Label: "身份证号", Match: true, Submitted: Mask(req.IDNo), Registered: Mask(req.IDNo)},
			}}
		if !ok {
			r.Outcome, r.Note = enum.ProviderFailed, "模拟：姓名与身份证号不一致（开发假实现，第 15～17 位 000）"
		}
		return r, nil
	}
	regName, regLegal, regStatus := req.RealName, req.LegalPerson, "存续"
	switch code {
	case "000":
		regName = req.RealName + "（登记名称不同）"
	case "111":
		regLegal = "王某某"
	case "222":
		regStatus = "注销"
	}
	checks := []Check{
		{Item: "name", Label: "企业名称", Match: regName == req.RealName, Submitted: req.RealName, Registered: regName},
		{Item: "uscc", Label: "统一社会信用代码", Match: true, Submitted: Mask(req.IDNo), Registered: Mask(req.IDNo)},
		{Item: "legal_person", Label: "法定代表人", Match: regLegal == req.LegalPerson, Submitted: req.LegalPerson, Registered: regLegal},
		{Item: "reg_status", Label: "登记状态", Match: regStatus == "存续", Submitted: "存续", Registered: regStatus},
	}
	if req.LegalPersonIDNo != "" {
		ok := seg(req.LegalPersonIDNo) != "000"
		reg := Mask(req.LegalPersonIDNo)
		if !ok {
			reg = "（与登记的法定代表人证件号不一致）"
		}
		checks = append(checks, Check{Item: "legal_person_id", Label: "法定代表人证件号", Match: ok, Submitted: Mask(req.LegalPersonIDNo), Registered: reg})
	}
	r := Result{Provider: "fake", ProviderRef: ref, Outcome: enum.ProviderPassed, Checks: checks, Note: "模拟：工商信息四项一致"}
	if !r.AllMatch() {
		r.Outcome, r.Note = enum.ProviderFailed, "模拟：工商信息比对有不一致项（开发假实现，统一社会信用代码第 15～17 位 "+code+"）"
	}
	return r, nil
}

// ---- 生产配置位----

// DefaultTimeout 是单次核验的超时。
const DefaultTimeout = 8 * time.Second

// Config 是实名核验渠道配置。ST_KYC_PROVIDER 取 vendor（第三方核验服务商，个人二要素 + 企业工商四要素）或留空（不接）。
// **渠道选定、签约、拿到凭据与出口 IP 白名单之前，Vendor.Verify 不建任何网络连接**，一律返回服务不可用；
// 接入时只改 Verify 的实现（请求走 ST_EGRESS_BIZ_PROXY，与其他第三方一致）。
type Config struct {
	Provider  string        // ST_KYC_PROVIDER
	Endpoint  string        // ST_KYC_ENDPOINT（https://…）
	AppID     string        // ST_KYC_APP_ID
	AppSecret string        // ST_KYC_APP_SECRET 或 ST_KYC_APP_SECRET_FILE（文件优先）
	Timeout   time.Duration // ST_KYC_TIMEOUT_MS，默认 8 秒
	Proxy     string        // ST_EGRESS_BIZ_PROXY
}

// LogValue 让 Config 打日志时不带密钥。
func (c Config) LogValue() slog.Value {
	secret := ""
	if c.AppSecret != "" {
		secret = "[已设置]"
	}
	return slog.GroupValue(slog.String("provider", c.Provider), slog.String("endpoint", c.Endpoint), slog.String("app_id", c.AppID),
		slog.String("app_secret", secret), slog.Duration("timeout", c.Timeout), slog.Bool("proxy", c.Proxy != ""))
}

// String 同样不带密钥。
func (c Config) String() string { return c.LogValue().String() }

// ConfigFromEnv 读配置；缺的、错的一次列全（不发请求）。Provider 为空时返回空配置、nil 错误（表示不接）。
func ConfigFromEnv(env func(string) string) (Config, error) {
	get := func(k string) string { return strings.TrimSpace(env(k)) }
	c := Config{Provider: strings.ToLower(get("ST_KYC_PROVIDER")), Endpoint: get("ST_KYC_ENDPOINT"), AppID: get("ST_KYC_APP_ID"),
		AppSecret: get("ST_KYC_APP_SECRET"), Proxy: get("ST_EGRESS_BIZ_PROXY"), Timeout: DefaultTimeout}
	if c.Provider == "" {
		return c, nil
	}
	if c.Provider != "vendor" {
		return c, fmt.Errorf("ST_KYC_PROVIDER=%q 不对，只能是 vendor 或留空（不接）", c.Provider)
	}
	var errs []error
	if f := get("ST_KYC_APP_SECRET_FILE"); f != "" {
		b, err := os.ReadFile(f)
		if err != nil {
			errs = append(errs, fmt.Errorf("读 ST_KYC_APP_SECRET_FILE 失败：%w", err))
		} else {
			c.AppSecret = strings.TrimSpace(string(b))
		}
	}
	if !strings.HasPrefix(c.Endpoint, "https://") {
		errs = append(errs, errors.New("ST_KYC_ENDPOINT 必填，且必须是 https:// 地址"))
	}
	if c.AppID == "" {
		errs = append(errs, errors.New("缺少 ST_KYC_APP_ID"))
	}
	if c.AppSecret == "" {
		errs = append(errs, errors.New("缺少 ST_KYC_APP_SECRET（或 _FILE）"))
	}
	if ms := get("ST_KYC_TIMEOUT_MS"); ms != "" {
		var v int
		if _, err := fmt.Sscanf(ms, "%d", &v); err != nil || v < 1000 || v > 60000 {
			errs = append(errs, errors.New("ST_KYC_TIMEOUT_MS 取 1000～60000"))
		} else {
			c.Timeout = time.Duration(v) * time.Millisecond
		}
	}
	return c, errors.Join(errs...)
}

// New 按配置构造适配器；Provider 为空返回 Unconfigured。
func New(c Config) Verifier {
	if c.Provider == "vendor" {
		return &Vendor{cfg: c}
	}
	return Unconfigured{}
}

// Live 判断这个适配器此刻能不能真的出核验结果（界面据此写「约 1 分钟」还是「人工审核约 1 个工作日」）。
// 没配、开发替身、服务商只配了还没接入的都算不能；Vendor 接入真实请求后要把这里改成 true。
func Live(v Verifier) bool {
	switch v.(type) {
	case nil, Unconfigured, ManualOnly, *Vendor:
		return false
	}
	return true
}

// Vendor 是第三方核验服务商的配置位（未接入：不发请求）。
type Vendor struct{ cfg Config }

// Name 实现 Verifier。
func (*Vendor) Name() string { return "vendor" }

// Verify 实现 Verifier：接入前一律服务不可用，不建任何网络连接。
func (*Vendor) Verify(context.Context, Request) (Result, error) {
	return Result{Provider: "vendor"}, fmt.Errorf("%w：第三方核验服务尚未开通", ErrUnavailable)
}
