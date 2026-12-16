package report

import (
	"net/http"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/jackc/pgx/v5"

	"speedtoken/server/internal/app"
	"speedtoken/server/internal/billing"
	"speedtoken/server/internal/market"
	"speedtoken/server/internal/platform/db"
	"speedtoken/server/internal/platform/enum"
	"speedtoken/server/internal/platform/httpx"
	"speedtoken/server/internal/platform/ids"
)

func registerBuyerQuotes(r *app.Router, h *handlers) {
	r.Console("GET /api/console/buy/quotes", httpx.Handle(h.buyerQuotes))
	r.Console("GET /api/console/buy/quotes/{id}/repeat", httpx.Handle(h.buyerQuoteRepeat))
	r.Console("GET /api/console/buy/quotes/{id}/interruptions", httpx.Handle(h.buyerQuoteInterruptions))
	r.Console("PUT /api/console/buy/quotes/{id}/pin", httpx.Handle(h.pinBuyerQuote))
}

// 常用报价和失效提醒从同一时点的生效价格和实际供给状态判断，排除本人供货的代售。
const buyerSupplySQL = `supply AS NOT MATERIALIZED (
    SELECT l.id,l.model_code,l.short_code,l.seller_id,l.source_tag,l.overhead_bearer,a.seller_id AS asset_owner,l.status_changed_at AS supply_changed_at,
        p.id AS price_id,p.price_in,p.price_out,p.price_cache_read,p.price_cache_write,p.cache_supported,
        CASE WHEN l.status=@paused THEN 'paused' WHEN l.status=@delisted THEN 'delisted'
             WHEN l.status<>@listed THEN 'offline' WHEN l.verify_status<>@verified THEN 'unverified'
             WHEN l.engine_state<>@active OR u.status<>@userActive OR NOT u.can_sell OR sp.status IS DISTINCT FROM @approved
               OR EXISTS (SELECT 1 FROM gateway_blocklist b
                          WHERE b.scope=@block AND b.scope_id=l.id AND b.lifted_at IS NULL) THEN 'offline'
             WHEN p.price_in IS NULL THEN 'unpriced' END AS reason
    FROM listings l JOIN assets a ON a.id=l.asset_id
    JOIN users u ON u.id=l.seller_id
    LEFT JOIN seller_profiles sp ON sp.user_id=l.seller_id
    LEFT JOIN LATERAL (
        SELECT lp.id,lp.price_in,lp.price_out,lp.price_cache_read,lp.price_cache_write,lp.cache_supported
        FROM listing_prices lp WHERE lp.listing_id=l.id AND lp.canceled_at IS NULL
          AND lp.effective_from<=@now AND (lp.effective_to IS NULL OR lp.effective_to>@now)
        ORDER BY lp.effective_from DESC LIMIT 1
    ) p ON true
    WHERE l.seller_id<>@uid AND a.seller_id<>@uid
)`

func buyerSupplyArgs(uid int64, now time.Time) pgx.NamedArgs {
	return pgx.NamedArgs{"uid": uid, "now": now, "charged": enum.BillingCharged,
		"paused": enum.ListingPaused, "delisted": enum.ListingDelisted, "listed": enum.ListingListed,
		"verified": enum.VerifyVerified, "enabled": enum.CatalogEnabled, "active": enum.EngineActive,
		"userActive": enum.UserActive, "approved": enum.SellerApproved, "block": enum.BlockListing}
}

type buyerPrice struct {
	Input  int64                `json:"price_in_micros_per_m"`
	Output int64                `json:"price_out_micros_per_m"`
	Read   *int64               `json:"price_cache_read_micros_per_m"`
	Write  *int64               `json:"price_cache_write_micros_per_m"`
	Bearer *enum.OverheadBearer `json:"overhead_bearer"`
}

type quoteCall struct {
	Request string    `json:"request_id"`
	At      time.Time `json:"request_time"`
}

type quoteIssue struct {
	quoteCall
	Outcome  string     `json:"outcome"`
	Cost     string     `json:"cost_micros"`
	Recovery *quoteCall `json:"recovery,omitempty"`
}

