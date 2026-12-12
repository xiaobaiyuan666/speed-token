package verification

import (
	"encoding/json"
	"fmt"
	"time"

	"speedtoken/server/internal/platform/enum"
)

// ---- 本模块自有的取值（迁移 20261112000601 的列注释）。对外一律英文码。----

// State 是 verification_reports.state。
type State int16

const (
	StateQueued    State = 1 // 排队（含等待验真 deployment 注册）
	StateRunning   State = 2 // 执行中
	StateFinished  State = 3 // 已完成，verdict 非空
	StateCancelled State = 4 // 已取消（卖家撤回、被卖家申请替换的排队抽检、预算用尽）
	StateError     State = 5 // 平台侧原因未出结论（验真通道不可用等），不影响挂牌状态
)

var stateCodes = map[State]string{StateQueued: "queued", StateRunning: "running", StateFinished: "finished", StateCancelled: "cancelled", StateError: "error"}

func (s State) Code() string { return stateCodes[s] }
func (s State) MarshalJSON() ([]byte, error) {
	c, ok := stateCodes[s]
	if !ok {
		return nil, fmt.Errorf("verification: 未定义的 state %d", s)
	}
	return json.Marshal(c)
}

func (s *State) UnmarshalJSON(b []byte) error {
	var c string
	if err := json.Unmarshal(b, &c); err != nil {
		return err
	}
	v, ok := ParseState(c)
	if !ok {
		return fmt.Errorf("verification: 未知的 state %q", c)
	}
	*s = v
	return nil
}

// ParseState 解析查询参数里的英文码。
func ParseState(code string) (State, bool) {
	for k, v := range stateCodes {
		if v == code {
			return k, true
		}
	}
	return 0, false
}

// Scope 是 verification_reports.scope：这次跑哪些检测项。
type Scope int16

const (
	ScopeFull          Scope = 1 // 全量（上架、全量复验、卖家申请、运营手动）：7 组
	ScopeQuick         Scope = 2 // 快速验真（换 Key、改限速、只改路径）：V0-2、V1、V2、V11、V12；凡含 V1 的范围都加 V17
	ScopeQuickIdentity Scope = 3 // 快速验真 + 指纹项（改上游模型名）：再加 V5、V6、V14、V15
	ScopeIdentity      Scope = 4 // 指纹抽检：V5、V6、V10、V14、V15（每周加一次 V7）
	ScopeMeter         Scope = 5 // 计量抽检：V4、V12
	ScopeOfficialToken Scope = 6 // 官方直连每日分词指纹抽样：只跑 V5
)

var scopeCodes = map[Scope]string{ScopeFull: "full", ScopeQuick: "quick", ScopeQuickIdentity: "quick_identity", ScopeIdentity: "identity", ScopeMeter: "meter", ScopeOfficialToken: "official_tokenizer"}

func (s Scope) Code() string { return scopeCodes[s] }
func (s Scope) MarshalJSON() ([]byte, error) {
	c, ok := scopeCodes[s]
	if !ok {
		return nil, fmt.Errorf("verification: 未定义的 scope %d", s)
	}
	return json.Marshal(c)
}

func (s *Scope) UnmarshalJSON(b []byte) error {
	var c string
	if err := json.Unmarshal(b, &c); err != nil {
		return err
	}
	v, ok := ParseScope(c)
	if !ok {
		return fmt.Errorf("verification: 未知的 scope %q", c)
	}
	*s = v
	return nil
}

// ParseScope 解析英文码。
func ParseScope(code string) (Scope, bool) {
	for k, v := range scopeCodes {
		if v == code {
			return k, true
		}
	}
	return 0, false
}

// Purpose 是 verification_probe_calls.purpose。
const (
	PurposeListing   int16 = 1 // 上架或变更验真
	PurposeSampling  int16 = 2 // 例行抽检（计入 probe_daily_budget）
	PurposeLiveness  int16 = 3 // 探活（计入 probe_daily_budget）
	PurposeSelfTest  int16 = 4 // 卖家自测（不结算）
	PurposeManual    int16 = 5 // 运营或卖家手动、灰区加测（不受日预算限制）
	PurposeAddrCheck int16 = 6 // 每日地址复查（直连）
)

