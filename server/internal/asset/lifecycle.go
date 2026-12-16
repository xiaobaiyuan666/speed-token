package asset

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"time"

	"speedtoken/server/internal/asset/listingsync"
	"speedtoken/server/internal/notify"
	"speedtoken/server/internal/platform/audit"
	"speedtoken/server/internal/platform/db"
	"speedtoken/server/internal/platform/enum"
	"speedtoken/server/internal/platform/httpx"
	"speedtoken/server/internal/platform/ids"
	"speedtoken/server/internal/platform/outbox"
)

// listing 7 态状态机。listing 的全部状态变更都经 Transition：
// 校验迁移合法 → 写 listings → 网关拦截名单（暂停、下架立即生效）→ 版本号加一并入队引擎同步 → 审计，全部在调用方的事务里。

// allowed 是合法迁移。
var allowed = map[[2]int16]bool{
	{enum.ListingDraft, enum.ListingVerifying}:         true, // 卖家提交且预检通过
	{enum.ListingVerifying, enum.ListingPendingReview}: true, // 必过项全过（含灰区，带标记进人工队列）
	{enum.ListingVerifying, enum.ListingRejected}:      true, // 任一必过项失败（不可强制通过）
	{enum.ListingVerifying, enum.ListingDraft}:         true, // 卖家撤回
	{enum.ListingPendingReview, enum.ListingListed}:    true, // 审核通过（或免审）且引擎同步回读一致
	{enum.ListingPendingReview, enum.ListingRejected}:  true, // 运营驳回
	{enum.ListingPendingReview, enum.ListingDraft}:     true, // 卖家撤回或运营要求补充
	{enum.ListingRejected, enum.ListingDraft}:          true, // 卖家修改
	{enum.ListingListed, enum.ListingPaused}:           true, // 卖家、巡检、运营、冻结
	{enum.ListingPaused, enum.ListingListed}:           true, // 恢复条件满足
	{enum.ListingPaused, enum.ListingDelisted}:         true, // 暂停超期或运营、卖家下架
	{enum.ListingListed, enum.ListingDelisted}:         true, // 卖家或运营下架
	{enum.ListingDelisted, enum.ListingDraft}:          true, // 卖家重新编辑（违规下架的需运营先解除）
}

// CanTransition 判断迁移是否合法。
func CanTransition(from, to int16) bool { return allowed[[2]int16{from, to}] }

// ErrBadTransition 表示当前状态不允许该操作。
var ErrBadTransition = errors.New("asset: 当前状态不允许该操作")

// Move 描述一次状态迁移。
type Move struct {
	To          int16
	ActorType   int16 // enum.Actor*；0 时审计从上下文推断
	ActorID     int64
	PausedBy    int16  // To = PAUSED 时必填：enum.PausedBy*
	PauseReason string // To = PAUSED 时必填：enum.Pause*
	Note        string // 运营强制暂停、下架的原因（必填）、系统暂停说明
	Violation   bool   // 运营下架（确认违规）
	Action      string // 审计动作名，如 listing.pause、listing.force_delist
	Now         time.Time
	NoSync      bool // 不入队引擎同步（worker 在同步处理函数里完成上架时用）
}

// pauseVerifyStatus 是暂停原因对应的验真状态（报价表展示）。
func pauseVerifyStatus(reason string, cur int16) int16 {
	switch reason {
	case enum.PauseFingerprint:
		return enum.VerifyRechecking
	case enum.PauseUpstreamAuth, enum.PauseUnavailable, enum.PauseLowSuccess, enum.PauseMetering, enum.PauseAddress, enum.PauseReconcile, enum.PauseOverhead:
		return enum.VerifySuspended
	}
	return cur
}

func validPauseReason(r string) bool {
	switch r {
	case enum.PauseSeller, enum.PauseOperator, enum.PauseUpstreamAuth, enum.PauseUnavailable, enum.PauseLowSuccess, enum.PauseMetering,
		enum.PauseFingerprint, enum.PauseAddress, enum.PauseReconcile, enum.PauseIdle, enum.PauseSellerFrozen, enum.PauseAccountDisabled, enum.PausePriceCap,
		enum.PauseOverhead, enum.PausePOExhausted, enum.PausePOExclusive, enum.PausePOSupplier, enum.PauseUpstreamCost:
		return true
	}
	return false
}

type stateSnap struct {
	Status      enum.ListingStatus `json:"status"`
	PauseReason *string            `json:"pause_reason,omitempty"`
	Note        *string            `json:"note,omitempty"`
}

