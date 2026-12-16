package market

import (
	"context"
	"net/http"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	"speedtoken/server/internal/app"
	"speedtoken/server/internal/platform/auth"
	"speedtoken/server/internal/platform/db"
	"speedtoken/server/internal/platform/enum"
	"speedtoken/server/internal/platform/httpx"
	"speedtoken/server/internal/platform/ids"
)

const (
	demandID       ids.Kind = "dmd"
	offerID        ids.Kind = "dof"
	demandLifetime          = 7 * 24 * time.Hour
	maxOpenDemands          = 20
	maxDemandPrice          = 1_000_000_000_000 // 微元 / 百万 Token
	demandLimit             = 100
)

func registerDemands(r *app.Router, h *handlers) {
	r.Console("GET /api/console/buy/demands", httpx.Handle(h.buyerDemands))
	r.Console("GET /api/console/buy/demands/{id}/charges", httpx.Handle(h.demandCharges))
	r.Console("GET /api/console/buy/demands/{id}", httpx.Handle(h.buyerDemand))
	r.Console("POST /api/console/buy/demands", httpx.Handle(h.publishDemand))
	r.Console("POST /api/console/buy/demands/{id}/close", httpx.Handle(h.closeDemand))
	r.Console("PUT /api/console/sell/demand-alerts", httpx.Handle(h.setDemandAlerts))
	r.Console("GET /api/console/sell/demands", httpx.Handle(h.sellerDemands))
	r.Console("GET /api/console/sell/demands/{id}/listings", httpx.Handle(h.demandListings))
	r.Seller("POST /api/console/sell/demands/{id}/offers", httpx.Handle(h.answerDemand))
}

type demandTerms struct {
	Model  string `json:"model_code"`
	MaxIn  int64  `json:"max_in_micros_per_m"`
	MaxOut int64  `json:"max_out_micros_per_m"`
}

// 对外只给匿名需求号。卖家视图不包含其他卖家的回应。
type demand struct {
	demandTerms
	ID      string         `json:"id"`
	Kind    enum.ModelKind `json:"kind"`
	Created time.Time      `json:"created_at"`
	Expires time.Time      `json:"expires_at"`
	Closed  *time.Time     `json:"closed_at,omitempty"`
	State   string         `json:"state"`
	key     int64
}
type buyerRequest struct {
	demand
	Offers       []demandOffer       `json:"offers"`
	Alternatives *demandAlternatives `json:"alternatives,omitempty"`
}
type sellerRequest struct {
	demand
	Offer *demandOffer `json:"offer,omitempty"`
	Ready bool         `json:"ready"`
}

func demandUser(w http.ResponseWriter, r *http.Request) (int64, error) {
	w.Header().Set("Cache-Control", "private, no-store")
	uid, ok := auth.UserID(r.Context())
	if !ok {
		return 0, httpx.E(httpx.CodeUnauthorized, "请先登录")
	}
	return uid, nil
}
func demandKey(r *http.Request) (int64, error) {
	id, err := ids.Parse(demandID, r.PathValue("id"))
	if err != nil || id <= 0 {
		return 0, httpx.NotFound("需求不存在")
	}
	return id, nil
}

const demandColumns = `d.id,d.model_code,d.kind,d.max_in,d.max_out,d.created_at,d.expires_at,d.closed_at`

func readDemand(row pgx.Row, now time.Time, extra ...any) (demand, error) {
	var d demand
	dest := []any{&d.key, &d.Model, &d.Kind, &d.MaxIn, &d.MaxOut, &d.Created, &d.Expires, &d.Closed}
	if err := row.Scan(append(dest, extra...)...); err != nil {
		return d, err
	}
	d.ID = ids.Format(demandID, d.key)
	switch {
	case d.Closed != nil:
		d.State = "closed"
	case !now.Before(d.Expires):
		d.State = "expired"
	default:
		d.State = "open"
	}
	return d, nil
}