type buyerQuote struct {
	RepeatVersion  string          `json:"repeat_version,omitempty"`
	Plan           *repeatPlan     `json:"repeat_plan,omitempty"`
	Interrupted    int64           `json:"interrupted_charges"`
	InterruptedNet string          `json:"interrupted_net_micros"`
	Returned       string          `json:"returned_micros"`
	Net            string          `json:"net_micros"`
	LastIncomplete *quoteIssue     `json:"last_incomplete,omitempty"`
	Compare        *quoteCall      `json:"comparison_request"`
	ID             string          `json:"listing_id"`
	Short          string          `json:"short_code"`
	Model          string          `json:"model_code"`
	Kind           enum.ModelKind  `json:"kind"`
	Enabled        bool            `json:"model_enabled"`
	Seller         string          `json:"seller_ref,omitempty"`
	Source         *enum.SourceTag `json:"source_tag,omitempty"`
	Pinned         bool            `json:"pinned"`
	Reason         *string         `json:"reason"`
	Current        *buyerPrice     `json:"current"`
	Previous       *buyerPrice     `json:"previous"`
	Success        int64           `json:"success"`
	Failed         int64           `json:"failed"`
	Limited        int64           `json:"limited"`
	Disconnected   int64           `json:"disconnected"`
	Cost           string          `json:"cost_micros"`
	LastPaid       *time.Time      `json:"last_paid"`
	Request        *string         `json:"request_id"`
	LastKeyID      *string         `json:"last_key_id"`
}

type buyerQuotePage struct {
	Items []buyerQuote `json:"items"`
	Total int          `json:"total"`
}

// 普通条目需近 30 个北京日有实际扣费，置顶跨期保留。先按平台请求号去重，再找同挂牌、同模型和卖家下的最近记录，
// 包含未扣费的失败，排除拦截、平台探针和没有唯一挂牌的路由失败。历史价格只取原账单引用的版本。
// 同一次排序分别标记最近扣费、可比原单、未完整交付和完整交付。避免按挂牌逐笔关联全部历史。
// 最近扣费可能是已扣费断流，不能拿这笔部分用量作为比价依据。
const buyerQuoteCallsSQL = `final_calls AS (
    SELECT DISTINCT ON (` + finalUsageKey + `) u.listing_id,u.model_code,u.seller_id,u.id,u.request_time,
        COALESCE(NULLIF(u.base_request_id,''),u.litellm_call_id) AS request_id,
        GREATEST(u.request_time,u.ended_at) AS finished,u.price_id,u.overhead_bearer,u.api_key_id,
        u.ended_at,u.buyer_cost,u.billing_state=@charged AND u.buyer_cost>0 AS paid,
        u.usage_source IN (@upstream,@platform) AS measured,` + billing.DeliveryOutcomeSQL + ` AS outcome
    FROM usage_records u WHERE u.user_id=@uid AND u.request_time>=@start AND u.request_time<=@now
      AND u.billing_state IN (@charged,@failed,@blocked)
    ORDER BY ` + finalUsageOrder + `
), refunds AS (
    SELECT e.usage_record_id,sum(t.amount) AS amount
    FROM wallet_transactions t
    JOIN settlement_entries rev ON rev.id=t.ref_id AND rev.type=3
    JOIN settlement_entries e ON e.id=rev.reverses_entry_id AND e.type=1 AND e.buyer_id=@uid
    WHERE t.user_id=@uid AND t.ref_type=@ref AND t.type IN (@void,@dispute)
      AND t.ledger IN (@cash,@transfer,@gift) AND t.created_at BETWEEN @start AND @now
    GROUP BY e.usage_record_id
), accounted AS (
    SELECT c.*,coalesce(r.amount,0) AS returned,
           greatest(0,c.buyer_cost-coalesce(r.amount,0)) AS net,
           c.paid AND c.outcome NOT IN ('delivered','blocked') AS interrupted
    FROM final_calls c LEFT JOIN refunds r ON r.usage_record_id=c.id
    WHERE c.listing_id IS NOT NULL AND (@id::bigint=0 OR c.listing_id=@id)
), pins AS (
    SELECT listing_id,model_code,seller_id,created_at,repeat_days,repeat_budget_micros,repeat_price_id,repeat_saved_at,repeat_version,repeat_alerts_enabled,repeat_budget_alerts_enabled FROM buyer_quote_pins
    WHERE user_id=@uid AND (@id::bigint=0 OR listing_id=@id)
)`