// Transition 执行一次状态迁移（q 必须是事务，l 必须是 FOR UPDATE 读出的行）。成功后 l 反映新状态。
func Transition(ctx context.Context, q db.Querier, l *Listing, m Move) error {
	if !CanTransition(l.Status, m.To) {
		return fmt.Errorf("%w：%s → %s", ErrBadTransition, enum.ListingStatus(l.Status).Code(), enum.ListingStatus(m.To).Code())
	}
	if m.Now.IsZero() {
		m.Now = time.Now().UTC()
	}
	if l.Status == enum.ListingDelisted && m.To == enum.ListingDraft && l.DelistViolation {
		return fmt.Errorf("%w：因违规被下架的挂牌需运营先解除限制", ErrBadTransition)
	}
	if m.To == enum.ListingListed && l.Status == enum.ListingPaused && l.POItemID != nil {
		// 平台采购单预付已用完期间，任何恢复路径（供应商解冻、重新验真通过、运营解除）都不让平台采购挂牌回到在售，改挂「预付用完」（方案 5.4）
		if held, err := poHoldExhausted(ctx, q, l); err != nil || held {
			return err
		}
	}
	before := stateSnap{Status: enum.ListingStatus(l.Status), PauseReason: l.PauseReason}
	verify := l.VerifyStatus
	var pausedBy *int16
	var reason, note *string
	pausedAt, delistedAt, listedAt := (*time.Time)(nil), l.DelistedAt, l.ListedAt
	activation := l.ActivationRequestedAt
	violation := l.DelistViolation
	switch m.To {
	case enum.ListingPaused:
		if m.PausedBy == 0 || !validPauseReason(m.PauseReason) {
			return errors.New("asset: 暂停必须给出 paused_by 与合法的 pause_reason")
		}
		pb, pr := m.PausedBy, m.PauseReason
		pausedBy, reason, pausedAt = &pb, &pr, &m.Now
		if m.Note != "" {
			n := m.Note
			note = &n
		}
		verify = pauseVerifyStatus(pr, verify)
	case enum.ListingDelisted:
		delistedAt, activation = &m.Now, nil
		violation = m.Violation
		if m.Note != "" {
			n := m.Note
			note = &n
		}
	case enum.ListingListed:
		if listedAt == nil {
			listedAt = &m.Now
		}
		activation = nil
		if verify == enum.VerifyNone || verify == enum.VerifySuspended || verify == enum.VerifyRechecking {
			verify = enum.VerifyVerified
		}
	case enum.ListingDraft, enum.ListingVerifying:
		activation = nil
		if l.Status == enum.ListingDelisted {
			violation = false
		}
		if m.To == enum.ListingVerifying {
			verify = enum.VerifyNone
		}
	case enum.ListingRejected:
		activation = nil
	}
	_, err := q.Exec(ctx, `UPDATE listings SET status = $2, status_changed_at = $3, paused_by = $4, pause_reason = $5, pause_note = $6,
		paused_at = $7, delisted_at = $8, delist_violation = $9, listed_at = $10, activation_requested_at = $11, verify_status = $12,
		quality_recovered_at = CASE WHEN status=$13 AND pause_reason=$14 AND $2::smallint=$15 THEN $3 ELSE quality_recovered_at END
		WHERE id = $1`, l.ID, m.To, m.Now, pausedBy, reason, note, pausedAt, delistedAt, violation, listedAt, activation, verify, enum.ListingPaused, enum.PauseLowSuccess, enum.ListingListed)
	if err != nil {
		return err
	}
	// 网关拦截名单：暂停、下架立即生效（毫秒级，先于引擎）；恢复上架时解除
	switch {
	case m.To == enum.ListingPaused || m.To == enum.ListingDelisted:
		r := m.PauseReason
		if m.To == enum.ListingDelisted {
			r = "delisted"
		}
		if m.Note != "" {
			r += ": " + m.Note
		}
		if err := block(ctx, q, l.ID, r, m); err != nil {
			return err
		}
	case m.To == enum.ListingListed:
		// 兼容升级前已被接管但仍记着原原因的活动拦截。只在本次解除时校准，
		// 不修改以往的恢复记录，直接从审核进入在售时也不替换下架原因。
		if _, err := q.Exec(ctx, `UPDATE gateway_blocklist SET lifted_at = $3,
			reason = CASE WHEN $4::text IS NOT NULL AND split_part(reason,':',1) <> $4 THEN $4 ELSE reason END
			WHERE scope = $1 AND scope_id = $2 AND lifted_at IS NULL`,
			enum.BlockListing, l.ID, m.Now, before.PauseReason); err != nil {
			return err
		}
	}
	if !m.NoSync {
		kind := outbox.KindDeploymentUpsert
		switch m.To {
		case enum.ListingPaused:
			kind = outbox.KindDeploymentBlock
		case enum.ListingListed:
			kind = outbox.KindDeploymentUnblock
		case enum.ListingDelisted, enum.ListingRejected, enum.ListingDraft:
			kind = outbox.KindDeploymentDelete
		}
		v, err := listingsync.Enqueue(ctx, q, l.ID, kind, enum.ListingStatus(m.To).Code())
		if err != nil {
			return err
		}
		l.Version = v
	}
	action := m.Action
	if action == "" {
		action = "listing." + enum.ListingStatus(m.To).Code()
	}
	after := stateSnap{Status: enum.ListingStatus(m.To), PauseReason: reason, Note: note}
	if err := audit.Write(ctx, q, audit.Entry{ActorType: m.ActorType, ActorID: m.ActorID, Action: action, ObjectType: "listing",
		ObjectID: ids.Format(ids.Listing, l.ID), Before: before, After: after}); err != nil {
		return err
	}
	if m.To == enum.ListingDelisted && (before.Status == enum.ListingStatus(enum.ListingListed) || before.Status == enum.ListingStatus(enum.ListingPaused)) {
		// 在售 / 暂停的挂牌下架时，通知近 7 天调用过它的买家（与邮件，按各人开关）；同一次下架按时刻去重
		if _, err := notify.SendToRecentBuyers(ctx, q, l.ID, l.SellerID, m.Now, notify.Message{Kind: notify.KindListingGoneBuyer,
			Title: "在用挂牌已下架：" + l.ModelCode,
			Body: "你近 7 天调用过的挂牌 " + l.ShortCode + "（" + l.ModelCode + "）已下架，后续请求不会再路由到它。" +
				"同模型还有其他卖家在售时会自动换路由；如果你按挂牌指定了路由，请到模型详情另选。",
			Target: "/hall/" + l.ModelCode, DedupeKey: "gone:" + ids.Format(ids.Listing, l.ID) + ":" + strconv.FormatInt(m.Now.Unix(), 10),
			// 同时推买家 Webhook listing.delisted
			Event: "listing.delisted", EventData: map[string]any{"listing_short_code": l.ShortCode, "model": l.ModelCode, "delisted_at": m.Now.UTC()}}); err != nil {
			return err
		}
	}
	l.Status, l.PausedBy, l.PauseReason, l.PauseNote, l.PausedAt = m.To, pausedBy, reason, note, pausedAt
	l.DelistedAt, l.DelistViolation, l.ListedAt, l.ActivationRequestedAt, l.VerifyStatus = delistedAt, violation, listedAt, activation, verify
	l.StatusChangedAt = m.Now
	return nil
}

