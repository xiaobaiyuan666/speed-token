package market

import (
	"context"
	"fmt"
	"maps"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	"speedtoken/server/internal/notify"
	"speedtoken/server/internal/platform/auth"
	"speedtoken/server/internal/platform/db"
	"speedtoken/server/internal/platform/enum"
	"speedtoken/server/internal/platform/httpx"
	"speedtoken/server/internal/platform/money"
)

// 两个开关只控制自选提醒，不影响在用挂牌的涨价、下架等交易通知。
type watchPreferences struct {
	Supply  bool `json:"supply_enabled"`
	Drop    bool `json:"drop_enabled"`
	Percent int  `json:"drop_percent"`
}

type watchAccount struct {
	ID       int64
	Codes    []string
	Prefs    watchPreferences
	Snapshot watchSnapshot
}

// 版本号随行情变化递增，允许同一模型下次断供后再次提醒。
type watchSnapshot struct {
	Revision int64                 `json:"revision"`
	Models   map[string]watchPoint `json:"models"`
}

type watchPoint struct {
	Available bool  `json:"available"`
	Minimum   int64 `json:"minimum"`
	// 零权重表示没有可比的纯净计费报价，区别于单价为零。
	Weights Weights `json:"weights"`
}

const watchColumns = `w.user_id, w.model_codes, w.supply_enabled, w.drop_enabled, w.drop_percent, w.alert_snapshot`

func scanWatch(row pgx.Row) (watchAccount, error) {
	var v watchAccount
	err := row.Scan(&v.ID, &v.Codes, &v.Prefs.Supply, &v.Prefs.Drop, &v.Prefs.Percent, &v.Snapshot)
	return v, err
}

func lockWatch(ctx context.Context, tx pgx.Tx, uid int64, now time.Time) (watchAccount, error) {
	if _, err := tx.Exec(ctx, `INSERT INTO user_watchlists (user_id, updated_at) VALUES ($1, $2) ON CONFLICT (user_id) DO NOTHING`, uid, now); err != nil {
		return watchAccount{}, err
	}
	return scanWatch(tx.QueryRow(ctx, `SELECT `+watchColumns+` FROM user_watchlists w WHERE user_id=$1 FOR UPDATE`, uid))
}

func (h *handlers) getWatchAlerts(w http.ResponseWriter, r *http.Request) error {
	uid, ok := auth.UserID(r.Context())
	if !ok {
		return httpx.E(httpx.CodeUnauthorized, "请先登录")
	}
	var p watchPreferences
	err := h.d.DB.QueryRow(r.Context(), `SELECT supply_enabled,drop_enabled,drop_percent FROM user_watchlists WHERE user_id=$1`, uid).Scan(&p.Supply, &p.Drop, &p.Percent)
	if db.IsNoRows(err) {
		p = watchPreferences{Supply: true, Drop: true, Percent: 1}
	} else if err != nil {
		return err
	}
	httpx.OK(w, p)
	return nil
}

func (h *handlers) putWatchAlerts(w http.ResponseWriter, r *http.Request) error {
	ctx := r.Context()
	uid, ok := auth.UserID(ctx)
	if !ok {
		return httpx.E(httpx.CodeUnauthorized, "请先登录")
	}
	var req struct {
		Supply  *bool `json:"supply_enabled"`
		Drop    *bool `json:"drop_enabled"`
		Percent int   `json:"drop_percent"`
	}
	if err := httpx.ReadJSON(w, r, &req, 1024); err != nil {
		return err
	}
	if req.Supply == nil || req.Drop == nil || req.Percent < 1 || req.Percent > 100 {
		return httpx.BadRequest("请指定两类提醒开关和 1 至 100 的整数降幅")
	}
	p := watchPreferences{Supply: *req.Supply, Drop: *req.Drop, Percent: req.Percent}
	weights := LoadWeights(ctx, h.d.Settings)
	err := db.InTx(ctx, h.d.DB, func(tx pgx.Tx) error {
		a, err := lockWatch(ctx, tx, uid, h.now())
		if err != nil {
			return err
		}
		if err := a.seed(ctx, tx, a.Codes, p, weights, h.now()); err != nil {
			return err
		}
		_, err = tx.Exec(ctx, `UPDATE user_watchlists SET supply_enabled=$2, drop_enabled=$3,
                drop_percent=$4,alert_snapshot=$5 WHERE user_id=$1`, uid, p.Supply, p.Drop, p.Percent, a.Snapshot)
		return err
	})
	if err != nil {
		return err
	}
	httpx.OK(w, p)
	return nil
}

