package market

// 全站状态页 /status。
//
//	GET /api/market/status       按模型汇总近 24 小时 / 近 7 天可用率与首字延迟、近 7 个北京时间自然日的每日可用率，可展开看分挂牌；
//	                             附进行中与近 14 天恢复的事故公告。Redis 缓存 60 秒（运营改公告时清掉）。
//	GET /api/market/incidents    只有事故公告（模型列表横幅用，轻量）。
//
// 口径（与行情表、报价表同一套，见 aggregate.go 文件头）：
//   - 可用率 = 成功率 = 有效成功 ÷（有效请求 − 429）；429 不计入分母（另给 429 数）。
//   - 首字延迟 = 各 5 分钟桶 P50 按请求数加权。
//   - 只算现在在售（LISTED）的挂牌；样本数（有效请求）低于 market_min_samples 时可用率、首字延迟给 null（前端显示「样本不足」）。
//   - 档位：≥ 95% 正常（ok）、80%～95% 降级（degraded）、< 80% 异常（poor）、样本不足 unknown —— 与降权档一致。
//   - 分挂牌的 24 小时 / 7 天数字直接读 listing_metrics（market.aggregate 每轮刷新）。

import (
	"context"
	"encoding/json"
	"net/http"
	"sort"
	"strconv"
	"time"

	"speedtoken/server/internal/platform/clock"
	"speedtoken/server/internal/platform/db"
	"speedtoken/server/internal/platform/enum"
	"speedtoken/server/internal/platform/httpx"
)

// StatusTTL 是状态页的缓存时长。
const StatusTTL = 60 * time.Second

// StatusDays 是状态页每日色条的天数（含今天）。
const StatusDays = 7

// 状态档位。
const (
	StatusOK       = "ok"
	StatusDegraded = "degraded"
	StatusPoor     = "poor"
	StatusUnknown  = "unknown"
)

// statusLevel 按可用率定档（≥ 95% 正常，80%～95% 降权，< 80% 兜底层）。
func statusLevel(ppm *int64) string {
	switch {
	case ppm == nil:
		return StatusUnknown
	case *ppm >= 950_000:
		return StatusOK
	case *ppm >= 800_000:
		return StatusDegraded
	}
	return StatusPoor
}

// StatusDay 是一个北京时间自然日的可用率。
type StatusDay struct {
	Day             string `json:"day"` // YYYY-MM-DD（北京时间）
	AvailabilityPPM *int64 `json:"availability_ppm"`
	SampleN         int64  `json:"sample_n"`
	Err429N         int64  `json:"err_429_n"`
	Level           string `json:"level"`
	// 平台探测：当天探测次数；source = "probe" 表示当天可用率来自平台探测（买家请求不足样本下限）
	ProbeN int64  `json:"probe_n"`
	Source string `json:"source,omitempty"`
}

// StatusListing 是状态页展开后的一个挂牌。
type StatusListing struct {
	ShortCode          string         `json:"short_code"`
	AssetName          string         `json:"asset_name"`
	SourceTag          enum.SourceTag `json:"source_tag"`
	Availability24hPPM *int64         `json:"availability_24h_ppm"`
	TTFT24hMS          *int64         `json:"ttft_p50_24h_ms"`
	SampleN24h         int64          `json:"sample_n_24h"`
	Availability7dPPM  *int64         `json:"availability_7d_ppm"`
	TTFT7dMS           *int64         `json:"ttft_p50_7d_ms"`
	SampleN7d          int64          `json:"sample_n_7d"`
	Level              string         `json:"level"`
	// 平台探测：source_24h / source_7d = "probe" 表示对应窗口的可用率与首字延迟来自平台探测（买家请求不足样本下限）
	ProbeN24h int64  `json:"probe_n_24h"`
	ProbeN7d  int64  `json:"probe_n_7d"`
	Source24h string `json:"source_24h,omitempty"`
	Source7d  string `json:"source_7d,omitempty"`
}

