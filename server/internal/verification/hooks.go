package verification

import (
	"context"
	"encoding/json"
	"log/slog"
	"regexp"
	"strings"
	"sync"

	"github.com/jackc/pgx/v5"

	"speedtoken/server/internal/notify"
	"speedtoken/server/internal/platform/audit"
	"speedtoken/server/internal/platform/enum"
	"speedtoken/server/internal/platform/ids"
	"speedtoken/server/internal/platform/outbox"
)

// 跨模块的挂钩。verification 不 import review、asset、risk、notify（它们可能反过来读验真报告，避免环），
// 由对方在自己的 Register 里调用 SetHooks 注册实现；没注册时用下面按表契约写的最小默认实现
// （只改 listings 的状态相关列 + 引擎同步任务；风控事件与站内信只打日志）。见 README「跨模块需求」。

// Outcome 是一次验真出结论后交给挂钩的信息。
type Outcome struct {
	ReportID        int64
	ListingID       int64
	SellerID        int64
	AssetVersionID  *int64
	Trigger         int16
	Scope           Scope
	RequestedByType int16
	Verdict         int16 // enum.Verdict*
	GrayFlag        bool  // 模型身份灰区（「模型一致性存疑」），不适用免审
	Reason          string
	ListingStatus   int16 // 结论落地后 listing 的状态
	PrevStatus      int16
}

// RiskEvent 是要交给 risk 模块登记的风控事件。
type RiskEvent struct {
	RuleCode  string
	ListingID int64
	Action    int16 // enum.Risk*
	Evidence  map[string]any
}

// Notice 是要发给卖家的站内信（02 附 A）。
type Notice struct {
	UserID int64
	Event  string // verification_passed / verification_rejected / verification_gray / listing_paused / listing_resumed / probe_budget_exceeded
	Title  string
	Body   string
}

// Hooks 是可替换的跨模块实现。全部在调用方的事务里执行，不能发外部请求。
type Hooks struct {
	// AfterVerdict：review 推进审核单（待验真 → 待审核 / 驳回、关联 verification_report_id、灰区风险标签）、免审放行；
	// asset 处理变更验真（trigger=change）的版本切换。默认什么都不做。
	AfterVerdict func(ctx context.Context, tx pgx.Tx, o Outcome) error
	// PauseListing：asset 的系统暂停（网关拦截名单 + 引擎屏蔽）。返回 false 表示 listing 已不在可暂停的状态。
	PauseListing func(ctx context.Context, tx pgx.Tx, listingID int64, reason string) (bool, error)
	// ResumeListing：asset 的系统恢复（解除拦截 + 引擎解除屏蔽）。
	ResumeListing func(ctx context.Context, tx pgx.Tx, listingID int64) (bool, error)
	// RaiseRisk：risk 登记风控事件。
	RaiseRisk func(ctx context.Context, tx pgx.Tx, e RiskEvent) error
	// Notify：notify 发站内信。
	Notify func(ctx context.Context, tx pgx.Tx, n Notice) error
}

var (
	hooksMu sync.RWMutex
	hooks   = Hooks{}
	hookLog = slog.Default()
)

// SetHooks 注册挂钩；字段为 nil 的保持原值。供 review、asset、risk、notify 在 Register 里调用。
func SetHooks(h Hooks) {
	hooksMu.Lock()
	defer hooksMu.Unlock()
	if h.AfterVerdict != nil {
		hooks.AfterVerdict = h.AfterVerdict
	}
	if h.PauseListing != nil {
		hooks.PauseListing = h.PauseListing
	}
	if h.ResumeListing != nil {
		hooks.ResumeListing = h.ResumeListing
	}
	if h.RaiseRisk != nil {
		hooks.RaiseRisk = h.RaiseRisk
	}
	if h.Notify != nil {
		hooks.Notify = h.Notify
	}
}

func currentHooks() Hooks {
	hooksMu.RLock()
	defer hooksMu.RUnlock()
	h := hooks
	if h.AfterVerdict == nil {
		h.AfterVerdict = func(context.Context, pgx.Tx, Outcome) error { return nil }
	}
	if h.PauseListing == nil {
		h.PauseListing = defaultPause
	}
	if h.ResumeListing == nil {
		h.ResumeListing = defaultResume
	}
	if h.RaiseRisk == nil {
		h.RaiseRisk = func(_ context.Context, _ pgx.Tx, e RiskEvent) error {
			hookLog.Warn("verification risk event (risk 模块未注册 RaiseRisk，只记日志)", "rule", e.RuleCode,
				"listing", ids.Format(ids.Listing, e.ListingID), "action", e.Action)
			return nil
		}
	}
	if h.Notify == nil {
		h.Notify = defaultNotify
	}
	return h
}

// defaultNotify 在调用方事务里经 notify.Send 发站内信（集成修复：notify 是叶子包，由本包直接调用，不需要 notify 反向注册）。
func defaultNotify(ctx context.Context, tx pgx.Tx, n Notice) error {
	if n.UserID == 0 {
		return nil
	}
	kind := notify.KindSystemNotice
	switch n.Event {
	case "verification_passed", "verification_gray", "verification_rejected", "verification_failed", "verification_decided":
		kind = notify.KindVerifyDone
	case "listing_paused":
		kind = notify.KindListingPaused
	}
	body, target := humanizeListingRefs(ctx, tx, n.Body)
	_, err := notify.Send(ctx, tx, notify.Message{UserID: n.UserID, Kind: kind, Title: n.Title, Body: body, Target: target})
	return err
}

