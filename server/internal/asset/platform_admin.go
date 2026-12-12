package asset

import (
	"context"
	"encoding/json"
	"net/http"
	"sort"
	"strings"
	"time"

	"speedtoken/server/internal/app"
	"speedtoken/server/internal/platform/db"
	"speedtoken/server/internal/platform/enum"
	"speedtoken/server/internal/platform/httpx"
	"speedtoken/server/internal/platform/ids"
	"speedtoken/server/internal/platform/sellerpolicy"
)

// 管理端「上游平台」只读页：平台自己的货源（平台自营卖家、平台托管账号名下的上游平台）
// 不必再输两步验证码进卖家中心才能看。一个聚合接口给出 平台 → 分组 → 挂牌 的余额、生效倍率、成本、售价、净利润率、
// 待确认项与最近读取失败；改价、加分组、确认降幅这些写操作仍在卖家中心（经「托管账号 › 进入卖家中心」，保留的两步验证不绕过）。
// 第三方卖家的上游成本照旧只给卖家本人看（超管带理由逐个读取：GET /api/admin/assets/{id}/upstream-cost）。

// registerPlatformAdmin 注册管理端只读接口（仅超管：成本、倍率、利润只给卖家本人与超管看）。
func registerPlatformAdmin(r *app.Router, d *app.Deps) {
	r.Admin("GET /api/admin/upstream-platforms", app.SuperOnly, adminUpstreamPlatforms(d))
	r.Admin("GET /api/admin/upstream-platforms/summary", app.SuperOnly, adminUpstreamSummary(d))
}

// platformColsP 是带表别名 p. 的 platformCols（与其他表联查时用）。
var platformColsP = func() string {
	parts := strings.Split(platformCols, ",")
	for i := range parts {
		parts[i] = "p." + strings.TrimSpace(parts[i])
	}
	return strings.Join(parts, ", ")
}()

// needSellerWindow：「待卖家确认」的改价只看近 7 天的成本变动（之后卖家没改价也不再算待确认，免得常年挂着）。
const needSellerWindow = 7 * 24 * time.Hour

// UpstreamPendingItem 是一条上游待确认事项（「上游待确认」待办与 M1 页共用一个口径）。
type UpstreamPendingItem struct {
	// Kind：anomaly 上游倍率降幅异常待确认（分组级）；need_seller 系统没有代为改价、等卖家确认（挂牌级）
	Kind         string    `json:"kind"`
	AssetID      string    `json:"asset_id"`
	PlatformID   string    `json:"platform_id"`
	PlatformName string    `json:"platform_name"`
	GroupName    string    `json:"group_name"`
	ListingID    *string   `json:"listing_id"`
	ModelCode    *string   `json:"model_code"`
	Note         string    `json:"note"`
	At           time.Time `json:"at"`
	assetID      int64
}

