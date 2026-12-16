package market

import (
	"fmt"
	"net/http"
	"strings"
	"time"

	"speedtoken/server/internal/app"
	"speedtoken/server/internal/platform/auth"
	"speedtoken/server/internal/platform/db"
	"speedtoken/server/internal/platform/enum"
	"speedtoken/server/internal/platform/httpx"
	"speedtoken/server/internal/platform/ids"
	"speedtoken/server/internal/platform/settings"
)

// KeyPlaceholder 是调用示例里 Key 的占位符；面板拿到明文（或用户自己的 Key）后替换。
const KeyPlaceholder = "{{SPEEDTOKEN_API_KEY}}"

// QuickBuyKey 是可用 Key 的摘要（只给前缀和后四位）。
type QuickBuyKey struct {
	ID          string           `json:"id"`
	Name        string           `json:"name"`
	Prefix      string           `json:"prefix"`
	Tail        string           `json:"tail"`
	RouteSource enum.RouteSource `json:"route_source"`
	QuotaLimit  *int64           `json:"quota_limit_micros"`
	QuotaUsed   int64            `json:"quota_used_micros"`
	ExpiresAt   *time.Time       `json:"expires_at"`
	LastUsedAt  *time.Time       `json:"last_used_at"`
	Default     bool             `json:"default"`
}

// QuickBuy 是 GET /api/console/hall/quick-buy 的响应（右侧面板）。
type QuickBuy struct {
	ModelCode    string         `json:"model_code"`
	Mode         string         `json:"mode"`        // smart | pinned
	ModelParam   string         `json:"model_param"` // 请求里 model 的写法：智能路由为模型名，指定挂牌为「模型@短码」
	Kind         enum.ModelKind `json:"kind"`        // chat / embedding / rerank；向量、重排的 examples 换成 *_embeddings / *_rerank
	BaseURL      string         `json:"base_url"`    // OpenAI 格式接入地址（…/v1）
	AnthropicURL string         `json:"anthropic_base_url"`

	Listing *PinnedListing `json:"listing"` // 指定挂牌时的挂牌信息

	OfficialOnly       bool        `json:"official_only"`        // 账号级「只用官方直连挂牌」
	OfficialListings   int         `json:"official_listings"`    // 该模型在售官方直连挂牌数（排除本人）
	NoOfficialWarning  bool        `json:"no_official_warning"`  // 开了只用官方直连但没有官方挂牌：请求会 503
	AllowOverhead      bool        `json:"allow_overhead"`       // 账号级「允许附加提示词的挂牌」；SmartRange 按它算
	NoCleanWarning     bool        `json:"no_clean_warning"`     // 没开 allow_overhead，而可命中的挂牌都是附加提示词计入：智能路由会 503 no_clean_listing
	SmartRange         *PriceRange `json:"smart_range"`          // 智能路由可命中挂牌的价格区间（排除本人；按账号级来源偏好）
	SmartRangeAny      *PriceRange `json:"smart_range_any"`      // 不限来源时的区间（面板勾选切换时用）
	SmartRangeOfficial *PriceRange `json:"smart_range_official"` // 只用官方直连时的区间
	PrivacyNoticeCode  *string     `json:"privacy_notice_code"`  // 智能路由且未开只用官方直连：可能命中中转挂牌
	MessagesNative     bool        `json:"messages_native"`      // 有 Anthropic 原生协议的可命中挂牌

	HasKey bool          `json:"has_key"`
	Keys   []QuickBuyKey `json:"keys"`

	CashBalanceMicros         int64 `json:"cash_balance_micros"` // 充值余额（可退 + 转入）
	GiftBalanceMicros         int64 `json:"gift_balance_micros"`
	LowBalanceThresholdMicros int64 `json:"low_balance_threshold_micros"`
	MinBalanceMicros          int64 `json:"min_balance_micros"`
	BalanceEnough             bool  `json:"balance_enough"`
	GiftOnlyWarning           bool  `json:"gift_only_warning"` // 只剩赠送余额而可能命中第三方挂牌（赠送余额仅限自营）
	KYCRequired               bool  `json:"kyc_required"`      // buy_requires_kyc 打开且未实名

	Examples        map[string]string `json:"examples"` // curl_openai、python_openai、typescript_openai、curl_anthropic、python_anthropic、claude_code
	ResponseHeaders []string          `json:"response_headers"`
}