// 完整交付仍按原回执统计。只有实际退回本人的钱包流水才冲减实付，
// 全额退回的完整账单也不能成为下一次比价的模板。
const buyerQuotesSQL = `WITH ` + buyerSupplySQL + `, ` + buyerQuoteCallsSQL + `, ranked AS (
    SELECT *,
        count(*) FILTER (WHERE paid) OVER recent AS paid_n,
        count(*) FILTER (WHERE paid AND net>0 AND measured AND outcome='delivered') OVER recent AS compare_n,
        count(*) FILTER (WHERE outcome='delivered') OVER recent AS delivered_n,
        count(*) FILTER (WHERE outcome NOT IN ('delivered','blocked')) OVER recent AS issue_n
    FROM accounted
    WINDOW recent AS (PARTITION BY listing_id,model_code,seller_id ORDER BY request_time DESC,id DESC ROWS UNBOUNDED PRECEDING)
), activity AS (
    SELECT *, paid AND paid_n=1 AS latest_paid,
        paid AND net>0 AND measured AND outcome='delivered' AND compare_n=1 AS comparable,
        outcome='delivered' AND delivered_n=1 AS delivered,
        outcome NOT IN ('delivered','blocked') AND issue_n=1 AS issue
    FROM ranked
), history AS (
    SELECT listing_id,model_code,seller_id,max(request_time) FILTER (WHERE latest_paid) AS last_paid,
        max(request_id) FILTER (WHERE latest_paid) AS paid_request,
        max(price_id) FILTER (WHERE latest_paid) AS price_id,
        max(overhead_bearer) FILTER (WHERE latest_paid) AS overhead_bearer,
        max(api_key_id) FILTER (WHERE latest_paid) AS api_key_id,
        max(request_id) FILTER (WHERE comparable) AS compare_request,
        max(request_time) FILTER (WHERE comparable) AS compare_at,
        max(request_id) FILTER (WHERE issue) AS issue_request,
        max(request_time) FILTER (WHERE issue) AS issue_at,
        max(finished) FILTER (WHERE issue) AS issue_end,
        max(outcome) FILTER (WHERE issue) AS issue_kind,
        max(CASE WHEN paid THEN buyer_cost ELSE 0 END) FILTER (WHERE issue) AS issue_cost,
        max(request_id) FILTER (WHERE delivered) AS delivered_request,
        max(request_time) FILTER (WHERE delivered) AS delivered_at,
        sum(buyer_cost) FILTER (WHERE paid) AS cost,
        count(*) FILTER (WHERE interrupted) AS interrupted_n,
        sum(net) FILTER (WHERE interrupted) AS interrupted_net,
        sum(returned) FILTER (WHERE paid) AS returned,
        sum(net) FILTER (WHERE paid) AS net,
        count(*) FILTER (WHERE outcome='delivered') AS success,
        count(*) FILTER (WHERE outcome IN ('service_errors','stream_errors','other')) AS failed,
        count(*) FILTER (WHERE outcome='limited') AS limited, count(*) FILTER (WHERE outcome='disconnected') AS disconnected
    FROM activity GROUP BY listing_id,model_code,seller_id
), candidates AS (
    SELECT *
    FROM history FULL JOIN pins USING (listing_id,model_code,seller_id)
    WHERE created_at IS NOT NULL OR (NOT @pinned AND last_paid IS NOT NULL
        AND NOT EXISTS (SELECT 1 FROM pins p WHERE p.listing_id=history.listing_id))
), page AS (
    SELECT c.*,l.short_code,l.status_changed_at,m.kind,m.status=@enabled AS enabled,count(*) OVER () AS total
    FROM candidates c JOIN listings l ON l.id=c.listing_id JOIN assets a ON a.id=l.asset_id
    JOIN models_catalog m ON m.model_code=c.model_code
    WHERE (c.created_at IS NOT NULL OR (m.status=@enabled AND c.model_code=l.model_code
        AND c.seller_id=l.seller_id AND c.seller_id<>@uid AND a.seller_id<>@uid))
      AND (NOT @interrupted OR c.interrupted_n>0)
      AND strpos(lower(c.model_code||'@'||l.short_code),lower(@search))>0
    ORDER BY c.created_at DESC NULLS LAST,c.last_paid DESC NULLS LAST,c.listing_id
    LIMIT @limit OFFSET @offset
)
SELECT c.listing_id,c.short_code,c.model_code,c.kind,c.enabled,c.seller_id,s.source_tag,c.created_at IS NOT NULL,
    CASE WHEN s.id IS NULL OR NOT c.enabled THEN 'offline' ELSE s.reason END,
    coalesce(s.price_in,0),coalesce(s.price_out,0),CASE WHEN s.cache_supported THEN s.price_cache_read END,
    CASE WHEN s.cache_supported THEN s.price_cache_write END,s.overhead_bearer,
    old.id IS NOT NULL,coalesce(old.price_in,0),coalesce(old.price_out,0),CASE WHEN old.cache_supported THEN old.price_cache_read END,
    CASE WHEN old.cache_supported THEN old.price_cache_write END,c.overhead_bearer,
    coalesce(c.success,0),coalesce(c.failed,0),coalesce(c.limited,0),coalesce(c.disconnected,0),
    coalesce(c.cost,0)::text,c.last_paid,c.paid_request,k.id,c.total,
    coalesce(c.interrupted_n,0),coalesce(c.interrupted_net,0)::text,coalesce(c.returned,0)::text,coalesce(c.net,0)::text,
    c.compare_request,c.compare_at,c.issue_request,c.issue_at,c.issue_kind,c.issue_cost::text,
    CASE WHEN c.delivered_at>c.issue_end THEN c.delivered_request END,
    CASE WHEN c.delivered_at>c.issue_end THEN c.delivered_at END,
    coalesce(c.repeat_version,''), c.repeat_days,c.repeat_budget_micros::text,coalesce(c.repeat_alerts_enabled,false),coalesce(c.repeat_budget_alerts_enabled,false),
    CASE WHEN c.repeat_days IS NULL THEN ''
         WHEN s.id IS NULL OR NOT c.enabled OR s.reason IS NOT NULL THEN 'unavailable'
         WHEN c.repeat_price_id IS NULL THEN 'restored'
         WHEN c.repeat_price_id<>s.price_id THEN 'repriced'
         WHEN c.status_changed_at>c.repeat_saved_at AND c.status_changed_at<=@now THEN 'restored' ELSE '' END
FROM page c
LEFT JOIN supply s ON s.id=c.listing_id AND s.model_code=c.model_code AND s.seller_id=c.seller_id
LEFT JOIN api_keys k ON k.id=c.api_key_id AND k.user_id=@uid AND k.status<>@deletedKey
LEFT JOIN listing_prices old ON old.id=c.price_id AND old.listing_id=c.listing_id
ORDER BY c.created_at DESC NULLS LAST,c.last_paid DESC NULLS LAST,c.listing_id`

