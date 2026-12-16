package risk

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/redis/go-redis/v9"

	"speedtoken/server/internal/automation"
	"speedtoken/server/internal/market"
	"speedtoken/server/internal/platform/approval"
	"speedtoken/server/internal/platform/audit"
	"speedtoken/server/internal/platform/db"
	"speedtoken/server/internal/platform/enum"
	"speedtoken/server/internal/platform/httpx"
	"speedtoken/server/internal/platform/ids"
	"speedtoken/server/internal/platform/settings"
	"speedtoken/server/internal/risk/acctgroup"
	"speedtoken/server/internal/risk/riskcore"
	"speedtoken/server/internal/settlement"
	"speedtoken/server/internal/verification"
	"speedtoken/server/internal/wallet"
)

// Service 是风控模块的业务实现；暂挂与冲正经 settlement。
type Service struct {
	*settlement.Service
	Redis *redis.Client // 冲正退回买家后刷新网关余额缓存；可为 nil
}

// New 构造。
func New(s *settlement.Service, rdb *redis.Client) *Service { return &Service{Service: s, Redis: rdb} }

// ---- 关联交易扫描（risk.related_party_scan）----

// ScanRelated 对近 days 天内有成交、且明细仍可暂挂的买卖对做四项比对：命中（或已有未排除线索）的打 related_party 暂挂；
// 已确认的对子对新成交直接全额冲正并按原来源退回。返回新暂挂、新冲正的明细数。
func (s *Service) ScanRelated(ctx context.Context, days int) (held, reversed int, err error) {
	if days <= 0 {
		days = 60
	}
	rows, err := s.DB.Query(ctx, `SELECT DISTINCT e.buyer_id, e.seller_id FROM settlement_entries e LEFT JOIN statements st ON st.id = e.statement_id
		WHERE e.type = 1 AND e.buyer_id IS NOT NULL AND e.buyer_id <> e.seller_id AND e.status <> 4 AND e.created_at > $1
		  AND (e.statement_id IS NULL OR st.status IN (1, 2, 3))`, s.Clock.Now().AddDate(0, 0, -days))
	if err != nil {
		return 0, 0, err
	}
	type pair struct{ b, s int64 }
	var pairs []pair
	for rows.Next() {
		var p pair
		if err := rows.Scan(&p.b, &p.s); err != nil {
			rows.Close()
			return 0, 0, err
		}
		pairs = append(pairs, p)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return 0, 0, err
	}
	for _, p := range pairs {
		var h, r int
		var buyers []int64
		err := db.InTx(ctx, s.DB, func(tx pgx.Tx) error {
			h, r, buyers = 0, 0, nil
			var err error
			if h, err = s.HoldRelatedPair(ctx, tx, p.b, p.s, 0); err != nil {
				return err
			}
			_, confirmed, err := riskcore.PairState(ctx, tx, p.b, p.s)
			if err != nil || !confirmed {
				return err
			}
			r, err = s.reversePair(ctx, tx, p.b, p.s)
			if r > 0 {
				buyers = append(buyers, p.b)
			}
			return err
		})
		if err != nil {
			return held, reversed, err
		}
		held += h
		reversed += r
		wallet.NotifyChanged(ctx, s.Redis, buyers...)
	}
	return held, reversed, nil
}

// reversePair 对已确认关联的买卖对：未全额冲正的成交一律全额冲正（reversal_reason = related_party），按原来源退回买家。
func (s *Service) reversePair(ctx context.Context, tx pgx.Tx, buyerID, sellerID int64) (int, error) {
	rows, err := tx.Query(ctx, `SELECT id FROM settlement_entries WHERE buyer_id = $1 AND seller_id = $2 AND type = 1 AND status <> 4 ORDER BY id`,
		buyerID, sellerID)
	if err != nil {
		return 0, err
	}
	var list []int64
	for rows.Next() {
		var id int64
		if err := rows.Scan(&id); err != nil {
			rows.Close()
			return 0, err
		}
		list = append(list, id)
	}
	rows.Close()
	n := 0
	var done []int64
	for _, id := range list {
		_, err := s.CreateReversal(ctx, tx, settlement.ReversalInput{EntryID: id, Reason: enum.ReverseRelatedParty, RefundBuyer: true,
			Remark: "关联交易确认，全额冲正并按原支付来源退回"})
		if errors.Is(err, settlement.ErrAlreadyReversed) {
			continue
		}
		if err != nil {
			return n, err
		}
		n++
		done = append(done, id)
	}
	// 同组成交的统计剔除标记已在 listing_stats_5m 累加过；冲正时 settlement 又累加一次，撤掉标记避免重复剔除
	return n, acctgroup.DropReversedMarkers(ctx, tx, done)
}

