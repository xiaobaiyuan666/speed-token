package review

import (
	"context"
	"encoding/json"
	"math/rand/v2"
	"time"

	"github.com/jackc/pgx/v5"

	"speedtoken/server/internal/asset"
	"speedtoken/server/internal/asset/listingsync"
	"speedtoken/server/internal/automation"
	"speedtoken/server/internal/notify"
	"speedtoken/server/internal/platform/clock"
	"speedtoken/server/internal/platform/db"
	"speedtoken/server/internal/platform/enum"
	"speedtoken/server/internal/platform/ids"
	"speedtoken/server/internal/platform/outbox"
	"speedtoken/server/internal/review/reviewdb"
	"speedtoken/server/internal/verification"
)

// 上架免审与事后抽查（内置流程，没有开关，只把例外转人工）。
//
// 上架验真通过（或只有可以自动处理的灰区）进入「待审核」的新上架单，由系统判断：
//
//	名称或简介检查不通过 → 系统退回「待补充」，写明原因（只有卖家能改名，不进员工队列）；
//	第三方挂牌模型身份灰区（验真已换题复测过一次仍灰区）→ 系统驳回（「模型一致性存疑」），卖家可以申请人工复核或修改后重新提交；
//	下面的例外 → 留在人工队列，auto_route.reasons 记原因（上架审核待办按原因分项显示）：
//	  仿冒官方域名 official_impersonation；违规记录 violation_history（标签或卖家有违规下架）；第三方卖家低于同模型最低价一半 below_market_half；
//	  同主机名近 30 天因指纹、计量、对账被暂停 host_paused_recent；平台自营挂牌的身份灰区 identity_gray；
//	  首个上架采集基线不满足自动条件 first_listing_baseline（拟合还没出结论的 first_listing_fit_pending 由定时任务稍后再判）；
//	  附加提示词明显变大且不能自动认可 overhead_increased（买家承担附加量，或附加量不固定）；
//	其余 → 系统直接上架（审核单「免审自动放行」，auto_actions + 审计记规则与依据）：
//	  只有「低于限价下限」的照常上架并进 14 天低价观察期（与上架后改价同一口径）；首个上架采集基线在同一事务里启用；
//	  附加量由卖家承担且稳定的，认可新的附加量（基线 = 生效值，系统审计）。
//
// 新卖家（卖出能力开通不满 listing_new_seller_days 天）先上架，100% 进免审抽查，抽查期 = 上架后 listing_new_seller_days 天，
// 期间指纹抽检加密到每 2 小时、对账单不自动锁定（settlement 拦下）；其余按 listing_audit_ratio_ppm（10%）抽，期限 listing_audit_workdays 个工作日。
// 平台自营托管账号的挂牌不抽查。抽查由系统按抽检结果出结论（audit_autoclose.go），员工不用逐条点。
var (
	ruleListingAutoApprove = automation.Define(automation.Rule{Name: "listing.auto_approve", Version: 3,
		Desc:  "验真通过、没有例外情形的挂牌系统直接上架；低于限价下限的进 14 天低价观察期；新卖家上架后 100% 抽查、指纹抽检加密、抽查期内不结算。",
		Label: "验真通过、无例外情形的挂牌直接上架"})
	ruleGrayAutoReject = automation.Define(automation.Rule{Name: "listing.gray_auto_reject", Version: 1, Adverse: true,
		Desc:  "第三方挂牌的上架或变更验真出现模型身份灰区（已换题复测一次仍存疑），系统驳回；卖家可以申请人工复核，或修改后重新提交。",
		Label: "模型一致性存疑的挂牌系统驳回"})
	ruleNameNeedMore = automation.Define(automation.Rule{Name: "listing.name_need_more", Version: 1,
		Desc:  "挂牌名称或简介不符合规则时，系统把上架申请退回「待补充」并写明原因，卖家修改后重新提交。",
		Label: "名称或简介不合规的挂牌退回补充"})
	ruleChangeAutoApprove = automation.Define(automation.Rule{Name: "listing.change_auto_approve", Version: 1,
		Desc:  "更换主机名的变更验真通过、没有例外情形时，系统通过变更并切换到新配置（例外同上架审核）。",
		Label: "更换主机名的变更验真通过后自动切换"})
)

