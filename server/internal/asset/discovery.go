package asset

import (
	"context"
	"crypto/tls"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"strings"
	"syscall"
	"time"

	"github.com/jackc/pgx/v5"

	"speedtoken/server/internal/app"
	"speedtoken/server/internal/catalog"
	"speedtoken/server/internal/platform/audit"
	"speedtoken/server/internal/platform/crypto"
	"speedtoken/server/internal/platform/db"
	"speedtoken/server/internal/platform/enum"
	"speedtoken/server/internal/platform/ids"
	"speedtoken/server/internal/platform/proxyaddr"
)

// 快速上架第一步的模型发现（只有它和每日地址复查由 probe 经上游出站代理直连卖家地址）。
// 直连客户端不跟随重定向（遇 3xx 判失败，(4)）；建连时再校验一次解析出的 IP（开发环境没有出站代理时的兜底）；
// 探针请求的限制为建连 5 秒、TLS 5 秒、首字节 30 秒、总时长 120 秒、响应体 2 MB。
// 回显给卖家的只有错误类别（4.5 末段），不回显上游响应原文。

// 连通性错误类别。
const (
	ErrCatAuth        = "auth_failed"       // 鉴权失败（401、403）
	ErrCatTimeout     = "timeout"           // 超时
	ErrCatTLS         = "tls_error"         // 证书无效
	ErrCatRedirect    = "redirect"          // 返回了重定向
	ErrCatUnreachable = "unreachable"       // 无法连接
	ErrCatForbiddenIP = "address_forbidden" // 解析到内网或保留地址
	ErrCatNotFound    = "not_found"         // 接口不存在（404）
	ErrCatUpstream    = "upstream_error"    // 上游返回错误
	ErrCatKey         = "key_unavailable"   // Key 无法读取（已销毁等）
	ErrCatProxy       = "proxy_failed"      // 经卖家出站代理失败（egress 反代回 X-ST-Egress-Reason）
)

// proxyReasonMessage 是 egress 反代失败原因给卖家的文案（不回显代理地址与上游内容）。
var proxyReasonMessage = map[string]string{
	"proxy_auth_failed":   "出站代理连接失败：代理账号或密码不对",
	"proxy_unreachable":   "出站代理连接失败：无法连接代理，或握手超时",
	"proxy_refused":       "出站代理连接失败：代理拒绝转发到上游",
	"proxy_forbidden":     "出站代理地址解析到内网或保留地址，不能使用",
	"proxy_unavailable":   "出站代理暂不可用，请稍后重新检测",
	"upstream_redirect":   "该地址跳转到了不允许的地址",
	"upstream_tls_failed": "经出站代理连接上游时证书校验失败",
}

// egressReasonHeader 与 egress.ReasonHeader 相同（asset 不 import egress）。
const egressReasonHeader = "X-St-Egress-Reason"

var errCatMessage = map[string]string{
	ErrCatAuth: "鉴权失败：Key 无效或没有权限", ErrCatTimeout: "连接超时", ErrCatTLS: "证书无效",
	ErrCatRedirect: "该地址跳转到了不允许的地址", ErrCatUnreachable: "无法连接", ErrCatForbiddenIP: "该地址解析到内网或保留地址，不能上架",
	ErrCatNotFound: "接口不存在，请检查地址路径", ErrCatUpstream: "上游返回错误", ErrCatKey: "Key 已失效，请重新填写",
}

// DiscoveredModel 是上游模型列表里的一项与目录的匹配结果。
type DiscoveredModel struct {
	UpstreamModel string  `json:"upstream_model"`
	ModelCode     *string `json:"model_code"` // 自动匹配到的平台模型；null 表示目录里没有
	DisplayName   *string `json:"display_name"`
	Listable      bool    `json:"listable"` // 匹配到的模型可以上架（启用；向量、重排须已有基线）
	// BaselinePending：匹配到的对话模型还没有验真基线，上架走「首个上架采集」（转人工审核）
	BaselinePending bool `json:"baseline_pending"`
	// MatchedBy：exact（与模型名或别名相同）| normalized（去掉写法差异后唯一对上，界面标「按名称推断」）；没对上为空（catalog.Matcher）
	MatchedBy string `json:"matched_by,omitempty"`
	// Suggestions：没对上时按名称相近给的候选（最多 3 个），卖家一键确认
	Suggestions []catalog.MatchCandidate `json:"suggestions,omitempty"`
}

