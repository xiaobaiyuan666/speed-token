package verification

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	"speedtoken/server/internal/automation"
	"speedtoken/server/internal/platform/clock"
	"speedtoken/server/internal/platform/db"
	"speedtoken/server/internal/platform/enum"
	"speedtoken/server/internal/platform/ids"
	"speedtoken/server/internal/platform/settings"
)

// 系统暂停后的自动重测。
//
// 连不上（unavailable）、地址异常（address）、7 天无成功请求（idle）、低成功率（low_success）被系统暂停的挂牌，
// 按 auto_retest_backoff（从暂停起 30 分钟、2 小时、6 小时、24 小时，之后每天一次）由系统自动排一次全量验真，
// 与卖家点「重新验真」同一个范围、同一套恢复条件（不降门槛；方案原写「探活后快速验真」，暂停中的挂牌引擎已屏蔽、探活打不到，
// 而卖家重测是全量，按「恢复条件和人工点重测完全一样」取全量）。通过即按 ResumeAfterVerification 恢复，发站内信、记审计。
//
//	报告 trigger = 抽检、发起方 = 系统、note = AutoRetestNote：计入 probe_daily_budget（purpose 抽检），不占卖家每天 3 次额度；
//	当天预算用完停止自动重测，写 budget_stop_day，卖家页「我的卖出」写明，第二天继续。
//	upstream_auth（401/402，Key 失效或欠费）不自动重测：卖家换 Key 生效后由 asset 调 StartAutoRetest 自动发起重验。
//	同一挂牌 7 天内被自动重测恢复 3 次，第 4 次起不再自动重测（反复出现，转卖家自己重测，第 2 节第 4 条）。
//	一直不恢复的满 pause_max_days（30 天）由 asset.pause_timeout 下架；任何原因的暂停在第 23、28 天各提醒一次卖家。
//
// 内置规则，没有开关。指纹、附加量的需复核暂停也自动重测（恢复条件更严、例外转人工，见 review_pause.go）。
var (
	ruleAutoRetest = automation.Define(automation.Rule{Name: "listing.auto_retest_resume", Version: 1, Desc: "挂牌因连接失败、地址异常、长期无调用或成功率低被系统暂停后，按重测节奏自动重测，通过即恢复。",
		Label: "系统暂停的挂牌自动重测通过后恢复上架"})
)

// AutoRetestNote 是系统自动重测报告的 note，decideEffect 据此允许系统发起的重测恢复挂牌。
const AutoRetestNote = "系统自动重测"

// legacyAutoRetestNote 是之前写入的 note（带内部编号），已有报告仍按它识别。
const legacyAutoRetestNote = "系统自动重测（Z02）"

// AutoRetestReasons 是自动重测的暂停原因（含指纹、附加量；计量、对账仍只由人工复核）。
var AutoRetestReasons = []string{enum.PauseUnavailable, enum.PauseAddress, enum.PauseIdle, enum.PauseLowSuccess, enum.PauseFingerprint, enum.PauseOverhead}

// pauseRemindDays 是暂停满多少天提醒卖家（满 pause_max_days 自动下架）。
var pauseRemindDays = []int{23, 28}

// DefaultBackoff 是 auto_retest_backoff 缺省值。
var DefaultBackoff = []time.Duration{30 * time.Minute, 2 * time.Hour, 6 * time.Hour, 24 * time.Hour}

// ParseBackoff 解析 "30m,2h,6h,24h"；任何一项不合法或不递增时返回缺省值。
func ParseBackoff(s string) []time.Duration {
	var out []time.Duration
	for _, x := range strings.Split(s, ",") {
		d, err := time.ParseDuration(strings.TrimSpace(x))
		if err != nil || d <= 0 || (len(out) > 0 && d <= out[len(out)-1]) {
			return DefaultBackoff
		}
		out = append(out, d)
	}
	if len(out) == 0 {
		return DefaultBackoff
	}
	return out
}

// RetestDue 是第 n 次（从 0 起）自动重测的时间：前几次按退避表，之后在最后一档基础上每天一次。
func RetestDue(pausedAt time.Time, n int, backoff []time.Duration) time.Time {
	if n < len(backoff) {
		return pausedAt.Add(backoff[n])
	}
	last := backoff[len(backoff)-1]
	return pausedAt.Add(last + time.Duration(n-len(backoff)+1)*24*time.Hour)
}

