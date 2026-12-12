package review

import (
	"context"
	"encoding/json"
	"errors"
	"time"

	"github.com/jackc/pgx/v5"

	"speedtoken/server/internal/app"
	"speedtoken/server/internal/asset"
	"speedtoken/server/internal/automation"
	"speedtoken/server/internal/platform/audit"
	"speedtoken/server/internal/platform/db"
	"speedtoken/server/internal/platform/enum"
	"speedtoken/server/internal/platform/ids"
	"speedtoken/server/internal/platform/settings"
	"speedtoken/server/internal/pricing"
	"speedtoken/server/internal/review/reviewdb"
	"speedtoken/server/internal/verification"
)

// 验真出结论后的审核单推进（verification 的 AfterVerdict 挂钩，在 verification 的事务里执行）。
//   - 上架验真（trigger=listing）：verification 已把 listing 从 VERIFYING 改为 PENDING_REVIEW 或 REJECTED；这里把审核单
//     「待验真」推进为「待审核」或「驳回」，关联报告，必要时免审放行。
//   - 变更验真（trigger=change）：失败 → 驳回并放弃变更，旧版本继续服务；第三方挂牌模型身份灰区 → 系统驳回；
//     换主机名的按上架审核的例外清单判断，没有例外系统通过；其余系统通过，同一资产版本的审核单全部通过后原子切换（asset.ApplyPendingChange）。
//   - 其他（待审核期间运营「重新验真」等）：把审核单关联到最新报告。

// Service 持有审核用到的依赖（免审放行要读系统设置）。
type Service struct{ d *app.Deps }

func (s *Service) now() time.Time {
	if s.d != nil && s.d.Clock != nil {
		return s.d.Clock.Now().UTC()
	}
	return time.Now().UTC()
}

// AfterVerdict 是注册给 verification 的挂钩实现。
func (s *Service) AfterVerdict(ctx context.Context, tx pgx.Tx, o verification.Outcome) error {
	now := s.now()
	if o.PrevStatus != o.ListingStatus {
		// verification 直接改了 listings.status（它不 import asset），这里补状态时间
		if _, err := tx.Exec(ctx, `UPDATE listings SET status_changed_at = $2 WHERE id = $1`, o.ListingID, now); err != nil {
			return err
		}
	}
	switch o.Trigger {
	case enum.TriggerListing:
		return s.afterListingVerdict(ctx, tx, o, now)
	case enum.TriggerChange:
		return s.afterChangeVerdict(ctx, tx, o, now)
	}
	if o.ListingStatus == enum.ListingPendingReview {
		if rv, err := reviewdb.Active(ctx, tx, o.ListingID, true); err == nil && rv.Status == enum.ReviewPending {
			_, err := tx.Exec(ctx, `UPDATE listing_reviews SET verification_report_id = $2, updated_at = $3 WHERE id = $1`, rv.ID, o.ReportID, now)
			return err
		}
	}
	return nil
}

func (s *Service) afterListingVerdict(ctx context.Context, tx pgx.Tx, o verification.Outcome, now time.Time) error {
	rv, err := reviewdb.Active(ctx, tx, o.ListingID, true)
	if errors.Is(err, reviewdb.ErrNotFound) {
		return nil
	}
	if err != nil {
		return err
	}
	if _, err := tx.Exec(ctx, `UPDATE listing_reviews SET verification_report_id = $2, updated_at = $3 WHERE id = $1`, rv.ID, o.ReportID, now); err != nil {
		return err
	}
	switch o.ListingStatus {
	case enum.ListingRejected:
		// 任一必过项失败：系统驳回，不可强制通过
		op := "验真未通过"
		if t := verification.ReasonText(o.Reason); t != "" {
			op += "：" + t
		}
		if err := reviewdb.SetStatus(ctx, tx, rv.ID, enum.ReviewRejected, 0, op, now); err != nil {
			return err
		}
		return audit.Write(ctx, tx, audit.Entry{ActorType: enum.ActorSystem, Action: "review.verify_rejected", ObjectType: "listing_review",
			ObjectID: ids.Format(ids.ListingReview, rv.ID), After: map[string]any{"report_id": ids.Format(ids.VerifyReport, o.ReportID), "reason": o.Reason}})
	case enum.ListingPendingReview:
		tags, err := RiskTags(ctx, tx, s.d.Settings, o.ListingID, o.Verdict == enum.VerdictGray || o.GrayFlag)
		if err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `UPDATE listing_reviews SET status = $2, risk_tags = $3, updated_at = $4 WHERE id = $1`, rv.ID, enum.ReviewPending, tags, now); err != nil {
			return err
		}
		return s.routeAuto(ctx, tx, rv.ID, o, tags, now)
	}
	return nil
}