// 转人工原因码（auto_route.reasons；前端 Reviews/helpers.ts 有同一张中文表，旧原因码只留在历史数据里）。
const (
	RouteVerdict         = "verdict_not_pass"          // 验真结论不是通过（兜底）
	RouteIdentityGray    = "identity_gray"             // 平台自营挂牌的模型身份灰区
	RouteFirstListing    = "first_listing_baseline"    // 首个上架采集基线不满足自动启用条件
	RouteFirstListingFit = "first_listing_fit_pending" // 首个上架采集基线还在拟合（系统稍后再判，不计人工）
	RouteImpersonation   = "official_impersonation"    // 仿冒官方域名
	RouteViolation       = "violation_history"         // 违规记录
	RouteBelowMarket     = "below_market_half"         // 第三方卖家低于同模型最低价一半
	RouteHostPaused      = "host_paused_recent"        // 同主机名近 30 天因指纹、计量、对账被暂停
	RouteOverhead        = "overhead_increased"        // 附加提示词明显变大且不能自动认可
)

// 系统判断的结果（auto_route.outcome）。
const (
	OutcomeApproved = "approved"  // 系统上架
	OutcomeManual   = "manual"    // 转人工
	OutcomeNeedMore = "need_more" // 系统退回待补充（名称或简介）
	OutcomeRejected = "rejected"  // 系统驳回（模型身份灰区）
)

// AutoRoute 是系统对一张审核单的判断。
type AutoRoute struct {
	Approved  bool      `json:"approved"`
	Outcome   string    `json:"outcome,omitempty"`
	Reasons   []string  `json:"reasons"`
	NewSeller bool      `json:"new_seller,omitempty"`
	Audit     string    `json:"audit,omitempty"` // new_seller / sampled：进了免审抽查
	LowWatch  bool      `json:"low_price_watch,omitempty"`
	Rule      string    `json:"rule"`
	Version   int       `json:"version"`
	At        time.Time `json:"at"`
}

// 抽查原因（listing_audits.reason）。
const (
	AuditNewSeller int16 = 1
	AuditSampled   int16 = 2
)

func (s *Service) intSetting(ctx context.Context, key string, def int64) int64 {
	if s.d == nil || s.d.Settings == nil {
		return def
	}
	if v, err := s.d.Settings.Int64(ctx, key); err == nil {
		return v
	}
	return def
}

// addWorkdays 返回 t（北京时间）之后第 n 个工作日的同一时刻（只跳周末，与争议、待办同口径）。
func addWorkdays(t time.Time, n int) time.Time {
	d := t.In(clock.Shanghai)
	for n > 0 {
		d = d.AddDate(0, 0, 1)
		if wd := d.Weekday(); wd != time.Saturday && wd != time.Sunday {
			n--
		}
	}
	return d.UTC()
}

// facts 是判断用到的事实（routeAuto 与变更审核共用）。
type facts struct {
	PlatformSelf bool
	Official     bool
	Host         string
	NameMsg      string // 名称或简介检查不通过的原因
	Violations   int
	HostPaused   bool
	NewSeller    bool
	AgeHours     int64
	OverheadAuto bool // 附加量明显变大但可以由系统认可（卖家承担且稳定）
	OverheadIn   *int64
	OverheadBase *int64
	Bearer       int16
}