func buyerQuoteArgs(uid int64, now time.Time, id int64, limit, offset int) pgx.NamedArgs {
	args := buyerSupplyArgs(uid, now)
	args["start"], args["id"] = bjDay(now).AddDate(0, 0, -29), id
	args["deletedKey"] = enum.KeyDeleted
	args["blocked"] = enum.BillingBlocked
	args["failed"] = enum.BillingFailed
	args["upstream"], args["platform"] = enum.UsageUpstream, enum.UsagePlatform
	args["limit"], args["offset"] = limit, offset
	args["ref"], args["void"], args["dispute"] = enum.RefSettlementEntry, enum.WTxVoidReturn, enum.WTxDisputeReturn
	args["cash"], args["transfer"], args["gift"] = enum.LedgerCashRefundable, enum.LedgerCashTransferred, enum.LedgerGift
	return args
}

func (h *handlers) buyerQuotes(w http.ResponseWriter, r *http.Request) error {
	uid, err := userID(r)
	if err != nil {
		return err
	}
	w.Header().Set("Cache-Control", "private, no-store")
	page, err := httpx.ParsePage(r)
	if err != nil {
		return err
	}
	q := r.URL.Query()
	search := strings.TrimSpace(q.Get("q"))
	if !utf8.ValidString(search) || strings.IndexByte(search, 0) >= 0 || utf8.RuneCountInString(search) > 100 ||
		(q.Has("pinned") && q.Get("pinned") != "1") || (q.Has("interrupted") && q.Get("interrupted") != "1") || page.Page > 1_000_000 {
		return httpx.BadRequest("请核对常用报价筛选条件")
	}
	var id int64
	if q.Has("listing") {
		id, err = ids.Parse(ids.Listing, q.Get("listing"))
		if err != nil || id == 0 {
			return httpx.BadRequest("挂牌编号无效")
		}
	}
	now := h.now()
	args := buyerQuoteArgs(uid, now, id, page.PageSize, page.Offset())
	args["interrupted"] = q.Get("interrupted") == "1"
	args["pinned"], args["search"] = q.Get("pinned") == "1", search
	rows, err := h.d.DB.Query(r.Context(), buyerQuotesSQL, args)
	if err != nil {
		return err
	}
	defer rows.Close()
	out := buyerQuotePage{Items: []buyerQuote{}}
	for rows.Next() {
		var it buyerQuote
		var lid, sid int64
		var keyID *int64
		var current, previous buyerPrice
		var hasPrev bool
		var days *int16
		var plan repeatPlan
		var compareID, issueID, issueKind, issueCost, recoveryID *string
		var compareAt, issueAt, recoveryAt *time.Time
		if err := rows.Scan(&lid, &it.Short, &it.Model, &it.Kind, &it.Enabled, &sid, &it.Source, &it.Pinned, &it.Reason,
			&current.Input, &current.Output, &current.Read, &current.Write, &current.Bearer,
			&hasPrev, &previous.Input, &previous.Output, &previous.Read, &previous.Write, &previous.Bearer,
			&it.Success, &it.Failed, &it.Limited, &it.Disconnected, &it.Cost, &it.LastPaid, &it.Request, &keyID, &out.Total,
			&it.Interrupted, &it.InterruptedNet, &it.Returned, &it.Net,
			&compareID, &compareAt, &issueID, &issueAt, &issueKind, &issueCost, &recoveryID, &recoveryAt, &it.RepeatVersion, &days, &plan.Budget, &plan.Alerts, &plan.BudgetAlerts, &plan.Change); err != nil {
			return err
		}
		it.ID = ids.Format(ids.Listing, lid)
		if days != nil {
			plan.Days = *days
			it.Plan = &plan
		}
		if compareID != nil && compareAt != nil {
			it.Compare = &quoteCall{Request: *compareID, At: *compareAt}
		}
		if issueID != nil && issueAt != nil && issueKind != nil && issueCost != nil {
			it.LastIncomplete = &quoteIssue{quoteCall: quoteCall{Request: *issueID, At: *issueAt}, Outcome: *issueKind, Cost: *issueCost}
			if recoveryID != nil && recoveryAt != nil {
				it.LastIncomplete.Recovery = &quoteCall{Request: *recoveryID, At: *recoveryAt}
			}
		}
		if keyID != nil {
			// 仅供买家手动选择。可用性仍由接入页按当前账号和挂牌核对。
			key := ids.Format(ids.APIKey, *keyID)
			it.LastKeyID = &key
		}
		if it.Reason == nil {
			it.Current = &current
			it.Seller = market.SellerRef(sid)
		} else {
			it.Source = nil
		}
		if hasPrev {
			it.Previous = &previous
		}
		out.Items = append(out.Items, it)
	}
	if err := rows.Err(); err != nil {
		return err
	}
	httpx.OK(w, out)
	return nil
}