func (s *Service) afterChangeVerdict(ctx context.Context, tx pgx.Tx, o verification.Outcome, now time.Time) error {
	if o.AssetVersionID == nil {
		return nil
	}
	rv, err := reviewdb.Active(ctx, tx, o.ListingID, true)
	if errors.Is(err, reviewdb.ErrNotFound) {
		return nil
	}
	if err != nil {
		return err
	}
	if rv.AssetVersionID == nil || *rv.AssetVersionID != *o.AssetVersionID {
		return nil
	}
	if _, err := tx.Exec(ctx, `UPDATE listing_reviews SET verification_report_id = $2, updated_at = $3 WHERE id = $1`, rv.ID, o.ReportID, now); err != nil {
		return err
	}
	vid := *o.AssetVersionID
	if o.Verdict == enum.VerdictFail {
		op := "变更验真未通过，已保留原配置"
		if t := verification.ReasonText(o.Reason); t != "" {
			op += "：" + t
		}
		return rejectChange(ctx, tx, vid, 0, op, now)
	}
	pc, err := asset.PendingByVersion(ctx, tx, vid)
	if errors.Is(err, asset.ErrNotFound) {
		return reviewdb.SetStatus(ctx, tx, rv.ID, enum.ReviewWithdrawn, 0, "变更已不存在", now)
	}
	if err != nil {
		return err
	}
	gray := o.Verdict == enum.VerdictGray || o.GrayFlag
	if pc.Full || gray {
		// 主机名变了（视为换了上游），或改上游模型名出现灰区：
		//   第三方挂牌模型身份灰区 → 系统驳回变更（旧配置继续服务，卖家可申请人工复核）；
		//   换主机名验真通过 → 按上架审核同一张例外清单判断，没有例外由系统通过并切换；其余转人工。
		tags, err := RiskTags(ctx, tx, s.d.Settings, o.ListingID, gray)
		if err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `UPDATE listing_reviews SET status = $2, risk_tags = $3, updated_at = $4 WHERE id = $1`, rv.ID, enum.ReviewPending, tags, now); err != nil {
			return err
		}
		f, err := s.loadFacts(ctx, tx, o.ListingID, tags, now)
		if err != nil {
			return err
		}
		if gray && o.Reason == verification.ReasonIdentity && !f.PlatformSelf {
			l, err := asset.GetListing(ctx, tx, o.ListingID, false)
			if err != nil {
				return err
			}
			if err := rejectChange(ctx, tx, vid, 0, grayOpinion+"，已保留原配置", now); err != nil {
				return err
			}
			return s.recordGrayReject(ctx, tx, rv.ID, o, l, "变更", now)
		}
		f.NewSeller = false // 变更不进新卖家抽查（挂牌已在售）
		f.OverheadAuto = false
		r := decideRoute(judgeIn{Verdict: o.Verdict, Gray: gray, Reason: o.Reason, Tags: tags, Facts: f})
		r.Rule, r.Version, r.At = ruleChangeAutoApprove.Name, ruleChangeAutoApprove.Version, now
		b, _ := json.Marshal(r)
		if _, err := tx.Exec(ctx, `UPDATE listing_reviews SET auto_route = $2 WHERE id = $1`, rv.ID, b); err != nil {
			return err
		}
		if !r.Approved {
			return nil
		}
		if err := reviewdb.SetStatus(ctx, tx, rv.ID, enum.ReviewApproved, 0, "变更验真通过（系统审核）", now); err != nil {
			return err
		}
		if _, err := automation.Done(ctx, tx, automation.Action{Rule: ruleChangeAutoApprove, ObjectType: "listing_review", ObjectID: ids.Format(ids.ListingReview, rv.ID),
			UserID: o.SellerID, AuditAction: "review.auto_approve", Before: map[string]any{"status": "pending"},
			After: map[string]any{"status": "approved", "listing_id": ids.Format(ids.Listing, o.ListingID)},
			Basis: map[string]any{"report_id": ids.Format(ids.VerifyReport, o.ReportID), "risk_tags": tags, "host": f.Host, "official": f.Official,
				"host_paused_30d": f.HostPaused, "violations": f.Violations, "platform_self_operated": f.PlatformSelf}}, now); err != nil {
			return err
		}
		return maybeApplyChange(ctx, tx, vid, now)
	}
	if err := reviewdb.SetStatus(ctx, tx, rv.ID, enum.ReviewApproved, 0, "快速验真通过", now); err != nil {
		return err
	}
	return maybeApplyChange(ctx, tx, vid, now)
}