func (s *Service) loadFacts(ctx context.Context, tx db.Querier, lid int64, tags []string, now time.Time) (facts, error) {
	var f facts
	var sellerSince *time.Time
	var name string
	var summary *string
	var ovMin *int64
	if err := tx.QueryRow(ctx, `
		SELECT COALESCE(sp.is_self_operated, false) AND u.managed_by_platform,
		       GREATEST(u.kyc_verified_at, (SELECT max(s.signed_at) FROM agreement_signatures s JOIN agreements g ON g.id = s.agreement_id
		                                   WHERE s.user_id = u.id AND g.kind = $2)),
		       a.name, a.summary, a.base_host,
		       (SELECT count(*) FROM listings x WHERE x.seller_id = u.id AND x.delist_violation),
		       l.overhead_bearer, l.overhead_in_tokens, l.overhead_min_tokens, l.overhead_baseline_tokens
		  FROM listings l JOIN assets a ON a.id = l.asset_id JOIN users u ON u.id = l.seller_id
		  LEFT JOIN seller_profiles sp ON sp.user_id = u.id
		 WHERE l.id = $1`, lid, enum.AgreementSeller).Scan(&f.PlatformSelf, &sellerSince, &name, &summary, &f.Host, &f.Violations,
		&f.Bearer, &f.OverheadIn, &ovMin, &f.OverheadBase); err != nil {
		return f, err
	}
	if msg := asset.CheckName(name); msg != "" {
		f.NameMsg = msg
	} else if summary != nil {
		f.NameMsg = asset.CheckSummary(*summary)
	}
	f.Official = hasTag(tags, TagOfficial)
	newDays := s.intSetting(ctx, "listing_new_seller_days", 14)
	var age time.Duration
	if sellerSince != nil {
		age = now.Sub(*sellerSince)
	}
	f.AgeHours = int64(age.Hours())
	f.NewSeller = sellerSince == nil || age < time.Duration(newDays)*24*time.Hour
	if !f.Official {
		if err := tx.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM gateway_blocklist b JOIN listings l ON l.id = b.scope_id JOIN assets a ON a.id = l.asset_id
			         WHERE b.scope = $2 AND a.base_host = $1 AND b.created_at > $3
			           AND (b.reason LIKE 'fingerprint%' OR b.reason LIKE 'metering%' OR b.reason LIKE 'reconcile%'))`,
			f.Host, enum.BlockListing, now.Add(-30*24*time.Hour)).Scan(&f.HostPaused); err != nil {
			return f, err
		}
	}
	if hasTag(tags, TagOverheadIncreased) && f.Bearer == enum.OverheadSeller && f.OverheadIn != nil {
		lo := *f.OverheadIn
		if ovMin != nil {
			lo = *ovMin
		}
		f.OverheadAuto = !verification.OverheadUnstable(ctx, s.d.Settings, lo, *f.OverheadIn)
	}
	return f, nil
}

// judgeIn 是 decideRoute 的输入（纯函数，便于单测）。
type judgeIn struct {
	Verdict int16
	Gray    bool
	Reason  string // 验真结论原因（verification.ReasonIdentity / ReasonFirstListing …）
	Tags    []string
	Facts   facts
	First   verification.FirstListingAuto // 首个上架采集（Reason = ReasonFirstListing 时有意义）
}

// decideRoute 按 内置的例外清单判断：没有例外 → 系统上架，否则列出转人工的原因。
func decideRoute(in judgeIn) AutoRoute {
	r := AutoRoute{Reasons: []string{}}
	add := func(c string) {
		for _, x := range r.Reasons {
			if x == c {
				return
			}
		}
		r.Reasons = append(r.Reasons, c)
	}
	f := in.Facts
	switch {
	case in.Reason == verification.ReasonFirstListing && (in.Verdict == enum.VerdictGray || in.Gray):
		switch {
		case in.First.OK:
		case in.First.Pending && in.First.Version != "":
			add(RouteFirstListingFit)
		default:
			add(RouteFirstListing)
		}
	case in.Verdict == enum.VerdictGray || in.Gray:
		add(RouteIdentityGray)
	case in.Verdict != enum.VerdictPass:
		add(RouteVerdict)
	}
	for _, t := range in.Tags {
		switch t {
		case TagImpersonation:
			add(RouteImpersonation)
		case TagViolationHistory:
			add(RouteViolation)
		case TagBelowMarket:
			if !f.PlatformSelf {
				add(RouteBelowMarket)
			}
		case TagOverheadIncreased:
			if !f.OverheadAuto {
				add(RouteOverhead)
			}
		case TagLowPrice:
			r.LowWatch = true
		}
	}
	if f.PlatformSelf && hasTag(in.Tags, TagBelowMarket) {
		r.LowWatch = true
	}
	if f.Violations > 0 {
		add(RouteViolation)
	}
	if f.HostPaused {
		add(RouteHostPaused)
	}
	r.NewSeller = f.NewSeller && !f.PlatformSelf
	r.Approved = len(r.Reasons) == 0
	r.Outcome = OutcomeManual
	if r.Approved {
		r.Outcome = OutcomeApproved
	}
	return r
}

// routeAuto 在上架验真出结论（审核单已是「待审核」）后由系统处理：退回补充、驳回灰区、直接上架，或带原因转人工。
func (s *Service) routeAuto(ctx context.Context, tx pgx.Tx, reviewID int64, o verification.Outcome, tags []string, now time.Time) error {
	if s.d == nil {
		return nil
	}
	if o.SellerID == 0 {
		if err := tx.QueryRow(ctx, `SELECT seller_id FROM listings WHERE id = $1`, o.ListingID).Scan(&o.SellerID); err != nil {
			return err
		}
	}
	f, err := s.loadFacts(ctx, tx, o.ListingID, tags, now)
	if err != nil {
		return err
	}
	if f.NameMsg != "" {
		return s.systemNeedMore(ctx, tx, reviewID, o, f.NameMsg, now)
	}
	gray := o.Verdict == enum.VerdictGray || o.GrayFlag
	if gray && o.Reason == verification.ReasonIdentity && !f.PlatformSelf {
		return s.grayAutoReject(ctx, tx, reviewID, o, now)
	}
	in := judgeIn{Verdict: o.Verdict, Gray: gray, Reason: o.Reason, Tags: tags, Facts: f}
	if o.Reason == verification.ReasonFirstListing {
		var model string
		if err := tx.QueryRow(ctx, `SELECT model_code FROM listings WHERE id = $1`, o.ListingID).Scan(&model); err != nil {
			return err
		}
		if in.First, err = verification.CheckFirstListingAuto(ctx, tx, model, o.ListingID, f.Official); err != nil {
			return err
		}
	}
	r := decideRoute(in)
	r.Rule, r.Version, r.At = ruleListingAutoApprove.Name, ruleListingAutoApprove.Version, now
	basis := map[string]any{"verdict": enum.Verdict(o.Verdict), "gray_flag": o.GrayFlag, "reason": o.Reason, "risk_tags": tags,
		"seller_age_hours": f.AgeHours, "new_seller": r.NewSeller, "violations": f.Violations, "official": f.Official, "host": f.Host,
		"host_paused_30d": f.HostPaused, "platform_self_operated": f.PlatformSelf, "reasons": r.Reasons}
	if o.Reason == verification.ReasonFirstListing {
		basis["first_listing"] = map[string]any{"version": in.First.Version, "fit_status": in.First.FitStatus, "tokenizer": in.First.Tokenizer}
	}
	if r.Approved && !f.PlatformSelf {
		// 新卖家 100% 抽查是内置的（这是先上架后抽查的兜底，不能调低）；其余按 listing_audit_ratio_ppm 随机抽
		ratio, reason := s.intSetting(ctx, "listing_audit_ratio_ppm", 100_000), AuditSampled
		if r.NewSeller {
			ratio, reason = 1_000_000, AuditNewSeller
		}
		if ratio >= 1_000_000 || (ratio > 0 && rand.Int64N(1_000_000) < ratio) {
			r.Audit = auditReasonCodes[reason]
			basis["audit_reason"], basis["audit_ratio_ppm"] = r.Audit, ratio
		}
	}
	b, _ := json.Marshal(r)
	if _, err := tx.Exec(ctx, `UPDATE listing_reviews SET auto_route = $2 WHERE id = $1`, reviewID, b); err != nil {
		return err
	}
	if !r.Approved {
		return nil
	}
	if err := s.autoApprove(ctx, tx, reviewID, o, r, f, in.First, basis, now); err != nil {
		return err
	}
	if r.Audit == "" {
		return nil
	}
	reason, due := AuditSampled, addWorkdays(now, int(s.intSetting(ctx, "listing_audit_workdays", 3)))
	if r.Audit == auditReasonCodes[AuditNewSeller] {
		// 新卖家抽查期 = 上架后 listing_new_seller_days 天：与指纹抽检加密、结算暂挂同一个窗口
		return s.openNewSellerAudit(ctx, tx, reviewID, o.ListingID, o.SellerID, now)
	}
	_, err = tx.Exec(ctx, `INSERT INTO listing_audits (review_id, listing_id, seller_id, reason, created_at, due_at) VALUES ($1, $2, $3, $4, $5, $6)
		ON CONFLICT DO NOTHING`, reviewID, o.ListingID, o.SellerID, reason, now, due)
	return err
}

// openNewSellerAudit 给新卖家（非平台自营）的挂牌建事后抽查单：「先上架、100% 抽查、抽查期内不结算、指纹抽检加密到每 2 小时」
// 是按新卖家这个身份内置的，与这张单是系统免审放行还是人工审核通过无关（异常转人工的单更该抽查）；已有抽查单时不动。
func (s *Service) openNewSellerAudit(ctx context.Context, tx db.Querier, reviewID, listingID, sellerID int64, now time.Time) error {
	days := s.intSetting(ctx, "listing_new_seller_days", 14)
	if days < 1 {
		days = 1 // 抽查期至少 1 天：阈值被误设为 0 时不能变成「上架即出结论、款立刻可结」
	}
	_, err := tx.Exec(ctx, `INSERT INTO listing_audits (review_id, listing_id, seller_id, reason, created_at, due_at)
		VALUES ($1, $2, $3, $4, $5, $6) ON CONFLICT DO NOTHING`, reviewID, listingID, sellerID, AuditNewSeller, now,
		now.Add(time.Duration(days)*24*time.Hour))
	return err
}

// autoApprove 由系统完成「待审核 → 上架生效中」（auto_actions + 审计记规则与依据）；之后与人工通过同一条引擎同步路径。
func (s *Service) autoApprove(ctx context.Context, tx pgx.Tx, reviewID int64, o verification.Outcome, r AutoRoute, f facts, first verification.FirstListingAuto,
	basis map[string]any, now time.Time) error {
	if err := reviewdb.SetStatus(ctx, tx, reviewID, enum.ReviewApproved, 0, "免审自动放行", now); err != nil {
		return err
	}
	var watchUntil any
	if r.LowWatch {
		watchUntil = now.Add(time.Duration(s.intSetting(ctx, "low_price_watch_days", 14)) * 24 * time.Hour)
		basis["low_price_watch_until"] = watchUntil
	}
	var model string
	if err := tx.QueryRow(ctx, `UPDATE listings SET activation_requested_at = $2, auto_approved = true,
		low_price_watch_until = COALESCE($3::timestamptz, low_price_watch_until) WHERE id = $1 RETURNING model_code`, o.ListingID, now, watchUntil).Scan(&model); err != nil {
		return err
	}
	if o.Reason == verification.ReasonFirstListing && first.OK {
		// 首个上架采集（自动启用）：灰区报告由系统登记「放行」，候选基线设为模型当前基线
		note := "首个上架采集基线自动启用"
		if f.Official {
			note += "（官方直连）"
		} else {
			note += "（候选基线与公开分词器 " + first.Tokenizer + " 对得上）"
		}
		if err := verification.DecideGraySystem(ctx, tx, o.ReportID, enum.ApprovalApproved, note); err != nil {
			return err
		}
		v, err := verification.ActivateFirstListingBaseline(ctx, tx, model, o.ListingID)
		if err != nil {
			return err
		}
		basis["first_listing_activated"] = v
	}
	if f.OverheadAuto {
		if err := resetOverheadBaseline(ctx, tx, o.ListingID, f.OverheadBase, 0); err != nil {
			return err
		}
		basis["overhead_accepted"] = f.OverheadIn
	}
	if _, err := listingsync.Enqueue(ctx, tx, o.ListingID, outbox.KindDeploymentUpsert, "auto_approve"); err != nil {
		return err
	}
	_, err := automation.Done(ctx, tx, automation.Action{Rule: ruleListingAutoApprove, ObjectType: "listing_review",
		ObjectID: ids.Format(ids.ListingReview, reviewID), UserID: o.SellerID, AuditAction: "review.auto_approve",
		Before: map[string]any{"status": "pending"}, After: map[string]any{"status": "approved", "listing_id": ids.Format(ids.Listing, o.ListingID)},
		Basis: basis}, now)
	if err != nil || !f.OverheadAuto {
		return err
	}
	_, err = automation.Done(ctx, tx, automation.Action{Rule: verification.RuleOverheadAccept, ObjectType: "listing",
		ObjectID: ids.Format(ids.Listing, o.ListingID), UserID: o.SellerID, AuditAction: "listing.overhead_accept",
		Before: map[string]any{"overhead_baseline_tokens": f.OverheadBase}, After: map[string]any{"overhead_baseline_tokens": f.OverheadIn},
		Basis: map[string]any{"review_id": ids.Format(ids.ListingReview, reviewID), "overhead_bearer": "seller"}}, now)
	return err
}

// systemNeedMore：名称或简介不符合规则 → 系统把申请退回「待补充」（挂牌回到草稿），卖家改完重新提交（只有卖家能改名，不进员工队列）。
func (s *Service) systemNeedMore(ctx context.Context, tx pgx.Tx, reviewID int64, o verification.Outcome, msg string, now time.Time) error {
	l, err := asset.GetListing(ctx, tx, o.ListingID, true)
	if err != nil {
		return err
	}
	op := "名称或简介不符合规则：" + msg
	if err := asset.Transition(ctx, tx, l, asset.Move{To: enum.ListingDraft, ActorType: enum.ActorSystem, Note: op, Now: now, Action: "listing.request_info"}); err != nil {
		return err
	}
	if err := reviewdb.SetStatus(ctx, tx, reviewID, enum.ReviewNeedMore, 0, op, now); err != nil {
		return err
	}
	b, _ := json.Marshal(AutoRoute{Outcome: OutcomeNeedMore, Reasons: []string{}, Rule: ruleNameNeedMore.Name, Version: ruleNameNeedMore.Version, At: now})
	if _, err := tx.Exec(ctx, `UPDATE listing_reviews SET auto_route = $2 WHERE id = $1`, reviewID, b); err != nil {
		return err
	}
	if _, err := automation.Done(ctx, tx, automation.Action{Rule: ruleNameNeedMore, ObjectType: "listing_review", ObjectID: ids.Format(ids.ListingReview, reviewID),
		UserID: o.SellerID, AuditAction: "review.request_info", Before: map[string]any{"status": "pending"}, After: map[string]any{"status": "need_more", "opinion": op},
		Basis: map[string]any{"name_check": msg}}, now); err != nil {
		return err
	}
	return notifyDecision(ctx, tx, "review.request_info", &reviewdb.Review{ID: reviewID, Type: enum.ReviewNew}, l, op)
}

// grayOpinion 是模型身份灰区系统驳回的说明（卖家可见）。
const grayOpinion = "模型一致性存疑（已换题复测仍存疑）"

// grayAutoReject：第三方挂牌上架验真模型身份灰区 → 系统登记灰区「不予放行」并驳回（不利结论，卖家可申请人工复核，或修改后重新提交）。
func (s *Service) grayAutoReject(ctx context.Context, tx pgx.Tx, reviewID int64, o verification.Outcome, now time.Time) error {
	if err := verification.DecideGraySystem(ctx, tx, o.ReportID, enum.ApprovalRejected, grayOpinion); err != nil {
		return err
	}
	l, err := asset.GetListing(ctx, tx, o.ListingID, true)
	if err != nil {
		return err
	}
	if err := asset.CancelVerification(ctx, tx, l.ID, "rejected"); err != nil {
		return err
	}
	if err := asset.Transition(ctx, tx, l, asset.Move{To: enum.ListingRejected, ActorType: enum.ActorSystem, Note: grayOpinion, Now: now,
		Action: "listing.review_reject"}); err != nil {
		return err
	}
	if err := reviewdb.SetStatus(ctx, tx, reviewID, enum.ReviewRejected, 0, grayOpinion, now); err != nil {
		return err
	}
	return s.recordGrayReject(ctx, tx, reviewID, o, l, "上架", now)
}

// recordGrayReject 写系统驳回的 auto_route、自动动作与带人工复核入口的站内信（上架与变更共用）。
func (s *Service) recordGrayReject(ctx context.Context, tx pgx.Tx, reviewID int64, o verification.Outcome, l *asset.Listing, what string, now time.Time) error {
	b, _ := json.Marshal(AutoRoute{Outcome: OutcomeRejected, Reasons: []string{}, Rule: ruleGrayAutoReject.Name, Version: ruleGrayAutoReject.Version, At: now})
	if _, err := tx.Exec(ctx, `UPDATE listing_reviews SET auto_route = $2 WHERE id = $1`, reviewID, b); err != nil {
		return err
	}
	obj := ids.Format(ids.ListingReview, reviewID)
	if _, err := automation.Done(ctx, tx, automation.Action{Rule: ruleGrayAutoReject, ObjectType: "listing_review", ObjectID: obj, UserID: l.SellerID,
		AuditAction: "review.auto_reject", Before: map[string]any{"status": "pending"}, After: map[string]any{"status": "rejected", "opinion": grayOpinion},
		Basis: map[string]any{"report_id": ids.Format(ids.VerifyReport, o.ReportID), "reason": o.Reason, "listing_id": ids.Format(ids.Listing, l.ID)}}, now); err != nil {
		return err
	}
	var name string
	if err := tx.QueryRow(ctx, `SELECT name FROM assets WHERE id = $1`, l.AssetID).Scan(&name); err != nil {
		return err
	}
	body := "挂牌「" + name + " / " + l.ModelCode + "」的" + what + "验真" + grayOpinion + "，系统未予通过。"
	if what == "变更" {
		body += "原配置继续服务。"
	} else {
		body += "可以检查上游后修改并重新提交。"
	}
	m := automation.WithReviewEntry(notify.Message{UserID: l.SellerID, Kind: notify.KindReviewRejected, Title: what + "审核未通过：模型一致性存疑", Body: body},
		"listing_review", obj)
	_, err := notify.Send(ctx, tx, m)
	return err
}