// DiscoveryResult 是发现任务的结果（asset_probe_tasks.result）。
type DiscoveryResult struct {
	Address           string            `json:"address"`      // pass / fail
	Connectivity      string            `json:"connectivity"` // pass / fail
	ErrorCategory     *string           `json:"error_category"`
	ErrorMessage      string            `json:"error_message,omitempty"`
	LatencyMS         int64             `json:"latency_ms"`
	ModelsListed      bool              `json:"models_listed"` // 读到了模型列表（读不到不算失败，第二步手工填）
	Models            []DiscoveredModel `json:"models"`
	ModelCount        int               `json:"model_count"`
	MatchedCount      int               `json:"matched_count"`
	AnthropicNative   *bool             `json:"anthropic_native"` // 顺带探测 Anthropic 原生接口的结果
	SuggestedProtocol string            `json:"suggested_protocol"`
	CheckedAt         time.Time         `json:"checked_at"`
}

// probeClient 构造不跟随重定向的直连客户端。dial 不为空时改拨该地址（开发白名单）；否则建连时校验 IP。
func probeClient(proxy string, dial string, dev bool) *http.Client {
	d := &net.Dialer{Timeout: 5 * time.Second}
	if !dev {
		d.Control = func(network, address string, _ syscall.RawConn) error {
			host, _, err := net.SplitHostPort(address)
			if err != nil {
				return err
			}
			a, err := netip.ParseAddr(host)
			if err != nil || ForbiddenIP(a.Unmap()) {
				return errForbiddenIP
			}
			return nil
		}
	}
	tr := &http.Transport{
		TLSHandshakeTimeout:   5 * time.Second,
		ResponseHeaderTimeout: 30 * time.Second,
		TLSClientConfig:       &tls.Config{MinVersion: tls.VersionTLS12},
		MaxIdleConns:          0,
		DisableKeepAlives:     true,
		DialContext: func(ctx context.Context, network, addr string) (net.Conn, error) {
			if dial != "" {
				addr = dial
			}
			return d.DialContext(ctx, network, addr)
		},
	}
	if proxy != "" && !dev {
		if u, err := url.Parse(proxy); err == nil {
			tr.Proxy = http.ProxyURL(u)
			// 经代理时由代理做 IP 校验；本地 Control 看到的是代理地址，不再校验
			d.Control = nil
		}
	}
	return &http.Client{
		Timeout:   120 * time.Second,
		Transport: tr,
		CheckRedirect: func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}
}

var errForbiddenIP = errors.New("forbidden ip")

func classify(err error) string {
	var ne net.Error
	var ce *tls.CertificateVerificationError
	switch {
	case errors.Is(err, errForbiddenIP):
		return ErrCatForbiddenIP
	case errors.As(err, &ce), strings.Contains(err.Error(), "x509:"), strings.Contains(err.Error(), "tls:"):
		return ErrCatTLS
	case errors.As(err, &ne) && ne.Timeout(), errors.Is(err, context.DeadlineExceeded):
		return ErrCatTimeout
	}
	return ErrCatUnreachable
}

// modelsURL 返回 /v1/models 的地址：base 已以 /v1 结尾时直接拼 /models。
func modelsURL(base string) string {
	b := strings.TrimRight(base, "/")
	if strings.HasSuffix(b, "/v1") {
		return b + "/models"
	}
	return b + "/v1/models"
}

type modelList struct {
	Data []struct {
		ID string `json:"id"`
	} `json:"data"`
}

// egressFail 是经 egress 反代时 egress 自己判的失败（响应头带原因码）；不是上游的应答。
type egressFail struct{ reason string }

func (e *egressFail) Error() string { return "egress: " + e.reason }