// maybeApplyChange：同一资产版本的审核单全部通过时切换。
func maybeApplyChange(ctx context.Context, tx db.Querier, vid int64, now time.Time) error {
	var open int
	if err := tx.QueryRow(ctx, `SELECT count(*) FROM listing_reviews WHERE asset_version_id = $1 AND status IN ($2, $3)`,
		vid, enum.ReviewAwaitVerify, enum.ReviewPending).Scan(&open); err != nil {
		return err
	}
	if open > 0 {
		return nil
	}
	return asset.ApplyPendingChange(ctx, tx, vid, now)
}

// rejectChange：变更的任一审核单驳回（验真失败或运营驳回）→ 同版本的其他审核单一并驳回，放弃变更，旧配置继续服务。
func rejectChange(ctx context.Context, tx db.Querier, vid, reviewer int64, opinion string, now time.Time) error {
	rows, err := tx.Query(ctx, `SELECT id, listing_id FROM listing_reviews WHERE asset_version_id = $1 AND status IN ($2, $3) FOR UPDATE`,
		vid, enum.ReviewAwaitVerify, enum.ReviewPending)
	if err != nil {
		return err
	}
	type x struct{ id, lid int64 }
	var list []x
	for rows.Next() {
		var v x
		if err := rows.Scan(&v.id, &v.lid); err != nil {
			rows.Close()
			return err
		}
		list = append(list, v)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return err
	}
	for _, v := range list {
		if err := reviewdb.SetStatus(ctx, tx, v.id, enum.ReviewRejected, reviewer, opinion, now); err != nil {
			return err
		}
		if err := asset.CancelVerification(ctx, tx, v.lid, "change_rejected"); err != nil {
			return err
		}
	}
	return asset.DiscardPendingChange(ctx, tx, vid, opinion)
}

// autoApprovable 与 autoApprove 见 auto_approve.go。

// 风险标签（「风险标签」列）。
const (
	TagGray             = "gray"                    // 模型一致性存疑（模型身份灰区）
	TagLowPrice         = "low_price"               // 低于限价下限
	TagBelowMarket      = "below_market_half"       // 低于同模型最低价 suspicious_discount（50%）
	TagFirstListing     = "first_listing"           // 卖家首次上架
	TagIndividual       = "individual_seller"       // 个人卖家
	TagResubmitted      = "resubmitted"             // 补充后重提
	TagSameHost         = "same_host_multi_account" // 同一接口域名出现在多个账号名下
	TagImpersonation    = "official_impersonation"  // 中转地址仿冒官方域名
	TagViolationHistory = "violation_history"       // 与违规下架的资产同一主机名或同一 Key 指纹
	TagOfficial         = "official_no_fingerprint" // 官方直连，免指纹检测
	// TagOverheadIncreased：上架验真实测的附加提示词比原基线明显变大（下架、驳回后重提）。
	// 不适用免审；运营人工通过即认可新值（基线 = 生效值），与运营解除 overhead 暂停同口径
	TagOverheadIncreased = "overhead_increased"
	// TagBaselineCollect：该模型还没有验真基线，本挂牌的上架验真采集了候选基线（首个上架采集）；人工通过后启用为模型基线
	TagBaselineCollect = "baseline_collect"
)

