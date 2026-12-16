package market

// 自选模型保存到账号，登录后合并本机数据。
//
//	GET /api/console/hall/watchlist   → {model_codes, updated_at}
//	PUT /api/console/hall/watchlist   {model_codes, merge?, remove_codes?}：merge = false 整体替换；merge = true 与账号里已有的合并（已有的在前，新的按顺序追加），
//	                                  游客首次同步后只增补明确关注的模型，remove_codes 指定要移除的模型，避免旧设备覆盖其他变更。
//	表：user_watchlists（迁移 20261121000503）。不在模型目录里的代码静默丢弃；去重后最多 200 个。

import (
	"context"
	"net/http"
	"slices"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	"speedtoken/server/internal/platform/auth"
	"speedtoken/server/internal/platform/db"
	"speedtoken/server/internal/platform/httpx"
)

// MaxWatchlist 是自选上限。
const MaxWatchlist = 200

// Watchlist 是账号自选。
type Watchlist struct {
	ModelCodes []string   `json:"model_codes"`
	UpdatedAt  *time.Time `json:"updated_at"`
}

// MergeWatch 合并两个自选列表：a 在前保持顺序，b 里 a 没有的按顺序追加；去空白、去重。
func MergeWatch(a, b []string) []string {
	out := []string{}
	for _, list := range [][]string{a, b} {
		for _, c := range list {
			if c = strings.TrimSpace(c); c != "" && len(c) <= 128 && !slices.Contains(out, c) {
				out = append(out, c)
			}
		}
	}
	return out
}

func loadWatchlist(ctx context.Context, q db.Querier, uid int64) (Watchlist, error) {
	sql := `SELECT model_codes, updated_at FROM user_watchlists WHERE user_id = $1`
	var w Watchlist
	err := q.QueryRow(ctx, sql, uid).Scan(&w.ModelCodes, &w.UpdatedAt)
	if db.IsNoRows(err) {
		return Watchlist{ModelCodes: []string{}}, nil
	}
	if w.ModelCodes == nil {
		w.ModelCodes = []string{}
	}
	return w, err
}

// GET /api/console/hall/watchlist
func (h *handlers) getWatchlist(w http.ResponseWriter, r *http.Request) error {
	uid, ok := auth.UserID(r.Context())
	if !ok {
		return httpx.E(httpx.CodeUnauthorized, "请先登录")
	}
	wl, err := loadWatchlist(r.Context(), h.d.DB, uid)
	if err != nil {
		return err
	}
	httpx.OK(w, wl)
	return nil
}

type watchlistReq struct {
	ModelCodes  []string `json:"model_codes"`
	Merge       bool     `json:"merge"`
	RemoveCodes []string `json:"remove_codes,omitempty"`
}

// PUT /api/console/hall/watchlist
func (h *handlers) putWatchlist(w http.ResponseWriter, r *http.Request) error {
	ctx := r.Context()
	uid, ok := auth.UserID(ctx)
	if !ok {
		return httpx.E(httpx.CodeUnauthorized, "请先登录")
	}
	var req watchlistReq
	if err := httpx.ReadJSON(w, r, &req, 64<<10); err != nil {
		return err
	}
	if !req.Merge && len(req.RemoveCodes) > 0 {
		return httpx.BadRequest("增量取消自选请指定 merge=true")
	}
	if len(req.ModelCodes) > 2*MaxWatchlist || len(req.RemoveCodes) > 2*MaxWatchlist {
		return httpx.BadRequest("自选最多 200 个模型")
	}
	weights := LoadWeights(ctx, h.d.Settings)
	var out Watchlist
	err := db.InTx(ctx, h.d.DB, func(tx pgx.Tx) error {
		cur, err := lockWatch(ctx, tx, uid, h.now())
		if err != nil {
			return err
		}
		next := MergeWatch(req.ModelCodes, nil)
		if req.Merge {
			next = MergeWatch(cur.Codes, req.ModelCodes)
			if len(req.RemoveCodes) > 0 {
				remove := MergeWatch(req.RemoveCodes, nil)
				next = slices.DeleteFunc(next, func(code string) bool { return slices.Contains(remove, code) })
			}
		}
		// 只留目录里有的模型（下线的模型保留，目录删除的才丢）
		if len(next) > 0 {
			rows, err := tx.Query(ctx, `SELECT model_code FROM models_catalog WHERE model_code = ANY ($1)`, next)
			if err != nil {
				return err
			}
			known, err := pgx.CollectRows(rows, pgx.RowTo[string])
			if err != nil {
				return err
			}
			next = slices.DeleteFunc(next, func(c string) bool { return !slices.Contains(known, c) })
		}
		if len(next) > MaxWatchlist {
			return httpx.BadRequest("自选最多 200 个模型")
		}
		now := h.now()
		if err := cur.seed(ctx, tx, next, cur.Prefs, weights, now); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `UPDATE user_watchlists SET model_codes = $2, updated_at = $3, alert_snapshot=$4 WHERE user_id = $1`, uid, next, now, cur.Snapshot); err != nil {
			return err
		}
		out = Watchlist{ModelCodes: next, UpdatedAt: &now}
		return nil
	})
	if err != nil {
		return err
	}
	httpx.OK(w, out)
	return nil
}