// PinnedListing 是指定挂牌的报价。
type PinnedListing struct {
	ListingID          string         `json:"listing_id"`
	ShortCode          string         `json:"short_code"`
	AssetName          string         `json:"asset_name"`
	SourceTag          enum.SourceTag `json:"source_tag"`
	SelfOperated       bool           `json:"self_operated"`
	PriceInMicrosPerM  int64          `json:"price_in_micros_per_m"`
	PriceOutMicrosPerM int64          `json:"price_out_micros_per_m"`
	PrivacyNoticeCode  *string        `json:"privacy_notice_code"`
	FallbackHeader     string         `json:"fallback_header"` // 失败时改走智能路由一次要加的请求头
	QuoteOverhead                     // 附加提示词公示：buyer 挂牌提示「每次约 ¥x」（指定挂牌不受 allow_overhead 限制）
}

// publicBase 从请求推出对外接入地址（开发环境没有单独的公网域名配置，见 README 跨模块需求）。
// APIBase 是对外推理接入地址（不带 /v1）：配置了 ST_PUBLIC_API_BASE 用它，否则按请求 Host 推出。
// 快速买入面板和 GET /api/console/me 的 api_base_url 共用。
func APIBase(r *http.Request, d *app.Deps) string {
	if d != nil && d.Config != nil && d.Config.PublicAPIBase != "" {
		return d.Config.PublicAPIBase
	}
	return publicBase(r)
}

func publicBase(r *http.Request) string {
	scheme := "https"
	if p := r.Header.Get("X-Forwarded-Proto"); p == "http" || p == "https" {
		scheme = p
	} else if r.TLS == nil {
		scheme = "http"
	}
	host := r.Header.Get("X-Forwarded-Host")
	if host == "" {
		host = r.Host
	}
	if i := strings.IndexByte(host, ','); i >= 0 {
		host = strings.TrimSpace(host[:i])
	}
	if host == "" || strings.ContainsAny(host, "/\\ \"'<>") {
		host = "api.speedtoken.example"
	}
	return scheme + "://" + host
}

// Examples 生成调用示例（调用示例块）。model 为请求里 model 的写法，fallback 为真时多一行 X-ST-Fallback: smart。
func Examples(base, model string, fallback bool) map[string]string {
	return chatExamples(base, model, exampleHeader(fallback, ""))
}

// 示例仅接受平台生成的版本号，不能把用户输入直接插入可执行示例。
type requestHeader struct{ key, value string }

