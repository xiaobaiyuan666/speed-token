package pricing

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	"speedtoken/server/internal/app"
	"speedtoken/server/internal/automation"
	"speedtoken/server/internal/notify"
	"speedtoken/server/internal/platform/audit"
	"speedtoken/server/internal/platform/auth"
	"speedtoken/server/internal/platform/clock"
	"speedtoken/server/internal/platform/db"
	"speedtoken/server/internal/platform/enum"
	"speedtoken/server/internal/platform/httpx"
	"speedtoken/server/internal/platform/ids"
	"speedtoken/server/internal/platform/money"
	"speedtoken/server/internal/platform/settings"
)

// 卖家调价与批量。
//
//	自动调价规则（listing_price_rules，一个挂牌一条，卖家自己设）：
//	  mode guide  = 平台指导价 × ratio_ppm（950000 = 95%）；
//	  mode market = 市场最低价 ×（1 − ratio_ppm）（10000 = 减 1%），参考的是前一日收盘（北京 0 点）时他人在售的纯净计费挂牌，不含自己；
//	  必须设底价（floor_in / floor_out），算出的价低于底价按底价、高于限价上限按上限。
//	任务 pricing.auto_rules（每 10 分钟）：每条规则每个北京自然日最多执行一次，照 6.3 由系统代提交（降价下个整分钟生效、涨价公示后生效、
//	  占每日改价次数）。内置规则、没有开关；算出的价低于模型限价下限、但不低于卖家自己设的底价时照常代调，
//	  与卖家手动改到下限以下同一口径——进入低价观察期加密抽检；不再按「7 天内已代调 3 次」转卖家确认（规则是卖家定的，
//	  每天最多一次、受每日改价次数与卖家底价约束）。只有卖家底价已高于限价上限、今天改价次数用完、没有参考价时才转卖家待办。
//	  每次代调写审计（系统 + 规则 + 依据）并发站内信。
//	批量改价：资产下多个挂牌按指导价 / 市场最低价 / 参考价的统一比例改价，先预览（逐行生效时间与今天剩余次数），再逐个提交、汇总成功与失败。
//	降到上限：限价上限下调后挂牌价超出的，一键把超出的那项降到上限（卖家自己的改价，占次数）。

// ruleAutoPrice 的规则：卖家设的规则，系统只是代执行，结论对卖家不算不利（不开放人工复核申请，卖家随时可关规则或手动改价）。
var ruleAutoPrice = automation.Define(automation.Rule{Name: "listing_price.auto_adjust", Version: 1, Desc: "卖家设置了自动调价规则的挂牌，系统每天最多代为调价一次（降价下一分钟生效，涨价公示后生效，计入每日改价次数）。",
	Label: "按卖家自动调价规则代改价"})

// 规则方式（listing_price_rules.mode）。
const (
	RuleModeGuide  int16 = 1
	RuleModeMarket int16 = 2
)

// 最近一次执行结果（listing_price_rules.last_outcome）。
const (
	RuleChanged    int16 = 1 // 已代调
	RuleUnchanged  int16 = 2 // 价格不变
	RuleNeedSeller int16 = 3 // 底价已高于限价上限、或提交被拒：没代调，等卖家处理
	RuleNoQuota    int16 = 4 // 今天改价次数已用完
	RuleRepeat     int16 = 5 // 旧口径：7 天内已代调 3 次转卖家确认（删除，只在历史记录里）
	RuleNoRef      int16 = 6 // 没有参考价（暂无指导价、没有其他卖家在售）
	RuleNotLive    int16 = 7 // 挂牌不在售
)

var ruleOutcomeCode = map[int16]string{RuleChanged: "changed", RuleUnchanged: "unchanged", RuleNeedSeller: "need_seller", RuleNoQuota: "no_quota",
	RuleRepeat: "repeat", RuleNoRef: "no_reference", RuleNotLive: "not_live"}

// 比例的取值范围（ppm）：按指导价 30%～150%，市场最低价减 0～50%。
const (
	guideRatioMin = 300_000
	guideRatioMax = 1_500_000
	marketCutMax  = 500_000
)

// scalePPM：v × ppm ÷ 1,000,000，四舍五入到 100 微元步长（最多 4 位小数）。
func scalePPM(v, ppm int64) int64 {
	if v <= 0 || ppm <= 0 {
		return 0
	}
	x := (v*ppm + 500_000) / 1_000_000
	step := int64(money.MinPriceStep)
	return (x + step/2) / step * step
}