func fetchModels(ctx context.Context, c *http.Client, u string, hdr http.Header) (int, []string, time.Duration, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
	if err != nil {
		return 0, nil, 0, err
	}
	req.Header = hdr
	start := time.Now()
	resp, err := c.Do(req)
	if err != nil {
		return 0, nil, time.Since(start), err
	}
	defer resp.Body.Close()
	lat := time.Since(start)
	if reason := resp.Header.Get(egressReasonHeader); reason != "" && resp.StatusCode >= 400 {
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 64<<10))
		return resp.StatusCode, nil, lat, &egressFail{reason: reason}
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, 2<<20))
	if err != nil {
		return resp.StatusCode, nil, lat, err
	}
	if resp.StatusCode != http.StatusOK {
		return resp.StatusCode, nil, lat, nil
	}
	var ml modelList
	if json.Unmarshal(body, &ml) != nil {
		return resp.StatusCode, nil, lat, nil
	}
	var out []string
	seen := map[string]bool{}
	for _, m := range ml.Data {
		id := strings.TrimSpace(m.ID)
		if id != "" && len(id) <= 200 && !seen[id] {
			seen[id] = true
			out = append(out, id)
		}
		if len(out) >= 500 {
			break
		}
	}
	return resp.StatusCode, out, lat, nil
}

// Discover 对一个资产做连通与模型发现（probe 进程）。key 用完由调用方清零。
func Discover(ctx context.Context, q db.Querier, c *http.Client, baseURL string, protocol int16, key string, now time.Time) DiscoveryResult {
	res := DiscoveryResult{Address: "pass", Connectivity: "fail", Models: []DiscoveredModel{}, CheckedAt: now,
		SuggestedProtocol: enum.Protocol(protocol).Code()}
	fail := func(cat string) DiscoveryResult {
		res.ErrorCategory, res.ErrorMessage = &cat, errCatMessage[cat]
		if cat == ErrCatForbiddenIP || cat == ErrCatRedirect {
			res.Address = "fail"
		}
		return res
	}
	u := modelsURL(baseURL)
	oh := http.Header{"Authorization": {"Bearer " + key}, "Accept": {"application/json"}, "User-Agent": {"SpeedToken-Probe/1"}}
	ah := http.Header{"X-Api-Key": {key}, "Anthropic-Version": {"2023-06-01"}, "Accept": {"application/json"}, "User-Agent": {"SpeedToken-Probe/1"}}
	first, second := oh, ah
	if protocol == enum.ProtocolAnthropic {
		first, second = ah, oh
	}
	status, models, lat, err := fetchModels(ctx, c, u, first)
	res.LatencyMS = lat.Milliseconds()
	var ef *egressFail
	if errors.As(err, &ef) {
		r := fail(ErrCatProxy)
		if m := proxyReasonMessage[ef.reason]; m != "" {
			r.ErrorMessage = m
		}
		if ef.reason == "upstream_redirect" {
			cat := ErrCatRedirect
			r.ErrorCategory, r.Address = &cat, "fail"
		}
		if ef.reason == "proxy_forbidden" {
			r.Address = "fail"
		}
		return r
	}
	if err != nil {
		return fail(classify(err))
	}
	switch {
	case status >= 300 && status < 400:
		return fail(ErrCatRedirect)
	case status == 401 || status == 403:
		return fail(ErrCatAuth)
	case status >= 500:
		return fail(ErrCatUpstream)
	}
	// 连通：有 HTTP 应答且不是鉴权失败。404 等说明列表接口不可用，第二步手工填模型名（不算失败）
	res.Connectivity = "pass"
	if status == http.StatusOK && models != nil {
		res.ModelsListed = true
	}
	// 顺带探测另一种协议的模型列表（Anthropic 原生 /v1/models 用 x-api-key + anthropic-version）
	st2, models2, _, err2 := fetchModels(ctx, c, u, second)
	native := false
	if protocol == enum.ProtocolAnthropic {
		native = status == http.StatusOK
	} else if err2 == nil && st2 == http.StatusOK {
		for _, m := range models2 {
			if strings.Contains(strings.ToLower(m), "claude") {
				native = true
				break
			}
		}
	}
	res.AnthropicNative = &native
	if !res.ModelsListed && err2 == nil && st2 == http.StatusOK && models2 != nil {
		models, res.ModelsListed = models2, true
	}
	mt, err := catalog.LoadMatcher(ctx, q)
	if err != nil {
		mt = nil
	}
	for _, m := range models {
		dm := DiscoveredModel{UpstreamModel: m}
		if matchDiscovered(ctx, q, mt, &dm) {
			res.MatchedCount++
		}
		res.Models = append(res.Models, dm)
	}
	res.ModelCount = len(res.Models)
	return res
}