func exampleHeader(fallback bool, priceID string) requestHeader {
	if priceID != "" {
		return requestHeader{"X-ST-Expected-Price", priceID}
	}
	if fallback {
		return requestHeader{"X-ST-Fallback", "smart"}
	}
	return requestHeader{}
}
func (h requestHeader) snippets() (curl, py, ts string) {
	if h.key == "" {
		return
	}
	return fmt.Sprintf(" \\\n  -H '%s: %s'", h.key, h.value),
		fmt.Sprintf("\n    extra_headers={\"%s\": \"%s\"},", h.key, h.value),
		fmt.Sprintf("\n  headers: { '%s': '%s' },", h.key, h.value)
}
func chatExamples(base, model string, h requestHeader) map[string]string {
	fb, fbPy, fbTS := h.snippets()
	k := KeyPlaceholder
	return map[string]string{
		"curl_openai": fmt.Sprintf("curl %s/v1/chat/completions \\\n  -H 'Authorization: Bearer %s' \\\n  -H 'Content-Type: application/json'%s \\\n  -d '{\"model\": \"%s\", \"messages\": [{\"role\": \"user\", \"content\": \"你好\"}]}'",
			base, k, fb, model),
		"python_openai": fmt.Sprintf("from openai import OpenAI\n\nclient = OpenAI(base_url=\"%s/v1\", api_key=\"%s\")\nresp = client.chat.completions.create(\n    model=\"%s\",\n    messages=[{\"role\": \"user\", \"content\": \"你好\"}],%s\n)\nprint(resp.choices[0].message.content)",
			base, k, model, fbPy),
		"typescript_openai": fmt.Sprintf("import OpenAI from 'openai';\n\nconst client = new OpenAI({ baseURL: '%s/v1', apiKey: '%s' });\nconst resp = await client.chat.completions.create({\n  model: '%s',\n  messages: [{ role: 'user', content: '你好' }],\n}, {%s\n});\nconsole.log(resp.choices[0].message.content);",
			base, k, model, fbTS),
		"curl_anthropic": fmt.Sprintf("curl %s/v1/messages \\\n  -H 'x-api-key: %s' \\\n  -H 'anthropic-version: 2023-06-01' \\\n  -H 'Content-Type: application/json'%s \\\n  -d '{\"model\": \"%s\", \"max_tokens\": 1024, \"messages\": [{\"role\": \"user\", \"content\": \"你好\"}]}'",
			base, k, fb, model),
		"python_anthropic": fmt.Sprintf("import anthropic\n\nclient = anthropic.Anthropic(base_url=\"%s\", api_key=\"%s\")\nmsg = client.messages.create(\n    model=\"%s\",\n    max_tokens=1024,\n    messages=[{\"role\": \"user\", \"content\": \"你好\"}],%s\n)\nprint(msg.content[0].text)",
			base, k, model, fbPy),
		"typescript_anthropic": fmt.Sprintf("import Anthropic from '@anthropic-ai/sdk';\n\nconst client = new Anthropic({ baseURL: '%s', apiKey: '%s' });\nconst msg = await client.messages.create({\n  model: '%s',\n  max_tokens: 1024,\n  messages: [{ role: 'user', content: '你好' }],\n}, {%s\n});\nconsole.log(msg.content[0].text);",
			base, k, model, fbTS),
		"claude_code": fmt.Sprintf("export ANTHROPIC_BASE_URL=%s\nexport ANTHROPIC_AUTH_TOKEN=%s\nclaude --model %s", base, k, model),
		// /v1/responses 与 Codex CLI（只走 Responses API）
		"curl_responses": fmt.Sprintf("curl %s/v1/responses \\\n  -H 'Authorization: Bearer %s' \\\n  -H 'Content-Type: application/json'%s \\\n  -d '{\"model\": \"%s\", \"input\": \"你好\"}'",
			base, k, fb, model),
		"codex": CodexExample(base, model),
	}
}

// CodexExample 是 Codex CLI 的接入写法：~/.codex/config.toml 加一个自定义 provider，wire_api = "responses"，
// Key 放环境变量（不写进配置文件）。Codex 只走 /v1/responses。
func CodexExample(base, model string) string {
	return fmt.Sprintf("# ~/.codex/config.toml\nmodel = \"%s\"\nmodel_provider = \"speedtoken\"\n\n[model_providers.speedtoken]\nname = \"SpeedToken\"\nbase_url = \"%s/v1\"\nenv_key = \"SPEEDTOKEN_API_KEY\"\nwire_api = \"responses\"\n\n# 终端里\nexport SPEEDTOKEN_API_KEY=%s\ncodex",
		model, base, KeyPlaceholder)
}