// SuspectList 生成「疑似关联」人工抽查清单（risk.suspect_list）：设备指纹、登录与调用 IP、上游主机名相同的买卖对写入 related_party_links
// （signal 为 device / ip / upstream_host，待复核，不自动暂挂）；互为买卖方的账号对（12.3 对倒）记风控事件。
func (s *Service) SuspectList(ctx context.Context, days int) (links, wash int, err error) {
	if days <= 0 {
		days = 35
	}
	since := s.Clock.Now().AddDate(0, 0, -days)
	rows, err := s.DB.Query(ctx, `SELECT DISTINCT buyer_id, seller_id FROM settlement_entries
		WHERE type = 1 AND buyer_id IS NOT NULL AND buyer_id <> seller_id AND created_at > $1`, since)
	if err != nil {
		return 0, 0, err
	}
	type pair struct{ b, s int64 }
	var pairs []pair
	set := map[pair]bool{}
	for rows.Next() {
		var p pair
		if err := rows.Scan(&p.b, &p.s); err != nil {
			rows.Close()
			return 0, 0, err
		}
		pairs = append(pairs, p)
		set[p] = true
	}
	rows.Close()
	for _, p := range pairs {
		ms, err := riskcore.SoftMatches(ctx, s.DB, p.b, p.s)
		if err != nil {
			return links, wash, err
		}
		for _, m := range ms {
			l, err := riskcore.UpsertLink(ctx, s.DB, p.b, p.s, m)
			if err != nil {
				return links, wash, err
			}
			if l.Created {
				links++
			}
		}
		if p.b < p.s && set[pair{p.s, p.b}] {
			day := s.Clock.Now().Format("2006-01-02")
			_, created, err := riskcore.RecordEvent(ctx, s.DB, riskcore.Event{RuleCode: riskcore.RuleWashTrade, SubjectType: enum.SubjectUser,
				SubjectID: p.s, Action: enum.RiskRecordOnly, DedupeKey: fmt.Sprintf("%d:%d:%s", p.b, p.s, day),
				Evidence: map[string]any{"account_a": ids.Format(ids.User, p.b), "account_b": ids.Format(ids.User, p.s), "window_days": days}})
			if err != nil {
				return links, wash, err
			}
			if created {
				wash++
			}
		}
	}
	return links, wash, nil
}

// KeySpike 检查 Key 用量突增（risk.key_spike，12.2）：近 10 分钟消费 > 过去 7 天日均 × spike_ratio 且 > spike_min。默认仅告警，临时限速与叠加来源异常时的暂停由不同设置控制。
func (s *Service) KeySpike(ctx context.Context) (int, error) {
	ratio, err := s.Settings.Int64(ctx, "spike_ratio")
	if err != nil {
		ratio = 10
	}
	minAmt, err := s.Settings.Int64(ctx, "spike_min")
	if err != nil {
		minAmt = 20_000_000
	}
	now := s.Clock.Now()
	rows, err := s.DB.Query(ctx, `WITH recent AS (
		  SELECT api_key_id, user_id, sum(buyer_cost) c FROM usage_records
		  WHERE request_time >= $1 AND request_time < $2 AND api_key_id IS NOT NULL AND billing_state = 1 GROUP BY api_key_id, user_id),
		hist AS (
		  SELECT api_key_id, sum(buyer_cost) / 7 avg FROM usage_records
		  WHERE request_time >= $3 AND request_time < $1 AND api_key_id IN (SELECT api_key_id FROM recent) AND billing_state = 1 GROUP BY api_key_id)
		SELECT r.api_key_id, r.user_id, r.c, trunc(COALESCE(h.avg, 0))::bigint FROM recent r LEFT JOIN hist h ON h.api_key_id = r.api_key_id
		WHERE r.c > $4 AND r.c > COALESCE(h.avg, 0) * $5`, now.Add(-10*time.Minute), now, now.AddDate(0, 0, -7), minAmt, ratio)
	if err != nil {
		return 0, err
	}
	type hit struct{ key, user, c, avg int64 }
	var hits []hit
	for rows.Next() {
		var h hit
		if err := rows.Scan(&h.key, &h.user, &h.c, &h.avg); err != nil {
			rows.Close()
			return 0, err
		}
		hits = append(hits, h)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return 0, err
	}
	rpm, settingErr := s.Settings.Int64(ctx, "key_spike_rpm")
	if err := s.restoreSpikeLimits(ctx, now, settingErr == nil && rpm == 0); err != nil {
		return 0, err
	}
	spikes := make(map[int64]bool, len(hits))
	for _, h := range hits {
		spikes[h.key] = true
	}
	// 先执行双条件暂停。已停用的 Key 不再叠加临时限速。
	n, spreadErr := s.keyIPSpread(ctx, now, spikes)
	for _, h := range hits {
		created, err := s.recordSpike(ctx, now, h.key, rpm, map[string]any{
			"user_id": ids.Format(ids.User, h.user), "recent_10m_micros": h.c, "daily_avg_7d_micros": h.avg,
			"spike_ratio": ratio, "spike_min_micros": minAmt})
		if err != nil {
			return n, err
		}
		if created {
			n++
		}
	}
	return n, spreadErr
}

// ---- 收入转入余额前的检查（wallet 调用）----

// TransferCheck 是收入转入前检查的结果。
type TransferCheck struct {
	HeldEntries int    // 本次关联比对新暂挂的明细数（已退回 pending，不计入可转金额）
	NeedReview  bool   // 集中度命中：本次转入整笔改为人工复核
	Reason      string // 给财务看的原因
	MaxBuyerPPM int64
}

