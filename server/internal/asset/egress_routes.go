package asset

import (
	"crypto/sha256"
	"encoding/hex"
	"net"
	"net/http"
	"net/url"
	"path"
	"sort"
	"strconv"
	"strings"
	"time"

	"speedtoken/server/internal/app"
	"speedtoken/server/internal/platform/enum"
	"speedtoken/server/internal/platform/httpx"
	"speedtoken/server/internal/platform/ids"
)

// GET /internal/egress/routes：egress 反向代理模式的路由表。
// 配了卖家出站代理的资产，LiteLLM / probe / worker 不走 CONNECT，而是把请求明文发给 egress 的 /x/<资产>/<槽位>/<上游路径>，
// egress 按 (资产, 槽位) 查本表 → 解封代理配置 → 经卖家代理与上游建立 TLS → 转发。
//
// 每项 {asset, slot, origin, base_path, rev, sealed}：
//   - slot f（正式）：资产配了代理（proxy_sealed 非空），且在册（有验真中、待审核、在售、暂停的挂牌）或是 24 小时内的草稿
//     （与 allowlist 的 asset、draft 分支口径一致）。origin、base_path 取正式地址。
//   - slot p（待生效）：资产有待生效变更（pending_kind 非空），且待生效配置下仍走代理：换代理（kind 5）取 pending_proxy_*，
//     「去掉代理」（pending_proxy_clear）则没有 p 槽位，验真流量直连；换 Key、换地址（kind 3、4）沿用正式代理，origin 取待生效地址。
//     验真流量走 p、正式流量走 f，互不影响。
//   - 过渡期 f 路由（egress_retired_routes）：正式代理或配了代理的资产正式地址切换生效时，旧的 f 路由（旧 proxy_rev、旧 origin、旧密文）
//     再保留 retiredRouteGrace（挂牌引擎同步没追上时顺延，最长 retiredRouteMax）。LiteLLM 多进程切到新 api_base 之前，
//     旧地址 /x/<资产>/f<旧版本号> 的正式流量继续走旧代理 / 旧 origin（去掉代理时也不会 404）。
//   - sealed 是 egress 公钥封装的 {scheme, host, port, user, pass}（platform/sealbox，AAD = proxyaddr.SealAAD(asset)），本接口与 api 都解不开；
//   - rev 是路由版本号，也写在反代地址的槽位段里（proxyaddr.SlotSegment）：f 为 proxy_rev（正式代理或正式地址每变一次加一），
//     p 为 pending_version_id（每次待生效变更唯一，放弃后再提交、kind 3/4 之后紧接 kind 5 都不会重复）。egress 按 (资产, 槽位, rev) 精确命中，
//     缓存里没有就补拉，所以不会把上一次待生效变更或切换前的路由当成新的。
//
// 与 allowlist 一样用 r.Internal（无鉴权，只在内网监听）：响应里没有明文代理地址与凭证。带版本号：?version= 或 If-None-Match 一致时回 304。

type egressRoute struct {
	Asset    string `json:"asset"`     // ast_…
	Slot     string `json:"slot"`      // f 正式 / p 待生效
	Origin   string `json:"origin"`    // https://host:port（端口总是写出）
	BasePath string `json:"base_path"` // 上游 base URL 的路径（无则空串），只用于排障
	Rev      int64  `json:"rev"`
	Sealed   []byte `json:"sealed"` // JSON 里是 base64
}

type routesResp struct {
	Version     string        `json:"version"`
	GeneratedAt time.Time     `json:"generated_at"`
	Routes      []egressRoute `json:"routes"`
}

// routeOrigin 由 base_url 与 host、port 列拼 origin 与 base_path。base_url 的 scheme 原样带出（开发环境可能是 http），
// 是否接受由 egress 判（反代模式只连 https 上游）。
func routeOrigin(baseURL, host string, port int) (origin, basePath string) {
	scheme := "https"
	if u, err := url.Parse(baseURL); err == nil {
		if u.Scheme != "" {
			scheme = strings.ToLower(u.Scheme)
		}
		if p := u.EscapedPath(); p != "" && p != "/" {
			basePath = path.Clean("/" + strings.TrimLeft(p, "/"))
		}
	}
	if port == 0 {
		port = 443
	}
	return scheme + "://" + net.JoinHostPort(host, strconv.Itoa(port)), basePath
}

// 过渡期 f 路由的保留时长：至少 retiredRouteGrace；资产有挂牌引擎同步没追上时顺延，但最长 retiredRouteMax。
const (
	retiredRouteGrace = 10 * time.Minute
	retiredRouteMax   = time.Hour
)