// withCache 按当前版本的缓存价与输入价的比例给新输入价配缓存价（缓存价等于输入价的仍等于新输入价）。
func withCache(cur *Version, in, out int64) PriceInput {
	sup := cur.CacheSupported
	p := PriceInput{In: in, Out: out, CacheSupported: &sup}
	if !sup || cur.Prices.In <= 0 {
		return p
	}
	f := func(c money.UnitPrice) *int64 {
		if c == cur.Prices.In {
			v := in
			return &v
		}
		v := scalePPM(in, int64(c)*1_000_000/int64(cur.Prices.In))
		return &v
	}
	p.CacheRead, p.CacheWrite = f(cur.Prices.CacheRead), f(cur.Prices.CacheWrite)
	return p
}

// basePair 取一种参考价：guide 平台指导价、market 市场最低价（排除本人，按 at 时刻的价格）、ref 官方参考价。没有返回 ok=false 与原因。
func basePair(ctx context.Context, q db.Querier, d *app.Deps, m *Model, basis string, seller int64, at time.Time) (in, out int64, ok bool, why string, err error) {
	switch basis {
	case "guide":
		if m.GuideIn == nil || m.GuideOut == nil || *m.GuideIn <= 0 || *m.GuideOut <= 0 {
			return 0, 0, false, "暂无平台指导价（近 7 天成交样本不足）", nil
		}
		return *m.GuideIn, *m.GuideOut, true, "", nil
	case "market":
		mm, err := MarketMinPrice(ctx, q, d.Settings, at, m.Code, seller)
		if err != nil {
			return 0, 0, false, "", err
		}
		if mm == nil {
			return 0, 0, false, "暂时没有其他卖家的在售挂牌", nil
		}
		return int64(mm.In), int64(mm.Out), true, "", nil
	case "ref":
		if m.Ref.In <= 0 || m.Ref.Out <= 0 {
			return 0, 0, false, "模型没有官方参考价", nil
		}
		return int64(m.Ref.In), int64(m.Ref.Out), true, "", nil
	}
	return 0, 0, false, "", httpx.BadRequest("basis 取 guide、market、ref")
}

// ---------------- 规则的读写 ----------------

// PriceRuleDTO 是一条自动调价规则。
type PriceRuleDTO struct {
	ListingID   string     `json:"listing_id"`
	ModelCode   string     `json:"model_code"`
	Mode        string     `json:"mode"` // guide / market
	RatioPPM    int64      `json:"ratio_ppm"`
	FloorIn     int64      `json:"floor_in_micros_per_m"`
	FloorOut    int64      `json:"floor_out_micros_per_m"`
	Enabled     bool       `json:"enabled"`
	LastRunAt   *time.Time `json:"last_run_at"`
	LastOutcome *string    `json:"last_outcome"` // changed / unchanged / need_seller / no_quota / repeat / no_reference / not_live
	LastNote    *string    `json:"last_note"`
	SuggestIn   *int64     `json:"suggest_in_micros_per_m"` // need_seller、repeat 时系统算出的建议价
	SuggestOut  *int64     `json:"suggest_out_micros_per_m"`
	UpdatedAt   time.Time  `json:"updated_at"`
}

func modeCode(m int16) string {
	if m == RuleModeMarket {
		return "market"
	}
	return "guide"
}

const ruleCols = `r.listing_id, l.model_code, r.mode, r.ratio_ppm, r.floor_in, r.floor_out, r.enabled, r.last_run_at, r.last_outcome, r.last_note,
	r.suggest_in, r.suggest_out, r.updated_at`

func scanRule(row pgx.Row) (PriceRuleDTO, error) {
	var x PriceRuleDTO
	var lid int64
	var mode int16
	var oc *int16
	if err := row.Scan(&lid, &x.ModelCode, &mode, &x.RatioPPM, &x.FloorIn, &x.FloorOut, &x.Enabled, &x.LastRunAt, &oc, &x.LastNote,
		&x.SuggestIn, &x.SuggestOut, &x.UpdatedAt); err != nil {
		return x, err
	}
	x.ListingID, x.Mode = ids.Format(ids.Listing, lid), modeCode(mode)
	if oc != nil {
		s := ruleOutcomeCode[*oc]
		x.LastOutcome = &s
	}
	return x, nil
}

