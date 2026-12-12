package asset

import (
	"context"
	"errors"
	"net/http"
	"net/url"
	"strings"
	"time"

	"speedtoken/server/internal/app"
	"speedtoken/server/internal/platform/db"
	"speedtoken/server/internal/platform/enum"
	"speedtoken/server/internal/platform/proxyaddr"
)

// 上游平台分组 Key 的只读接口访问与 upstream_cost 暂停 / 恢复（实施细则 2.5、3.3、3.6）。
// probe 进程用分组 Key 读上游的倍率（/v1/sub2api/billing）与用量、余额（/v1/usage），不发模型请求：
// 经上游出站代理（配了卖家出站代理走反代），完整 URL 先过地址检查，不跟随重定向；非开发环境没配出站代理直接拒绝，不回退直连。

// UpstreamEgressReasonHeader 是 egress 拒绝或代理失败时带回的响应头（有值 = 「未读取」，不算上游出错）。
const UpstreamEgressReasonHeader = egressReasonHeader

// upstreamReadTimeout 是一次只读请求的总时长。
const upstreamReadTimeout = 30 * time.Second

// ErrUpstreamNoEgress 表示非开发环境没有配置 ST_EGRESS_UPSTREAM_PROXY（不回退直连）。
var ErrUpstreamNoEgress = errors.New("asset: 未配置上游出站代理，不读取上游只读接口")

// UpstreamReadURL 拼只读接口地址：base_url 的 scheme://host:port + path（path 如 "/v1/sub2api/billing"），去掉 base 的路径；
// 返回 constructed=true 表示 base 带了 /v1 以外的路径（404 时 1 天后重试，否则 7 天）。base 不合法时返回空串。
func UpstreamReadURL(baseURL, path string) (u string, constructed bool) {
	b, err := url.Parse(strings.TrimSpace(baseURL))
	if err != nil || b.Host == "" || (b.Scheme != "http" && b.Scheme != "https") {
		return "", false
	}
	p := strings.TrimRight(b.Path, "/")
	constructed = p != "" && p != "/v1"
	if !strings.HasPrefix(path, "/") {
		path = "/" + path
	}
	return strings.ToLower(b.Scheme) + "://" + b.Host + path, constructed
}

// UpstreamReadClient 给 probe 用：完整 URL 先过 checkerFor(ctx, d).Check；配了卖家代理走 localReverseBase(d, a, proxyaddr.SlotFormal, u) + reverseClient()；
// 否则 probeClient(d.Config.EgressUpstreamProxy, ep.DialAddr, ep.Dev)。非开发环境没配 ST_EGRESS_UPSTREAM_PROXY 时返回错误（不回退直连）。
// 返回实际请求的地址与客户端（不跟随重定向，总时长 30 秒）。
func UpstreamReadClient(ctx context.Context, d *app.Deps, a *Asset, u string) (target string, c *http.Client, err error) {
	ep, err := checkerFor(ctx, d).Check(ctx, u)
	if err != nil {
		return "", nil, err
	}
	if a.HasProxy() {
		base, err := localReverseBase(d, a, proxyaddr.SlotFormal, u)
		if err != nil {
			return "", nil, err
		}
		c := reverseClient()
		c.Timeout = upstreamReadTimeout
		return base, c, nil
	}
	proxy, dev := "", false
	if d.Config != nil {
		proxy, dev = d.Config.EgressUpstreamProxy, d.Config.IsDev()
	}
	if proxy == "" && !dev && !ep.Dev {
		return "", nil, ErrUpstreamNoEgress
	}
	c = probeClient(proxy, ep.DialAddr, ep.Dev)
	c.Timeout = upstreamReadTimeout
	return u, c, nil
}

// PauseUpstreamCost：在售 → 暂停（paused_by 系统、pause_reason upstream_cost、审计 listing.system_pause），不记风控事件；不在售返回 false。
// tx 必须是事务。upstream_cost 暂停不计入可用率与卖家分级（暂停期间挂牌不参与路由，没有请求统计）。
func PauseUpstreamCost(ctx context.Context, tx db.Querier, listingID int64, note string, now time.Time) (bool, error) {
	l, err := GetListing(ctx, tx, listingID, true)
	if err != nil {
		return false, err
	}
	if l.Status != enum.ListingListed {
		return false, nil
	}
	if err := Transition(ctx, tx, l, Move{To: enum.ListingPaused, ActorType: enum.ActorSystem, PausedBy: enum.PausedBySystem,
		PauseReason: enum.PauseUpstreamCost, Note: note, Action: "listing.system_pause", Now: now}); err != nil {
		return false, err
	}
	return true, nil
}

// ResumeUpstreamCost：pause_reason = upstream_cost 的暂停 → 在售（审计 listing.system_resume）；其他原因暂停的、卖家不允许在售（SellerMayList）的不动，返回 false。
func ResumeUpstreamCost(ctx context.Context, tx db.Querier, listingID int64, now time.Time) (bool, error) {
	l, err := GetListing(ctx, tx, listingID, true)
	if err != nil {
		return false, err
	}
	if l.Status != enum.ListingPaused || l.PauseReason == nil || *l.PauseReason != enum.PauseUpstreamCost {
		return false, nil
	}
	// 卖出能力冻结、账号禁用、实名失效期间不自动恢复
	if ok, err := SellerMayList(ctx, tx, l.SellerID); err != nil || !ok {
		return false, err
	}
	if err := Transition(ctx, tx, l, Move{To: enum.ListingListed, ActorType: enum.ActorSystem, Action: "listing.system_resume", Now: now}); err != nil {
		return false, err
	}
	return true, nil
}