func block(ctx context.Context, q db.Querier, listingID int64, reason string, m Move) error {
	var createdBy any
	if m.ActorType == enum.ActorStaff && m.ActorID != 0 {
		createdBy = m.ActorID
	}
	var exists bool
	if err := q.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM gateway_blocklist WHERE scope = $1 AND scope_id = $2 AND lifted_at IS NULL)`,
		enum.BlockListing, listingID).Scan(&exists); err != nil {
		return err
	}
	if exists {
		_, err := q.Exec(ctx, `UPDATE gateway_blocklist SET reason = $3 WHERE scope = $1 AND scope_id = $2 AND lifted_at IS NULL`, enum.BlockListing, listingID, reason)
		return err
	}
	_, err := q.Exec(ctx, `INSERT INTO gateway_blocklist (id, scope, scope_id, reason, created_by, created_at) VALUES ($1,$2,$3,$4,$5,$6)`,
		ids.New(), enum.BlockListing, listingID, reason, createdBy, m.Now)
	return err
}

// asHTTP 把状态机错误转成给用户的错误。
func asHTTP(err error) error {
	if errors.Is(err, ErrBadTransition) {
		return httpx.Conflict(err.Error()[len("asset: "):])
	}
	if errors.Is(err, ErrNotFound) {
		return httpx.NotFound("挂牌不存在")
	}
	return err
}

// ---- 给其他模块的导出函数（都在调用方的事务里执行）----

// Pause 由系统或风控暂停一个在售挂牌（巡检 5.3、地址复查、计量、指纹等）。不在售时不做任何事。
// pausedBy 取 enum.PausedBySystem / PausedByRisk；reason 取 enum.Pause*（seller、operator 除外）。
func Pause(ctx context.Context, tx db.Querier, listingID int64, pausedBy int16, reason, note string) error {
	if reason == enum.PauseSeller || reason == enum.PauseOperator {
		return errors.New("asset.Pause: 卖家、运营暂停走各自的接口")
	}
	l, err := GetListing(ctx, tx, listingID, true)
	if err != nil {
		return err
	}
	if l.Status != enum.ListingListed {
		return nil
	}
	return Transition(ctx, tx, l, Move{To: enum.ListingPaused, ActorType: enum.ActorSystem, PausedBy: pausedBy, PauseReason: reason, Note: note,
		Action: "listing.system_pause"})
}

// 同一轮暂停改由系统接管。只更新已存在的活动拦截，不重置暂停时间和已排定的下架期限。
func takeOverSystemPause(ctx context.Context, q db.Querier, listingID int64, reason string, note *string) error {
	_, err := q.Exec(ctx, `WITH changed AS (
		UPDATE listings SET pause_reason=$2, paused_by=$3, pause_note=coalesce($4::text,pause_note)
		WHERE id=$1 RETURNING id
	) UPDATE gateway_blocklist b SET reason=$2 FROM changed
	WHERE b.scope=$5 AND b.scope_id=changed.id AND b.lifted_at IS NULL`,
		listingID, reason, enum.PausedBySystem, note, enum.BlockListing)
	return err
}

// PauseSeller 按卖家暂停其全部在售挂牌（卖出能力冻结、实名 EXPIRED：seller_frozen；整号禁用：account_disabled；4.1）。
// 卖家自己暂停中、上游成本暂停中的挂牌改记为该原因，避免冻结期间被卖家或系统恢复。返回受影响的挂牌数。
func PauseSeller(ctx context.Context, tx db.Querier, sellerID int64, reason string) (int, error) {
	if reason != enum.PauseSellerFrozen && reason != enum.PauseAccountDisabled {
		return 0, errors.New("asset.PauseSeller: reason 只能是 seller_frozen 或 account_disabled")
	}
	rows, err := tx.Query(ctx, `SELECT `+ListingCols+` FROM listings l WHERE l.seller_id = $1 AND l.status IN ($2, $3) ORDER BY l.id FOR UPDATE`,
		sellerID, enum.ListingListed, enum.ListingPaused)
	if err != nil {
		return 0, err
	}
	var ls []*Listing
	for rows.Next() {
		l, err := scanListing(rows)
		if err != nil {
			rows.Close()
			return 0, err
		}
		ls = append(ls, l)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return 0, err
	}
	n := 0
	for _, l := range ls {
		switch {
		case l.Status == enum.ListingListed:
			if err := Transition(ctx, tx, l, Move{To: enum.ListingPaused, ActorType: enum.ActorSystem, PausedBy: enum.PausedBySystem,
				PauseReason: reason, Action: "listing.system_pause"}); err != nil {
				return n, err
			}
			n++
		case l.PauseReason != nil && (*l.PauseReason == enum.PauseSeller || *l.PauseReason == enum.PauseUpstreamCost):
			if err := takeOverSystemPause(ctx, tx, l.ID, reason, nil); err != nil {
				return n, err
			}
			n++
		}
	}
	return n, nil
}

// PauseSellerListings 是 PauseSeller 的别名（kyc、admin 在 README「跨模块需求」里约定的名字）。
func PauseSellerListings(ctx context.Context, tx db.Querier, sellerID int64, reason string) (int, error) {
	return PauseSeller(ctx, tx, sellerID, reason)
}

// ResumeSellerListings 是 ResumeSeller 的别名。
func ResumeSellerListings(ctx context.Context, tx db.Querier, sellerID int64, reason string) (int, error) {
	return ResumeSeller(ctx, tx, sellerID, reason)
}

// ResumeSeller 解冻或启用账号后恢复因该原因暂停的挂牌（第 3 节恢复规则）。返回恢复的挂牌数。
func ResumeSeller(ctx context.Context, tx db.Querier, sellerID int64, reason string) (int, error) {
	if reason != enum.PauseSellerFrozen && reason != enum.PauseAccountDisabled {
		return 0, errors.New("asset.ResumeSeller: reason 只能是 seller_frozen 或 account_disabled")
	}
	rows, err := tx.Query(ctx, `SELECT `+ListingCols+` FROM listings l WHERE l.seller_id = $1 AND l.status = $2 AND l.pause_reason = $3 ORDER BY l.id FOR UPDATE`,
		sellerID, enum.ListingPaused, reason)
	if err != nil {
		return 0, err
	}
	var ls []*Listing
	for rows.Next() {
		l, err := scanListing(rows)
		if err != nil {
			rows.Close()
			return 0, err
		}
		ls = append(ls, l)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return 0, err
	}
	for _, l := range ls {
		if err := Transition(ctx, tx, l, Move{To: enum.ListingListed, ActorType: enum.ActorSystem, Action: "listing.system_resume"}); err != nil {
			return 0, err
		}
	}
	return len(ls), nil
}

// SellerMayList 判断卖家当前是否允许有在售挂牌：账号正常、can_sell（实名有效且签了卖家协议）、卖出能力 APPROVED。
// 系统自动恢复（重新验真通过、价格回到限价内）和运营解除暂停在恢复上架前都要过这一关，
// 否则冻结、禁用、实名失效卖家因其他原因暂停的挂牌会被恢复。卖家/账号级原因的恢复走 ResumeSeller。
func SellerMayList(ctx context.Context, q db.Querier, sellerID int64) (bool, error) {
	var ok bool
	err := q.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM users u JOIN seller_profiles sp ON sp.user_id = u.id
		WHERE u.id = $1 AND u.status = $2 AND u.can_sell AND sp.status = $3)`, sellerID, enum.UserActive, enum.SellerApproved).Scan(&ok)
	return ok, err
}