// RuleOverheadIncreased 是附加量明显变大暂停时登记的风控规则码。
const RuleOverheadIncreased = "overhead_increased"

// requester 把 requested_by_type 转成对外的发起方：seller / operator / system。
func requester(t int16) string {
	switch t {
	case enum.ActorUser:
		return "seller"
	case enum.ActorStaff:
		return "operator"
	default:
		return "system"
	}
}

// ---- 检测组与检测项 ----

// Group 是对外展示的 7 个检测组。
type Group string

const (
	GroupAddress     Group = "address"      // 地址安全
	GroupConnect     Group = "connectivity" // 连通性
	GroupStream      Group = "streaming"    // 流式输出
	GroupCapability  Group = "capability"   // 功能声明
	GroupLongContext Group = "long_context" // 长上下文
	GroupIdentity    Group = "identity"     // 模型身份
	GroupMetering    Group = "metering"     // 计量与计费
)

// Groups 是检测组的固定展示顺序。
var Groups = []Group{GroupAddress, GroupConnect, GroupStream, GroupCapability, GroupLongContext, GroupIdentity, GroupMetering}

var groupNames = map[Group]string{
	GroupAddress: "地址安全", GroupConnect: "连通性", GroupStream: "流式输出", GroupCapability: "功能声明",
	GroupLongContext: "长上下文", GroupIdentity: "模型身份", GroupMetering: "计量与计费",
}

// GroupName 返回中文组名。
func GroupName(g Group) string { return groupNames[g] }

// 检测项编号。
const (
	CheckAddress    = "V0-2"
	CheckNonStream  = "V1"
	CheckStream     = "V2"
	CheckLatency    = "V3"
	CheckMeter      = "V4"
	CheckTokenizer  = "V5"
	CheckQuestions  = "V6"
	CheckLongCtx    = "V7"
	CheckFeatures   = "V8"
	CheckRateLimit  = "V9"
	CheckIntegrity  = "V10"
	CheckEngineCost = "V11"
	CheckRespID     = "V12"
	CheckProtocol   = "V14"
	CheckSpeed      = "V15"
	CheckOverhead   = "V17" // 附加提示词实测：流式组结束后立即在内存算出，结果项归计量组展示
	CheckLiveness   = "liveness"
	CheckSelfTest   = "self_test"
	CheckAddrDirect = "address_recheck"
)

// checkGroup 是检测项到展示组的映射。
var checkGroup = map[string]Group{
	CheckAddress: GroupAddress, CheckNonStream: GroupConnect, CheckRateLimit: GroupConnect,
	CheckStream: GroupStream, CheckLatency: GroupStream, CheckFeatures: GroupCapability, CheckLongCtx: GroupLongContext,
	CheckCapability: GroupIdentity, // 能力抽测：只记录，不进 identityChecks（不会灰区）
	CheckTokenizer:  GroupIdentity, CheckQuestions: GroupIdentity, CheckIntegrity: GroupIdentity, CheckProtocol: GroupIdentity, CheckSpeed: GroupIdentity,
	CheckMeter: GroupMetering, CheckEngineCost: GroupMetering, CheckRespID: GroupMetering, CheckOverhead: GroupMetering,
}

// identityChecks 是模型身份组的检测项：只有通过与灰区，没有自动失败。
var identityChecks = map[string]bool{CheckTokenizer: true, CheckQuestions: true, CheckIntegrity: true, CheckProtocol: true, CheckSpeed: true}

// Status 是检测项与检测组的状态。
type Status string

const (
	StPending Status = "pending" // 等待中
	StRunning Status = "running" // 检测中
	StPass    Status = "pass"
	StFail    Status = "fail"
	StGray    Status = "gray"    // 只出现在模型身份组
	StSkipped Status = "skipped" // 本次范围不含、目录未声明、缺基线、前置项失败、超出 token 上限
	StInfo    Status = "info"    // 只记录（V3 延迟基线）
)