// CheckTransfer 在 wallet 的转入事务里调用：对本次要动用的可用明细（未出单、已转可用，按 release_at 从早到晚消耗 amount）做关联方比对，
// 命中的打 related_party 暂挂；再对这些明细按买家计算集中度（白名单买家不计入），超过 buyer_concentration_max_ppm 且金额超过
// concentration_min_amount 的整笔转人工复核。调用方随后应重新 Lock 读取可转金额。
func (s *Service) CheckTransfer(ctx context.Context, tx pgx.Tx, sellerID, amount int64) (*TransferCheck, error) {
	out := &TransferCheck{}
	rows, err := tx.Query(ctx, `SELECT id, buyer_id, seller_income FROM settlement_entries
		WHERE seller_id = $1 AND statement_id IS NULL AND released_at IS NOT NULL AND type = 1 AND status <> 4 AND buyer_id IS NOT NULL
		ORDER BY release_at, id`, sellerID)
	if err != nil {
		return nil, err
	}
	type ent struct{ id, buyer, inc int64 }
	var used []ent
	var acc int64
	for rows.Next() {
		var e ent
		if err := rows.Scan(&e.id, &e.buyer, &e.inc); err != nil {
			rows.Close()
			return nil, err
		}
		if acc >= amount {
			continue
		}
		used = append(used, e)
		acc += e.inc
	}
	rows.Close()
	buyers := map[int64]int64{}
	for _, e := range used {
		buyers[e.buyer] += e.inc
	}
	ordered := make([]int64, 0, len(buyers))
	for b := range buyers {
		ordered = append(ordered, b)
	}
	sort.Slice(ordered, func(i, j int) bool { return ordered[i] < ordered[j] })
	for _, b := range ordered {
		n, err := s.HoldRelatedPair(ctx, tx, b, sellerID, 0)
		if err != nil {
			return nil, err
		}
		if n > 0 {
			out.HeldEntries += n
			delete(buyers, b)
		}
	}
	wl := map[int64]bool{}
	wrows, err := tx.Query(ctx, `SELECT buyer_id FROM concentration_whitelist WHERE seller_id = $1 AND revoked_at IS NULL`, sellerID)
	if err != nil {
		return nil, err
	}
	for wrows.Next() {
		var b int64
		if err := wrows.Scan(&b); err != nil {
			wrows.Close()
			return nil, err
		}
		wl[b] = true
	}
	wrows.Close()
	var total int64
	for _, v := range buyers {
		total += v
	}
	maxPPM, _ := s.Settings.Int64(ctx, settings.BuyerConcentrationMaxPPM)
	minAmt, _ := s.Settings.Int64(ctx, settings.ConcentrationMinAmount)
	if total > 0 {
		for b, v := range buyers {
			if wl[b] {
				continue
			}
			ppm := settlement.PPMOf(v, total)
			if ppm > out.MaxBuyerPPM {
				out.MaxBuyerPPM = ppm
			}
			if ppm > maxPPM && v > minAmt {
				out.NeedReview = true
				out.Reason = fmt.Sprintf("单一买家占本次可转金额 %.1f%%，超过阈值", float64(ppm)/10_000)
			}
		}
	}
	return out, nil
}

// RecordSelfPurchase 记一条自买兜底风控事件（billing 入账发现 buyer = seller 时调用，第 6 步）。
func RecordSelfPurchase(ctx context.Context, q db.Querier, userID, listingID int64, requestID string) error {
	_, _, err := riskcore.RecordEvent(ctx, q, riskcore.Event{RuleCode: riskcore.RuleSelfPurchase, SubjectType: enum.SubjectUser, SubjectID: userID,
		Action: enum.RiskRecordOnly, DedupeKey: requestID,
		Evidence: map[string]any{"listing_id": ids.Format(ids.Listing, listingID), "request_id": requestID}})
	return err
}

// ---- 处置 ----

// ReviewEvent 运营登记风控事件的复核结论：待复核 → 已确认 / 已解除，必填结论。
func (s *Service) ReviewEvent(ctx context.Context, staffID, id int64, status, note string) (*EventDTO, error) {
	out, _, err := s.ReviewEventOp(ctx, staffID, id, status, note, "")
	return out, err
}

