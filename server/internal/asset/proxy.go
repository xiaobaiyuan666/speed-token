package asset

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/netip"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	"speedtoken/server/internal/app"
	"speedtoken/server/internal/platform/audit"
	"speedtoken/server/internal/platform/db"
	"speedtoken/server/internal/platform/enum"
	"speedtoken/server/internal/platform/httpx"
	"speedtoken/server/internal/platform/ids"
	"speedtoken/server/internal/platform/proxyaddr"
	"speedtoken/server/internal/platform/redisx"
	"speedtoken/server/internal/platform/sealbox"
)

// 卖家自配出站代理。
//
// 链路：配了代理的资产不再走 CONNECT 隧道，LiteLLM（deployment 的 api_base）、probe 与 worker 的 Go 客户端把请求明文发给
// egress 的反代地址 /x/<资产>/<槽位>/<上游路径>，egress 按路由表（GET /internal/egress/routes）经卖家代理与上游建立 TLS。
// 槽位 f 是正式配置，p 是待生效变更的验真流量（换代理、换 Key、换地址期间），两者互不影响。
//
// 凭证：api 只持有 egress 的公钥（ST_EGRESS_SEAL_PUBLIC），把 {scheme, host, port, user, pass} 封装成 proxy_sealed 存库
// （AAD 绑定资产，platform/sealbox）；明文列只有类型、主机、端口与「是否配了账号」。凭证永不落明文、不进审计详情、
// 不进错误信息、不回显（界面只显示「已配置账号」）。官方端点也允许配代理（直挂官方 Key 需要境外出口是主要场景）。

// proxyInput 是卖家填写的代理：url（scheme://[user:pass@]host:port）与分栏字段二选一。
type proxyInput struct {
	URL      string `json:"url"`
	Scheme   string `json:"scheme"`
	Host     string `json:"host"`
	Port     int    `json:"port"`
	Username string `json:"username"`
	Password string `json:"password"`
}

// proxyOp 是一次请求对代理的操作。
type proxyOp int

const (
	proxyKeep  proxyOp = iota // 字段缺省：不改（新资产 = 不配）
	proxyClear                // null：去掉代理
	proxySet                  // 对象：配置 / 更换
)

// decodeProxyField 区分 JSON 里的缺省、null 与对象。
func decodeProxyField(raw json.RawMessage) (proxyOp, *proxyInput, error) {
	s := strings.TrimSpace(string(raw))
	switch {
	case s == "":
		return proxyKeep, nil, nil
	case s == "null":
		return proxyClear, nil, nil
	}
	var in proxyInput
	dec := json.NewDecoder(strings.NewReader(s))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&in); err != nil {
		return 0, nil, httpx.BadRequest("proxy 格式不对：填 url，或 scheme、host、port（可带 username、password）")
	}
	return proxySet, &in, nil
}

// devProxyHostsOverride 让测试替换开发假代理白名单。
var devProxyHostsOverride map[string]bool

// proxyPolicy 按配置构造代理准入规则：禁止网段 + 平台出口 / 入口 IP；开发假代理白名单只在非生产生效。
func proxyPolicy(d *app.Deps) proxyaddr.Policy {
	var p proxyaddr.Policy
	if d.Config == nil {
		return p
	}
	for _, s := range strings.Split(d.Config.EgressPublicIPs+","+d.Config.PlatformIngressIPs, ",") {
		if a, err := netip.ParseAddr(strings.TrimSpace(s)); err == nil {
			p.PlatformIPs = append(p.PlatformIPs, a.Unmap())
		}
	}
	if d.Config.IsDev() {
		p.DevHosts = proxyaddr.ParseDevHosts(d.Config.DevProxyHosts)
		if devProxyHostsOverride != nil {
			p.DevHosts = devProxyHostsOverride
		}
	}
	return p
}