// autoResumeReasons 是重新验真通过即可自动恢复的系统暂停原因（第 3 节「申请重新验真」）。
// fingerprint、overhead 也由系统重测恢复（恢复条件由 verification 判断：指纹连续两次全量通过且间隔 2 小时，附加量回到正常范围
// 或卖家承担时认可新值，例外转人工）；metering、reconcile 仍需运营复核（/api/admin/listings/{id}/unpause），operator 只能运营解除。
var autoResumeReasons = map[string]bool{
	enum.PauseUpstreamAuth: true, enum.PauseUnavailable: true, enum.PauseLowSuccess: true, enum.PauseAddress: true, enum.PauseIdle: true,
	enum.PauseFingerprint: true, enum.PauseOverhead: true,
}

// ResumeAfterVerification 由 verification 在重新验真通过后调用：因连通、鉴权、成功率、地址、长期无调用被系统暂停的挂牌恢复上架。
// 其他原因（含卖家、运营暂停）不动。返回是否恢复。
func ResumeAfterVerification(ctx context.Context, tx db.Querier, listingID int64) (bool, error) {
	l, err := GetListing(ctx, tx, listingID, true)
	if err != nil {
		return false, err
	}
	if l.Status != enum.ListingPaused || l.PauseReason == nil || !autoResumeReasons[*l.PauseReason] {
		return false, nil
	}
	// 卖出能力冻结、账号禁用、实名失效期间不自动恢复（「FROZEN：全部 listing 强制暂停」）
	if ok, err := SellerMayList(ctx, tx, l.SellerID); err != nil || !ok {
		return false, err
	}
	return true, Transition(ctx, tx, l, Move{To: enum.ListingListed, ActorType: enum.ActorSystem, Action: "listing.resume_after_verify"})
}