// GET /api/console/sell/assets/{id}/price-rules：资产下各挂牌的自动调价规则（平台没有开关，规则启用即执行）。
func listPriceRules(d *app.Deps) http.Handler {
	return httpx.Handle(func(w http.ResponseWriter, r *http.Request) error {
		aid, err := httpx.PathID(r, "id", ids.Asset)
		if err != nil {
			return err
		}
		uid, _ := auth.UserID(r.Context())
		rows, err := d.DB.Query(r.Context(), `SELECT `+ruleCols+` FROM listing_price_rules r JOIN listings l ON l.id = r.listing_id
			WHERE l.asset_id = $1 AND r.seller_id = $2 ORDER BY l.model_code`, aid, uid)
		if err != nil {
			return err
		}
		defer rows.Close()
		out := []PriceRuleDTO{}
		for rows.Next() {
			x, err := scanRule(rows)
			if err != nil {
				return err
			}
			out = append(out, x)
		}
		if err := rows.Err(); err != nil {
			return err
		}
		httpx.OK(w, map[string]any{"rules": out})
		return nil
	})
}

type priceRuleReq struct {
	Mode     string `json:"mode"`
	RatioPPM int64  `json:"ratio_ppm"`
	FloorIn  int64  `json:"floor_in_micros_per_m"`
	FloorOut int64  `json:"floor_out_micros_per_m"`
	Enabled  *bool  `json:"enabled"`
}

// PUT /api/console/sell/listings/{id}/price-rule：设置或修改自动调价规则（底价必填、不能高于限价上限）。
func putPriceRule(d *app.Deps) http.Handler {
	return httpx.Handle(func(w http.ResponseWriter, r *http.Request) error {
		lid, err := httpx.PathID(r, "id", ids.Listing)
		if err != nil {
			return err
		}
		var req priceRuleReq
		if err := httpx.ReadJSON(w, r, &req, 0); err != nil {
			return err
		}
		var mode int16
		switch strings.TrimSpace(req.Mode) {
		case "guide":
			mode = RuleModeGuide
			if req.RatioPPM < guideRatioMin || req.RatioPPM > guideRatioMax {
				return httpx.BadRequest("按指导价的比例取 30%～150%")
			}
		case "market":
			mode = RuleModeMarket
			if req.RatioPPM < 0 || req.RatioPPM > marketCutMax {
				return httpx.BadRequest("比市场最低价低的比例取 0～50%")
			}
		default:
			return httpx.BadRequest("mode 取 guide（按平台指导价的比例）或 market（按市场最低价减 x%）")
		}
		step := int64(money.MinPriceStep)
		if req.FloorIn <= 0 || req.FloorOut <= 0 || req.FloorIn%step != 0 || req.FloorOut%step != 0 {
			return httpx.BadRequest("底价必填，输入、输出都要大于 0，最多 4 位小数")
		}
		enabled := req.Enabled == nil || *req.Enabled
		uid, _ := auth.UserID(r.Context())
		now := nowOf(d)
		var out PriceRuleDTO
		err = db.InTx(r.Context(), d.DB, func(tx pgx.Tx) error {
			var seller int64
			var status int16
			var code string
			err := tx.QueryRow(r.Context(), `SELECT seller_id, status, model_code FROM listings WHERE id = $1 AND po_item_id IS NULL FOR UPDATE`, lid).
				Scan(&seller, &status, &code)
			if db.IsNoRows(err) || (err == nil && seller != uid) {
				return httpx.NotFound("挂牌不存在")
			}
			if err != nil {
				return err
			}
			if status == enum.ListingDelisted {
				return httpx.Conflict("已下架的挂牌不能设自动调价")
			}
			m, err := LoadModel(r.Context(), tx, code)
			if err != nil {
				return err
			}
			b := m.Bounds()
			if money.UnitPrice(req.FloorIn) > b.CapIn || money.UnitPrice(req.FloorOut) > b.CapOut {
				return httpx.BadRequest(fmt.Sprintf("底价不能高于限价上限（输入 %s、输出 %s 元 / 百万 token）", money.FormatUnitPrice(b.CapIn), money.FormatUnitPrice(b.CapOut)))
			}
			if _, err := tx.Exec(r.Context(), `INSERT INTO listing_price_rules (listing_id, seller_id, mode, ratio_ppm, floor_in, floor_out, enabled, created_at, updated_at)
				VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $8)
				ON CONFLICT (listing_id) DO UPDATE SET mode = EXCLUDED.mode, ratio_ppm = EXCLUDED.ratio_ppm, floor_in = EXCLUDED.floor_in,
				  floor_out = EXCLUDED.floor_out, enabled = EXCLUDED.enabled, updated_at = EXCLUDED.updated_at`,
				lid, uid, mode, req.RatioPPM, req.FloorIn, req.FloorOut, enabled, now); err != nil {
				return err
			}
			out, err = scanRule(tx.QueryRow(r.Context(), `SELECT `+ruleCols+` FROM listing_price_rules r JOIN listings l ON l.id = r.listing_id WHERE r.listing_id = $1`, lid))
			if err != nil {
				return err
			}
			return audit.Write(r.Context(), tx, audit.Entry{Action: "listing.price_rule", ObjectType: "listing", ObjectID: ids.Format(ids.Listing, lid),
				After: map[string]any{"mode": out.Mode, "ratio_ppm": out.RatioPPM, "floor_in": out.FloorIn, "floor_out": out.FloorOut, "enabled": out.Enabled}})
		})
		if err != nil {
			return err
		}
		httpx.OK(w, out)
		return nil
	})
}