func (s *Service) backoff(ctx context.Context) []time.Duration {
	if s.Settings != nil {
		var v string
		if err := s.Settings.Get(ctx, "auto_retest_backoff", &v); err == nil {
			return ParseBackoff(v)
		}
	}
	return DefaultBackoff
}

// AutoRetestStatus 是卖家页「我的卖出」展示的自动重测进度。
type AutoRetestStatus struct {
	Enabled      bool       `json:"enabled"`
	Attempts     int        `json:"attempts"`
	NextAt       *time.Time `json:"next_at"`
	LastAt       *time.Time `json:"last_at"`
	BudgetStop   bool       `json:"budget_stopped_today"` // 今天探针预算用完，停止自动重测（明天继续）
	Repeated     bool       `json:"repeated"`             // 7 天内已自动恢复 3 次，不再自动重测，请自己重测
	DelistAt     *time.Time `json:"delist_at"`            // 一直不恢复时自动下架的时间
	NeedsNewKey  bool       `json:"needs_new_key"`        // upstream_auth：换 Key 生效后自动重验
	ReviewNeeded bool       `json:"review_needed"`        // 计量、对账，及转人工的指纹、附加量：要运营复核
	HumanReason  *string    `json:"human_reason"`         // 指纹、附加量暂停转人工复核的原因
	NoteAt       *time.Time `json:"note_at"`              // 卖家这一轮暂停已提交补充说明的时间；没提交为 null
}

// RunAutoRetest 是任务 verification.auto_retest 的一轮：同步跟踪表、排到期的自动重测、发下架前提醒。返回排的报告数。
func (s *Service) RunAutoRetest(ctx context.Context) (int, error) {
	s.init()
	now := s.now()
	// 1. 跟踪表与当前暂停对齐：新暂停（或换了一轮暂停）建行 / 重置，恢复、下架的删掉
	if _, err := s.DB.Exec(ctx, `DELETE FROM listing_auto_retests t USING listings l WHERE l.id = t.listing_id
		AND (l.status <> $1 OR l.paused_at IS NULL OR l.paused_at <> t.paused_at)`, enum.ListingPaused); err != nil {
		return 0, err
	}
	bo := s.backoff(ctx)
	if _, err := s.DB.Exec(ctx, `INSERT INTO listing_auto_retests (listing_id, paused_at, pause_reason, next_at, updated_at)
		SELECT l.id, l.paused_at, l.pause_reason,
		       CASE WHEN l.pause_reason = ANY($2) AND l.paused_by = $3 THEN l.paused_at + $4::interval END, $5
		  FROM listings l WHERE l.status = $1 AND l.paused_at IS NOT NULL
		ON CONFLICT (listing_id) DO NOTHING`, enum.ListingPaused, AutoRetestReasons, enum.PausedBySystem,
		fmt.Sprintf("%d seconds", int(bo[0].Seconds())), now); err != nil {
		return 0, err
	}
	if err := s.remindPaused(ctx, now); err != nil {
		return 0, err
	}
	p := s.params(ctx)
	if err := s.markReviewPauseExceptions(ctx, p, now); err != nil {
		return 0, err
	}
	if err := s.releaseStaleOverheadHuman(ctx, p, now); err != nil {
		return 0, err
	}
	rows, err := s.DB.Query(ctx, `SELECT listing_id FROM listing_auto_retests WHERE next_at IS NOT NULL AND next_at <= $1 ORDER BY next_at LIMIT 200`, now)
	if err != nil {
		return 0, err
	}
	list, err := pgx.CollectRows(rows, pgx.RowTo[int64])
	if err != nil {
		return 0, err
	}
	n := 0
	for _, lid := range list {
		ok, err := s.autoRetestOne(ctx, lid, p, bo, now)
		if err != nil {
			s.Log.Warn("verification.auto_retest", "listing", ids.Format(ids.Listing, lid), "err", err)
			continue
		}
		if ok {
			n++
		}
	}
	return n, nil
}