// 给卖家看的原因类别（4.5 末段：只给类别，不回显上游原文）。
const (
	ReasonInvalidAddress = "invalid_address"     // 地址不合法（协议、端口、IP 字面量、用户名密码）
	ReasonForbiddenIP    = "forbidden_ip"        // 解析到内网、回环、链路本地或保留地址
	ReasonRedirect       = "redirect"            // 上游返回重定向
	ReasonUnreachable    = "unreachable"         // 无法连接
	ReasonTLS            = "tls_invalid"         // 证书无效
	ReasonAuth           = "auth_failed"         // 鉴权失败（上游 401、403）
	ReasonPayment        = "payment_required"    // 上游 402（额度不足）
	ReasonModelNotFound  = "model_not_found"     // 模型不存在
	ReasonTimeout        = "timeout"             // 超时
	ReasonRateLimited    = "rate_limited"        // 429 过多
	ReasonUpstream       = "upstream_error"      // 上游 5xx 或流中途出错
	ReasonBadResponse    = "bad_response"        // 响应结构不符
	ReasonNoUsage        = "no_usage"            // 不返回 usage
	ReasonTTFT           = "ttft_exceeded"       // 首字延迟超限
	ReasonUsageInflated  = "usage_inflated"      // 上游 usage 高于基线超过容差
	ReasonCostMismatch   = "cost_mismatch"       // 引擎计费与挂牌价不一致
	ReasonDuplicateID    = "duplicate_id"        // 响应 ID 为空或重复
	ReasonFeature        = "feature_unsupported" // 声明支持的功能实际不支持
	ReasonLongContext    = "long_context_failed" // 长上下文答不出
	ReasonIdentity       = "identity_gray"       // 模型一致性存疑
	ReasonBudget         = "token_budget"        // 超出单次验真 token 上限
	ReasonNoBaseline     = "no_baseline"         // 缺少基线，跳过
	ReasonNotDeclared    = "not_declared"        // 目录未声明，跳过
	ReasonPrereqFailed   = "prerequisite_failed" // 前置项失败，跳过
	ReasonChannel        = "channel_unavailable" // 验真通道（验真 deployment）不可用：平台侧原因
	// 附加提示词
	ReasonOverheadIncreased  = "overhead_increased"  // 复测附加量比基线明显变大（变更验真不通过；在售挂牌暂停 pause_reason=overhead）
	ReasonOverheadUnstable   = "overhead_unstable"   // 附加量波动大（只作提示，不判失败）
	ReasonOverheadUnmeasured = "overhead_unmeasured" // 附加量计入（buyer）的挂牌没测出附加量，不能上架
	// 卖家出站代理：V0-2 与每日复查对代理地址再做一次准入检查（platform/proxyaddr）
	ReasonProxyInvalid    = "proxy_invalid"      // 代理地址不合规（类型、端口、域名）
	ReasonProxyForbidden  = "proxy_forbidden"    // 代理地址解析到内网、保留地址或平台自己
	ReasonProxyUnresolved = "proxy_unresolvable" // 代理域名解析不到
	// 经卖家出站代理访问上游失败（egress 反代判的，引擎错误正文带 "egress: <原因>"）：归到代理，不说成「上游服务异常」
	ReasonProxyAuth        = "proxy_auth_failed" // 代理账号或密码不对
	ReasonProxyUnreachable = "proxy_unreachable" // 连不上代理、握手超时或代理暂不可用
	ReasonProxyRefused     = "proxy_refused"     // 代理拒绝转发到上游
)