func (h *handlers) quickBuy(w http.ResponseWriter, r *http.Request) error {
	ctx := r.Context()
	uid, ok := auth.UserID(ctx)
	if !ok {
		return httpx.E(httpx.CodeUnauthorized, "请先登录")
	}
	q := r.URL.Query()
	code := strings.TrimSpace(q.Get("model"))
	if code == "" {
		return httpx.BadRequest("缺少 model")
	}
	m, err := publicModel(ctx, h.d.DB, code)
	if err != nil {
		return err
	}
	wts, minS := LoadWeights(ctx, h.d.Settings), MinSamples(ctx, h.d.Settings)
	qc, err := h.cachedQuotes(ctx, m.Code, wts, minS)
	if err != nil {
		return err
	}
	out := QuickBuy{ModelCode: m.Code, Mode: "smart", ModelParam: m.Code, Keys: []QuickBuyKey{},
		ResponseHeaders: []string{"X-ST-Request-Id", "X-ST-Listing", "X-ST-Price-Id", "X-ST-Source", "X-ST-Protocol-Converted", "X-ST-Max-Tokens-Capped"}}
	base := APIBase(r, h.d)
	out.BaseURL, out.AnthropicURL = base+"/v1", base

	var route int16
	err = h.d.DB.QueryRow(ctx, `SELECT route_source, allow_overhead FROM routing_prefs WHERE user_id = $1`, uid).Scan(&route, &out.AllowOverhead)
	if err != nil && !db.IsNoRows(err) {
		return err
	}
	out.OfficialOnly = route == enum.RouteOfficialOnly
	out.SmartRangeAny = smartRange(qc.Rows, uid, false, out.AllowOverhead)
	out.SmartRangeOfficial = smartRange(qc.Rows, uid, true, out.AllowOverhead)
	out.SmartRange = out.SmartRangeAny
	if out.OfficialOnly {
		out.SmartRange = out.SmartRangeOfficial
	}
	// 官方直连挂牌数不看附加提示词偏好（网关先判只用官方直连、再判附加提示词，两种 503 分开提示）
	if r := smartRange(qc.Rows, uid, true, true); r != nil {
		out.OfficialListings = r.Listings
	}
	out.NoOfficialWarning = out.OfficialOnly && out.OfficialListings == 0
	out.NoCleanWarning = !out.NoOfficialWarning && !out.AllowOverhead && out.SmartRange == nil &&
		smartRange(qc.Rows, uid, out.OfficialOnly, true) != nil
	thirdParty := false
	for _, x := range qc.Rows {
		if !smartEligible(x, uid, out.OfficialOnly, out.AllowOverhead) {
			continue
		}
		if x.Protocol == enum.Protocol(enum.ProtocolAnthropic) {
			out.MessagesNative = true
		}
		if !x.SelfOperated {
			thirdParty = true
		}
	}
	if !out.OfficialOnly {
		c := PrivacyNoticeRelay
		out.PrivacyNoticeCode = &c
	}

	fallback := q.Get("fallback") == "smart"
	expected := q.Get("expected_price_id")
	if expected != "" && (fallback || strings.TrimSpace(q.Get("listing")) == "") {
		return httpx.BadRequest("核对价格版本时请指定挂牌并关闭自动换线")
	}
	if short := strings.TrimSpace(q.Get("listing")); short != "" {
		var found *quoteRow
		for i := range qc.Rows {
			if qc.Rows[i].ShortCode == short {
				found = &qc.Rows[i]
				break
			}
		}
		if found == nil {
			return httpx.NotFound("该模型下没有这个在售挂牌")
		}
		if ownsListing(uid, found.SellerID, found.OwnerID) {
			return httpx.E(httpx.CodeSelfListingNotAllowed, "不能调用自己的挂牌；测试自己的挂牌请用「自测」")
		}
		if out.OfficialOnly && found.SourceTag != enum.SourceTag(enum.SourceOfficial) {
			return httpx.E(httpx.CodeRoutePreferenceConflict, "已开启「只用官方直连挂牌」，不能指定中转挂牌")
		}
		if expected != "" && expected != found.PriceID {
			return httpx.Conflict("所选报价已更新，请刷新报价后再试")
		}
		out.Mode, out.ModelParam = "pinned", found.ModelParam
		out.Listing = &PinnedListing{ListingID: found.ListingID, ShortCode: found.ShortCode, AssetName: found.AssetName,
			SourceTag: found.SourceTag, SelfOperated: found.SelfOperated, PriceInMicrosPerM: found.PriceInMicrosPerM,
			PriceOutMicrosPerM: found.PriceOutMicrosPerM, PrivacyNoticeCode: found.PrivacyNoticeCode, FallbackHeader: "X-ST-Fallback: smart",
			QuoteOverhead: found.QuoteOverhead}
		out.PrivacyNoticeCode = found.PrivacyNoticeCode
		out.MessagesNative = found.Protocol == enum.Protocol(enum.ProtocolAnthropic)
		thirdParty = !found.SelfOperated
	} else {
		fallback = false
	}
	header := exampleHeader(fallback, expected)
	out.Examples = chatExamples(base, out.ModelParam, header)
	if expected != "" {
		delete(out.Examples, "claude_code")
		delete(out.Examples, "codex")
	}
	out.Kind = enum.ModelKind(modelKind(m)) // 向量、重排模型换成对应接口的示例
	if ex := embedExamples(base, out.ModelParam, modelKind(m), header); ex != nil {
		out.Examples = ex
	}

	// Key：启用、未过期、模型范围覆盖该模型；默认选最近使用的
	now := h.now()
	rows, err := h.d.DB.Query(ctx, `
		SELECT id, name, key_prefix, key_tail, route_source, quota_limit, quota_used, expires_at, last_used_at
		  FROM api_keys
		 WHERE user_id = $1 AND status = $2 AND (expires_at IS NULL OR expires_at > $3)
		   AND (model_scope IS NULL OR cardinality(model_scope) = 0 OR $4 = ANY (model_scope))
		 ORDER BY last_used_at DESC NULLS LAST, id DESC LIMIT 50`, uid, enum.KeyEnabled, now, m.Code)
	if err != nil {
		return err
	}
	for rows.Next() {
		var k QuickBuyKey
		var id int64
		if err := rows.Scan(&id, &k.Name, &k.Prefix, &k.Tail, &k.RouteSource, &k.QuotaLimit, &k.QuotaUsed, &k.ExpiresAt, &k.LastUsedAt); err != nil {
			rows.Close()
			return err
		}
		k.ID = ids.Format(ids.APIKey, id)
		out.Keys = append(out.Keys, k)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return err
	}
	if len(out.Keys) > 0 {
		out.HasKey, out.Keys[0].Default = true, true
	}

	// 余额与低余额阈值（按该模型 low_balance_threshold 判断 balance_enough）
	var cash, gift int64
	err = h.d.DB.QueryRow(ctx, `SELECT cash_refundable + cash_transferred, gift FROM wallets WHERE user_id = $1`, uid).Scan(&cash, &gift)
	if err != nil && !db.IsNoRows(err) {
		return err
	}
	out.CashBalanceMicros, out.GiftBalanceMicros = cash, gift
	out.LowBalanceThresholdMicros = int64(m.LowBalanceThreshold)
	minBal, _ := h.d.Settings.Int64(ctx, settings.MinBalance)
	out.MinBalanceMicros = minBal
	usable := cash
	if !thirdParty {
		usable += gift // 只会命中自营挂牌时赠送余额可用
	}
	out.BalanceEnough = usable >= out.LowBalanceThresholdMicros && usable >= minBal
	out.GiftOnlyWarning = thirdParty && cash < max(minBal, 1) && gift > 0
	if need, _ := h.d.Settings.Bool(ctx, settings.BuyRequiresKYC); need {
		var kyc int16
		if err := h.d.DB.QueryRow(ctx, `SELECT kyc_type FROM users WHERE id = $1`, uid).Scan(&kyc); err != nil && !db.IsNoRows(err) {
			return err
		}
		out.KYCRequired = kyc == enum.KYCNone
	}
	httpx.OK(w, out)
	return nil
}