// RiskTags 计算挂牌的风险标签（4.3 人工审核点 1–5 的系统比对部分）。
func RiskTags(ctx context.Context, q db.Querier, st *settings.Store, listingID int64, gray bool) ([]string, error) {
	tags := []string{}
	if gray {
		tags = append(tags, TagGray)
	}
	var seller, assetID int64
	var code, host, fp string
	var source int16
	var priceID *int64
	var kycType int16
	var ovIn, ovBase *int64
	if err := q.QueryRow(ctx, `SELECT l.seller_id, l.asset_id, l.model_code, a.base_host, a.api_key_fingerprint, a.source_tag, l.current_price_id, u.kyc_type,
		l.overhead_in_tokens, l.overhead_baseline_tokens
		FROM listings l JOIN assets a ON a.id = l.asset_id JOIN users u ON u.id = l.seller_id WHERE l.id = $1`, listingID).
		Scan(&seller, &assetID, &code, &host, &fp, &source, &priceID, &kycType, &ovIn, &ovBase); err != nil {
		return nil, err
	}
	if has, err := verification.ModelHasBaseline(ctx, q, code); err != nil {
		return nil, err
	} else if !has {
		tags = append(tags, TagBaselineCollect)
	}
	if priceID != nil {
		v, err := pricing.GetVersion(ctx, q, *priceID)
		if err != nil {
			return nil, err
		}
		m, err := pricing.LoadModel(ctx, q, code)
		if err != nil {
			return nil, err
		}
		b := m.Bounds()
		if v.Prices.In < b.FloorIn || v.Prices.Out < b.FloorOut {
			tags = append(tags, TagLowPrice)
		}
		w := pricing.CompositeWeights(ctx, st)
		mm, err := pricing.MarketMinPrice(ctx, q, st, time.Now().UTC(), code, seller)
		if err != nil {
			return nil, err
		}
		if mm != nil {
			disc := int64(500_000)
			if st != nil {
				if x, err := st.Int64(ctx, "suspicious_discount_ppm"); err == nil {
					disc = x
				}
			}
			mine := int64(w.Composite(v.Prices.In, v.Prices.Out))
			market := int64(w.Composite(mm.In, mm.Out))
			if mine*1_000_000 < market*disc {
				tags = append(tags, TagBelowMarket)
			}
		}
	}
	var prevApproved, resub, sameHost, violation bool
	if err := q.QueryRow(ctx, `SELECT
		EXISTS (SELECT 1 FROM listing_reviews rv JOIN listings l ON l.id = rv.listing_id WHERE l.seller_id = $1 AND rv.status = $2 AND rv.type = $3),
		EXISTS (SELECT 1 FROM listing_reviews rv WHERE rv.listing_id = $4 AND rv.status = $5),
		EXISTS (SELECT 1 FROM assets a WHERE a.base_host = $6 AND a.seller_id <> $1 AND a.deleted_at IS NULL),
		EXISTS (SELECT 1 FROM listings l JOIN assets a ON a.id = l.asset_id WHERE l.delist_violation AND (a.base_host = $6 OR a.api_key_fingerprint = $7))`,
		seller, enum.ReviewApproved, enum.ReviewNew, listingID, enum.ReviewNeedMore, host, fp).Scan(&prevApproved, &resub, &sameHost, &violation); err != nil {
		return nil, err
	}
	if !prevApproved {
		tags = append(tags, TagFirstListing)
	}
	if kycType == enum.KYCIndividual {
		tags = append(tags, TagIndividual)
	}
	if resub {
		tags = append(tags, TagResubmitted)
	}
	if sameHost {
		tags = append(tags, TagSameHost)
	}
	if violation {
		tags = append(tags, TagViolationHistory)
	}
	if source == enum.SourceOfficial {
		tags = append(tags, TagOfficial)
	} else {
		imp, err := impersonates(ctx, q, host)
		if err != nil {
			return nil, err
		}
		if imp {
			tags = append(tags, TagImpersonation)
		}
	}
	if ovIn != nil && verification.OverheadIncreased(ctx, st, ovBase, *ovIn) {
		tags = append(tags, TagOverheadIncreased)
	}
	return tags, nil
}

// impersonates 判断中转主机名是否像在仿冒官方域名：主机名里含有官方端点表某个主机的品牌标签（如 api.openai.com 的 openai），
// 但本身不在表里（表内主机已判为官方直连）。启发式，只作为审核提示。
func impersonates(ctx context.Context, q db.Querier, host string) (bool, error) {
	rows, err := q.Query(ctx, `SELECT DISTINCT host FROM official_endpoints WHERE status = $1`, enum.EndpointEnabled)
	if err != nil {
		return false, err
	}
	defer rows.Close()
	for rows.Next() {
		var h string
		if err := rows.Scan(&h); err != nil {
			return false, err
		}
		if brand := brandLabel(h); brand != "" && len(brand) >= 4 && containsLabel(host, brand) {
			return true, nil
		}
	}
	return false, rows.Err()
}