func egressRoutes(d *app.Deps) http.Handler {
	return httpx.Handle(func(w http.ResponseWriter, r *http.Request) error {
		ctx := r.Context()
		now := nowOf(d)
		rows, err := d.DB.Query(ctx, `
			SELECT a.id, 'f', a.base_url, a.base_host, a.base_port, a.proxy_rev::bigint, a.proxy_sealed
			  FROM assets a
			 WHERE a.deleted_at IS NULL AND a.proxy_sealed IS NOT NULL
			   AND (EXISTS (SELECT 1 FROM listings l WHERE l.asset_id = a.id AND l.status IN ($1, $2, $3, $4))
			        OR (a.updated_at > $5 AND NOT EXISTS (SELECT 1 FROM listings l WHERE l.asset_id = a.id AND l.status NOT IN ($6, $7))))
			UNION ALL
			SELECT r.asset_id, 'f', r.base_url, r.base_host, r.base_port, r.rev, r.sealed
			  FROM egress_retired_routes r JOIN assets a ON a.id = r.asset_id
			 WHERE a.deleted_at IS NULL AND NOT (a.proxy_sealed IS NOT NULL AND a.proxy_rev = r.rev)
			   AND (r.expires_at > $9
			        OR (r.retired_at > $10 AND EXISTS (SELECT 1 FROM listings l WHERE l.asset_id = r.asset_id AND l.status IN ($3, $4)
			                                             AND l.engine_synced_version < l.version)))
			UNION ALL
			SELECT a.id, 'p', COALESCE(a.pending_base_url, a.base_url), COALESCE(a.pending_base_host, a.base_host),
			       COALESCE(a.pending_base_port, a.base_port), a.pending_version_id,
			       CASE WHEN a.pending_kind = $8 THEN a.pending_proxy_sealed ELSE a.proxy_sealed END
			  FROM assets a
			 WHERE a.deleted_at IS NULL AND a.pending_kind IS NOT NULL
			   AND (CASE WHEN a.pending_kind = $8 THEN a.pending_proxy_sealed ELSE a.proxy_sealed END) IS NOT NULL`,
			enum.ListingVerifying, enum.ListingPendingReview, enum.ListingListed, enum.ListingPaused, now.Add(-24*time.Hour),
			enum.ListingDraft, enum.ListingRejected, enum.ReviewProxyChange, now, now.Add(-retiredRouteMax))
		if err != nil {
			return err
		}
		defer rows.Close()
		out := routesResp{GeneratedAt: now, Routes: []egressRoute{}}
		for rows.Next() {
			var (
				id                  int64
				slot, baseURL, host string
				port                int
				rev                 int64
				sealed              []byte
			)
			if err := rows.Scan(&id, &slot, &baseURL, &host, &port, &rev, &sealed); err != nil {
				return err
			}
			origin, bp := routeOrigin(baseURL, host, port)
			out.Routes = append(out.Routes, egressRoute{Asset: ids.Format(ids.Asset, id), Slot: slot, Origin: origin, BasePath: bp, Rev: rev, Sealed: sealed})
		}
		if err := rows.Err(); err != nil {
			return err
		}
		sort.Slice(out.Routes, func(i, k int) bool {
			if out.Routes[i].Asset != out.Routes[k].Asset {
				return out.Routes[i].Asset < out.Routes[k].Asset
			}
			if out.Routes[i].Slot != out.Routes[k].Slot {
				return out.Routes[i].Slot < out.Routes[k].Slot
			}
			return out.Routes[i].Rev > out.Routes[k].Rev
		})
		h := sha256.New()
		for _, x := range out.Routes {
			sum := sha256.Sum256(x.Sealed)
			h.Write([]byte(x.Asset + "|" + x.Slot + "|" + x.Origin + "|" + x.BasePath + "|" + strconv.FormatInt(x.Rev, 10) + "|" + hex.EncodeToString(sum[:]) + "\n"))
		}
		out.Version = hex.EncodeToString(h.Sum(nil))[:16]
		etag := `"` + out.Version + `"`
		w.Header().Set("ETag", etag)
		w.Header().Set("Cache-Control", "no-store")
		if r.URL.Query().Get("version") == out.Version || r.Header.Get("If-None-Match") == etag {
			w.WriteHeader(http.StatusNotModified)
			return nil
		}
		httpx.OK(w, out)
		return nil
	})
}