// StatusModel 是状态页的一个模型。
type StatusModel struct {
	ModelCode          string          `json:"model_code"`
	DisplayName        string          `json:"display_name"`
	Vendor             string          `json:"vendor"`
	Availability24hPPM *int64          `json:"availability_24h_ppm"`
	TTFT24hMS          *int64          `json:"ttft_p50_24h_ms"`
	SampleN24h         int64           `json:"sample_n_24h"`
	Err429N24h         int64           `json:"err_429_n_24h"`
	Availability7dPPM  *int64          `json:"availability_7d_ppm"`
	TTFT7dMS           *int64          `json:"ttft_p50_7d_ms"`
	SampleN7d          int64           `json:"sample_n_7d"`
	Level              string          `json:"level"` // 按 24 小时可用率
	Daily              []StatusDay     `json:"daily"`
	Listings           []StatusListing `json:"listings"`
	IncidentIDs        []string        `json:"incident_ids"` // 影响本模型的进行中事故
	// 平台探测：source_24h / source_7d = "probe" 表示对应窗口的可用率与首字延迟来自平台探测（买家请求不足样本下限）
	ProbeN24h int64  `json:"probe_n_24h"`
	ProbeN7d  int64  `json:"probe_n_7d"`
	Source24h string `json:"source_24h,omitempty"`
	Source7d  string `json:"source_7d,omitempty"`
}

// StatusPage 是 GET /api/market/status 的响应。
type StatusPage struct {
	ComputedAt time.Time     `json:"computed_at"`
	MinSamples int64         `json:"min_samples"`
	Level      string        `json:"level"` // 全站：有进行中的 outage / major 事故或有模型异常时降档
	Models     []StatusModel `json:"models"`
	Incidents  []Incident    `json:"incidents"`
}

// rate 按样本门槛算成功率与首字延迟（口径见文件头）。
func rate(er, es, e429 int64, tw, tn *int64, minSamples int64) (avail, ttft *int64) {
	if er < minSamples || er <= 0 {
		return nil, nil
	}
	if d := er - e429; d > 0 {
		v := min(es*1_000_000/d, 1_000_000)
		avail = &v
	}
	if tw != nil && tn != nil && *tn > 0 {
		v := (*tw + *tn/2) / *tn
		ttft = &v
	}
	return avail, ttft
}

// statusDays 返回近 StatusDays 个北京时间自然日（升序）与第一天 0 点（UTC）。
func statusDays(now time.Time) ([]string, time.Time) {
	bj := now.In(clock.Shanghai)
	today := time.Date(bj.Year(), bj.Month(), bj.Day(), 0, 0, 0, 0, clock.Shanghai)
	first := today.AddDate(0, 0, -(StatusDays - 1))
	out := make([]string, 0, StatusDays)
	for i := 0; i < StatusDays; i++ {
		out = append(out, first.AddDate(0, 0, i).Format(time.DateOnly))
	}
	return out, first.UTC()
}