var listingRefRe = regexp.MustCompile(`lst_[0-9a-z]+`)

// humanizeListingRefs 把站内信正文里的挂牌 ID（lst_…）换成卖家认得的「资产名 / 模型（短码）」，
// 并把跳转地址指到该挂牌所属的资产详情（只有一个挂牌时）；查不到时保留原文、跳我的挂牌（前端走查：消息里只有内部 ID 卖家看不懂）。
func humanizeListingRefs(ctx context.Context, tx pgx.Tx, body string) (string, string) {
	target := "/sell/listings"
	refs := listingRefRe.FindAllString(body, -1)
	for i, ref := range refs {
		id, err := ids.Parse(ids.Listing, ref)
		if err != nil {
			continue
		}
		var name, model string
		var short *string
		var assetID int64
		if err := tx.QueryRow(ctx, `SELECT a.id, a.name, l.model_code, l.short_code FROM listings l JOIN assets a ON a.id = l.asset_id WHERE l.id = $1`, id).
			Scan(&assetID, &name, &model, &short); err != nil {
			continue
		}
		label := "「" + name + " / " + model
		if short != nil && *short != "" {
			label += "（" + *short + "）"
		}
		label += "」"
		// 原文是「挂牌 lst_xxx 验真通过」，换成带书名号的名称后去掉两侧多余的空格
		body = strings.Replace(body, " "+ref+" ", label, 1)
		body = strings.Replace(body, ref, label, 1)
		if i == 0 {
			target = "/sell/assets/" + ids.Format(ids.Asset, assetID)
		}
	}
	return body, target
}

// defaultPause 按表契约暂停：LISTED → PAUSED（paused_by=系统），verify_status=suspended，listings.version 加一并入队
// deployment.block。网关拦截名单（gateway_blocklist）属于 asset，默认实现不写。
func defaultPause(ctx context.Context, tx pgx.Tx, listingID int64, reason string) (bool, error) {
	var version int64
	err := tx.QueryRow(ctx, `
		UPDATE listings SET status = $2, paused_by = $3, pause_reason = $4, paused_at = now(), status_changed_at = now(), verify_status = $5, version = version + 1, updated_at = now()
		 WHERE id = $1 AND status = $6
		RETURNING version`, listingID, enum.ListingPaused, enum.PausedBySystem, reason, enum.VerifySuspended, enum.ListingListed).Scan(&version)
	if err == pgx.ErrNoRows {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	payload, _ := json.Marshal(map[string]any{"reason": reason, "by": "verification"})
	if _, err := outbox.Enqueue(ctx, tx, outbox.Task{Kind: outbox.KindDeploymentBlock, ObjectID: ids.Format(ids.Listing, listingID),
		ObjectVersion: version, Payload: payload}); err != nil {
		return false, err
	}
	return true, audit.Write(ctx, tx, audit.Entry{ActorType: enum.ActorSystem, Action: "listing.system_pause", ObjectType: "listing",
		ObjectID: ids.Format(ids.Listing, listingID), Before: map[string]any{"status": "listed"},
		After: map[string]any{"status": "paused", "pause_reason": reason}})
}

// defaultResume 按表契约恢复系统暂停：PAUSED（系统）→ LISTED，清暂停原因，verify_status=verified，入队 deployment.unblock。
func defaultResume(ctx context.Context, tx pgx.Tx, listingID int64) (bool, error) {
	var reason string
	err := tx.QueryRow(ctx, `SELECT COALESCE(pause_reason, '') FROM listings WHERE id = $1 AND status = $2 AND paused_by = $3 FOR UPDATE`,
		listingID, enum.ListingPaused, enum.PausedBySystem).Scan(&reason)
	if err == pgx.ErrNoRows {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	var version int64
	if err := tx.QueryRow(ctx, `
		UPDATE listings SET status = $2, paused_by = NULL, pause_reason = NULL, paused_at = NULL, status_changed_at = now(), verify_status = $3, version = version + 1, updated_at = now()
		 WHERE id = $1 RETURNING version`, listingID, enum.ListingListed, enum.VerifyVerified).Scan(&version); err != nil {
		return false, err
	}
	payload, _ := json.Marshal(map[string]any{"by": "verification"})
	if _, err := outbox.Enqueue(ctx, tx, outbox.Task{Kind: outbox.KindDeploymentUnblock, ObjectID: ids.Format(ids.Listing, listingID),
		ObjectVersion: version, Payload: payload}); err != nil {
		return false, err
	}
	return true, audit.Write(ctx, tx, audit.Entry{ActorType: enum.ActorSystem, Action: "listing.system_resume", ObjectType: "listing",
		ObjectID: ids.Format(ids.Listing, listingID), Before: map[string]any{"status": "paused", "pause_reason": reason},
		After: map[string]any{"status": "listed"}})
}
