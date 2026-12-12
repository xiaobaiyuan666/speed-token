package httpx

import (
	"strings"
	"testing"
)

// 网关报错补改法：推理网关（server/internal/gateway 的推理接口，含 engine 翻译的上游错误）
// 会回给买家、经 errorBody 带出改法的错误码，每个都要有一句改法；help 路径必须是控制台真实存在的路由。
// 网关新增买家可见的错误码时，同步加进 buyerGatewayCodes 与 helpTable。

var buyerGatewayCodes = []Code{
	// 推理接口错误码
	CodeInvalidRequest, CodeInvalidAPIKey, CodeInsufficientBalance, CodeGiftNotApplicable,
	CodeKeyQuotaExceeded, CodeModelNotAllowed, CodeSelfListingNotAllowed, CodeRoutePreferenceConflict,
	CodeModelNotFound, CodeRequestTooLarge, CodeRateLimitExceeded, CodeUpstreamError,
	CodeNoOfficialListing, CodeNoNativeListing, CodeNoCleanListing, CodeNoAvailableChannel, CodeIPNotAllowed,
	// 网关推理接口也会回的通用码：接口路径不存在 / generation 查不到（not_found）。
	// 试调限频、控制台登录失效走 httpx.WriteError、不查本表，不列在这里。
	CodeNotFound,
}

// knownConsoleRoutes 抄自 web/src/router/routes.ts（不含动态段与管理端）；改路由时同步这里。
var knownConsoleRoutes = []string{
	"/login", "/register", "/forgot",
	"/hall", "/me", "/start", "/playground",
	"/buy/keys", "/buy/projects", "/buy/usage", "/buy/routing", "/buy/disputes",
	"/wallet", "/account", "/invite", "/messages",
	"/help", "/help/billing", "/docs", "/trust/methodology", "/price-changes", "/sellers", "/status", "/compare",
}

func TestD73BuyerGatewayCodesHaveFix(t *testing.T) {
	for _, c := range buyerGatewayCodes {
		if strings.TrimSpace(FixHint(c)) == "" {
			t.Errorf("%s：买家可见的网关错误码缺少改法（FixHint 为空）", c)
		}
	}
}

func TestD73HelpPathsAreConsoleRoutes(t *testing.T) {
	known := map[string]bool{}
	for _, p := range knownConsoleRoutes {
		known[p] = true
	}
	for c := range helpTable {
		p := HelpPath(c)
		if p == "" {
			continue
		}
		if !strings.HasPrefix(p, "/") {
			t.Errorf("%s：help 路径 %q 不是以 / 开头的相对路径", c, p)
			continue
		}
		route, _, _ := strings.Cut(p, "?")
		if !known[route] {
			t.Errorf("%s：help 路径 %q 的路由 %q 不在控制台路由表里", c, p, route)
		}
	}
}