// DELETE /api/console/sell/listings/{id}/price-rule：删除自动调价规则（之后只能手动改价）。
func deletePriceRule(d *app.Deps) http.Handler {
	return httpx.Handle(func(w http.ResponseWriter, r *http.Request) error {
		lid, err := httpx.PathID(r, "id", ids.Listing)
		if err != nil {
			return err
		}
		uid, _ := auth.UserID(r.Context())
		err = db.InTx(r.Context(), d.DB, func(tx pgx.Tx) error {
			tag, err := tx.Exec(r.Context(), `DELETE FROM listing_price_rules WHERE listing_id = $1 AND seller_id = $2`, lid, uid)
			if err != nil {
				return err
			}
			if tag.RowsAffected() == 0 {
				return httpx.NotFound("没有自动调价规则")
			}
			return audit.Write(r.Context(), tx, audit.Entry{Action: "listing.price_rule_delete", ObjectType: "listing", ObjectID: ids.Format(ids.Listing, lid)})
		})
		if err != nil {
			return err
		}
		httpx.OK(w, map[string]any{"listing_id": ids.Format(ids.Listing, lid), "deleted": true})
		return nil
	})
}

// ---------------- 系统按规则代调（pricing.auto_rules） ----------------

// RunAutoRules 是 pricing.auto_rules：今天（北京）还没执行过的启用规则逐条执行一次。
func RunAutoRules(ctx context.Context, d *app.Deps) error {
	now := nowOf(d)
	day := automation.BeijingDayStart(now)
	rows, err := d.DB.Query(ctx, `SELECT listing_id FROM listing_price_rules
		WHERE enabled AND (last_run_day IS NULL OR last_run_day < ($1 AT TIME ZONE 'Asia/Shanghai')::date) ORDER BY listing_id LIMIT 500`, day)
	if err != nil {
		return err
	}
	var lids []int64
	for rows.Next() {
		var id int64
		if err := rows.Scan(&id); err != nil {
			rows.Close()
			return err
		}
		lids = append(lids, id)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return err
	}
	for _, lid := range lids {
		if err := db.InTx(ctx, d.DB, func(tx pgx.Tx) error { return runRule(ctx, tx, d, lid, now, day) }); err != nil && d.Log != nil {
			d.Log.Error("pricing: auto price rule failed", "listing", ids.Format(ids.Listing, lid), "err", err)
		}
	}
	return nil
}

type ruleRow struct {
	seller            int64
	mode              int16
	ratio             int64
	floorIn, floorOut int64
	enabled           bool
	ran               bool
	assetID           int64
	status            int16
	code              string
	po                bool
}