// RunDiscovery 是 asset.discovery（probe 进程）：领取待执行的检测任务并执行。
// purpose = 2 的恢复检测跑同一个 Discover，再按结果恢复挂牌或保持暂停（applyResume）。
func RunDiscovery(ctx context.Context, d *app.Deps) error {
	now := nowOf(d)
	type task struct {
		id, asset, seller int64
		purpose           int16
		attempt           int
		listings          []int64
	}
	var tasks []task
	err := db.InTx(ctx, d.DB, func(tx pgx.Tx) error {
		rows, err := tx.Query(ctx, `SELECT id, asset_id, seller_id, purpose, attempts+1, COALESCE(listing_ids, '{}') FROM asset_probe_tasks
			WHERE status = $1 OR (status = $2 AND lease_until < $3) ORDER BY created_at LIMIT 10 FOR UPDATE SKIP LOCKED`, ProbePending, ProbeRunning, now)
		if err != nil {
			return err
		}
		tasks = tasks[:0]
		for rows.Next() {
			var t task
			if err := rows.Scan(&t.id, &t.asset, &t.seller, &t.purpose, &t.attempt, &t.listings); err != nil {
				rows.Close()
				return err
			}
			tasks = append(tasks, t)
		}
		rows.Close()
		if err := rows.Err(); err != nil {
			return err
		}
		for _, t := range tasks {
			if _, err := tx.Exec(ctx, `UPDATE asset_probe_tasks SET status = $2, attempts = attempts + 1, lease_until = $3 WHERE id = $1`,
				t.id, ProbeRunning, now.Add(3*time.Minute)); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		return err
	}
	for _, t := range tasks {
		res, ferr := runOneDiscovery(ctx, d, t.asset, now)
		status := ProbeDone
		if ferr != nil {
			status = ProbeFailed
			cat := ErrCatKey
			res = DiscoveryResult{Address: "pass", Connectivity: "fail", ErrorCategory: &cat, ErrorMessage: errCatMessage[cat], Models: []DiscoveredModel{}, CheckedAt: now}
			// 恢复检测：除 Key 已销毁外，检测本身出错是平台侧故障（解密、审计、出站反代等），不归咎卖家的 Key
			if t.purpose == ProbePurposeResume && !errors.Is(ferr, ErrKeyDestroyed) {
				res.ErrorCategory, res.ErrorMessage = nil, resumePlatformErrMsg
			}
			d.Log.Error("asset: discovery failed", "asset", ids.Format(ids.Asset, t.asset), "err", ferr)
		}
		var outcome []byte
		if t.purpose == ProbePurposeResume {
			outcome = marshalOutcome(applyResume(ctx, d, t.id, t.asset, t.seller, t.listings, t.attempt, res, ferr))
		}
		b, _ := json.Marshal(res)
		if _, err := d.DB.Exec(ctx, `UPDATE asset_probe_tasks SET status = $2, result = $3, outcome = $4, finished_at = $5, lease_until = NULL WHERE id = $1 AND status=$6 AND attempts=$7`,
			t.id, status, b, outcome, nowOf(d), ProbeRunning, t.attempt); err != nil {
			return err
		}
	}
	return nil
}

func runOneDiscovery(ctx context.Context, d *app.Deps, assetID int64, now time.Time) (DiscoveryResult, error) {
	a, err := GetAsset(ctx, d.DB, assetID, false)
	if err != nil {
		return DiscoveryResult{}, err
	}
	key, err := OpenUpstreamKey(ctx, d.DB, d.Opener, assetID, false)
	if err != nil {
		return DiscoveryResult{}, err
	}
	defer crypto.Zero(key)
	if err := audit.Write(ctx, d.DB, audit.Entry{ActorType: enum.ActorSystem, Action: "kms.decrypt", ObjectType: "asset",
		ObjectID: ids.Format(ids.Asset, assetID), After: map[string]any{"purpose": string(crypto.PurposeUpstreamKey), "use": "discovery"}}); err != nil {
		return DiscoveryResult{}, err
	}
	// 解析一次再校验（预检之后 DNS 可能已变），开发白名单除外
	chk := checkerFor(ctx, d)
	ep, err := chk.Check(ctx, a.BaseURL)
	if err != nil {
		var ae *AddrError
		cat := ErrCatUnreachable
		if errors.As(err, &ae) && (ae.Category == AddrPrivate || ae.Category == AddrPlatform) {
			cat = ErrCatForbiddenIP
		}
		r := DiscoveryResult{Address: "fail", Connectivity: "fail", ErrorCategory: &cat, ErrorMessage: errCatMessage[cat], Models: []DiscoveredModel{}, CheckedAt: now}
		if ae != nil && ae.Category != AddrPrivate && ae.Category != AddrPlatform {
			r.ErrorMessage = ae.Message
		}
		return r, nil
	}
	dctx, cancel := context.WithTimeout(ctx, 2*time.Minute)
	defer cancel()
	if a.HasProxy() {
		// 配了卖家出站代理：经 egress 反代（f 槽位）访问上游，不走 CONNECT、也不走开发白名单的直拨捷径（开发环境也要真的经过代理）。
		// 地址里带 proxy_rev（槽位段 f<rev>）：egress 缓存里没有这个版本的路由时先补拉（草稿刚换了代理就重新检测）。
		base, err := localReverseBase(d, a, proxyaddr.SlotFormal, a.BaseURL)
		if err != nil {
			return DiscoveryResult{}, err
		}
		c := reverseClient()
		return recordGaps(ctx, d, a.SellerID, Discover(dctx, d.DB, c, base, a.Protocol, string(key), now), now), nil
	}
	proxy := ""
	if d.Config != nil {
		proxy = d.Config.EgressUpstreamProxy
	}
	c := probeClient(proxy, ep.DialAddr, ep.Dev)
	res := Discover(dctx, d.DB, c, a.BaseURL, a.Protocol, string(key), now)
	return recordGaps(ctx, d, a.SellerID, res, now), nil
}

// recordGaps 把这次检测里上游列出、目录没有、也没有候选的模型名记进目录缺口（只读汇总，记失败只写日志、不影响检测结果）。
func recordGaps(ctx context.Context, d *app.Deps, sellerID int64, res DiscoveryResult, now time.Time) DiscoveryResult {
	var names []string
	for _, m := range res.Models {
		// 有「可能是」候选的（如 mock-gpt-4o → GPT-4o）多半就是目录里的模型、只是写法不同，
		// 先不记缺口，免得目录缺口待办里堆满这类名字；卖家确认没有对应、点「申请加入目录」时照常记入。
		if m.ModelCode == nil && len(m.Suggestions) == 0 {
			names = append(names, m.UpstreamModel)
		}
	}
	if len(names) == 0 {
		return res
	}
	if err := catalog.RecordGaps(ctx, d.DB, sellerID, names, now); err != nil && d.Log != nil {
		d.Log.Warn("asset: record catalog gaps failed", "seller", ids.Format(ids.User, sellerID), "err", err)
	}
	return res
}

// matchDiscovered 把上游模型名对应到平台统一模型名（catalog.Matcher：精确 → 去掉写法差异后唯一对上），填可否上架；
// 对不上时给候选。mt 为 nil（读目录失败）时只按模型名、别名精确匹配。返回是否对上。
func matchDiscovered(ctx context.Context, q db.Querier, mt *catalog.Matcher, dm *DiscoveredModel) bool {
	code, how := "", "exact"
	if mt != nil {
		code, how = mt.Match(dm.UpstreamModel)
	}
	if code == "" && mt == nil {
		code = dm.UpstreamModel
	}
	if code == "" {
		dm.Suggestions = mt.Suggest(dm.UpstreamModel, 3)
		return false
	}
	var name string
	var baseline *string
	var catStatus, kind int16
	err := q.QueryRow(ctx, `SELECT model_code, display_name, baseline_version, status, kind FROM models_catalog
		WHERE model_code = lower($1) OR lower($1) = ANY (aliases) LIMIT 1`, code).Scan(&code, &name, &baseline, &catStatus, &kind)
	if err != nil {
		return false
	}
	dm.ModelCode, dm.DisplayName, dm.MatchedBy = &code, &name, how
	hasBase := baseline != nil && *baseline != ""
	embed := kind == enum.ModelEmbedding || kind == enum.ModelRerank
	dm.Listable = catStatus == enum.CatalogEnabled && (hasBase || !embed)
	dm.BaselinePending = dm.Listable && !hasBase
	return true
}