// ReviewEventOp 登记处理结论，op 非空时在同一事务里先做一键操作（解除暂停、维持暂停并下架、暂停挂牌、停用 Key），
// 操作失败整笔回滚、结论也不登记。返回挂牌模型（做了挂牌操作时，调用方提交后刷新行情）。
func (s *Service) ReviewEventOp(ctx context.Context, staffID, id int64, status, note, op string) (*EventDTO, string, error) {
	note = strings.TrimSpace(note)
	if note == "" {
		return nil, "", httpx.BadRequest("必须填写处理结论")
	}
	var to int16
	switch status {
	case "confirmed":
		to = enum.RiskConfirmed
	case "dismissed":
		to = enum.RiskDismissed
	default:
		return nil, "", httpx.BadParam("status 取 confirmed 或 dismissed")
	}
	var out *EventDTO
	var model string
	err := db.InTx(ctx, s.DB, func(tx pgx.Tx) error {
		model = ""
		var cur int16
		if err := tx.QueryRow(ctx, `SELECT status FROM risk_events WHERE id = $1 FOR UPDATE`, id).Scan(&cur); err != nil {
			if db.IsNoRows(err) {
				return httpx.NotFound("风控事件不存在")
			}
			return err
		}
		if cur != enum.RiskPending {
			return httpx.Conflict("该事件已处理")
		}
		var opDone map[string]any
		if op != "" {
			e, err := loadEvent(ctx, tx, id)
			if err != nil {
				return err
			}
			if model, opDone, err = s.runQuickOp(ctx, tx, e, op, staffID, note); err != nil {
				return err
			}
		}
		if _, err := tx.Exec(ctx, `UPDATE risk_events SET status = $2, reviewer_id = $3, review_note = $4, reviewed_at = $5 WHERE id = $1`,
			id, to, staffID, note, s.Clock.Now()); err != nil {
			return err
		}
		if err := audit.Write(ctx, tx, audit.Entry{Action: "risk_event.review", ObjectType: "risk_event", ObjectID: ids.Format(ids.RiskEvent, id),
			Before: map[string]any{"status": "pending"}, After: map[string]any{"status": status, "note": note, "op": nilIfEmpty(op), "op_result": opDone}}); err != nil {
			return err
		}
		e, err := loadEvent(ctx, tx, id)
		out = e
		return err
	})
	if err != nil {
		return nil, "", err
	}
	return out, model, nil
}

// 关联线索的两步操作（related_party_links.pending_action）。
const (
	linkConfirm int16 = 1
	linkDismiss int16 = 2
)

// RequestLinkAction 财务发起确认或排除。单管理员模式（approval.OneStep）下发起即生效——同一事务里直接执行原来复核通过的动作
// （确认：全额冲正；排除：释放暂挂），复核人记为发起人，另记审计 approval.one_step；不再产生「关联交易复核」待办。
// 关掉单管理员模式时照旧只写 pending，等超管复核。
func (s *Service) RequestLinkAction(ctx context.Context, staff settlement.Staff, id int64, action int16, note string) (*LinkDTO, error) {
	note = strings.TrimSpace(note)
	if note == "" {
		return nil, httpx.BadRequest("必须填写依据")
	}
	var out *LinkDTO
	var buyerToNotify int64
	err := db.InTx(ctx, s.DB, func(tx pgx.Tx) error {
		buyerToNotify = 0
		var status int16
		var pending *int16
		var buyer, seller int64
		if err := tx.QueryRow(ctx, `SELECT status, pending_action, buyer_id, seller_id FROM related_party_links WHERE id = $1 FOR UPDATE`, id).
			Scan(&status, &pending, &buyer, &seller); err != nil {
			if db.IsNoRows(err) {
				return httpx.NotFound("关联线索不存在")
			}
			return err
		}
		if status != enum.RiskPending {
			return httpx.Conflict("该线索已处理")
		}
		if pending != nil {
			return httpx.Conflict("该线索已有待复核的操作")
		}
		if _, err := tx.Exec(ctx, `UPDATE related_party_links SET pending_action = $2, applicant_id = $3, requested_at = $4, requested_note = $5
			WHERE id = $1`, id, action, staff.ID, s.Clock.Now(), note); err != nil {
			return err
		}
		if err := audit.Write(ctx, tx, audit.Entry{Action: "related_party." + linkActionCode(action) + ".request", ObjectType: "related_party",
			ObjectID: ids.Format(ids.RelatedParty, id), After: map[string]any{"note": note}}); err != nil {
			return err
		}
		if _, err := approval.Submit(ctx, tx, "related_party.review", "related_party", ids.Format(ids.RelatedParty, id), func() (e error) {
			buyerToNotify, e = s.decideLink(ctx, tx, staff.ID, id, buyer, seller, action, note)
			return e
		}); err != nil {
			return err
		}
		l, err := loadLink(ctx, tx, id)
		out = l
		return err
	})
	if err == nil && buyerToNotify != 0 {
		wallet.NotifyChanged(ctx, s.Redis, buyerToNotify)
	}
	return out, err
}

func linkActionCode(a int16) string {
	if a == linkConfirm {
		return "confirm"
	}
	return "dismiss"
}