// LoadStatus 组装状态页（不含缓存）。
func LoadStatus(ctx context.Context, q db.Querier, now time.Time, minSamples int64) (*StatusPage, error) {
	page := &StatusPage{ComputedAt: now.UTC(), MinSamples: minSamples, Models: []StatusModel{}, Incidents: []Incident{}}
	// 1) 模型：启用且有在售挂牌
	rows, err := q.Query(ctx, `
		SELECT mc.model_code, mc.display_name, mc.vendor
		  FROM models_catalog mc
		 WHERE mc.status = $1 AND EXISTS (SELECT 1 FROM listings l WHERE l.model_code = mc.model_code AND l.status = $2)
		 ORDER BY mc.model_code`, enum.CatalogEnabled, enum.ListingListed)
	if err != nil {
		return nil, err
	}
	idx := map[string]int{}
	for rows.Next() {
		var m StatusModel
		if err := rows.Scan(&m.ModelCode, &m.DisplayName, &m.Vendor); err != nil {
			rows.Close()
			return nil, err
		}
		m.Listings, m.IncidentIDs = []StatusListing{}, []string{}
		idx[m.ModelCode] = len(page.Models)
		page.Models = append(page.Models, m)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, err
	}
	if len(page.Models) == 0 {
		return page, loadIncidentsInto(ctx, q, now, page)
	}

	// 2) 模型级 24 小时、7 天（滚动窗口，与 listing_metrics 同样按 5 分钟桶对齐）
	from24, from7 := windowStart(now, 24*time.Hour), windowStart(now, 7*24*time.Hour)
	rows, err = q.Query(ctx, `
		SELECT l.model_code,
		       greatest(COALESCE(sum(s.req_n) FILTER (WHERE s.bucket_start >= $2), 0) - COALESCE(sum(s.reversed_related_n) FILTER (WHERE s.bucket_start >= $2), 0), 0)::bigint,
		       greatest(COALESCE(sum(s.success_n) FILTER (WHERE s.bucket_start >= $2), 0) - COALESCE(sum(s.reversed_related_n) FILTER (WHERE s.bucket_start >= $2), 0), 0)::bigint,
		       COALESCE(sum(s.err_429_n) FILTER (WHERE s.bucket_start >= $2), 0)::bigint,
		       sum(s.ttft_p50_ms::bigint * s.req_n) FILTER (WHERE s.bucket_start >= $2 AND s.ttft_p50_ms IS NOT NULL AND s.req_n > 0)::bigint,
		       sum(s.req_n) FILTER (WHERE s.bucket_start >= $2 AND s.ttft_p50_ms IS NOT NULL AND s.req_n > 0)::bigint,
		       greatest(sum(s.req_n) - sum(s.reversed_related_n), 0)::bigint,
		       greatest(sum(s.success_n) - sum(s.reversed_related_n), 0)::bigint,
		       sum(s.err_429_n)::bigint,
		       sum(s.ttft_p50_ms::bigint * s.req_n) FILTER (WHERE s.ttft_p50_ms IS NOT NULL AND s.req_n > 0)::bigint,
		       sum(s.req_n) FILTER (WHERE s.ttft_p50_ms IS NOT NULL AND s.req_n > 0)::bigint
		  FROM listings l JOIN listing_stats_5m s ON s.listing_id = l.id AND s.bucket_start >= $3 AND s.bucket_start <= $1
		 WHERE l.status = $4
		 GROUP BY l.model_code`, now, from24, from7, enum.ListingListed)
	if err != nil {
		return nil, err
	}
	for rows.Next() {
		var code string
		var er24, es24, e24, er7, es7, e7 int64
		var tw24, tn24, tw7, tn7 *int64
		if err := rows.Scan(&code, &er24, &es24, &e24, &tw24, &tn24, &er7, &es7, &e7, &tw7, &tn7); err != nil {
			rows.Close()
			return nil, err
		}
		i, ok := idx[code]
		if !ok {
			continue
		}
		m := &page.Models[i]
		m.SampleN24h, m.Err429N24h, m.SampleN7d = er24, e24, er7
		m.Availability24hPPM, m.TTFT24hMS = rate(er24, es24, e24, tw24, tn24, minSamples)
		m.Availability7dPPM, m.TTFT7dMS = rate(er7, es7, e7, tw7, tn7, minSamples)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, err
	}

	// 3) 每日（北京时间自然日）
	days, firstDay := statusDays(now)
	daily := map[string]map[string]StatusDay{}
	rows, err = q.Query(ctx, `
		SELECT l.model_code, to_char((s.bucket_start AT TIME ZONE 'Asia/Shanghai')::date, 'YYYY-MM-DD'),
		       greatest(sum(s.req_n) - sum(s.reversed_related_n), 0)::bigint,
		       greatest(sum(s.success_n) - sum(s.reversed_related_n), 0)::bigint,
		       sum(s.err_429_n)::bigint
		  FROM listings l JOIN listing_stats_5m s ON s.listing_id = l.id AND s.bucket_start >= $1 AND s.bucket_start <= $2
		 WHERE l.status = $3
		 GROUP BY 1, 2`, firstDay, now, enum.ListingListed)
	if err != nil {
		return nil, err
	}
	for rows.Next() {
		var code, day string
		var er, es, e429 int64
		if err := rows.Scan(&code, &day, &er, &es, &e429); err != nil {
			rows.Close()
			return nil, err
		}
		d := StatusDay{Day: day, SampleN: er, Err429N: e429}
		d.AvailabilityPPM, _ = rate(er, es, e429, nil, nil, minSamples)
		if daily[code] == nil {
			daily[code] = map[string]StatusDay{}
		}
		daily[code][day] = d
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, err
	}
	// 平台探测兜底：窗口与每日
	pm, err := loadProbeWindows(ctx, q, now, probeByModel, nil)
	if err != nil {
		return nil, err
	}
	pd, err := loadProbeDaily(ctx, q, firstDay, now)
	if err != nil {
		return nil, err
	}
	for i := range page.Models {
		m := &page.Models[i]
		w := pm[m.ModelCode]
		m.ProbeN24h, m.ProbeN7d = w.d1.n, w.d7.n
		m.Source24h = fillProbe(&m.Availability24hPPM, &m.TTFT24hMS, w.d1, minSamples)
		m.Source7d = fillProbe(&m.Availability7dPPM, &m.TTFT7dMS, w.d7, minSamples)
		m.Level = statusLevel(m.Availability24hPPM)
		m.Daily = make([]StatusDay, 0, len(days))
		for _, day := range days {
			d, ok := daily[m.ModelCode][day]
			if !ok {
				d = StatusDay{Day: day}
			}
			if a, ok := pd[m.ModelCode][day]; ok {
				d.ProbeN = a.n
				d.Source = fillProbe(&d.AvailabilityPPM, nil, a, minSamples)
			}
			d.Level = statusLevel(d.AvailabilityPPM)
			m.Daily = append(m.Daily, d)
		}
	}

	// 4) 分挂牌（listing_metrics 的 24 小时、7 天窗口）
	rows, err = q.Query(ctx, `
		SELECT l.id, l.model_code, l.short_code, `+poAssetName+`, l.source_tag,
		       m24.success_rate_ppm, m24.ttft_p50_ms, COALESCE(m24.sample_n, 0),
		       m7.success_rate_ppm, m7.ttft_p50_ms, COALESCE(m7.sample_n, 0)
		  FROM listings l JOIN assets a ON a.id = l.asset_id JOIN users u ON u.id = l.seller_id
		  LEFT JOIN listing_metrics m24 ON m24.listing_id = l.id AND m24.time_window = $2
		  LEFT JOIN listing_metrics m7 ON m7.listing_id = l.id AND m7.time_window = $3
		 WHERE l.status = $1
		 ORDER BY l.model_code, l.short_code`, enum.ListingListed, enum.Window24h, enum.Window7d)
	if err != nil {
		return nil, err
	}
	pl, err := loadProbeWindows(ctx, q, now, probeByListing, nil)
	if err != nil {
		rows.Close()
		return nil, err
	}
	for rows.Next() {
		var code string
		var lid int64
		var x StatusListing
		var a24, t24, a7, t7 *int32
		var n24, n7 int32
		if err := rows.Scan(&lid, &code, &x.ShortCode, &x.AssetName, &x.SourceTag, &a24, &t24, &n24, &a7, &t7, &n7); err != nil {
			rows.Close()
			return nil, err
		}
		i, ok := idx[code]
		if !ok {
			continue
		}
		x.SampleN24h, x.SampleN7d = int64(n24), int64(n7)
		x.Availability24hPPM, x.TTFT24hMS = gate64(a24, n24, minSamples), gate64(t24, n24, minSamples)
		x.Availability7dPPM, x.TTFT7dMS = gate64(a7, n7, minSamples), gate64(t7, n7, minSamples)
		w := pl[strconv.FormatInt(lid, 10)]
		x.ProbeN24h, x.ProbeN7d = w.d1.n, w.d7.n
		x.Source24h = fillProbe(&x.Availability24hPPM, &x.TTFT24hMS, w.d1, minSamples)
		x.Source7d = fillProbe(&x.Availability7dPPM, &x.TTFT7dMS, w.d7, minSamples)
		x.Level = statusLevel(x.Availability24hPPM)
		page.Models[i].Listings = append(page.Models[i].Listings, x)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, err
	}

	if err := loadIncidentsInto(ctx, q, now, page); err != nil {
		return nil, err
	}
	page.Level = overallLevel(page)
	return page, nil
}