// 新加入的模型即时取基准。跨设备合并、重新排序及无关开关的变化都不覆盖已有基准。
func (a *watchAccount) seed(ctx context.Context, tx pgx.Tx, codes []string, p watchPreferences, weights Weights, now time.Time) error {
	resetSupply := p.Supply && !a.Prefs.Supply
	resetPrice := p.Drop && (!a.Prefs.Drop || p.Percent != a.Prefs.Percent)
	next := make(map[string]watchPoint, len(codes))
	var need []string
	for _, code := range codes {
		old, ok := a.Snapshot.Models[code]
		if !ok || resetSupply || resetPrice {
			need = append(need, code)
		}
		if ok {
			next[code] = old
		}
	}
	if len(need) > 0 {
		offers, err := readWatchOffers(ctx, tx, need, weights, now)
		if err != nil {
			return err
		}
		for _, code := range need {
			point := offers.point(code, a.ID)
			if old, ok := next[code]; ok {
				if !resetSupply {
					point.Available = old.Available
				}
				if !resetPrice {
					point.Minimum, point.Weights = old.Minimum, old.Weights
				}
			}
			next[code] = point
		}
	}
	a.Snapshot.Models = next
	return nil
}

type watchOffer struct {
	seller, owner int64
	clean         bool
	price         int64
}

type watchOffers struct {
	byModel map[string][]watchOffer
	weights Weights
}

// 一批账号共读一次行情。只取检查时已生效、未撤销的价格，同一挂牌的生效区间由数据库约束互斥。
// 供给含买家承担附加费的报价，降价只比较纯净计费。按市场综合单价的精度四舍五入。
func readWatchOffers(ctx context.Context, q db.Querier, codes []string, weights Weights, now time.Time) (watchOffers, error) {
	offers := watchOffers{byModel: make(map[string][]watchOffer), weights: weights}
	rows, err := q.Query(ctx, `SELECT l.model_code, l.seller_id, a.seller_id, l.overhead_bearer=$6,
              round((p.price_in::numeric*$7::bigint + p.price_out::numeric*$8::bigint)/($7::bigint+$8::bigint))::bigint AS price
         FROM listings l JOIN models_catalog m ON m.model_code=l.model_code
         JOIN assets a ON a.id=l.asset_id
         JOIN listing_prices p ON p.listing_id=l.id
        WHERE l.model_code=ANY($1) AND m.status=$2 AND l.status=$3 AND l.verify_status=$4
          AND p.canceled_at IS NULL AND p.effective_from <= $5 AND (p.effective_to IS NULL OR p.effective_to > $5)
        ORDER BY l.model_code, price`, codes, enum.CatalogEnabled, enum.ListingListed, enum.VerifyVerified, now, enum.OverheadSeller, weights.In, weights.Out)
	if err != nil {
		return offers, err
	}
	defer rows.Close()
	for rows.Next() {
		var o watchOffer
		var code string
		if err := rows.Scan(&code, &o.seller, &o.owner, &o.clean, &o.price); err != nil {
			return offers, err
		}
		offers.byModel[code] = append(offers.byModel[code], o)
	}
	return offers, rows.Err()
}

func (offers watchOffers) point(code string, uid int64) watchPoint {
	var p watchPoint
	for _, o := range offers.byModel[code] {
		if ownsListing(uid, o.seller, o.owner) {
			continue
		}
		p.Available = true
		if o.clean {
			p.Minimum, p.Weights = o.price, offers.weights
			break
		}
	}
	return p
}

// 先拆出整百再相乘，既避免大单价溢出，也不会把略低于阈值的降幅进位。
func meetsDrop(before, after int64, percent int) bool {
	remain := int64(100 - percent)
	return before > 0 && after <= before/100*remain+(before%100)*remain/100
}