// resolveProxy 解析、规范化并校验代理地址（解析全部 A / AAAA 过禁止网段）。错误一律是固定中文文案的 400，
// 不回显输入（里面可能有密码）；指向内网的提交与上游地址共用同账号计数告警。
func resolveProxy(ctx context.Context, d *app.Deps, uid int64, in *proxyInput) (proxyaddr.Addr, error) {
	pol := proxyPolicy(d)
	var a proxyaddr.Addr
	var err error
	if strings.TrimSpace(in.URL) != "" {
		if in.Scheme != "" || in.Host != "" || in.Port != 0 || in.Username != "" || in.Password != "" {
			return a, httpx.BadRequest("代理地址填 url，或分栏填写类型、主机、端口，二选一")
		}
		a, err = pol.Parse(in.URL)
	} else {
		a, err = pol.FromParts(in.Scheme, in.Host, in.Port, in.Username, in.Password)
	}
	if err == nil {
		_, err = pol.Validate(ctx, a)
	}
	var pe *proxyaddr.Error
	if errors.As(err, &pe) {
		if pe.Code == proxyaddr.CodeForbidden && d.Redis != nil {
			n, cerr := redisx.CountWindow(ctx, d.Redis, redisx.Key("asset", "ssrf", ids.Encode(uid)), time.Hour)
			if cerr == nil && n >= 5 && d.Log != nil {
				d.Log.Warn("asset: 同一账号短时间内多次提交内网或保留地址", "user", ids.Format(ids.User, uid), "count", n, "kind", "proxy")
			}
		}
		return a, httpx.BadRequest(pe.Message)
	}
	return a, err
}

// sealProxy 用 egress 公钥封装代理配置（AAD 绑定资产）。没配公钥时 503：平台未开放出站代理。
func sealProxy(d *app.Deps, assetID int64, a proxyaddr.Addr) ([]byte, error) {
	if d.Config == nil || strings.TrimSpace(d.Config.EgressSealPublic) == "" {
		return nil, httpx.E(httpx.CodeUnavailable, "平台暂未开放出站代理配置")
	}
	pub, err := sealbox.ParsePublicKey(d.Config.EgressSealPublic)
	if err != nil {
		return nil, errors.New("asset: ST_EGRESS_SEAL_PUBLIC 不合规")
	}
	pt, err := a.Secret()
	if err != nil {
		return nil, err
	}
	defer clear(pt)
	return sealbox.Seal(pub, pt, proxyaddr.SealAAD(ids.Format(ids.Asset, assetID)))
}

// sealedProxy 是一份封装好的代理配置（只有展示用的明文字段与密文）。
type sealedProxy struct {
	Scheme  int16
	Host    string
	Port    int
	UserSet bool
	Sealed  []byte
	Display string // 脱敏形式 scheme://host:port[ (auth)]，审计与日志用
}

func newSealedProxy(d *app.Deps, assetID int64, a proxyaddr.Addr) (*sealedProxy, error) {
	b, err := sealProxy(d, assetID, a)
	if err != nil {
		return nil, err
	}
	return &sealedProxy{Scheme: int16(a.Scheme), Host: a.Host, Port: a.Port, UserSet: a.HasAuth(), Sealed: b, Display: a.String()}, nil
}

// proxyDisplay 返回资产正式代理的脱敏形式（审计用）；没有代理返回 nil。
func proxyDisplay(a *Asset) any {
	if !a.HasProxy() {
		return nil
	}
	return displayOf(*a.ProxyScheme, *a.ProxyHost, *a.ProxyPort, a.ProxyUserSet)
}

func displayOf(scheme int16, host string, port int, user bool) string {
	a := proxyaddr.Addr{Scheme: proxyaddr.Scheme(scheme), Host: host, Port: port}
	if user {
		a.User = "-" // 只用来让 String() 带上「(auth)」，不是真实用户名
	}
	return a.String()
}

// ---- 反代地址 ----

// reverseSlot 返回资产这次请求应走的反代槽位；空串表示不走代理（照旧 CONNECT 隧道）。
// verify 为真且资产有待生效变更时按待生效配置：换代理看新代理（去掉代理则直连），换 Key、换地址沿用正式代理，都走 p 槽位。
func reverseSlot(a *Asset, verify bool) string {
	if verify && a.PendingKind != nil {
		if a.PendingProxy() {
			return proxyaddr.SlotPending
		}
		return ""
	}
	if a.HasProxy() {
		return proxyaddr.SlotFormal
	}
	return ""
}

// routeRev 是反代地址槽位段里的路由版本号（与 GET /internal/egress/routes 的 rev 同值）：f 为 proxy_rev，
// p 为 pending_version_id（每次待生效变更唯一）。egress 按 (资产, 槽位, 版本号) 精确命中，缓存里没有就补拉。
func routeRev(a *Asset, slot string) int64 {
	if slot == proxyaddr.SlotPending && a.PendingVersionID != nil {
		return *a.PendingVersionID
	}
	return int64(a.ProxyRev)
}