// 以账号行串行化发布，防止同模型并发发布和并发绕过活跃数上限。过期无需定时任务。
func (h *handlers) publishDemand(w http.ResponseWriter, r *http.Request) error {
	uid, err := demandUser(w, r)
	if err != nil {
		return err
	}
	ctx := r.Context()
	var req demandTerms
	if err := httpx.ReadJSON(w, r, &req, 2048); err != nil {
		return err
	}
	req.Model = strings.TrimSpace(req.Model)
	if req.Model == "" || req.MaxIn <= 0 || req.MaxIn > maxDemandPrice || req.MaxOut < 0 || req.MaxOut > maxDemandPrice {
		return httpx.BadRequest("请指定模型和有效的单价上限")
	}
	var out demand
	err = db.InTx(ctx, h.d.DB, func(tx pgx.Tx) error {
		var active bool
		err := tx.QueryRow(ctx, `SELECT status=$2 FROM users WHERE id=$1 FOR UPDATE`, uid, enum.UserActive).Scan(&active)
		if err != nil {
			return err
		}
		if !active {
			return httpx.E(httpx.CodeForbidden, "账号当前不能发布需求")
		}
		var kind int16
		err = tx.QueryRow(ctx, `SELECT kind FROM models_catalog WHERE model_code=$1 AND status=$2 FOR SHARE`, req.Model, enum.CatalogEnabled).Scan(&kind)
		if db.IsNoRows(err) {
			return httpx.BadRequest("模型未开放")
		}
		if err != nil {
			return err
		}
		if (kind == enum.ModelChat) != (req.MaxOut > 0) {
			return httpx.BadRequest("对话模型请填写输出单价上限，其他模型只填输入单价")
		}
		now := h.now().UTC().Truncate(time.Microsecond)
		var total int
		var duplicate bool
		if err := tx.QueryRow(ctx, `SELECT count(*),count(*) FILTER(WHERE model_code=$2)>0 FROM market_demands
            WHERE buyer_id=$1 AND closed_at IS NULL AND expires_at>$3`, uid, req.Model, now).Scan(&total, &duplicate); err != nil {
			return err
		}
		if duplicate {
			return httpx.Conflict("这个模型已有进行中的需求，请刷新查看")
		}
		if total >= maxOpenDemands {
			return httpx.Conflict("已有 20 条进行中的需求，请先关闭不需要的需求")
		}
		out, err = readDemand(tx.QueryRow(ctx, `INSERT INTO market_demands AS d
            (id,buyer_id,model_code,kind,max_in,max_out,created_at,expires_at)
            VALUES ($1,$2,$3,$4,$5,$6,$7,$8) RETURNING `+demandColumns,
			ids.New(), uid, req.Model, kind, req.MaxIn, req.MaxOut, now, now.Add(demandLifetime)), now)
		return err
	})
	if err != nil {
		return err
	}
	httpx.OK(w, buyerRequest{demand: out, Offers: []demandOffer{}})
	return nil
}

func (h *handlers) buyerDemands(w http.ResponseWriter, r *http.Request) error {
	uid, err := demandUser(w, r)
	if err != nil {
		return err
	}
	ctx := r.Context()
	now := h.now().UTC()
	rows, err := h.d.DB.Query(ctx, `SELECT `+demandColumns+` FROM market_demands d WHERE d.buyer_id=$1
        AND ($2='' OR d.model_code=$2)
        ORDER BY (d.closed_at IS NULL AND d.expires_at>$3) DESC,d.created_at DESC,d.id DESC LIMIT $4`,
		uid, strings.TrimSpace(r.URL.Query().Get("model")), now, demandLimit+1)
	if err != nil {
		return err
	}
	list, err := pgx.CollectRows(rows, func(row pgx.CollectableRow) (demand, error) { return readDemand(row, now) })
	if err != nil {
		return err
	}
	keys := make([]int64, 0, len(list))
	for _, d := range list[:min(len(list), demandLimit)] {
		keys = append(keys, d.key)
	}
	offers, err := h.readDemandOffers(ctx, h.d.DB, keys, 0, now)
	if err != nil {
		return err
	}
	items := make([]buyerRequest, 0, len(keys))
	for i, id := range keys {
		items = append(items, buyerRequest{demand: list[i], Offers: offers[id]})
	}
	httpx.OK(w, map[string]any{"items": items, "truncated": len(list) > demandLimit, "as_of": now})
	return nil
}

