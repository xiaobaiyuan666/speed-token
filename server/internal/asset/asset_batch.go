package asset

import (
	"context"
	"strings"
	"time"

	"speedtoken/server/internal/app"
	"speedtoken/server/internal/platform/enum"
	"speedtoken/server/internal/platform/ids"
)

// 资产 DTO 批量组装（后端）：「我的资产」一页每行原来要 7～8 条查询（接入点厂商、Responses 声明、各状态挂牌数、24h 成交、
// 上游平台、采购预留、最近一次探测），现在按本页资产 ID 各查一次。组装与原 buildAssetDTO 逐项一致（asset_batch_test.go 对比旧实现）。

type assetPre struct {
	vendor     map[int64]string // endpoint_id → vendor
	respNative map[int64]bool
	counts     map[int64]map[string]int
	gross      map[int64]int64
	platform   map[int64]*AssetPlatformRef
	po         map[int64][]POReservation
	probe      map[int64]*probeBrief
}

func preloadAssets(ctx context.Context, d *app.Deps, as []*Asset, admin bool) (*assetPre, error) {
	q := d.DB
	p := &assetPre{vendor: map[int64]string{}, respNative: map[int64]bool{}, counts: map[int64]map[string]int{}, gross: map[int64]int64{},
		platform: map[int64]*AssetPlatformRef{}, po: map[int64][]POReservation{}, probe: map[int64]*probeBrief{}}
	if len(as) == 0 {
		return p, nil
	}
	var aids, eps []int64
	for _, a := range as {
		aids = append(aids, a.ID)
		if a.EndpointID != nil {
			eps = append(eps, *a.EndpointID)
		}
	}
	if len(eps) > 0 {
		if rows, err := q.Query(ctx, `SELECT id, vendor FROM official_endpoints WHERE id = ANY ($1)`, eps); err == nil {
			for rows.Next() {
				var id int64
				var v string
				if rows.Scan(&id, &v) == nil {
					p.vendor[id] = v
				}
			}
			rows.Close()
		}
	}
	if rows, err := q.Query(ctx, `SELECT id, responses_native FROM assets WHERE id = ANY ($1)`, aids); err == nil {
		for rows.Next() {
			var id int64
			var v bool
			if rows.Scan(&id, &v) == nil {
				p.respNative[id] = v
			}
		}
		rows.Close()
	}
	poCond := ` AND po_item_id IS NULL`
	if admin {
		poCond = ``
	}
	rows, err := q.Query(ctx, `SELECT asset_id, status, count(*) FROM listings WHERE asset_id = ANY ($1)`+poCond+` GROUP BY asset_id, status`, aids)
	if err != nil {
		return nil, err
	}
	for rows.Next() {
		var aid int64
		var st int16
		var n int
		if err := rows.Scan(&aid, &st, &n); err != nil {
			rows.Close()
			return nil, err
		}
		if p.counts[aid] == nil {
			p.counts[aid] = map[string]int{}
		}
		p.counts[aid][enum.ListingStatus(st).Code()] = n
	}
	rows.Close()
	if rows, err := q.Query(ctx, `SELECT l.asset_id, COALESCE(sum(s.gross_amount), 0) FROM listing_stats_5m s JOIN listings l ON l.id = s.listing_id
		WHERE l.asset_id = ANY ($1) AND s.bucket_start >= $2`+strings.ReplaceAll(poCond, "po_item_id", "l.po_item_id")+` GROUP BY l.asset_id`,
		aids, nowOf(d).Add(-24*time.Hour)); err == nil {
		for rows.Next() {
			var aid, g int64
			if rows.Scan(&aid, &g) == nil {
				p.gross[aid] = g
			}
		}
		rows.Close()
	}
	if !admin {
		if rows, err := q.Query(ctx, `SELECT a.id, a.platform_id, pl.name, a.group_name, a.group_note FROM assets a LEFT JOIN supplier_platforms pl ON pl.id = a.platform_id
			WHERE a.id = ANY ($1)`, aids); err == nil {
			for rows.Next() {
				var aid int64
				var pid *int64
				ref := &AssetPlatformRef{}
				if rows.Scan(&aid, &pid, &ref.PlatformName, &ref.GroupName, &ref.GroupNote) == nil {
					ref.PlatformID = fmtIDPtr(ids.SupplierPlatform, pid)
					p.platform[aid] = ref
				}
			}
			rows.Close()
		}
		rows, err := q.Query(ctx, `SELECT i.asset_id, p.id, p.po_no, i.model_code, i.reserved_rpm, i.reserved_tpm, i.exclusive
			FROM purchase_order_items i JOIN purchase_orders p ON p.id = i.po_id
			WHERE i.asset_id = ANY ($1) AND i.live AND p.status >= $2 ORDER BY i.asset_id, i.model_code`, aids, enum.POSupplierConfirming)
		if err != nil {
			return nil, err
		}
		for rows.Next() {
			var aid, pid int64
			var x POReservation
			if err := rows.Scan(&aid, &pid, &x.PONo, &x.ModelCode, &x.ReservedRPM, &x.ReservedTPM, &x.Exclusive); err != nil {
				rows.Close()
				return nil, err
			}
			x.PurchaseOrderID = ids.Format(ids.PurchaseOrder, pid)
			p.po[aid] = append(p.po[aid], x)
		}
		rows.Close()
		if err := rows.Err(); err != nil {
			return nil, err
		}
	}
	if rows, err := q.Query(ctx, `SELECT DISTINCT ON (asset_id) asset_id, id, status, finished_at, result FROM asset_probe_tasks WHERE asset_id = ANY ($1)
		ORDER BY asset_id, created_at DESC, id DESC`, aids); err == nil {
		for rows.Next() {
			var aid, tid int64
			var st int16
			var res []byte
			var pb probeBrief
			if rows.Scan(&aid, &tid, &st, &pb.FinishedAt, &res) != nil {
				continue
			}
			pb.TaskID, pb.Status = ids.Format(ProbeTaskKind, tid), probeStatusCode[st]
			var dr DiscoveryResult
			if len(res) > 0 && jsonUnmarshal(res, &dr) == nil && dr.Connectivity != "" {
				c := dr.Connectivity
				pb.Connectivity = &c
			}
			p.probe[aid] = &pb
		}
		rows.Close()
	}
	return p, nil
}