// RecordVerification 由 verification 在一次验真或抽检出结论后调用，更新挂牌上的验真展示字段：
// 通过 → last_verified_at、last_report_id，在售的验真状态为 verified；灰区 → 在售的为 rechecking；失败不改展示（由暂停处置）。
func RecordVerification(ctx context.Context, tx db.Querier, listingID, reportID int64, verdict int16, finishedAt time.Time) error {
	switch verdict {
	case enum.VerdictPass:
		_, err := tx.Exec(ctx, `UPDATE listings SET last_verified_at = $3, last_report_id = $2,
			verify_status = CASE WHEN status = $4 THEN $5 ELSE verify_status END WHERE id = $1`,
			listingID, reportID, finishedAt, enum.ListingListed, enum.VerifyVerified)
		return err
	case enum.VerdictGray:
		_, err := tx.Exec(ctx, `UPDATE listings SET last_report_id = $2,
			verify_status = CASE WHEN status = $3 THEN $4 ELSE verify_status END WHERE id = $1`,
			listingID, reportID, enum.ListingListed, enum.VerifyRechecking)
		return err
	}
	return nil
}

// EnqueueSync 让 worker 按 listing 的当前状态重新对齐引擎（版本号加一并入队 deployment.upsert）。
func EnqueueSync(ctx context.Context, tx db.Querier, listingID int64, reason string) error {
	_, err := listingsync.Enqueue(ctx, tx, listingID, outbox.KindDeploymentUpsert, reason)
	return err
}
