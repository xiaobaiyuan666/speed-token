package report

import (
	"math/big"
	"net/http"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	"speedtoken/server/internal/platform/enum"
	"speedtoken/server/internal/platform/httpx"
	"speedtoken/server/internal/platform/overhead"
)

// 试算和用量导出都以十万笔为界。不能用前几笔的价格差推断整个期间。
const compareCallLimit = 100_000

type compareWorkload struct {
	Input  int64 `json:"input"` // 含缓存，已剔除原线路附加量
	Output int64 `json:"output"`
	Read   int64 `json:"read"`
	Write  int64 `json:"write"`
}

type compareGroup struct {
	compareWorkload
	Calls int `json:"calls"`
}

type compareUsage struct {
	From       string         `json:"from"`
	To         string         `json:"to"`
	Models     []string       `json:"models"`
	Model      string         `json:"model_code"`
	Listing    string         `json:"listing,omitempty"`
	Kind       string         `json:"kind"`
	Limit      int            `json:"limit"`
	OverLimit  bool           `json:"over_limit"`
	Calls      int            `json:"calls"`
	Estimated  int            `json:"estimated"`
	Incomplete int            `json:"incomplete"`
	Cost       string         `json:"cost_micros"`
	Groups     []compareGroup `json:"groups"`
}

// 还原规则同请求详情的 repriceWorkload。买家承担时要用成交当时的单价顺序扣减，
// 卖家承担时账单已经扣过。平台改判后的缓存数同样直接取计费分项。
func compareTokens(kind, call, bearer int16, b overhead.Buckets, output, extra int64, prices *overhead.Prices) (compareWorkload, bool) {
	const safe = 1<<53 - 1 // 用量会交给浏览器的逐笔试算
	if b.Input < 0 || b.Input > safe || b.CacheRead < 0 || b.CacheRead > safe || b.CacheWrite < 0 || b.CacheWrite > safe ||
		b.Total() <= 0 || b.Total() > safe || output < 0 || output > safe || extra < 0 || extra > safe {
		return compareWorkload{}, false
	}
	if kind == enum.ModelChat {
		if call != enum.CallChat && call != enum.CallMessages && call != enum.CallResponses {
			return compareWorkload{}, false
		}
	} else if !enum.IsEmbedLike(call) || enum.CallTypeOfKind(kind) != call || output != 0 || b.CacheRead+b.CacheWrite != 0 {
		return compareWorkload{}, false
	}
	switch bearer {
	case enum.OverheadBuyer:
		if extra >= b.Total() {
			return compareWorkload{}, false
		}
		if extra > 0 {
			if prices == nil {
				if max(b.Input, b.CacheRead, b.CacheWrite) != b.Total() {
					return compareWorkload{}, false
				}
				prices = &overhead.Prices{} // 只有一项，缺少价格也不影响扣减顺序
			}
			b = overhead.Deduct(b, extra, *prices)
		}
	case enum.OverheadSeller:
	case 0:
		if extra != 0 {
			return compareWorkload{}, false
		}
	default:
		return compareWorkload{}, false
	}
	return compareWorkload{Input: b.Total(), Output: output, Read: b.CacheRead, Write: b.CacheWrite}, true
}