// reasonText 是原因类别的固定文案（给卖家）。
var reasonText = map[string]string{
	ReasonInvalidAddress: "接口地址不合法", ReasonForbiddenIP: "接口地址解析到不允许的网段", ReasonRedirect: "上游返回了重定向",
	ReasonUnreachable: "无法连接上游", ReasonTLS: "上游证书无效", ReasonAuth: "上游鉴权失败，请检查 Key", ReasonPayment: "上游额度不足",
	ReasonModelNotFound: "上游模型不存在，请检查上游模型名", ReasonTimeout: "上游超时", ReasonRateLimited: "限速测试中触发限流（429）过多，请下调声明的 RPM",
	ReasonUpstream: "上游服务异常", ReasonBadResponse: "响应结构不符合协议", ReasonNoUsage: "上游未返回用量信息",
	ReasonTTFT: "首字延迟超过平台上限", ReasonUsageInflated: "上游返回的用量超出平台计量容差", ReasonCostMismatch: "计费金额与挂牌价不一致",
	ReasonDuplicateID: "响应 ID 为空或重复", ReasonFeature: "声明支持的功能实际不可用", ReasonLongContext: "长上下文测试未通过",
	ReasonIdentity: "模型一致性存疑，已转人工复核", ReasonBudget: "超出单次验真 token 上限，未执行", ReasonNoBaseline: "该模型暂未配置验真标准，未执行",
	ReasonFirstListing: "该模型首次上架，已采集验真基线，转人工复核",
	ReasonNotDeclared:  "目录未声明该能力", ReasonPrereqFailed: "前置检测未通过，未执行", ReasonChannel: "平台验真服务暂不可用，将自动重试",
	ReasonOverheadIncreased: "平台复测发现每次附加提示词明显变大", ReasonOverheadUnstable: "每次附加提示词的长度波动较大",
	ReasonOverheadUnmeasured: "未能测出附加提示词长度，该承担方式需有实测值",
	ReasonProxyInvalid:       "出站代理地址不合规", ReasonProxyForbidden: "出站代理地址解析到不允许的网段", ReasonProxyUnresolved: "出站代理域名无法解析",
	ReasonProxyAuth: "出站代理账号或密码错误", ReasonProxyUnreachable: "无法连接出站代理", ReasonProxyRefused: "出站代理拒绝转发到上游",
}

// ReasonText 返回原因类别的中文说明。
func ReasonText(code string) string { return reasonText[code] }

// suggestions 是失败项的修复建议。
var suggestions = map[string]string{
	ReasonAuth:               "确认 Key 有效且有额度，必要时更换 Key 后重新提交",
	ReasonPayment:            "为上游账号充值后申请重新验真",
	ReasonModelNotFound:      "核对上游模型名是否与中转站一致",
	ReasonRedirect:           "接口地址不能返回重定向，请填写最终地址",
	ReasonForbiddenIP:        "接口地址必须解析到公网地址",
	ReasonRateLimited:        "下调声明的 RPM，或提高上游并发后重新提交",
	ReasonNoUsage:            "确认上游在流式输出结束时返回用量信息",
	ReasonTTFT:               "检查上游排队或网络延迟",
	ReasonUsageInflated:      "检查中转站的用量统计倍率设置",
	ReasonDuplicateID:        "确认上游每次响应的 ID 唯一",
	ReasonFeature:            "确认上游支持所声明的能力（工具调用、JSON 模式、图片输入）；不支持的请在挂牌的「能力声明」里取消勾选后重新验真",
	ReasonLongContext:        "确认上游支持该模型声明的上下文长度",
	ReasonTimeout:            "检查上游可用性后重新提交",
	ReasonUnreachable:        "检查接口地址与网络可达性",
	ReasonUpstream:           "检查上游服务状态后重新提交",
	ReasonOverheadIncreased:  "检查中转站注入的系统提示词是否被加长；恢复后提交说明材料，由运营复核解除",
	ReasonOverheadUnmeasured: "确认上游正常返回用量后重新提交，或改为纯净计费",
	ReasonProxyInvalid:       "在接入配置里重新填写出站代理（类型 http / https / socks5，端口 80、443 或 1024～65535）",
	ReasonProxyForbidden:     "出站代理必须是公网地址，请更换代理",
	ReasonProxyUnresolved:    "检查代理域名的解析，或改填代理的公网 IP",
	ReasonProxyAuth:          "核对出站代理的账号和密码后重新填写",
	ReasonProxyUnreachable:   "确认出站代理在线、地址和端口正确，且允许平台出口访问",
	ReasonProxyRefused:       "确认出站代理允许转发到上游地址的 443 端口",
}