// engineEgressBase 是写进 deployment 的反代前缀（ST_EGRESS_REVERSE_BASE_ENGINE + /x/<资产>/<槽位><版本号>）；不走代理返回空串。
// 版本号写进 api_base：正式代理 / 地址切换、每次待生效变更都会让 api_base 变化，LiteLLM 发出的流量（不带任何提示头）也能让 egress 精确命中。
func engineEgressBase(d *app.Deps, a *Asset, verify bool) (string, error) {
	slot := reverseSlot(a, verify)
	if slot == "" {
		return "", nil
	}
	if d.Config == nil || d.Config.EgressReverseBaseEngine == "" {
		return "", errors.New("asset: 资产配了出站代理，但没有配置 ST_EGRESS_REVERSE_BASE_ENGINE")
	}
	return proxyaddr.ReversePrefix(d.Config.EgressReverseBaseEngine, ids.Format(ids.Asset, a.ID), slot, routeRev(a, slot)), nil
}

// localReverseBase 返回 probe / worker 的 Go 客户端访问该资产上游用的地址（ST_EGRESS_REVERSE_BASE_LOCAL 反代 + 上游 base 的路径）。
func localReverseBase(d *app.Deps, a *Asset, slot, baseURL string) (string, error) {
	if d.Config == nil || d.Config.EgressReverseBaseLocal == "" {
		return "", errors.New("asset: 资产配了出站代理，但没有配置 ST_EGRESS_REVERSE_BASE_LOCAL")
	}
	return proxyaddr.ViaReverse(proxyaddr.ReversePrefix(d.Config.EgressReverseBaseLocal, ids.Format(ids.Asset, a.ID), slot, routeRev(a, slot)), baseURL)
}