// ReviewLinkAction 超管复核（单管理员模式关掉、发起时写了 pending 才会走到这里）。通过：按 decideLink 执行结论；驳回：清掉 pending。
func (s *Service) ReviewLinkAction(ctx context.Context, staff settlement.Staff, id int64, action int16, decision, note string) (*LinkDTO, error) {
	if staff.Role != enum.RoleSuper {
		return nil, httpx.E(httpx.CodeForbidden, "复核需要超管")
	}
	if decision != "approve" && decision != "reject" {
		return nil, httpx.BadRequest("decision 取 approve 或 reject")
	}
	var out *LinkDTO
	var buyerToNotify int64
	err := db.InTx(ctx, s.DB, func(tx pgx.Tx) error {
		buyerToNotify = 0
		var buyer, seller int64
		var pending *int16
		var applicant *int64
		if err := tx.QueryRow(ctx, `SELECT buyer_id, seller_id, pending_action, applicant_id FROM related_party_links WHERE id = $1 FOR UPDATE`, id).
			Scan(&buyer, &seller, &pending, &applicant); err != nil {
			if db.IsNoRows(err) {
				return httpx.NotFound("关联线索不存在")
			}
			return err
		}
		if pending == nil || *pending != action {
			return httpx.Conflict("该线索没有待复核的" + map[int16]string{linkConfirm: "确认", linkDismiss: "排除"}[action] + "操作")
		}
		if applicant != nil && *applicant == staff.ID {
			if err := approval.Self(ctx, tx, httpx.E(httpx.CodeForbidden, "复核人不能是发起人"), "related_party.review", "related_party_link", ids.Format(ids.RelatedParty, id)); err != nil {
				return err
			}
		}
		if decision == "reject" {
			if _, err := tx.Exec(ctx, `UPDATE related_party_links SET pending_action = NULL, reviewer_id = $2, review_note = $3 WHERE id = $1`,
				id, staff.ID, nilIfEmpty(note)); err != nil {
				return err
			}
			if err := audit.Write(ctx, tx, audit.Entry{Action: "related_party." + linkActionCode(action) + ".review", ObjectType: "related_party",
				ObjectID: ids.Format(ids.RelatedParty, id), After: map[string]any{"decision": decision, "note": note}}); err != nil {
				return err
			}
		} else {
			b, err := s.decideLink(ctx, tx, staff.ID, id, buyer, seller, action, note)
			if err != nil {
				return err
			}
			buyerToNotify = b
		}
		l, err := loadLink(ctx, tx, id)
		out = l
		return err
	})
	if err == nil && buyerToNotify != 0 {
		wallet.NotifyChanged(ctx, s.Redis, buyerToNotify)
	}
	return out, err
}

// decideLink 执行关联线索的结论（复核通过，或单管理员模式下发起即生效）：确认 → 线索置已确认、该对成交全额冲正（related_party）并按原来源退回；
// 排除 → 线索置已排除，若该对再无未排除的四项线索，解除 related_party 暂挂。同一事务里关闭这条线索对应的风控事件（
// dedupe_key = link:{id}，确认记已确认、排除记已解除），写审计。返回要通知余额变化的买家（确认时）。
func (s *Service) decideLink(ctx context.Context, tx pgx.Tx, reviewer, id, buyer, seller int64, action int16, note string) (int64, error) {
	var buyerToNotify int64
	now := s.Clock.Now()
	result := map[string]any{"decision": "approve", "note": note}
	eventStatus := enum.RiskDismissed
	if action == linkConfirm {
		if _, err := tx.Exec(ctx, `UPDATE related_party_links SET status = $2, pending_action = NULL, reviewer_id = $3, review_note = $4,
			decided_at = $5 WHERE id = $1`, id, enum.RiskConfirmed, reviewer, nilIfEmpty(note), now); err != nil {
			return 0, err
		}
		n, err := s.reversePair(ctx, tx, buyer, seller)
		if err != nil {
			return 0, err
		}
		result["reversed_entries"] = n
		buyerToNotify = buyer
		eventStatus = enum.RiskConfirmed
	} else {
		if _, err := tx.Exec(ctx, `UPDATE related_party_links SET status = $2, pending_action = NULL, reviewer_id = $3, review_note = $4,
			decided_at = $5 WHERE id = $1`, id, enum.RiskDismissed, reviewer, nilIfEmpty(note), now); err != nil {
			return 0, err
		}
		hold, _, err := riskcore.PairState(ctx, tx, buyer, seller)
		if err != nil {
			return 0, err
		}
		released := 0
		if !hold {
			rows, err := tx.Query(ctx, `SELECT id FROM settlement_entries WHERE buyer_id = $1 AND seller_id = $2 AND hold_flags & $3 <> 0`,
				buyer, seller, enum.HoldRelatedParty)
			if err != nil {
				return 0, err
			}
			var list []int64
			for rows.Next() {
				var eid int64
				if err := rows.Scan(&eid); err != nil {
					rows.Close()
					return 0, err
				}
				list = append(list, eid)
			}
			rows.Close()
			for _, eid := range list {
				if _, err := s.ReleaseHold(ctx, tx, eid, enum.HoldRelatedParty); err != nil {
					return 0, err
				}
				released++
			}
		}
		result["released_entries"] = released
	}
	ext := ids.Format(ids.RelatedParty, id)
	tag, err := tx.Exec(ctx, `UPDATE risk_events SET status = $2, reviewer_id = $3, review_note = $4, reviewed_at = $5, updated_at = $5
		WHERE rule_code = $6 AND dedupe_key = $1 AND status = $7`, "link:"+ext, eventStatus, reviewer,
		"关联线索已"+map[int16]string{linkConfirm: "确认", linkDismiss: "排除"}[action]+"："+note, now, riskcore.RuleRelatedParty, enum.RiskPending)
	if err != nil {
		return 0, err
	}
	result["risk_events_closed"] = tag.RowsAffected()
	if err := audit.Write(ctx, tx, audit.Entry{Action: "related_party." + linkActionCode(action) + ".review", ObjectType: "related_party",
		ObjectID: ext, After: result}); err != nil {
		return 0, err
	}
	return buyerToNotify, nil
}