func gate64(v *int32, n int32, minSamples int64) *int64 {
	g := gate(v, n, minSamples)
	if g == nil {
		return nil
	}
	x := int64(*g)
	return &x
}

func loadIncidentsInto(ctx context.Context, q db.Querier, now time.Time, page *StatusPage) error {
	inc, err := PublicIncidents(ctx, q, now)
	if err != nil {
		return err
	}
	page.Incidents = inc
	idx := map[string]int{}
	for i, m := range page.Models {
		idx[m.ModelCode] = i
	}
	for _, x := range inc {
		if !x.Active {
			continue
		}
		if len(x.Models) == 0 { // 全站事故
			for i := range page.Models {
				page.Models[i].IncidentIDs = append(page.Models[i].IncidentIDs, x.ID)
			}
			continue
		}
		for _, c := range x.Models {
			if i, ok := idx[c]; ok {
				page.Models[i].IncidentIDs = append(page.Models[i].IncidentIDs, x.ID)
			}
		}
	}
	page.Level = overallLevel(page)
	return nil
}

// overallLevel 是全站档位：进行中的 outage / major 事故 → poor，minor → degraded；否则取各模型里最差的档（样本不足不算）。
// 没有进行中的事故、且没有一个模型有足够样本（含没有模型）时返回 unknown（前台「数据不足」），不报「全部服务正常」（评估 G2）。
func overallLevel(page *StatusPage) string {
	lv := StatusOK
	known := false
	worse := func(a string) {
		rank := map[string]int{StatusOK: 0, StatusDegraded: 1, StatusPoor: 2}
		if rank[a] > rank[lv] {
			lv = a
		}
	}
	for _, x := range page.Incidents {
		if !x.Active {
			continue
		}
		known = true
		if x.Impact == ImpactMinor {
			worse(StatusDegraded)
		} else {
			worse(StatusPoor)
		}
	}
	for _, m := range page.Models {
		if m.Level != StatusUnknown {
			known = true
			worse(m.Level)
		}
	}
	if !known {
		return StatusUnknown
	}
	return lv
}