func runRule(ctx context.Context, tx pgx.Tx, d *app.Deps, lid int64, now, day time.Time) error {
	var x ruleRow
	err := tx.QueryRow(ctx, `SELECT r.seller_id, r.mode, r.ratio_ppm, r.floor_in, r.floor_out, r.enabled,
			COALESCE(r.last_run_day >= ($2 AT TIME ZONE 'Asia/Shanghai')::date, false), l.asset_id, l.status, l.model_code, l.po_item_id IS NOT NULL
		FROM listing_price_rules r JOIN listings l ON l.id = r.listing_id WHERE r.listing_id = $1 FOR UPDATE OF r, l`, lid, day).
		Scan(&x.seller, &x.mode, &x.ratio, &x.floorIn, &x.floorOut, &x.enabled, &x.ran, &x.assetID, &x.status, &x.code, &x.po)
	if db.IsNoRows(err) {
		return nil
	}
	if err != nil {
		return err
	}
	if !x.enabled || x.ran {
		return nil
	}
	finish := func(oc int16, note string, sugIn, sugOut *int64) error {
		var sugAt any
		if sugIn != nil {
			sugAt = now
		}
		_, err := tx.Exec(ctx, `UPDATE listing_price_rules SET last_run_day = ($2 AT TIME ZONE 'Asia/Shanghai')::date, last_run_at = $3, last_outcome = $4,
			last_note = $5, suggest_in = $6, suggest_out = $7, suggest_at = $8 WHERE listing_id = $1`, lid, day, now, oc, note, sugIn, sugOut, sugAt)
		return err
	}
	if x.po || (x.status != enum.ListingListed && x.status != enum.ListingPaused) {
		return finish(RuleNotLive, "挂牌不在售，今天没有执行", nil, nil)
	}
	m, err := LoadModel(ctx, tx, x.code)
	if err != nil {
		return err
	}
	cur, err := PriceAt(ctx, tx, lid, now)
	if err != nil {
		return err
	}
	// 还在公示、没生效的改价（系统上次代调的涨价，或卖家手动挂的）：和目标价比较时以它为准，避免每天重提把它作废、涨价一直生效不了
	sch, err := Scheduled(ctx, tx, lid, now)
	if err != nil {
		return err
	}
	basis, ratio := "guide", x.ratio
	if x.mode == RuleModeMarket {
		basis, ratio = "market", 1_000_000-x.ratio
	}
	// 市场最低价看前一日收盘（今天北京 0 点）时他人的价格：两个跟价规则不会在一天里互相压价；多日下来仍可能一天天降到各自的底价（底价必填）
	refIn, refOut, ok, why, err := basePair(ctx, tx, d, m, basis, x.seller, day)
	if err != nil {
		return err
	}
	if !ok {
		return finish(RuleNoRef, why+"，今天没有调价", nil, nil)
	}
	b := m.Bounds()
	tin, tout := scalePPM(refIn, ratio), scalePPM(refOut, ratio)
	tin, tout = min(tin, int64(b.CapIn)), min(tout, int64(b.CapOut))
	tin, tout = max(tin, x.floorIn), max(tout, x.floorOut)
	basisMap := map[string]any{"mode": modeCode(x.mode), "ratio_ppm": x.ratio, "reference_in": refIn, "reference_out": refOut, "reference_at": day,
		"target_in": tin, "target_out": tout, "floor_in": x.floorIn, "floor_out": x.floorOut, "cap_in": int64(b.CapIn), "cap_out": int64(b.CapOut),
		"limit_floor_in": int64(b.FloorIn), "limit_floor_out": int64(b.FloorOut), "current_in": int64(cur.Prices.In), "current_out": int64(cur.Prices.Out)}
	if sch != nil {
		basisMap["scheduled_in"], basisMap["scheduled_out"], basisMap["scheduled_from"] = int64(sch.Prices.In), int64(sch.Prices.Out), sch.EffectiveFrom
	}
	sellerMsg := func(title, body string) error {
		_, err := notify.Send(ctx, tx, notify.Message{UserID: x.seller, Kind: notify.KindPriceEffective, Title: title, Body: body,
			Target: "/sell/assets/" + ids.Format(ids.Asset, x.assetID), DedupeKey: fmt.Sprintf("price_rule:%d:%s", lid, day.In(clock.Shanghai).Format(time.DateOnly))})
		return err
	}
	yuan := func(v int64) string { return money.FormatUnitPrice(money.UnitPrice(v)) }
	switch {
	case tin > int64(b.CapIn) || tout > int64(b.CapOut):
		note := "底价已高于新的限价上限，无法自动调价，请修改底价或手动改价"
		if err := sellerMsg("自动调价未执行："+m.Code, note); err != nil {
			return err
		}
		return finish(RuleNeedSeller, note, nil, nil)
	case sch == nil && tin == int64(cur.Prices.In) && tout == int64(cur.Prices.Out):
		return finish(RuleUnchanged, "按规则算出的价格和现价一样，没有改", nil, nil)
	case sch != nil && tin == int64(sch.Prices.In) && tout == int64(sch.Prices.Out):
		return finish(RuleUnchanged, "按规则算出的价格和已在公示的改价一样，没有再提交", nil, nil)
	case sch != nil && sch.CreatedBy != nil:
		// 卖家自己挂的改价还在公示：系统不作废它（卖家的决定优先），等它生效后再按规则调整
		return finish(RuleUnchanged, "你手动挂的改价还在公示中（"+sch.EffectiveFrom.In(clock.Shanghai).Format("01-02 15:04")+" 生效），系统没有动它；生效后再按规则调整", nil, nil)
	case sch != nil && (tin > int64(cur.Prices.In) || tout > int64(cur.Prices.Out)):
		// 上次代调的涨价还在公示：再提交会作废它、重新公示 24 小时，涨价永远生效不了；等它生效后再按规则调整。
		// 算出的是降价（不高于现价）时照常提交：降价下个整分钟生效、对买家有利，顺带作废还没生效的涨价。
		return finish(RuleUnchanged, "上次自动调价的涨价仍在公示中（"+sch.EffectiveFrom.In(clock.Shanghai).Format("01-02 15:04")+" 生效），本次未提交，生效后按规则调整", nil, nil)
	}
	left, err := ChangesLeft(ctx, tx, d.Settings, lid, now)
	if err != nil {
		return err
	}
	if left <= 0 {
		return finish(RuleNoQuota, "24 小时内的改价次数已用完，今日未自动调价", nil, nil)
	}
	below := money.UnitPrice(tin) < b.FloorIn || money.UnitPrice(tout) < b.FloorOut
	basisMap["below_floor"] = below
	act := automation.Action{Rule: ruleAutoPrice, ObjectType: "listing", ObjectID: ids.Format(ids.Listing, lid), UserID: x.seller,
		RepeatKey: "listing:" + ids.Format(ids.Listing, lid), Basis: basisMap, AuditAction: "listing.price_change"}
	if _, err := tx.Exec(ctx, `SAVEPOINT auto_price`); err != nil {
		return err
	}
	resp, err := submitChange(ctx, tx, d, lid, changeBy{seller: x.seller, system: true}, withCache(cur, tin, tout), now)
	if he := httpx.AsError(err); err != nil && he.Code != httpx.CodeInternal {
		if _, err := tx.Exec(ctx, `ROLLBACK TO SAVEPOINT auto_price`); err != nil {
			return err
		}
		note := "自动调价未成功：" + he.Message
		return finish(RuleNeedSeller, note, &tin, &tout)
	} else if err != nil {
		return err
	}
	act.Before, act.After = resp.Current, resp.Version
	if _, err := automation.Done(ctx, tx, act, now); err != nil {
		return err
	}
	when := "下一个整分钟生效"
	if resp.Version.ChangeKind == "increase" {
		when = resp.Version.EffectiveFrom.In(clock.Shanghai).Format("01-02 15:04") + " 生效（涨价先公示）"
	}
	body := fmt.Sprintf("按你设的规则（%s），系统把 %s 改为输入 %s、输出 %s 元 / 百万 token，%s；今天还剩 %d 次改价。不想要可以随时关掉规则或手动改价。",
		ruleText(x.mode, x.ratio), m.Code, yuan(tin), yuan(tout), when, resp.ChangesLeft)
	if below {
		body += "新价低于模型限价下限，进入低价观察期（抽检频率提高）。"
	}
	if err := sellerMsg("系统已按自动调价规则改价："+m.Code, body); err != nil {
		return err
	}
	return finish(RuleChanged, body, nil, nil)
}