func nilIfEmpty(s string) any {
	if strings.TrimSpace(s) == "" {
		return nil
	}
	return strings.TrimSpace(s)
}

// ---- DTO ----

// EventDTO 是风控事件。
type EventDTO struct {
	ID          string           `json:"id"`
	RuleCode    string           `json:"rule_code"`
	Summary     string           `json:"summary"`
	SubjectType enum.RiskSubject `json:"subject_type"`
	SubjectID   string           `json:"subject_id"`
	Evidence    json.RawMessage  `json:"evidence,omitempty"`
	Action      enum.RiskAction  `json:"action"`
	Status      enum.RiskStatus  `json:"status"`
	ReviewerID  *string          `json:"reviewer_id"`
	ReviewNote  *string          `json:"review_note"`
	ReviewedAt  *time.Time       `json:"reviewed_at"`
	CreatedAt   time.Time        `json:"created_at"`
	// 以下为展示字段：对象的可读名称、对象所属用户与其名称、复核人显示名。
	// subject_label：用户 = 脱敏手机号；资产 = 资产名；挂牌 = 「资产名 / 模型 · 短码」；Key = 「Key 名（前缀…尾号）」；对象已不存在为 null。
	SubjectLabel    *string `json:"subject_label"`
	SubjectUserID   *string `json:"subject_user_id"`
	SubjectUserName *string `json:"subject_user_name"` // market.AdminSellerNameSQL 同口径（企业名称 / 脱敏个人姓名 / 展示名 / 脱敏手机号）
	ReviewerName    *string `json:"reviewer_name"`
	// 系统自动关闭用的规则（为空 = 人工）与规则中文名；反复出现（7 天内已自动关闭 3 次，这一条转人工）
	AutoRule      *string    `json:"auto_rule"`
	AutoRuleLabel *string    `json:"auto_rule_label"`
	AutoRepeatAt  *time.Time `json:"auto_repeat_at"`
	// 处理弹窗可一键做的操作（待复核时才有；与结论同一事务提交）：
	// unpause 解除暂停、delist 维持暂停并下架、pause 暂停该挂牌、disable_key 停用该 Key
	QuickOps   []string `json:"quick_ops"`
	subjectRaw int64
}

// ruleSummary 是规则码的中文名。须与前端 web/src/views/admin/admin2/helpers.ts 的 RISK_RULE 键与文字一致（names_test 校验）。
var ruleSummary = map[string]string{
	riskcore.RuleRelatedParty:     "关联交易",
	riskcore.RuleSelfPurchase:     "自买拦截",
	riskcore.RuleConcentration:    "单一买家占比超限",
	riskcore.RuleKeySpike:         "API Key 用量突增",
	"key_4xx_ratio":               "API Key 客户端错误率过高",
	"probe_traffic_gap":           "平台探测与买家调用表现差异过大",
	riskcore.RuleKeyIPs:           "API Key 来源地址增多",
	riskcore.RuleWashTrade:        "疑似对倒交易",
	riskcore.RuleEgressDenied:     "上游地址安全拦截",
	riskcore.RuleContentSafety:    "内容安全重复命中", // 同一用户短时间内反复命中，须人工结论
	"metering_mismatch":           "计量偏差超限",
	"fingerprint_mismatch":        "模型一致性异常",
	"duplicate_response_id":       "上游响应 ID 重复",
	"overhead_increased":          "附加提示词用量异常增长", // verification 抽检复测，证据带基线与最近实测
	"probe_budget_exceeded":       "检测额度已用尽",
	"dns_change":                  "上游地址解析变化",
	"po_low_balance":              "采购单预付余额低",
	"po_overshoot":                "采购单预付超额使用",
	"stream_delivery_risk":        "连续两小时断流偏多",
	"low_success":                 "成功率过低自动暂停",
	"liveness_failed":             "可用性检测失败自动暂停",
	"reconcile_gap":               "对账差异自动暂停",
	automation.RuleBreakerTripped: "自动处置达到单日上限",
	// 退款 / 争议内置规则也会写风控事件，补上中文名（否则管理端显示规则码）
	"recharge_return_repeated":    "原路退回反复出现",
	"recharge_double_return":      "疑似重复退回",
	"dispute_auto_refund_listing": "争议自动退款",
	// 检测结论直接写的风控事件（verification.pauseFor）
	"probe_usage_inflated":        "检测发现上游用量偏高",
	"probe_duplicate_response_id": "检测发现上游响应 ID 重复",
	"address_unsafe":              "上游地址不安全",
	"engine_cost_mismatch":        "计费金额与挂牌价不一致",
	"verification_failed_listed":  "在售挂牌检测未通过",
	// 其他模块写的规则码（与前端同名，补齐两边）
	"price_churn":           "短时高频改价",
	"suspect_related":       "疑似关联交易",
	"acct_invariant":        "会计每日核对不平",
	"po_invariant":          "采购单台账核对不平",
	"bank_account_mismatch": "回单收款账号与记录不符",
	"buyer_overspend":       "买家欠款超过提醒线",
	"po_deposit_short":      "采购保证金余额不足退还",
	"fingerprint_gray":      "模型一致性存疑自动暂停",
}