func watchPrice(n int64) string {
	return "¥" + strings.TrimRight(strings.TrimRight(money.FormatYuan(money.Micros(n), 6), "0"), ".")
}

func watchMessage(p watchPreferences, code string, old, now watchPoint) notify.Message {
	switch {
	case p.Supply && !old.Available && now.Available:
		return notify.Message{Kind: notify.KindWatchSupply, Title: "自选模型恢复供应 · " + code,
			Body: code + " 已有通过验证的在售报价。打开模型页查看卖家、价格和实测表现。"}
	case p.Drop && old.Available && now.Available && now.Weights != (Weights{}) && old.Weights == now.Weights &&
		meetsDrop(old.Minimum, now.Minimum, p.Percent):
		return notify.Message{Kind: notify.KindWatchPriceDrop, Title: "自选模型降价 · " + code,
			Body: fmt.Sprintf("%s 的最低综合单价从 %s 降至 %s / 百万 Token，降幅达到你设置的 %d%%。仅比较纯净计费报价，输入与输出权重为 %d∶%d。实际费用取决于用量和所选报价。",
				code, watchPrice(old.Minimum), watchPrice(now.Minimum), p.Percent, now.Weights.In, now.Weights.Out)}
	}
	return notify.Message{}
}

func (a *watchAccount) check(ctx context.Context, tx pgx.Tx, offers watchOffers) error {
	next := make(map[string]watchPoint, len(a.Codes))
	for _, code := range a.Codes {
		now := offers.point(code, a.ID)
		next[code] = now
		old, known := a.Snapshot.Models[code]
		if !known || now == old {
			continue
		}
		msg := watchMessage(a.Prefs, code, old, now)
		if msg.Kind == 0 {
			continue
		}
		msg.UserID = a.ID
		msg.Target = "/hall/" + url.PathEscape(code) + "?view=market"
		msg.DedupeKey = fmt.Sprintf("watch:%d:%s", a.Snapshot.Revision, code)
		if _, err := notify.Send(ctx, tx, msg); err != nil {
			return err
		}
	}
	if maps.Equal(next, a.Snapshot.Models) {
		return nil
	}
	snapshot := watchSnapshot{Revision: a.Snapshot.Revision + 1, Models: next}
	_, err := tx.Exec(ctx, `UPDATE user_watchlists SET alert_snapshot=$2 WHERE user_id=$1`, a.ID, snapshot)
	return err
}

const watchBatchSize = 128

// 发信和推进基准在同一事务内。编辑中的账号留到下一次检查，避免持有整个自选表的锁。
func (a *Aggregator) WatchAlertsJob(ctx context.Context) error {
	weights := LoadWeights(ctx, a.Settings)
	var after int64
	for {
		var last int64
		err := db.InTx(ctx, a.DB, func(tx pgx.Tx) error {
			last = 0
			rows, err := tx.Query(ctx, `SELECT `+watchColumns+`
                FROM user_watchlists w JOIN users u ON u.id=w.user_id
               WHERE w.user_id>$1 AND u.status=$2 AND cardinality(w.model_codes)>0
                 AND (w.supply_enabled OR w.drop_enabled)
               ORDER BY w.user_id LIMIT $3 FOR UPDATE OF w SKIP LOCKED`, after, enum.UserActive, watchBatchSize)
			if err != nil {
				return err
			}
			accounts, err := pgx.CollectRows(rows, func(row pgx.CollectableRow) (watchAccount, error) { return scanWatch(row) })
			if err != nil || len(accounts) == 0 {
				return err
			}
			if len(accounts) == watchBatchSize {
				last = accounts[len(accounts)-1].ID
			}
			unique := make(map[string]bool)
			var codes []string
			for _, account := range accounts {
				for _, code := range account.Codes {
					if !unique[code] {
						unique[code] = true
						codes = append(codes, code)
					}
				}
			}
			offers, err := readWatchOffers(ctx, tx, codes, weights, a.now())
			if err != nil {
				return err
			}
			for i := range accounts {
				if err := accounts[i].check(ctx, tx, offers); err != nil {
					return err
				}
			}
			return nil
		})
		if err != nil || last == 0 {
			return err
		}
		after = last
	}
}