func ruleText(mode int16, ratio int64) string {
	if mode == RuleModeMarket {
		return fmt.Sprintf("比前一日收盘的市场最低价低 %s", pctText(ratio))
	}
	return "平台指导价的 " + pctText(ratio)
}

func pctText(ppm int64) string {
	s := fmt.Sprintf("%.2f", float64(ppm)/10_000)
	s = strings.TrimRight(strings.TrimRight(s, "0"), ".")
	return s + "%"
}

// ---------------- 批量改价、降到上限 ----------------

type batchReq struct {
	Basis      string   `json:"basis"` // guide / market / ref
	RatioPPM   int64    `json:"ratio_ppm"`
	ListingIDs []string `json:"listing_ids"` // 不填 = 资产下全部已上架、已暂停的挂牌
	DryRun     bool     `json:"dry_run"`
}

// BatchRow 是批量改价的一行结果。
type BatchRow struct {
	ListingID   string     `json:"listing_id"`
	ModelCode   string     `json:"model_code"`
	CurrentIn   int64      `json:"current_in_micros_per_m"`
	CurrentOut  int64      `json:"current_out_micros_per_m"`
	TargetIn    *int64     `json:"target_in_micros_per_m"`
	TargetOut   *int64     `json:"target_out_micros_per_m"`
	Kind        string     `json:"kind,omitempty"` // decrease / increase / same
	EffectiveAt *time.Time `json:"effective_at,omitempty"`
	ChangesLeft int64      `json:"changes_left"`
	Capped      bool       `json:"capped"`      // 超过限价上限，按上限填
	BelowFloor  bool       `json:"below_floor"` // 低于限价下限：可以提交，进入低价观察期
	OK          bool       `json:"ok"`
	Error       string     `json:"error,omitempty"`
}