// RuleSummary 是规则码的中文简述（员工通知用；没登记的返回「其他风控告警」，不在通知里露出规则码）。
func RuleSummary(rule string) string {
	if v, ok := ruleSummary[rule]; ok {
		return v
	}
	return "其他风控告警"
}

func summaryOf(rule string) string {
	if v, ok := ruleSummary[rule]; ok {
		return v
	}
	return rule
}

var subjectKinds = map[int16]ids.Kind{enum.SubjectUser: ids.User, enum.SubjectAsset: ids.Asset, enum.SubjectListing: ids.Listing, enum.SubjectKey: ids.APIKey}

// eventOwnerSQL 是事件对象所属用户（用户本人 / 资产与挂牌的卖家 / Key 的持有人）。
const eventOwnerSQL = `(CASE risk_events.subject_type
	WHEN 1 THEN risk_events.subject_id
	WHEN 2 THEN (SELECT ea.seller_id FROM assets ea WHERE ea.id = risk_events.subject_id)
	WHEN 3 THEN (SELECT el.seller_id FROM listings el WHERE el.id = risk_events.subject_id)
	WHEN 4 THEN (SELECT ek.user_id FROM api_keys ek WHERE ek.id = risk_events.subject_id) END)`

var eventCols = `id, rule_code, subject_type, subject_id, evidence, action, status, reviewer_id, review_note, reviewed_at, created_at,
	(CASE risk_events.subject_type
		WHEN 1 THEN (SELECT left(eu.phone, 3) || '****' || right(eu.phone, 4) FROM users eu WHERE eu.id = risk_events.subject_id)
		WHEN 2 THEN (SELECT ea.name FROM assets ea WHERE ea.id = risk_events.subject_id)
		WHEN 3 THEN (SELECT ea.name || ' / ' || el.model_code || ' · ' || el.short_code FROM listings el JOIN assets ea ON ea.id = el.asset_id WHERE el.id = risk_events.subject_id)
		WHEN 4 THEN (SELECT ek.name || '（' || ek.key_prefix || '…' || ek.key_tail || '）' FROM api_keys ek WHERE ek.id = risk_events.subject_id) END),
	` + eventOwnerSQL + `, ` + market.AdminSellerNameSQL(eventOwnerSQL) + `, ` + staffNameSQL("risk_events.reviewer_id") + `, auto_rule, auto_repeat_at`

// staffNameSQL 是后台账号显示名子查询（display_name，未设时 username；与 settlement.StaffNameSQL 同口径）。
func staffNameSQL(col string) string {
	return `(SELECT COALESCE(NULLIF(st.display_name, ''), st.username) FROM staff st WHERE st.id = ` + col + `)`
}

func scanEvent(row pgx.Row) (*EventDTO, error) {
	var e EventDTO
	var id, sid int64
	var st, act, status int16
	var reviewer, owner *int64
	if err := row.Scan(&id, &e.RuleCode, &st, &sid, &e.Evidence, &act, &status, &reviewer, &e.ReviewNote, &e.ReviewedAt, &e.CreatedAt,
		&e.SubjectLabel, &owner, &e.SubjectUserName, &e.ReviewerName, &e.AutoRule, &e.AutoRepeatAt); err != nil {
		return nil, err
	}
	if e.AutoRule != nil {
		l := automation.Label(*e.AutoRule)
		e.AutoRuleLabel = &l
	}
	if owner != nil {
		v := ids.Format(ids.User, *owner)
		e.SubjectUserID = &v
	}
	e.ID, e.SubjectType, e.Action, e.Status, e.Summary = ids.Format(ids.RiskEvent, id), enum.RiskSubject(st), enum.RiskAction(act),
		enum.RiskStatus(status), summaryOf(e.RuleCode)
	if k, ok := subjectKinds[st]; ok {
		e.SubjectID = ids.Format(k, sid)
	} else {
		e.SubjectID = ids.Encode(sid)
	}
	if reviewer != nil {
		v := ids.Format(ids.Staff, *reviewer)
		e.ReviewerID = &v
	}
	e.subjectRaw = sid
	e.QuickOps = quickOps(st, act, status)
	return &e, nil
}

func loadEvent(ctx context.Context, q db.Querier, id int64) (*EventDTO, error) {
	return scanEvent(q.QueryRow(ctx, `SELECT `+eventCols+` FROM risk_events WHERE id = $1`, id))
}