// CheckResult 是一个检测项的结果。Metrics 只有数字和类别，不含题目原文和回答。
type CheckResult struct {
	Code       string         `json:"code"`
	Status     Status         `json:"status"`
	Reason     string         `json:"reason,omitempty"`
	DurationMs int64          `json:"duration_ms"`
	Metrics    map[string]any `json:"metrics,omitempty"`
	// Detail 是只给运营看的原始数据（逐题结果、样本对照）；卖家视图不输出
	Detail any `json:"detail,omitempty"`
}

// GroupResult 是一个检测组的结果（verification_reports.items.groups[组名]）。
type GroupResult struct {
	Status     Status        `json:"status"`
	Reason     string        `json:"reason,omitempty"`
	Summary    string        `json:"summary,omitempty"`
	StartedAt  *time.Time    `json:"started_at,omitempty"`
	FinishedAt *time.Time    `json:"finished_at,omitempty"`
	DurationMs int64         `json:"duration_ms"`
	Checks     []CheckResult `json:"checks"`
	Retested   bool          `json:"retested,omitempty"` // 模型身份组已换题加测一轮
	// Round1 是加测前首轮的结果（只给运营看；对外以加测结果为准）
	Round1 []CheckResult `json:"round1,omitempty"`
}

// Items 是 verification_reports.items 的结构。进行中逐组写入，验真进度接口读它。
type Items struct {
	Groups  map[Group]*GroupResult `json:"groups"`
	Planned []Group                `json:"planned"`         // 本次范围包含的组
	Notes   []string               `json:"notes,omitempty"` // 系统说明（官方直连免指纹检测等）
	// Official 为真：官方直连挂牌，模型身份组只跑 V5（前台显示「官方直连，免模型身份检测」）
	Official bool `json:"official"`
}

func newItems(planned []Group, official bool) *Items {
	it := &Items{Groups: map[Group]*GroupResult{}, Planned: planned, Official: official}
	for _, g := range Groups {
		st := StSkipped
		for _, p := range planned {
			if p == g {
				st = StPending
			}
		}
		it.Groups[g] = &GroupResult{Status: st, Checks: []CheckResult{}}
	}
	if official {
		it.Notes = append(it.Notes, "官方直连，免模型身份检测")
	}
	return it
}

// scopeGroups 返回范围包含的检测组与检测项。
func scopeChecks(s Scope, official bool, withLongCtx bool) []string {
	var out []string
	switch s {
	case ScopeFull:
		out = []string{CheckAddress, CheckNonStream, CheckStream, CheckLatency, CheckOverhead, CheckRespID, CheckEngineCost, CheckMeter,
			CheckFeatures, CheckLongCtx, CheckRateLimit, CheckTokenizer, CheckQuestions, CheckIntegrity, CheckProtocol, CheckSpeed}
	case ScopeQuick:
		out = []string{CheckAddress, CheckNonStream, CheckStream, CheckLatency, CheckOverhead, CheckRespID, CheckEngineCost}
	case ScopeQuickIdentity:
		out = []string{CheckAddress, CheckNonStream, CheckStream, CheckLatency, CheckOverhead, CheckRespID, CheckEngineCost,
			CheckTokenizer, CheckQuestions, CheckProtocol, CheckSpeed}
	case ScopeIdentity:
		out = []string{CheckNonStream, CheckStream, CheckOverhead, CheckTokenizer, CheckQuestions, CheckIntegrity, CheckProtocol, CheckSpeed}
		if withLongCtx {
			out = append(out, CheckLongCtx)
		}
	case ScopeMeter:
		out = []string{CheckNonStream, CheckStream, CheckLatency, CheckOverhead, CheckRespID, CheckMeter}
	case ScopeOfficialToken:
		out = []string{CheckTokenizer}
	}
	if official {
		// 官方直连：模型身份组只跑 V5
		kept := out[:0]
		for _, c := range out {
			if identityChecks[c] && c != CheckTokenizer {
				continue
			}
			kept = append(kept, c)
		}
		out = kept
	}
	return out
}

func groupsOf(checks []string) []Group {
	seen := map[Group]bool{}
	for _, c := range checks {
		seen[checkGroup[c]] = true
	}
	var out []Group
	for _, g := range Groups {
		if seen[g] {
			out = append(out, g)
		}
	}
	return out
}