// POST /api/console/sell/assets/{id}/price-batch：资产下多个挂牌按同一参考与比例改价。dry_run 只预览；否则逐个提交（各自一个事务），返回逐行成功与失败。
func batchPrice(d *app.Deps) http.Handler {
	return httpx.Handle(func(w http.ResponseWriter, r *http.Request) error {
		ctx := r.Context()
		aid, err := httpx.PathID(r, "id", ids.Asset)
		if err != nil {
			return err
		}
		var req batchReq
		if err := httpx.ReadJSON(w, r, &req, 0); err != nil {
			return err
		}
		if req.Basis != "guide" && req.Basis != "market" && req.Basis != "ref" {
			return httpx.BadRequest("basis 取 guide（平台指导价）、market（市场最低价）、ref（官方参考价）")
		}
		if req.RatioPPM < 100_000 || req.RatioPPM > 1_500_000 {
			return httpx.BadRequest("比例取 10%～150%")
		}
		uid, _ := auth.UserID(ctx)
		want := map[int64]bool{}
		for _, s := range req.ListingIDs {
			id, err := ids.Parse(ids.Listing, s)
			if err != nil {
				return httpx.BadRequest("listing_ids 格式不对")
			}
			want[id] = true
		}
		rows, err := d.DB.Query(ctx, `SELECT l.id FROM listings l JOIN assets a ON a.id = l.asset_id
			WHERE l.asset_id = $1 AND a.seller_id = $2 AND l.po_item_id IS NULL AND l.status IN ($3, $4) ORDER BY l.model_code, l.id`,
			aid, uid, enum.ListingListed, enum.ListingPaused)
		if err != nil {
			return err
		}
		var lids []int64
		for rows.Next() {
			var id int64
			if err := rows.Scan(&id); err != nil {
				rows.Close()
				return err
			}
			if len(want) == 0 || want[id] {
				lids = append(lids, id)
			}
		}
		rows.Close()
		if err := rows.Err(); err != nil {
			return err
		}
		if len(lids) == 0 {
			return httpx.Conflict("没有可以改价的挂牌（只有已上架、已暂停的挂牌能改价）")
		}
		now := nowOf(d)
		out := []BatchRow{}
		var okN, failN int
		for _, lid := range lids {
			var row BatchRow
			err := db.InTx(ctx, d.DB, func(tx pgx.Tx) error {
				var err error
				row, err = batchOne(ctx, tx, d, lid, uid, req, now)
				if err != nil || req.DryRun || !row.OK {
					if err == nil {
						return errDryRun // 预览、或这一行不能提交：回滚
					}
					return err
				}
				return nil
			})
			if err != nil && !errors.Is(err, errDryRun) {
				he := httpx.AsError(err)
				if he.Code == httpx.CodeInternal {
					return err
				}
				row.OK, row.Error = false, he.Message
			}
			if row.OK {
				okN++
			} else {
				failN++
			}
			out = append(out, row)
		}
		httpx.OK(w, map[string]any{"asset_id": ids.Format(ids.Asset, aid), "dry_run": req.DryRun, "rows": out, "succeeded": okN, "failed": failN})
		return nil
	})
}

var errDryRun = errors.New("pricing: dry run")