// LinkDTO 是关联交易线索。
type LinkDTO struct {
	ID            string             `json:"id"`
	BuyerID       string             `json:"buyer_id"`
	SellerID      string             `json:"seller_id"`
	Signal        enum.RelatedSignal `json:"signal"`
	AutoHold      bool               `json:"auto_hold"` // 四项自动暂挂；设备、IP、主机名只进抽查清单
	Evidence      json.RawMessage    `json:"evidence"`
	Status        enum.RiskStatus    `json:"status"`
	PendingAction *string            `json:"pending_action"`
	ApplicantID   *string            `json:"applicant_id"`
	RequestedNote *string            `json:"requested_note"`
	RequestedAt   *time.Time         `json:"requested_at"`
	ReviewerID    *string            `json:"reviewer_id"`
	ReviewNote    *string            `json:"review_note"`
	DecidedAt     *time.Time         `json:"decided_at"`
	DetectedAt    time.Time          `json:"detected_at"`
	HeldEntries   int64              `json:"held_entries"`
	HeldMicros    int64              `json:"held_gross_micros"`
	ReversedN     int64              `json:"reversed_entries"`
	// 展示字段：买卖双方名称（market.AdminSellerNameSQL 同口径）、发起人与复核人显示名
	BuyerName     *string `json:"buyer_name"`
	SellerName    *string `json:"seller_name"`
	ApplicantName *string `json:"applicant_name"`
	ReviewerName  *string `json:"reviewer_name"`
}

var linkCols = `l.id, l.buyer_id, l.seller_id, l.signal, l.evidence, l.status, l.pending_action, l.applicant_id, l.requested_note, l.requested_at,
	l.reviewer_id, l.review_note, l.decided_at, l.detected_at,
	(SELECT count(*) FROM settlement_entries e WHERE e.buyer_id = l.buyer_id AND e.seller_id = l.seller_id AND e.hold_flags & 2 <> 0 AND e.status <> 4),
	(SELECT COALESCE(sum(gross_amount), 0) FROM settlement_entries e WHERE e.buyer_id = l.buyer_id AND e.seller_id = l.seller_id AND e.hold_flags & 2 <> 0 AND e.status <> 4),
	(SELECT count(*) FROM settlement_entries e WHERE e.buyer_id = l.buyer_id AND e.seller_id = l.seller_id AND e.type = 3 AND e.reversal_reason = 1),
	` + market.AdminSellerNameSQL("l.buyer_id") + `, ` + market.AdminSellerNameSQL("l.seller_id") + `, ` + staffNameSQL("l.applicant_id") + `, ` + staffNameSQL("l.reviewer_id")

func scanLink(row pgx.Row) (*LinkDTO, error) {
	var l LinkDTO
	var id, b, s int64
	var sig, status int16
	var pending *int16
	var applicant, reviewer *int64
	if err := row.Scan(&id, &b, &s, &sig, &l.Evidence, &status, &pending, &applicant, &l.RequestedNote, &l.RequestedAt, &reviewer, &l.ReviewNote,
		&l.DecidedAt, &l.DetectedAt, &l.HeldEntries, &l.HeldMicros, &l.ReversedN, &l.BuyerName, &l.SellerName, &l.ApplicantName, &l.ReviewerName); err != nil {
		return nil, err
	}
	l.ID, l.BuyerID, l.SellerID, l.Signal, l.Status = ids.Format(ids.RelatedParty, id), ids.Format(ids.User, b), ids.Format(ids.User, s),
		enum.RelatedSignal(sig), enum.RiskStatus(status)
	l.AutoHold = riskcore.IsHard(sig)
	if pending != nil {
		v := linkActionCode(*pending)
		l.PendingAction = &v
	}
	if applicant != nil {
		v := ids.Format(ids.Staff, *applicant)
		l.ApplicantID = &v
	}
	if reviewer != nil {
		v := ids.Format(ids.Staff, *reviewer)
		l.ReviewerID = &v
	}
	return &l, nil
}

func loadLink(ctx context.Context, q db.Querier, id int64) (*LinkDTO, error) {
	return scanLink(q.QueryRow(ctx, `SELECT `+linkCols+` FROM related_party_links l WHERE l.id = $1`, id))
}

// RecordIdentityRelation 记一条双向的关联线索（kyc 实名审核通过时发现主体、法人、收付款账户与已有账号相同）：
// 两个方向各写一行 related_party_links（待复核）。之后两者之间的成交由 risk.related_party_scan 暂挂。
func RecordIdentityRelation(ctx context.Context, q db.Querier, userA, userB int64, signal int16, detail string) error {
	if userA == 0 || userB == 0 || userA == userB {
		return errors.New("risk: 关联双方必须是两个不同的用户")
	}
	if !enum.RelatedSignal(signal).Valid() {
		return fmt.Errorf("risk: 未知关联信号 %d", signal)
	}
	for _, p := range [][2]int64{{userA, userB}, {userB, userA}} {
		if _, err := riskcore.UpsertLink(ctx, q, p[0], p[1], riskcore.Match{Signal: signal, Detail: detail}); err != nil {
			return err
		}
	}
	return nil
}

// raiseFromVerification 是 verification 的 RaiseRisk 钩子：验真、巡检命中的风控事件（subject = listing）。
func raiseFromVerification(ctx context.Context, tx pgx.Tx, e verification.RiskEvent) error {
	_, _, err := riskcore.RecordEvent(ctx, tx, riskcore.Event{RuleCode: e.RuleCode, SubjectType: enum.SubjectListing, SubjectID: e.ListingID,
		Action: e.Action, Evidence: e.Evidence})
	return err
}