func (c *Cache) statusKey() string { return c.key("status", "v1") }

// InvalidateStatus 清状态页缓存（运营改事故公告之后）。
func (c *Cache) InvalidateStatus(ctx context.Context) {
	if !c.ok() {
		return
	}
	_ = c.R.Del(ctx, c.statusKey()).Err()
}

// GET /api/market/status
func (h *handlers) status(w http.ResponseWriter, r *http.Request) error {
	ctx := r.Context()
	if b, hit := h.cache.get(ctx, h.cache.statusKey()); hit {
		var p StatusPage
		if json.Unmarshal(b, &p) == nil {
			httpx.OK(w, &p)
			return nil
		}
	}
	p, err := LoadStatus(ctx, h.d.DB, h.now(), MinSamples(ctx, h.d.Settings))
	if err != nil {
		return err
	}
	if b, err := json.Marshal(p); err == nil {
		h.cache.set(ctx, h.cache.statusKey(), b, StatusTTL)
	}
	httpx.OK(w, p)
	return nil
}

// GET /api/market/incidents（模型列表横幅；active=1 只要进行中的）
func (h *handlers) incidents(w http.ResponseWriter, r *http.Request) error {
	items, err := PublicIncidents(r.Context(), h.d.DB, h.now())
	if err != nil {
		return err
	}
	if r.URL.Query().Get("active") == "1" {
		out := []Incident{}
		for _, x := range items {
			if x.Active {
				out = append(out, x)
			}
		}
		items = out
	}
	sort.SliceStable(items, func(i, j int) bool { return items[i].Active && !items[j].Active })
	httpx.OK(w, map[string]any{"items": items})
	return nil
}

// fillProbe 是状态页的探测兜底：买家口径的可用率为空（样本不足）而探测样本够时，可用率与首字延迟改用探测，返回 "probe"；
// 否则不动、返回空串。ttft 可传 nil（每日格只有可用率）。
func fillProbe(avail, ttft **int64, a probeAgg, minSamples int64) string {
	if *avail != nil {
		return ""
	}
	s, t := a.gated(minSamples)
	if s == nil {
		return ""
	}
	*avail = s
	if ttft != nil {
		*ttft = t
	}
	return SourceProbe
}

// loadProbeDaily 按模型、北京时间自然日汇总探测（只算在售挂牌，不含卖家自测）。
func loadProbeDaily(ctx context.Context, q db.Querier, from, now time.Time) (map[string]map[string]probeAgg, error) {
	rows, err := q.Query(ctx, `
		SELECT l.model_code, to_char((p.created_at AT TIME ZONE 'Asia/Shanghai')::date, 'YYYY-MM-DD'),
		       count(*)::bigint, count(*) FILTER (WHERE p.success)::bigint
		  FROM verification_probe_calls p JOIN listings l ON l.id = p.listing_id
		 WHERE p.created_at >= $1 AND p.created_at <= $2 AND p.self_test_id IS NULL AND l.status = $3
		 GROUP BY 1, 2`, from, now, enum.ListingListed)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[string]map[string]probeAgg{}
	for rows.Next() {
		var code, day string
		var a probeAgg
		if err := rows.Scan(&code, &day, &a.n, &a.ok); err != nil {
			return nil, err
		}
		if out[code] == nil {
			out[code] = map[string]probeAgg{}
		}
		out[code][day] = a
	}
	return out, rows.Err()
}