const maxQuotePins = 20

func (h *handlers) pinBuyerQuote(w http.ResponseWriter, r *http.Request) error {
	uid, err := userID(r)
	if err != nil {
		return err
	}
	w.Header().Set("Cache-Control", "private, no-store")
	id, err := httpx.PathID(r, "id", ids.Listing)
	if err != nil {
		return err
	}
	var req struct {
		Pinned        *bool            `json:"pinned"`
		RepeatVersion string           `json:"repeat_version"`
		Plan          *repeatPlanInput `json:"repeat_plan"`
		Clear         bool             `json:"clear_plan"`
	}
	if err := httpx.ReadJSON(w, r, &req, 512); err != nil {
		return err
	}
	if req.Pinned == nil {
		return httpx.BadRequest("请指定置顶状态")
	}
	if (req.Plan != nil && req.Clear) || (!*req.Pinned && (req.Plan != nil || req.Clear)) || (req.Clear && req.RepeatVersion == "") {
		return httpx.BadRequest("请核对复购设置")
	}
	if req.Plan != nil {
		if err := req.Plan.validate(); err != nil {
			return err
		}
	}
	ctx := r.Context()
	var version string
	err = db.InTx(ctx, h.d.DB, func(tx pgx.Tx) error {
		// 多设备重复操作不能刷新顺序或超过置顶上限。取消时无需在售或仍有历史账单。
		var active bool
		if err := tx.QueryRow(ctx, `SELECT status=$2 FROM users WHERE id=$1 FOR NO KEY UPDATE`, uid, enum.UserActive).Scan(&active); err != nil {
			return err
		}
		if !active {
			return httpx.E(httpx.CodeForbidden, "账号当前无法修改置顶")
		}
		// 同一用户的修改均先锁用户行。旧窗口不得静默覆盖另一设备已更新的设置。
		var n int
		var current *string
		var saved bool
		if err := tx.QueryRow(ctx, `SELECT count(*),max(repeat_version) FILTER (WHERE listing_id=$2),
 count(*) FILTER(WHERE listing_id=$2 AND repeat_days IS NOT NULL)>0
 FROM buyer_quote_pins WHERE user_id=$1`, uid, id).Scan(&n, &current, &saved); err != nil {
			return err
		}
		if current != nil {
			version = *current
		}
		if !*req.Pinned {
			if current == nil {
				return nil
			}
			if (saved || req.RepeatVersion != "") && version != req.RepeatVersion {
				return repeatConflict()
			}
			_, err := tx.Exec(ctx, `DELETE FROM buyer_quote_pins WHERE user_id=$1 AND listing_id=$2`, uid, id)
			version = ""
			return err
		}
		changed := req.Plan != nil || req.Clear
		if changed && version != req.RepeatVersion {
			return repeatConflict()
		}
		if current == nil {
			if n >= maxQuotePins {
				return httpx.Conflict("最多置顶 20 份报价，请先取消一份置顶")
			}
			now := h.now()
			version = ids.Encode(ids.New())
			tag, err := tx.Exec(ctx, `
            INSERT INTO buyer_quote_pins(user_id,listing_id,seller_id,model_code,created_at,repeat_version)
            SELECT $1,l.id,l.seller_id,l.model_code,$3,$7 FROM listings l JOIN assets a ON a.id=l.asset_id
            JOIN models_catalog m ON m.model_code=l.model_code AND m.status=$6
            WHERE l.id=$2 AND l.seller_id<>$1 AND a.seller_id<>$1 AND EXISTS (
                SELECT 1 FROM usage_records u WHERE u.user_id=$1 AND u.listing_id=l.id
                  AND u.seller_id=l.seller_id AND u.model_code=l.model_code
                  AND u.request_time>=$4 AND u.request_time<=$3 AND u.billing_state=$5 AND u.buyer_cost>0
                  AND NOT EXISTS (SELECT 1 FROM usage_records peer WHERE peer.request_time<=$3 AND `+billing.PreferredAttemptSQL+`)
            )`, uid, id, now, bjDay(now).AddDate(0, 0, -29), enum.BillingCharged, enum.CatalogEnabled, version)
			if err != nil {
				return err
			}
			if tag.RowsAffected() == 0 {
				return httpx.NotFound("近 30 天未使用此报价或挂牌归属已变更")
			}
		}
		if changed {
			version = ids.Encode(ids.New())
			return updateRepeatPlan(ctx, tx, uid, id, h.now(), version, req.Plan)
		}
		return nil
	})
	if err != nil {
		return err
	}
	httpx.OK(w, struct {
		Pinned  bool   `json:"pinned"`
		Version string `json:"repeat_version,omitempty"`
	}{*req.Pinned, version})
	return nil
}