// reverseClient 是经 egress 反代访问上游的客户端：目标是平台内网的 egress（不做 IP 校验，安全检查在 egress），
// 不跟随重定向（egress 已把上游 3xx 改写为 502），超时与直连发现一致。
func reverseClient() *http.Client {
	tr := http.DefaultTransport.(*http.Transport).Clone()
	tr.Proxy = nil
	tr.DisableKeepAlives = true
	tr.ResponseHeaderTimeout = 30 * time.Second
	return &http.Client{Timeout: 120 * time.Second, Transport: tr,
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
}

// ---- 展示 ----

// ProxyView 是代理配置的对外形式（接入配置、管理端资产页）：不含凭证，只说是否配了账号。
// 失败统计（近 24 小时 egress 记的代理失败记录条数与最近原因）只在资产详情里查。条数是 egress_denied_logs 的行数，
// egress 对同一 (host, port, ip, reason) 5 秒内只写一行，所以不等于失败请求数（失败请求数看 listing_stats_5m）。
type ProxyView struct {
	Scheme         enum.ProxyScheme `json:"scheme"`
	Host           string           `json:"host"`
	Port           int              `json:"port"`
	AuthConfigured bool             `json:"auth_configured"`
	Failures24h    *int64           `json:"failures_24h,omitempty"`
	LastFailure    *string          `json:"last_failure_reason,omitempty"`
	LastFailureAt  *time.Time       `json:"last_failure_at,omitempty"`
}

func proxyViewOf(scheme *int16, host *string, port *int, user bool) *ProxyView {
	if scheme == nil || host == nil || port == nil {
		return nil
	}
	return &ProxyView{Scheme: enum.ProxyScheme(*scheme), Host: *host, Port: *port, AuthConfigured: user}
}

// proxyFailReasons 是 egress 反代模式里与代理链路相关的失败原因（egress_denied_logs.reason）。
var proxyFailReasons = []string{"proxy_forbidden", "proxy_unreachable", "proxy_auth_failed", "proxy_refused", "proxy_unavailable",
	"upstream_redirect", "upstream_tls_failed"}

// fillProxyFailures 填资产详情的近 24 小时代理失败次数与最近原因（查 egress_denied_logs，egress 按路由写 asset_id、槽位与版本号）。
// 正式代理只统计 f 槽位、版本号等于当前 proxy_rev 的记录；待生效的新代理只统计 p 槽位、版本号等于 pending_version_id 的记录。
// 这样换代理验真失败（新代理 Y 的失败）不会显示在仍在服务的正式代理 X 名下，换代理生效后旧代理的失败也不会算到新代理头上；
// 没带槽位的旧记录（本修正之前写的）不计入。
func fillProxyFailures(ctx context.Context, q db.Querier, o *AssetDTO, assetID int64, now time.Time) {
	pv := pendingProxyOf(o.PendingChange)
	if o.Proxy == nil && pv == nil {
		return
	}
	var proxyRev int64
	var pendingVer *int64
	if err := q.QueryRow(ctx, `SELECT proxy_rev, pending_version_id FROM assets WHERE id = $1`, assetID).Scan(&proxyRev, &pendingVer); err != nil {
		return
	}
	fill := func(v *ProxyView, slot int16, rev int64) {
		var n int64
		var reason *string
		var at *time.Time
		err := q.QueryRow(ctx, `SELECT count(*), (array_agg(reason ORDER BY created_at DESC))[1], max(created_at)
			FROM egress_denied_logs WHERE asset_id = $1 AND route_slot = $2 AND route_rev = $3 AND created_at >= $4 AND reason = ANY($5)`,
			assetID, slot, rev, now.Add(-24*time.Hour), proxyFailReasons).Scan(&n, &reason, &at)
		if err == nil {
			v.Failures24h, v.LastFailure, v.LastFailureAt = &n, reason, at
		}
	}
	if o.Proxy != nil {
		fill(o.Proxy, enum.RouteSlotFormal, proxyRev)
	}
	if pv != nil && pendingVer != nil {
		fill(pv, enum.RouteSlotPending, *pendingVer)
	}
}

func pendingProxyOf(p *pendingDTO) *ProxyView {
	if p == nil {
		return nil
	}
	return p.Proxy
}

// ---- 换代理 ----

type changeProxyReq struct {
	Proxy json.RawMessage `json:"proxy"` // 对象 = 配置或更换；null = 去掉代理
}

// PUT /api/console/sell/assets/{id}/proxy：配置、更换或去掉出站代理。
//   - 资产下没有审核中、在售、暂停的挂牌（草稿）：直接改，并重新做第一步检测（经新代理）；
//   - 有审核中的挂牌：409（参照 change-base-url）；
//   - 有在售、暂停的挂牌：写待生效列（pending_kind = 5 proxy_change），生成资产版本与审核单，走快速验真（ScopeQuick：V0-2 含代理地址检查、
//     V1、V2、V3），不需要人工审核；验真流量走 p 槽位、正式流量继续走 f 槽位；通过后 ApplyPendingChange 搬列、proxy_rev + 1、
//     挂牌入队 deployment.upsert（api_base 在直连与反代之间切换）。
func changeProxy(d *app.Deps) http.Handler {
	return httpx.Handle(func(w http.ResponseWriter, r *http.Request) error {
		ctx := r.Context()
		aid, err := httpx.PathID(r, "id", ids.Asset)
		if err != nil {
			return err
		}
		var req changeProxyReq
		if err := httpx.ReadJSON(w, r, &req, 8<<10); err != nil {
			return err
		}
		op, in, err := decodeProxyField(req.Proxy)
		if err != nil {
			return err
		}
		if op == proxyKeep {
			return httpx.BadRequest("请填写 proxy（对象为配置或更换代理，null 为去掉代理）")
		}
		uid, now := uidOf(ctx), nowOf(d)
		var sp *sealedProxy
		if op == proxySet {
			addr, err := resolveProxy(ctx, d, uid, in)
			if err != nil {
				return err
			}
			if sp, err = newSealedProxy(d, aid, addr); err != nil {
				return err
			}
		}
		var resp changeResp
		var view *ProxyView
		err = db.InTx(ctx, d.DB, func(tx pgx.Tx) error {
			var err error
			resp, view, err = changeProxyTx(ctx, tx, aid, uid, op, sp, now)
			return err
		})
		if err != nil {
			return err
		}
		httpx.OK(w, changeProxyResp{changeResp: resp, Proxy: view, ProxyCleared: op == proxyClear})
		return nil
	})
}

// changeProxyTx 是换代理的事务体（PUT /assets/{id}/proxy 与上游平台「修改地址或代理」共用）。op 为 proxyClear 或 proxySet；
// sp 是按本资产封装好的新代理（去掉时为 nil）。
func changeProxyTx(ctx context.Context, tx pgx.Tx, aid, uid int64, op proxyOp, sp *sealedProxy, now time.Time) (changeResp, *ProxyView, error) {
	resp := changeResp{AssetID: ids.Format(ids.Asset, aid), ReviewIDs: []string{}}
	var view *ProxyView
	a, err := GetAsset(ctx, tx, aid, true)
	if err != nil || a.SellerID != uid {
		return resp, view, httpx.NotFound("资产不存在")
	}
	resp.KeyMasked, resp.BaseHost = maskKey(a.KeyFingerprint), a.BaseHost
	if a.PendingKind != nil {
		return resp, view, httpx.Conflict("该资产已有待生效的变更，等它验真结束后再操作")
	}
	if op == proxyClear && !a.HasProxy() {
		return resp, view, httpx.BadRequest("当前没有配置出站代理")
	}
	live, reviewing, err := liveCounts(ctx, tx, aid)
	if err != nil {
		return resp, view, err
	}
	if reviewing > 0 {
		return resp, view, httpx.Conflict("资产下有审核中的挂牌，请先撤回或等审核结束")
	}
	after := map[string]any{"proxy": nil}
	if sp != nil {
		after["proxy"] = sp.Display
		view = &ProxyView{Scheme: enum.ProxyScheme(sp.Scheme), Host: sp.Host, Port: sp.Port, AuthConfigured: sp.UserSet}
	}
	if live == 0 {
		if err := setFormalProxy(ctx, tx, aid, sp, now); err != nil {
			return resp, view, err
		}
		tid, err := enqueueProbe(ctx, tx, aid, uid, now)
		if err != nil {
			return resp, view, err
		}
		s := ids.Format(ProbeTaskKind, tid)
		resp.Mode, resp.TaskID = "direct", &s
	} else {
		na := *a
		na.ProxyRev = a.ProxyRev + 1
		na.ProxyScheme, na.ProxyHost, na.ProxyPort, na.ProxyUserSet = nil, nil, nil, false
		if sp != nil {
			na.ProxyScheme, na.ProxyHost, na.ProxyPort, na.ProxyUserSet = &sp.Scheme, &sp.Host, &sp.Port, sp.UserSet
		}
		snap, err := snapshotFor(ctx, tx, &na, "proxy_change")
		if err != nil {
			return resp, view, err
		}
		vid, err := newVersion(ctx, tx, aid, uid, snap, now)
		if err != nil {
			return resp, view, err
		}
		var scheme, port any
		var host any
		var sealed []byte
		userSet := false
		if sp != nil {
			scheme, host, port, sealed, userSet = sp.Scheme, sp.Host, sp.Port, sp.Sealed, sp.UserSet
		}
		if _, err := tx.Exec(ctx, `UPDATE assets SET pending_kind = $2, pending_full = false, pending_version_id = $3,
			pending_proxy_scheme = $4, pending_proxy_host = $5, pending_proxy_port = $6, pending_proxy_user_set = $7,
			pending_proxy_sealed = $8, pending_proxy_clear = $9, pending_requested_at = $10 WHERE id = $1`,
			aid, enum.ReviewProxyChange, vid, scheme, host, port, userSet, sealed, sp == nil, now); err != nil {
			return resp, view, err
		}
		rids, err := startPending(ctx, tx, aid, vid, uid, enum.ReviewProxyChange, false, now)
		if err != nil {
			return resp, view, err
		}
		s := ids.Format(ids.AssetVersion, vid)
		resp.Mode, resp.AssetVersionID, resp.ReviewIDs = "pending", &s, rids
	}
	after["mode"] = resp.Mode
	return resp, view, audit.Write(ctx, tx, audit.Entry{Action: "asset.proxy_change", ObjectType: "asset", ObjectID: resp.AssetID,
		Before: map[string]any{"proxy": proxyDisplay(a)}, After: after})
}

type changeProxyResp struct {
	changeResp
	Proxy        *ProxyView `json:"proxy"`         // 新代理（不含凭证）；去掉代理时为 null
	ProxyCleared bool       `json:"proxy_cleared"` // 本次是去掉代理
}

// setFormalProxy 直接改正式代理列（草稿资产、第一步重新检测）；sp 为 nil 表示去掉。proxy_rev 每次加一。
func setFormalProxy(ctx context.Context, q db.Querier, assetID int64, sp *sealedProxy, now time.Time) error {
	var scheme, host, port any
	var sealed []byte
	userSet := false
	if sp != nil {
		scheme, host, port, sealed, userSet = sp.Scheme, sp.Host, sp.Port, sp.Sealed, sp.UserSet
	}
	_, err := q.Exec(ctx, `UPDATE assets SET proxy_scheme = $2, proxy_host = $3, proxy_port = $4, proxy_user_set = $5, proxy_sealed = $6,
		proxy_rev = proxy_rev + 1, updated_at = $7 WHERE id = $1`, assetID, scheme, host, port, userSet, sealed, now)
	return err
}