// LoadUpstreamPending 读平台自己的货源里待确认的事项：
//   - anomaly：分组有未确认的「降幅异常」变动（卖家在成本页签确认后清除）；
//   - need_seller：近 7 天最近一次成本变动里系统没有代为改价、等卖家确认的挂牌，且该挂牌此后没有新的价格版本（卖家已改价即视为处理过）。
func LoadUpstreamPending(ctx context.Context, q db.Querier, now time.Time) ([]UpstreamPendingItem, error) {
	out := []UpstreamPendingItem{}
	rows, err := q.Query(ctx, `SELECT a.id, p.id, p.name, COALESCE(a.group_name, ''), c.confirmed_at
		FROM assets a JOIN supplier_platforms p ON p.id = a.platform_id AND p.deleted_at IS NULL
		JOIN upstream_cost_changes c ON c.id = a.cost_anomaly_change_id AND c.anomaly_ack_at IS NULL
		WHERE a.deleted_at IS NULL AND `+sellerpolicy.PlatformOwnedSQL("a.seller_id")+`
		ORDER BY c.confirmed_at, a.id`)
	if err != nil {
		return nil, err
	}
	for rows.Next() {
		var it UpstreamPendingItem
		var pid int64
		if err := rows.Scan(&it.assetID, &pid, &it.PlatformName, &it.GroupName, &it.At); err != nil {
			rows.Close()
			return nil, err
		}
		it.Kind, it.AssetID, it.PlatformID = "anomaly", ids.Format(ids.Asset, it.assetID), ids.Format(ids.SupplierPlatform, pid)
		it.Note = "上游倍率较上次确认值下降超过 50%，系统暂不跟随降价，待确认"
		out = append(out, it)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, err
	}

	type change struct {
		assetID, platformID int64
		platformName, group string
		at                  time.Time
		results             []byte
	}
	var cs []change
	rows, err = q.Query(ctx, `SELECT a.id, p.id, p.name, COALESCE(a.group_name, ''), lc.confirmed_at, lc.results
		FROM assets a JOIN supplier_platforms p ON p.id = a.platform_id AND p.deleted_at IS NULL
		JOIN LATERAL (SELECT c.confirmed_at, c.results FROM upstream_cost_changes c WHERE c.asset_id = a.id ORDER BY c.confirmed_at DESC, c.id DESC LIMIT 1) lc ON true
		WHERE a.deleted_at IS NULL AND lc.confirmed_at >= $1 AND lc.results @> '[{"action":"need_seller"}]'::jsonb
		  AND `+sellerpolicy.PlatformOwnedSQL("a.seller_id")+`
		ORDER BY lc.confirmed_at, a.id`, now.Add(-needSellerWindow))
	if err != nil {
		return nil, err
	}
	for rows.Next() {
		var c change
		if err := rows.Scan(&c.assetID, &c.platformID, &c.platformName, &c.group, &c.at, &c.results); err != nil {
			rows.Close()
			return nil, err
		}
		cs = append(cs, c)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, err
	}
	for _, c := range cs {
		var rs []struct {
			ListingID string `json:"listing_id"`
			Action    string `json:"action"`
			Note      string `json:"note"`
		}
		if json.Unmarshal(c.results, &rs) != nil {
			continue
		}
		for _, r := range rs {
			if r.Action != "need_seller" {
				continue
			}
			lid, err := ids.Parse(ids.Listing, r.ListingID)
			if err != nil {
				continue
			}
			var model string
			var open bool
			err = q.QueryRow(ctx, `SELECT l.model_code, l.status IN ($3, $4, $5) AND NOT EXISTS (SELECT 1 FROM listing_prices lp WHERE lp.listing_id = l.id AND lp.created_at > $2)
				FROM listings l WHERE l.id = $1 AND l.asset_id = $6`, lid, c.at, enum.ListingListed, enum.ListingPaused, enum.ListingVerifying, c.assetID).Scan(&model, &open)
			if db.IsNoRows(err) || (err == nil && !open) {
				continue
			}
			if err != nil {
				return nil, err
			}
			l, m := r.ListingID, model
			out = append(out, UpstreamPendingItem{Kind: "need_seller", AssetID: ids.Format(ids.Asset, c.assetID), PlatformID: ids.Format(ids.SupplierPlatform, c.platformID),
				PlatformName: c.platformName, GroupName: c.group, ListingID: &l, ModelCode: &m, Note: r.Note, At: c.at, assetID: c.assetID})
		}
	}
	sort.SliceStable(out, func(i, j int) bool { return out[i].At.Before(out[j].At) })
	return out, nil
}

// UpstreamStatus 是平台自己货源的概况（工作台系统状态「上游平台」一行、上游平台页顶部）。
type UpstreamStatus struct {
	Platforms   int64 `json:"platforms"`    // 上游平台数（不含已删除）
	Groups      int64 `json:"groups"`       // 分组数
	LowBalance  int64 `json:"low_balance"`  // 余额低于提醒线的平台数
	SyncFailed  int64 `json:"sync_failed"`  // 最近一次读取上游倍率失败（未读取 / 不支持 / 结构变了）的分组数
	LossPaused  int64 `json:"loss_paused"`  // 因上游成本高于净收入被系统暂停的挂牌数
	Pending     int64 `json:"pending"`      // 待确认事项数（与「上游待确认」待办同一口径）
	NeedSeller  int64 `json:"need_seller"`  // 其中：等确认的改价
	Anomaly     int64 `json:"anomaly"`      // 其中：降幅异常待确认
	ListedTotal int64 `json:"listed_total"` // 在售挂牌数
}

