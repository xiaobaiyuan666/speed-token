package httpx

import (
	"os"
	"strings"
)

// 错误处理入口：推理接口错误体的 help 字段给控制台相对路径，用量明细与请求 ID 查询给一句处理建议。
// help 是本平台扩展字段，OpenAI、Anthropic 的错误体都没有同名字段，SDK 会忽略它；没有对应页面的错误码不给 help。
// help_url：同一页面的完整地址（ST_PUBLIC_WEB_BASE + help），开发者在终端里拿到可直接打开；没配主站地址时不给。
// 路径与 web 路由一一对应（web/src/router/routes.ts），改路由时同步这里。

type helpEntry struct {
	path string // 控制台相对路径；空 = 不给 help
	fix  string // 一句处理方法
}

var helpTable = map[Code]helpEntry{
	CodeInvalidAPIKey:           {"/buy/keys", "请检查 API Key 是否正确（以 sk-st- 开头、复制完整、前后无空格；重置后旧值立即失效）、是否已停用或过期，可在「API Key」页启用或新建"},
	CodeInsufficientBalance:     {"/wallet?action=recharge", "余额不足或账户欠款，请充值后重试；退款结算完成后自动恢复"},
	CodeGiftNotApplicable:       {"/wallet?action=recharge", "赠送余额只能用于平台自营挂牌，充值后可使用全部挂牌"},
	CodeKeyQuotaExceeded:        {"/buy/keys", "该 API Key 额度已用尽，请在「API Key」页调整额度或更换 API Key"},
	CodeModelNotAllowed:         {"/buy/keys", "该 API Key 未包含此模型，请在「API Key」页调整可用模型"},
	CodeSelfListingNotAllowed:   {"/hall", "不能调用自己的挂牌，请更换挂牌或去掉「@短码」使用智能路由"},
	CodeRoutePreferenceConflict: {"/buy/routing?adv=1", "指定的挂牌与路由配置冲突，请调整路由配置或更换挂牌"},
	CodeModelNotFound:           {"/hall", "模型名不正确或挂牌已下架，请在模型列表中复制正确的模型名"},
	CodeRequestTooLarge:         {"", "请求体过大，请缩短输入或分批请求"},
	CodeInvalidRequest:          {"", "请求参数有误（如缺少 model、max_tokens 超过模型上限），请按错误提示修改"},
	CodeRateLimitExceeded:       {"/buy/keys", "请求频率或并发超出限制，请降低频率；余额较低时并发会受限，充值后恢复"},
	CodeIPNotAllowed:            {"/buy/keys", "调用方 IP 不在该 API Key 的白名单内，请在「API Key」页添加"},
	CodeUpstreamError:           {"/buy/usage?status=failed", "上游服务暂时异常，未扣费，请稍后重试或更换挂牌"},
	// 网关按设置来源改写 help（Key 级 → /buy/keys?edit=<id>，项目级 → /buy/projects，账号级 → 本表），这里是账号级与查询页的默认值
	CodeNoOfficialListing:  {"/buy/routing?adv=1", "已开启「只用官方直连」，该模型暂无官方直连挂牌，请在设置处（API Key 的来源偏好、项目或路由配置）改为不限来源，或稍后重试"},
	CodeNoNativeListing:    {"/hall", "该模型暂无 Anthropic 原生协议挂牌，请改用 /v1/chat/completions"},
	CodeNoCleanListing:     {"/buy/routing?adv=1", "该模型仅有附加提示词由买家承担的挂牌，请在「路由配置」的高级设置中允许此类挂牌，或指定挂牌"},
	CodeNoAvailableChannel: {"/hall", "该模型暂无可用挂牌，请稍后重试或更换模型"},
	// 内容安全：输入被拦截不计费，输出中途被拦截按实际用量计费；误判凭请求 ID 申请人工复核
	CodeContentBlocked:          {"/buy/usage", "内容未通过内容安全检查，请修改后重试；如有异议，可凭请求 ID 申请人工复核"},
	CodeContentCheckUnavailable: {"", "内容安全检查服务暂时不可用，请求未转发、未扣费，请稍后重试"},
	// 网关报错补处理方法：推理网关会回给买家、原来只说结果的通用码 not_found
	//（推理接口路径不存在、/v1/generation 查不到这把 Key 的请求），错误体经 gateway errorBody 带出 help。
	// too_many_requests（试调限频）、unauthorized（控制台接口登录失效）走 httpx.WriteError，不查本表，
	// 且这两个码全平台共用，不在这里写只对试调成立的处理方法；下一步写在各自的 message 里。
	CodeNotFound: {"/start", "接口地址或请求 ID 不正确，请在「快速开始」核对接入地址与接口路径；仅可查询该 API Key 发起的请求"},
}

// HelpPath 返回错误码对应的控制台相对路径（推理接口错误体的 help 字段）；没有返回空串。
func HelpPath(c Code) string { return helpTable[c].path }

// HelpURL 把 help 相对路径拼成主站完整地址（ST_PUBLIC_WEB_BASE，如 https://www.example.com）；路径为空、没配主站地址或配的不是 http(s) 地址时返回空串。
func HelpURL(path string) string {
	if path == "" || !strings.HasPrefix(path, "/") {
		return ""
	}
	base := strings.TrimRight(strings.TrimSpace(os.Getenv("ST_PUBLIC_WEB_BASE")), "/")
	if !strings.HasPrefix(base, "https://") && !strings.HasPrefix(base, "http://") {
		return ""
	}
	return base + path
}

// FixHint 返回错误码对应的一句处理方法；没有返回空串。
func FixHint(c Code) string { return helpTable[c].fix }