func batchOne(ctx context.Context, tx pgx.Tx, d *app.Deps, lid, uid int64, req batchReq, now time.Time) (BatchRow, error) {
	row := BatchRow{ListingID: ids.Format(ids.Listing, lid)}
	var code string
	if err := tx.QueryRow(ctx, `SELECT model_code FROM listings WHERE id = $1 FOR UPDATE`, lid).Scan(&code); err != nil {
		return row, err
	}
	row.ModelCode = code
	m, err := LoadModel(ctx, tx, code)
	if err != nil {
		return row, err
	}
	cur, err := PriceAt(ctx, tx, lid, now)
	if err != nil {
		return row, err
	}
	row.CurrentIn, row.CurrentOut = int64(cur.Prices.In), int64(cur.Prices.Out)
	if row.ChangesLeft, err = ChangesLeft(ctx, tx, d.Settings, lid, now); err != nil {
		return row, err
	}
	in, out, ok, why, err := basePair(ctx, tx, d, m, req.Basis, uid, now)
	if err != nil {
		return row, err
	}
	if !ok {
		row.Error = why
		return row, nil
	}
	b := m.Bounds()
	tin, tout := scalePPM(in, req.RatioPPM), scalePPM(out, req.RatioPPM)
	if tin > int64(b.CapIn) || tout > int64(b.CapOut) {
		tin, tout, row.Capped = min(tin, int64(b.CapIn)), min(tout, int64(b.CapOut)), true
	}
	if tin <= 0 || tout <= 0 {
		row.Error = "算出的价格为 0"
		return row, nil
	}
	row.TargetIn, row.TargetOut = &tin, &tout
	row.BelowFloor = money.UnitPrice(tin) < b.FloorIn || money.UnitPrice(tout) < b.FloorOut
	pin := withCache(cur, tin, tout)
	row.Kind = "decrease"
	if tin > row.CurrentIn || tout > row.CurrentOut {
		row.Kind = "increase"
	}
	if tin == row.CurrentIn && tout == row.CurrentOut {
		row.Kind, row.Error = "same", "和现价一样，不用改"
		return row, nil
	}
	if row.ChangesLeft <= 0 {
		row.Error = "24 小时内的改价次数已用完"
		return row, nil
	}
	eff := nextMinute(now)
	if row.Kind == "increase" {
		eff = now.Add(time.Duration(settingInt(ctx, d.Settings, settings.PriceRaiseNoticeHours, 72)) * time.Hour)
	}
	row.EffectiveAt, row.OK = &eff, true
	if req.DryRun {
		return row, nil
	}
	resp, err := submitChange(ctx, tx, d, lid, changeBy{seller: uid}, pin, now)
	if err != nil {
		return row, err
	}
	e := resp.Version.EffectiveFrom
	row.EffectiveAt, row.ChangesLeft = &e, resp.ChangesLeft
	return row, nil
}

// POST /api/console/sell/listings/{id}/price-to-cap：限价上限下调后，把超出上限的输入价、输出价降到上限（卖家自己的改价，下个整分钟生效、占次数）。
func priceToCap(d *app.Deps) http.Handler {
	return httpx.Handle(func(w http.ResponseWriter, r *http.Request) error {
		lid, err := httpx.PathID(r, "id", ids.Listing)
		if err != nil {
			return err
		}
		uid, _ := auth.UserID(r.Context())
		now := nowOf(d)
		var resp priceChangeResp
		err = db.InTx(r.Context(), d.DB, func(tx pgx.Tx) error {
			var code string
			var seller int64
			err := tx.QueryRow(r.Context(), `SELECT seller_id, model_code FROM listings WHERE id = $1 AND po_item_id IS NULL FOR UPDATE`, lid).Scan(&seller, &code)
			if db.IsNoRows(err) || (err == nil && seller != uid) {
				return httpx.NotFound("挂牌不存在")
			}
			if err != nil {
				return err
			}
			m, err := LoadModel(r.Context(), tx, code)
			if err != nil {
				return err
			}
			cur, err := PriceAt(r.Context(), tx, lid, now)
			if err != nil {
				return err
			}
			b := m.Bounds()
			tin, tout := min(int64(cur.Prices.In), int64(b.CapIn)), min(int64(cur.Prices.Out), int64(b.CapOut))
			if tin == int64(cur.Prices.In) && tout == int64(cur.Prices.Out) {
				return httpx.BadRequest("当前价格没有超过限价上限，不用调整")
			}
			resp, err = submitChange(r.Context(), tx, d, lid, changeBy{seller: uid}, withCache(cur, tin, tout), now)
			return err
		})
		if err != nil {
			return err
		}
		httpx.OK(w, resp)
		return nil
	})
}