func (s *Service) autoRetestOne(ctx context.Context, lid int64, p params, bo []time.Duration, now time.Time) (bool, error) {
	started := false
	err := db.InTx(ctx, s.DB, func(tx pgx.Tx) error {
		started = false
		var attempts int
		var pausedAt time.Time
		var reason string
		var seller int64
		var mayList bool
		if err := tx.QueryRow(ctx, `SELECT t.attempts, t.paused_at, t.pause_reason, l.seller_id,
				EXISTS (SELECT 1 FROM users u JOIN seller_profiles sp ON sp.user_id = u.id WHERE u.id = l.seller_id AND u.status = $2 AND u.can_sell AND sp.status = $3)
			FROM listing_auto_retests t JOIN listings l ON l.id = t.listing_id WHERE t.listing_id = $1 FOR UPDATE OF t`,
			lid, enum.UserActive, enum.SellerApproved).Scan(&attempts, &pausedAt, &reason, &seller, &mayList); err != nil {
			if db.IsNoRows(err) {
				return nil
			}
			return err
		}
		next := RetestDue(pausedAt, attempts+1, bo)
		if !mayList { // 卖家冻结、禁用期间即使通过也不会恢复，不花探针费用
			_, err := tx.Exec(ctx, `UPDATE listing_auto_retests SET next_at = $2, updated_at = $3 WHERE listing_id = $1`, lid, next, now)
			return err
		}
		info, err := automation.Repeated(ctx, tx, s.Settings, ruleAutoRetest, "listing:"+ids.Format(ids.Listing, lid), now)
		if err != nil {
			return err
		}
		if info.Over() {
			if err := automation.Escalate(ctx, tx, automation.Action{Rule: ruleAutoRetest, ObjectType: "listing", ObjectID: ids.Format(ids.Listing, lid),
				RepeatKey: "listing:" + ids.Format(ids.Listing, lid), UserID: seller, Basis: map[string]any{"pause_reason": reason}}, info, now); err != nil {
				return err
			}
			_, err := tx.Exec(ctx, `UPDATE listing_auto_retests SET next_at = NULL, updated_at = $2 WHERE listing_id = $1`, lid, now)
			if err != nil {
				return err
			}
			return currentHooks().Notify(ctx, tx, Notice{UserID: seller, Event: "listing_paused", Title: "挂牌反复暂停，已停止自动重测",
				Body: fmt.Sprintf("挂牌 %s 7 天内已被系统自动恢复 %d 次又再次暂停，系统不再自动重测。请检查上游稳定性后自己申请重新验真。",
					ids.Format(ids.Listing, lid), info.Count)})
		}
		spent, err := routineSpendToday(ctx, tx, lid, now)
		if err != nil {
			return err
		}
		if int64(spent) >= p.ProbeDailyBudget {
			// 当天预算用完：停止自动重测，北京时间次日 0 点后再试
			tomorrow := beijingDayStart(now).Add(24 * time.Hour)
			_, err := tx.Exec(ctx, `UPDATE listing_auto_retests SET budget_stop_day = (($2::timestamptz) AT TIME ZONE 'Asia/Shanghai')::date,
				next_at = GREATEST(next_at, $3), updated_at = $2 WHERE listing_id = $1`, lid, now, tomorrow)
			return err
		}
		rid, err := Start(ctx, tx, StartInput{ListingID: lid, Trigger: enum.TriggerSample, Scope: ScopeFull, Note: AutoRetestNote, ReplaceQueuedSampling: true})
		if errors.Is(err, ErrActive) { // 已有进行中的验真（卖家自己点了重测等）：顺延到下一档
			_, err := tx.Exec(ctx, `UPDATE listing_auto_retests SET next_at = $2, updated_at = $3 WHERE listing_id = $1`, lid, next, now)
			return err
		}
		if err != nil {
			return err
		}
		started = true
		_, err = tx.Exec(ctx, `UPDATE listing_auto_retests SET attempts = attempts + 1, next_at = $2, last_report_id = $3, last_at = $4,
			budget_stop_day = NULL, updated_at = $4 WHERE listing_id = $1`, lid, next, rid, now)
		return err
	})
	return started, err
}

