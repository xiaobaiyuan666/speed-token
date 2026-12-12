package asset

import (
	"crypto/sha256"
	"encoding/hex"
	"net/http"
	"sort"
	"strconv"
	"time"

	"speedtoken/server/internal/app"
	"speedtoken/server/internal/platform/enum"
	"speedtoken/server/internal/platform/httpx"
)

// GET /internal/egress/allowlist（(2)；第二层）：上游出站代理定时拉取的主机名单。
// 名单 = 在册资产的 base_host（验真中、待审核、在售、暂停）+ 待生效的新地址 + 通过第一步预检、24 小时内的草稿主机 + 官方端点表启用行的 host
// + 24 小时内建或改过的上游平台（草稿或正常）。
// 未开通卖出能力的用户进不了第一步（403），所以他们的地址不会进名单。带版本号：?version= 或 If-None-Match 与当前一致时回 304。

type allowHost struct {
	Host   string `json:"host"`
	Port   int    `json:"port"`
	Source string `json:"source"` // asset / pending / draft / official / platform（导入上游平台 24 小时内的草稿或正常平台，供 api 识别平台与读分组）
}

type allowlistResp struct {
	Version     string      `json:"version"`
	GeneratedAt time.Time   `json:"generated_at"`
	Hosts       []allowHost `json:"hosts"`
}

func egressAllowlist(d *app.Deps) http.Handler {
	return httpx.Handle(func(w http.ResponseWriter, r *http.Request) error {
		ctx := r.Context()
		now := nowOf(d)
		rows, err := d.DB.Query(ctx, `
			SELECT host, port, min(src) FROM (
			  SELECT a.base_host AS host, a.base_port AS port, 'asset' AS src FROM assets a
			   WHERE a.deleted_at IS NULL AND EXISTS (SELECT 1 FROM listings l WHERE l.asset_id = a.id AND l.status IN ($1, $2, $3, $4))
			  UNION ALL
			  SELECT a.pending_base_host, a.pending_base_port, 'pending' FROM assets a WHERE a.deleted_at IS NULL AND a.pending_base_host IS NOT NULL
			  UNION ALL
			  SELECT a.base_host, a.base_port, 'draft' FROM assets a
			   WHERE a.deleted_at IS NULL AND a.updated_at > $5
			     AND NOT EXISTS (SELECT 1 FROM listings l WHERE l.asset_id = a.id AND l.status NOT IN ($6, $7))
			  UNION ALL
			  SELECT e.host, 443, 'official' FROM official_endpoints e WHERE e.status = $8
			  UNION ALL
			  SELECT sp.base_host, sp.base_port, 'platform' FROM supplier_platforms sp
			   WHERE sp.deleted_at IS NULL AND sp.status IN ($9, $10) AND sp.updated_at > $5
			) x GROUP BY host, port ORDER BY host, port`,
			enum.ListingVerifying, enum.ListingPendingReview, enum.ListingListed, enum.ListingPaused, now.Add(-24*time.Hour),
			enum.ListingDraft, enum.ListingRejected, enum.EndpointEnabled, enum.SupplierPlatformDraft, enum.SupplierPlatformActive)
		if err != nil {
			return err
		}
		defer rows.Close()
		out := allowlistResp{GeneratedAt: now, Hosts: []allowHost{}}
		for rows.Next() {
			var h allowHost
			if err := rows.Scan(&h.Host, &h.Port, &h.Source); err != nil {
				return err
			}
			out.Hosts = append(out.Hosts, h)
		}
		if err := rows.Err(); err != nil {
			return err
		}
		sort.Slice(out.Hosts, func(i, k int) bool {
			if out.Hosts[i].Host != out.Hosts[k].Host {
				return out.Hosts[i].Host < out.Hosts[k].Host
			}
			return out.Hosts[i].Port < out.Hosts[k].Port
		})
		h := sha256.New()
		for _, x := range out.Hosts {
			h.Write([]byte(x.Host + ":" + strconv.Itoa(x.Port) + "\n"))
		}
		out.Version = hex.EncodeToString(h.Sum(nil))[:16]
		etag := `"` + out.Version + `"`
		if r.URL.Query().Get("version") == out.Version || r.Header.Get("If-None-Match") == etag {
			w.Header().Set("ETag", etag)
			w.WriteHeader(http.StatusNotModified)
			return nil
		}
		w.Header().Set("ETag", etag)
		httpx.OK(w, out)
		return nil
	})
}