// 只读当前买家的已计费明细，按相同用量归组。每组仍按一次请求计价取整后乘次数。
// 退回的钱包分录不改变原成交价。替代报价只试算指定短码的正扣费请求。
func (h *handlers) buyUsageCompare(w http.ResponseWriter, r *http.Request) error {
	uid, err := userID(r)
	if err != nil {
		return err
	}
	q := r.URL.Query()
	days := 7
	switch q.Get("days") {
	case "30":
		days = 30
	case "", "7":
	default:
		return httpx.BadRequest("请选择近 7 天或 30 天")
	}
	model := strings.TrimSpace(q.Get("model"))
	listing := q.Get("listing")
	if q.Has("listing") && (!listingShortCode.MatchString(listing) || model == "" || days != 7) {
		return httpx.BadRequest("替代报价需要模型、挂牌短码和近 7 天用量")
	}
	now := h.now()
	today := bjDay(now)
	from := today.AddDate(0, 0, 1-days)
	out := compareUsage{From: from.Format(time.DateOnly), To: today.Format(time.DateOnly), Limit: compareCallLimit, Models: []string{}, Model: model, Cost: "0", Groups: []compareGroup{}}
	out.Listing = listing
	w.Header().Set("Cache-Control", "private, no-store")
	ctx := r.Context()
	// 默认选择期间原扣费最高的模型。显式选择的模型没有用量时不代选。
	list, err := h.d.DB.Query(ctx, `
		SELECT u.model_code, count(*), COALESCE(m.kind,0), COALESCE(m.status,0)
		FROM usage_records u LEFT JOIN models_catalog m ON m.model_code=u.model_code
		WHERE u.user_id=$1 AND u.request_time >= $2 AND u.request_time <= $3 AND u.billing_state=$4
		  AND ($5='' OR (u.listing_id=(SELECT id FROM listings WHERE short_code=$5) AND u.buyer_cost>0 AND u.model_code=$6))
		GROUP BY u.model_code,m.kind,m.status ORDER BY sum(u.buyer_cost) DESC, u.model_code`,
		uid, from, now, enum.BillingCharged, listing, model)
	if err != nil {
		return err
	}
	defer list.Close()
	var kind int16
	for list.Next() {
		var code string
		var k, status int16
		var n int64
		if err := list.Scan(&code, &n, &k, &status); err != nil {
			return err
		}
		out.Models = append(out.Models, code)
		if out.Model == "" {
			out.Model = code
		}
		if code == out.Model {
			out.OverLimit = n > compareCallLimit
			if status == enum.CatalogEnabled && enum.ModelKind(k).Valid() {
				kind = k
				out.Kind = enum.ModelKind(k).Code()
			}
		}
	}
	if err := list.Err(); err != nil {
		return err
	}
	if kind == 0 || out.OverLimit {
		httpx.OK(w, out)
		return nil
	}
	rows, err := h.d.DB.Query(ctx, `
		SELECT u.usage_source,u.call_type,u.buyer_cost,u.in_tokens,u.out_tokens,u.cache_read_tokens,u.cache_write_tokens,
			COALESCE(u.overhead_bearer,0),u.overhead_tokens,p.price_in,p.price_cache_read,p.price_cache_write
		FROM usage_records u
		LEFT JOIN listing_prices p ON p.id=u.price_id AND p.listing_id=u.listing_id AND u.overhead_tokens>0
		WHERE u.user_id=$1 AND u.request_time >= $2 AND u.request_time <= $3 AND u.billing_state=$4 AND u.model_code=$5
		  AND ($7='' OR (u.listing_id=(SELECT id FROM listings WHERE short_code=$7) AND u.buyer_cost>0))
		LIMIT $6`, uid, from, now, enum.BillingCharged, out.Model, compareCallLimit+1, listing)
	if err != nil {
		return err
	}
	defer rows.Close()
	if err := out.collect(rows, kind); err != nil {
		return err
	}
	httpx.OK(w, out)
	return nil
}

// 两个入口共享逐笔还原、按相同用量归组及十万笔上限。复购检查另行排除未完整交付和已全额退回的请求。
func (out *compareUsage) collect(rows pgx.Rows, kind int16) error {
	index := make(map[compareWorkload]int)
	var total big.Int
	for rows.Next() {
		if out.Calls+out.Incomplete+out.Estimated >= compareCallLimit {
			// 两次读取之间可能有新入账的请求。
			out.OverLimit = true
			out.Groups = []compareGroup{}
			out.Calls, out.Incomplete, out.Estimated = 0, 0, 0
			return nil
		}
		var source, call, bearer int16
		var cost, output, extra int64
		var pin, pr, pw *int64
		var b overhead.Buckets
		if err := rows.Scan(&source, &call, &cost, &b.Input, &output, &b.CacheRead, &b.CacheWrite, &bearer, &extra, &pin, &pr, &pw); err != nil {
			return err
		}
		if source == enum.UsageEstimated || source == enum.UsagePlatformEstimated {
			out.Estimated++
			continue
		}
		var p *overhead.Prices
		if pin != nil && pr != nil && pw != nil {
			p = &overhead.Prices{Input: *pin, CacheRead: *pr, CacheWrite: *pw}
		}
		g, ok := compareTokens(kind, call, bearer, b, output, extra, p)
		if !ok || cost < 0 || (source != enum.UsageUpstream && source != enum.UsagePlatform) {
			out.Incomplete++
			continue
		}
		out.Calls++
		total.Add(&total, big.NewInt(cost))
		if i, ok := index[g]; ok {
			out.Groups[i].Calls++
		} else {
			index[g] = len(out.Groups)
			out.Groups = append(out.Groups, compareGroup{compareWorkload: g, Calls: 1})
		}
	}
	if err := rows.Err(); err != nil {
		return err
	}
	out.Cost = total.String()
	return nil
}