func (h *handlers) buyerDemand(w http.ResponseWriter, r *http.Request) error {
	return h.ownDemand(w, r, false)
}
func (h *handlers) closeDemand(w http.ResponseWriter, r *http.Request) error {
	return h.ownDemand(w, r, true)
}
func (h *handlers) ownDemand(w http.ResponseWriter, r *http.Request, closeIt bool) error {
	uid, err := demandUser(w, r)
	if err != nil {
		return err
	}
	id, err := demandKey(r)
	if err != nil {
		return err
	}
	ctx := r.Context()
	var out buyerRequest
	err = db.InTx(ctx, h.d.DB, func(tx pgx.Tx) error {
		query := `SELECT ` + demandColumns + ` FROM market_demands d WHERE d.id=$1 AND d.buyer_id=$2`
		if closeIt {
			query += " FOR UPDATE"
		}
		now := h.now().UTC()
		d, err := readDemand(tx.QueryRow(ctx, query, id, uid), now)
		if db.IsNoRows(err) {
			return httpx.NotFound("需求不存在")
		}
		if err != nil {
			return err
		}
		if closeIt && d.State == "open" {
			now = h.now().UTC().Truncate(time.Microsecond)
			if !now.Before(d.Expires) {
				d.State = "expired"
			} else {
				if _, err := tx.Exec(ctx, `UPDATE market_demands SET closed_at=$2 WHERE id=$1`, id, now); err != nil {
					return err
				}
				d.Closed = &now
				d.State = "closed"
			}
		}
		offers, err := h.readDemandOffers(ctx, tx, []int64{id}, 0, now)
		if err != nil {
			return err
		}
		out = buyerRequest{demand: d, Offers: offers[id]}
		if !closeIt && d.State == "open" && r.URL.Query().Get("alternatives") == "1" {
			out.Alternatives, err = h.demandAlternatives(ctx, tx, id, uid, now)
			if err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		return err
	}
	httpx.OK(w, out)
	return nil
}

func (h *handlers) sellerDemands(w http.ResponseWriter, r *http.Request) error {
	uid, err := demandUser(w, r)
	if err != nil {
		return err
	}
	ctx := r.Context()
	frozen, err := h.demandSeller(ctx, uid)
	if err != nil {
		return err
	}
	page, err := httpx.ParsePage(r)
	if err != nil {
		return err
	}
	now := h.now().UTC()
	var alerts bool
	if err := h.d.DB.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM market_demand_alerts WHERE seller_id=$1 AND enabled)`, uid).Scan(&alerts); err != nil {
		return err
	}
	args := h.demandArgs(ctx, now, uid)
	q := r.URL.Query()
	args["sellers"], args["model"] = []int64{uid}, strings.TrimSpace(q.Get("model"))
	args["mine"], args["ready"], args["stale"] = q.Get("mine") == "1", q.Get("ready") == "1", q.Get("stale") == "1"
	args["size"], args["offset"] = page.PageSize, page.Offset()
	rows, err := h.d.DB.Query(ctx, sellerDemandStatus+`
        SELECT `+demandColumns+`,count(*) OVER (),d.ready FROM matches d
        WHERE strpos(lower(d.model_code),lower(@model))>0 AND (NOT @mine OR d.mine)
          AND (NOT @ready OR d.ready) AND (NOT @stale OR d.stale)
        ORDER BY d.ready DESC,d.stale DESC,d.mine,d.expires_at,d.id LIMIT @size OFFSET @offset`, args)
	if err != nil {
		return err
	}
	var total int64
	items, err := pgx.CollectRows(rows, func(row pgx.CollectableRow) (sellerRequest, error) {
		var ready bool
		d, err := readDemand(row, now, &total, &ready)
		return sellerRequest{demand: d, Ready: ready}, err
	})
	if err != nil {
		return err
	}
	keys := make([]int64, 0, len(items))
	for _, d := range items {
		keys = append(keys, d.key)
	}
	offers, err := h.readDemandOffers(ctx, h.d.DB, keys, uid, now)
	if err != nil {
		return err
	}
	for i, d := range items {
		if own := offers[d.key]; len(own) > 0 {
			items[i].Offer = &own[0]
		}
	}
	httpx.OK(w, map[string]any{"alerts_enabled": alerts, "as_of": now, "items": items, "frozen": frozen, "page": page.Page, "page_size": page.PageSize, "total": total})
	return nil
}

func (h *handlers) demandSeller(ctx context.Context, uid int64) (bool, error) {
	var frozen bool
	err := h.d.DB.QueryRow(ctx, `SELECT s.status=$2 FROM users u JOIN seller_profiles s ON s.user_id=u.id
        WHERE u.id=$1 AND u.status=$3 AND ((s.status=$4 AND u.can_sell) OR s.status=$2)`,
		uid, enum.SellerFrozen, enum.UserActive, enum.SellerApproved).Scan(&frozen)
	if db.IsNoRows(err) {
		return false, httpx.E(httpx.CodeForbidden, "仅已开通卖出的账号可查看市场机会")
	}
	return frozen, err
}