// buildAssetDTOs 批量组装资产 DTO（列表用）。
func buildAssetDTOs(ctx context.Context, d *app.Deps, as []*Asset, admin bool) ([]AssetDTO, error) {
	p, err := preloadAssets(ctx, d, as, admin)
	if err != nil {
		return nil, err
	}
	out := make([]AssetDTO, 0, len(as))
	for _, a := range as {
		out = append(out, p.assemble(a, admin))
	}
	return out, nil
}

// buildAssetDTO 组装单个资产 DTO（详情用；与列表同一套组装）。
func buildAssetDTO(ctx context.Context, d *app.Deps, a *Asset, admin bool) (AssetDTO, error) {
	out, err := buildAssetDTOs(ctx, d, []*Asset{a}, admin)
	if err != nil {
		return AssetDTO{}, err
	}
	return out[0], nil
}

// assemble 与原 buildAssetDTO 的组装逐项对应。
func (p *assetPre) assemble(a *Asset, admin bool) AssetDTO {
	o := AssetDTO{ID: ids.Format(ids.Asset, a.ID), SellerID: ids.Format(ids.User, a.SellerID), Type: enum.AssetType(a.Type), Name: a.Name,
		Summary: a.Summary, SourceNote: a.SourceNote, BaseHost: a.BaseHost, Protocol: enum.Protocol(a.Protocol), SourceTag: enum.SourceTag(a.SourceTag),
		KeyMasked: maskKey(a.KeyFingerprint), KeyDestroyed: a.KeyDestroyedAt != nil, TimeoutSec: a.TimeoutSec, StreamTimeoutSec: a.StreamTimeoutSec,
		CurrentVersionID: fmtIDPtr(ids.AssetVersion, a.CurrentVersionID), Counts: map[string]int{}, CreatedAt: a.CreatedAt, UpdatedAt: a.UpdatedAt}
	if admin {
		u := a.BaseURL
		o.BaseURL, o.ResolvedIPs = &u, a.ResolvedIPs
	}
	if a.EndpointID != nil {
		if v, ok := p.vendor[*a.EndpointID]; ok {
			o.EndpointVendor = &v
			o.ResponsesNativeAuto = strings.EqualFold(v, "openai") && a.Protocol == enum.ProtocolOpenAI && a.SourceTag == enum.SourceOfficial
		}
	}
	o.ResponsesNative = p.respNative[a.ID]
	for k, n := range p.counts[a.ID] {
		o.Counts[k] = n
	}
	o.Gross24hMicros = p.gross[a.ID]
	if !admin {
		if ref, ok := p.platform[a.ID]; ok {
			o.AssetPlatformRef = ref
		} else {
			o.AssetPlatformRef = &AssetPlatformRef{}
		}
		o.POReservations = append([]POReservation{}, p.po[a.ID]...)
	}
	if a.PendingKind != nil && a.PendingVersionID != nil {
		pc := &pendingDTO{Kind: enum.ReviewType(*a.PendingKind), AssetVersionID: ids.Format(ids.AssetVersion, *a.PendingVersionID),
			BaseHost: a.PendingBaseHost, FullReview: a.PendingFull, RequestedAt: a.PendingRequestedAt}
		if a.PendingKeyFingerprint != nil {
			m := maskKey(*a.PendingKeyFingerprint)
			pc.KeyMasked = &m
		}
		if *a.PendingKind == enum.ReviewProxyChange {
			pc.Proxy = proxyViewOf(a.PendingProxyScheme, a.PendingProxyHost, a.PendingProxyPort, a.PendingProxyUserSet)
			pc.ProxyCleared = a.PendingProxyClear
		}
		o.PendingChange = pc
	}
	o.Proxy = proxyViewOf(a.ProxyScheme, a.ProxyHost, a.ProxyPort, a.ProxyUserSet)
	o.LatestProbe = p.probe[a.ID]
	return o
}