// LoadUpstreamStatus 读平台自己货源的概况。
func LoadUpstreamStatus(ctx context.Context, q db.Querier, now time.Time) (UpstreamStatus, error) {
	var s UpstreamStatus
	own := sellerpolicy.PlatformOwnedSQL("p.seller_id")
	if err := q.QueryRow(ctx, `SELECT count(*), count(*) FILTER (WHERE p.balance_nano IS NOT NULL AND p.balance_alert_nano IS NOT NULL AND p.balance_nano < p.balance_alert_nano)
		FROM supplier_platforms p WHERE p.deleted_at IS NULL AND `+own).Scan(&s.Platforms, &s.LowBalance); err != nil {
		return s, err
	}
	if s.Platforms == 0 {
		return s, nil
	}
	if err := q.QueryRow(ctx, `SELECT count(DISTINCT a.id), count(DISTINCT a.id) FILTER (WHERE a.sync_state IN ($1, $2, $3)),
		count(l.id) FILTER (WHERE l.status = $4 AND l.pause_reason = 'upstream_cost' AND l.po_item_id IS NULL),
		count(l.id) FILTER (WHERE l.status = $5 AND l.po_item_id IS NULL)
		FROM assets a JOIN supplier_platforms p ON p.id = a.platform_id AND p.deleted_at IS NULL LEFT JOIN listings l ON l.asset_id = a.id
		WHERE a.deleted_at IS NULL AND `+own,
		enum.SyncStateNotRead, enum.SyncStateUnsupported, enum.SyncStateShapeChanged, enum.ListingPaused, enum.ListingListed).
		Scan(&s.Groups, &s.SyncFailed, &s.LossPaused, &s.ListedTotal); err != nil {
		return s, err
	}
	items, err := LoadUpstreamPending(ctx, q, now)
	if err != nil {
		return s, err
	}
	for _, it := range items {
		if it.Kind == "anomaly" {
			s.Anomaly++
		} else {
			s.NeedSeller++
		}
	}
	s.Pending = s.Anomaly + s.NeedSeller
	return s, nil
}

// GET /api/admin/upstream-platforms/summary（仅超管）：工作台系统状态用的概况。
func adminUpstreamSummary(d *app.Deps) http.Handler {
	return httpx.Handle(func(w http.ResponseWriter, r *http.Request) error {
		s, err := LoadUpstreamStatus(r.Context(), d.DB, nowOf(d))
		if err != nil {
			return err
		}
		httpx.OK(w, s)
		return nil
	})
}

// syncFailureDTO 是分组最近一次读取上游倍率失败的情况（sync_state 为未读取 / 不支持 / 结构变了时给出）。
type syncFailureDTO struct {
	State    enum.SyncState `json:"state"`
	LastOKAt *time.Time     `json:"last_ok_at"` // 最近一次读到倍率的时间
	NextAt   *time.Time     `json:"next_at"`    // 下次读取时间
}

type adminUpstreamGroup struct {
	platformGroupDTO
	MarkupPPM       int64            `json:"markup_ppm"`
	AnomalyChangeID *string          `json:"anomaly_change_id"`
	SyncFailure     *syncFailureDTO  `json:"sync_failure"`
	CostListings    []costListingDTO `json:"cost_listings"`
}

type adminUpstreamPlatform struct {
	SellerID     string               `json:"seller_id"`
	SellerName   string               `json:"seller_name"`
	Managed      bool                 `json:"managed"`
	SelfOperated bool                 `json:"self_operated"`
	Platform     PlatformDTO          `json:"platform"`
	Summary      platformSummary      `json:"summary"`
	Balance      platformBalance      `json:"balance"`
	Groups       []adminUpstreamGroup `json:"groups"`
}

type adminUpstreamResp struct {
	Status    UpstreamStatus          `json:"status"`
	Platforms []adminUpstreamPlatform `json:"platforms"`
	Pending   []UpstreamPendingItem   `json:"pending"`
	Paused    []SelfOpPausedItem      `json:"paused"` // 暂停中的自营挂牌
}