// remindPaused 给暂停满第 23、28 天的挂牌（任何原因）发一次下架前提醒。
func (s *Service) remindPaused(ctx context.Context, now time.Time) error {
	maxDays := int64(30)
	if s.Settings != nil {
		if v, err := s.Settings.Int64(ctx, "pause_max_days"); err == nil && v > 0 {
			maxDays = v
		}
	}
	for _, d := range pauseRemindDays {
		if int64(d) >= maxDays {
			continue
		}
		rows, err := s.DB.Query(ctx, `SELECT t.listing_id, l.seller_id, t.paused_at FROM listing_auto_retests t JOIN listings l ON l.id = t.listing_id
			WHERE t.paused_at <= $1 AND NOT ($2 = ANY(t.reminded_days)) LIMIT 500`, now.Add(-time.Duration(d)*24*time.Hour), d)
		if err != nil {
			return err
		}
		type x struct {
			lid, seller int64
			at          time.Time
		}
		var list []x
		for rows.Next() {
			var v x
			if err := rows.Scan(&v.lid, &v.seller, &v.at); err != nil {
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
			err := db.InTx(ctx, s.DB, func(tx pgx.Tx) error {
				tag, err := tx.Exec(ctx, `UPDATE listing_auto_retests SET reminded_days = array_append(reminded_days, $2) WHERE listing_id = $1 AND NOT ($2 = ANY(reminded_days))`, v.lid, d)
				if err != nil || tag.RowsAffected() == 0 {
					return err
				}
				delist := v.at.Add(time.Duration(maxDays) * 24 * time.Hour)
				return currentHooks().Notify(ctx, tx, Notice{UserID: v.seller, Event: "listing_paused", Title: fmt.Sprintf("挂牌已暂停 %d 天，即将自动下架", d),
					Body: fmt.Sprintf("挂牌 %s 已暂停 %d 天，满 %d 天（约 %s）仍未恢复会自动下架。请尽快处理暂停原因并申请重新验真。",
						ids.Format(ids.Listing, v.lid), d, maxDays, delist.In(clock.Shanghai).Format("2006-01-02 15:04"))})
			})
			if err != nil {
				return err
			}
		}
	}
	return nil
}

// StartAutoRetest 由 asset 在卖家换 Key 生效后调用（upstream_auth 暂停不自动重测，换了 Key 才重验）：
// 对该资产下因 upstream_auth 被系统暂停的挂牌各排一次系统重测（同全量范围，通过即恢复）。q 传调用方事务；已有进行中的验真跳过。
func StartAutoRetest(ctx context.Context, q db.Querier, assetID int64) (int, error) {
	rows, err := q.Query(ctx, `SELECT id FROM listings WHERE asset_id = $1 AND status = $2 AND pause_reason = $3 AND paused_by = $4`,
		assetID, enum.ListingPaused, enum.PauseUpstreamAuth, enum.PausedBySystem)
	if err != nil {
		return 0, err
	}
	list, err := pgx.CollectRows(rows, pgx.RowTo[int64])
	if err != nil {
		return 0, err
	}
	n := 0
	for _, lid := range list {
		_, err := Start(ctx, q, StartInput{ListingID: lid, Trigger: enum.TriggerSample, Scope: ScopeFull, Note: AutoRetestNote, ReplaceQueuedSampling: true})
		if errors.Is(err, ErrActive) {
			continue
		}
		if err != nil {
			return n, err
		}
		n++
	}
	return n, nil
}

// AutoRetestOf 返回一个挂牌的自动重测进度（卖家「我的卖出」）；没有在暂停的返回 nil。
func AutoRetestOf(ctx context.Context, q db.Querier, st *settings.Store, listingID int64, now time.Time) (*AutoRetestStatus, error) {
	var reason string
	var pausedAt time.Time
	var attempts int
	var next, last *time.Time
	var stopDay *time.Time
	var human *string
	var noteAt *time.Time
	err := q.QueryRow(ctx, `SELECT t.pause_reason, t.paused_at, t.attempts, t.next_at, t.last_at, t.budget_stop_day::timestamp, t.human_reason, n.created_at
		FROM listing_auto_retests t JOIN listings l ON l.id = t.listing_id
		LEFT JOIN listing_pause_notes n ON n.listing_id = t.listing_id AND n.paused_at = t.paused_at
		WHERE t.listing_id = $1 AND l.status = $2`, listingID, enum.ListingPaused).
		Scan(&reason, &pausedAt, &attempts, &next, &last, &stopDay, &human, &noteAt)
	if db.IsNoRows(err) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	maxDays := int64(30)
	if st != nil {
		if v, err := st.Int64(ctx, "pause_max_days"); err == nil && v > 0 {
			maxDays = v
		}
	}
	delist := pausedAt.Add(time.Duration(maxDays) * 24 * time.Hour)
	out := &AutoRetestStatus{Enabled: true, Attempts: attempts, NextAt: next, LastAt: last, DelistAt: &delist, HumanReason: human, NoteAt: noteAt}
	isAuto := false
	for _, r := range AutoRetestReasons {
		if r == reason {
			isAuto = true
		}
	}
	switch {
	case reason == enum.PauseUpstreamAuth:
		out.NeedsNewKey = true
	case reason == enum.PauseMetering || reason == enum.PauseReconcile || human != nil:
		out.ReviewNeeded = true
	case isAuto && next == nil:
		out.Repeated = true
	}
	if stopDay != nil {
		today := beijingDayStart(now).In(clock.Shanghai)
		out.BudgetStop = stopDay.Format(time.DateOnly) == today.Format(time.DateOnly)
	}
	return out, nil
}

func isAutoRetest(rep *reportRow) bool {
	return rep.RequestedByType == enum.ActorSystem && rep.Note != nil && (*rep.Note == AutoRetestNote || *rep.Note == legacyAutoRetestNote)
}

// recordAutoResume 记一条「自动重测恢复」的系统自动动作（auto_actions + 审计，反复出现计数用）。
func (s *Service) recordAutoResume(ctx context.Context, tx pgx.Tx, rep *reportRow, sellerID int64, pauseReason string) error {
	lst := ids.Format(ids.Listing, rep.ListingID)
	var attempts int
	var pausedAt *time.Time
	_ = tx.QueryRow(ctx, `SELECT attempts, paused_at FROM listing_auto_retests WHERE listing_id = $1`, rep.ListingID).Scan(&attempts, &pausedAt)
	basis := map[string]any{"report_id": ids.Format(ids.VerifyReport, rep.ID), "pause_reason": pauseReason, "attempts": attempts, "scope": rep.Scope.Code()}
	if pausedAt != nil {
		basis["paused_minutes"] = int64(s.now().Sub(*pausedAt).Minutes())
	}
	_, err := automation.Done(ctx, tx, automation.Action{Rule: ruleAutoRetest, ObjectType: "listing", ObjectID: lst, RepeatKey: "listing:" + lst,
		UserID: sellerID, AuditAction: "listing.auto_retest_resume", Before: map[string]any{"status": "paused", "pause_reason": pauseReason},
		After: map[string]any{"status": "listed"}, Basis: basis}, s.now())
	return err
}

func pauseReasonText(r string) string {
	switch r {
	case enum.PauseUnavailable:
		return "连不上上游"
	case enum.PauseAddress:
		return "地址异常"
	case enum.PauseIdle:
		return "7 天无成功请求"
	case enum.PauseLowSuccess:
		return "成功率过低"
	case enum.PauseUpstreamAuth:
		return "上游 Key 失效或欠费"
	case enum.PauseFingerprint:
		return "模型一致性存疑"
	case enum.PauseMetering:
		return "计量偏差超出容差，待人工复核"
	case enum.PauseReconcile:
		return "对账差异，待人工复核"
	case enum.PauseOverhead:
		return "附加提示词明显变大"
	case enum.PauseOperator:
		return "运营暂停"
	case enum.PauseSeller:
		return "卖家暂停"
	case enum.PauseSellerFrozen:
		return "卖出能力被冻结"
	case enum.PauseAccountDisabled:
		return "账号已停用"
	case enum.PausePriceCap:
		return "价格高于限价上限"
	}
	// 未列出的原因不把英文代码直接给卖家看
	return "系统暂停"
}