// GET /api/admin/upstream-platforms（仅超管）：平台自己货源的 平台 → 分组 → 挂牌 只读聚合。
func adminUpstreamPlatforms(d *app.Deps) http.Handler {
	return httpx.Handle(func(w http.ResponseWriter, r *http.Request) error {
		ctx := r.Context()
		q := d.DB
		now := nowOf(d)
		rows, err := q.Query(ctx, `SELECT `+platformColsP+`, COALESCE(NULLIF(u.nickname, ''), CASE WHEN `+sellerpolicy.SelfOperatedSQL("p.seller_id")+` THEN 'SpeedToken 自营' ELSE '托管卖家' END),
			u.managed_by_platform, `+sellerpolicy.SelfOperatedSQL("p.seller_id")+`
			FROM supplier_platforms p JOIN users u ON u.id = p.seller_id
			WHERE p.deleted_at IS NULL AND `+sellerpolicy.PlatformOwnedSQL("p.seller_id")+` ORDER BY p.created_at, p.id`)
		if err != nil {
			return err
		}
		type row struct {
			p             *Platform
			name          string
			managed, self bool
		}
		var ps []row
		for rows.Next() {
			var x row
			var p Platform
			if err := rows.Scan(append(platformDest(&p), &x.name, &x.managed, &x.self)...); err != nil {
				rows.Close()
				return err
			}
			x.p = &p
			ps = append(ps, x)
		}
		rows.Close()
		if err := rows.Err(); err != nil {
			return err
		}
		out := adminUpstreamResp{Platforms: []adminUpstreamPlatform{}}
		for _, x := range ps {
			det, err := loadPlatformDetail(ctx, d, x.p)
			if err != nil {
				return err
			}
			ap := adminUpstreamPlatform{SellerID: ids.Format(ids.User, x.p.SellerID), SellerName: x.name, Managed: x.managed, SelfOperated: x.self,
				Platform: det.Platform, Summary: det.Summary, Balance: det.Balance, Groups: []adminUpstreamGroup{}}
			for _, g := range det.Groups {
				aid, err := ids.Parse(ids.Asset, g.AssetID)
				if err != nil {
					return err
				}
				c, err := loadAssetCost(ctx, d, q, aid, 0)
				if err != nil {
					return err
				}
				ag := adminUpstreamGroup{platformGroupDTO: g, MarkupPPM: c.MarkupPPM, AnomalyChangeID: c.AnomalyChangeID, CostListings: c.Listings}
				// 每个挂牌近 7 天实际经营（买家支付、估算上游成本、附加提示词成本、毛利）
				lids := make([]int64, 0, len(ag.CostListings))
				for _, cl := range ag.CostListings {
					if id, err := ids.Parse(ids.Listing, cl.ListingID); err == nil {
						lids = append(lids, id)
					}
				}
				use, err := loadUsage7d(ctx, q, lids, now)
				if err != nil {
					return err
				}
				for i := range ag.CostListings {
					if id, err := ids.Parse(ids.Listing, ag.CostListings[i].ListingID); err == nil {
						u, ok := use[id]
						ag.CostListings[i].Realized7d = realizedOf(u, ok, ag.CostListings[i].Cost)
					}
				}
				var f syncFailureDTO
				var st int16
				if err := q.QueryRow(ctx, `SELECT sync_state, sync_obs_at, sync_next_at FROM assets WHERE id = $1`, aid).Scan(&st, &f.LastOKAt, &f.NextAt); err != nil {
					return err
				}
				if st == enum.SyncStateNotRead || st == enum.SyncStateUnsupported || st == enum.SyncStateShapeChanged {
					f.State = enum.SyncState(st)
					ag.SyncFailure = &f
				}
				ap.Groups = append(ap.Groups, ag)
			}
			out.Platforms = append(out.Platforms, ap)
		}
		if out.Pending, err = LoadUpstreamPending(ctx, q, now); err != nil {
			return err
		}
		if out.Paused, err = LoadSelfOpPaused(ctx, q); err != nil {
			return err
		}
		if out.Status, err = LoadUpstreamStatus(ctx, q, now); err != nil {
			return err
		}
		httpx.OK(w, out)
		return nil
	})
}
