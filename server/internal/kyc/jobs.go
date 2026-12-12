package kyc

import (
	"context"
	"fmt"
	"net/http"
	"time"

	"github.com/jackc/pgx/v5"

	"speedtoken/server/internal/app"
	"speedtoken/server/internal/notify"
	"speedtoken/server/internal/platform/audit"
	"speedtoken/server/internal/platform/db"
	"speedtoken/server/internal/platform/enum"
	"speedtoken/server/internal/platform/httpx"
	"speedtoken/server/internal/platform/ids"
	"speedtoken/server/internal/platform/kycprovider"
)

// ---- kyc.expire_check（证件过期 → EXPIRED）----

// expireBatch 是每轮最多处理的记录数。
const expireBatch = 500

// ExpireCheck 把证件有效期已过（valid_until < 北京时间今天）的 APPROVED 记录置为 EXPIRED，清 users.kyc_type、重算 can_sell。
// 返回处理条数。逐条一个事务，单条失败不影响其他条。
func ExpireCheck(ctx context.Context, d *app.Deps, now time.Time) (int, error) {
	day := today(now)
	rows, err := d.DB.Query(ctx, `SELECT id, user_id FROM identity_verifications WHERE status = $1 AND valid_until IS NOT NULL
		AND valid_until < $2 ORDER BY valid_until, id LIMIT $3`, enum.KYCApproved, day, expireBatch)
	if err != nil {
		return 0, err
	}
	type pair struct{ id, uid int64 }
	var todo []pair
	for rows.Next() {
		var p pair
		if err := rows.Scan(&p.id, &p.uid); err != nil {
			rows.Close()
			return 0, err
		}
		todo = append(todo, p)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return 0, err
	}
	n := 0
	var firstErr error
	for _, p := range todo {
		err := db.InTx(ctx, d.DB, func(tx pgx.Tx) error {
			if _, err := lockUser(ctx, tx, p.uid); err != nil {
				return err
			}
			rec, err := getRecord(ctx, tx, p.id, true)
			if err != nil {
				return err
			}
			if rec.Status != enum.KYCApproved || rec.ValidUntil == nil || !rec.ValidUntil.Before(day) {
				return nil // 期间已被处理
			}
			if err := expireRecord(ctx, tx, rec, ExpireIDExpired, enum.ActorSystem, 0, "", now); err != nil {
				return err
			}
			if _, err := syncSeller(ctx, tx, rec.UserID, now); err != nil {
				return err
			}
			n++
			return audit.Write(ctx, tx, audit.Entry{ActorType: enum.ActorSystem, Action: "kyc.expire", ObjectType: "identity_verification",
				ObjectID: ids.Format(ids.IdentityVerify, rec.ID), Before: map[string]any{"status": "approved"},
				After: map[string]any{"status": "expired", "reason": ExpireIDExpired, "valid_until": dateStr(rec.ValidUntil)}})
		})
		if err != nil && firstErr == nil {
			firstErr = fmt.Errorf("kyc.expire_check %s: %w", ids.Format(ids.IdentityVerify, p.id), err)
		}
		if err == nil {
			refreshSellerMarket(ctx, d, p.uid)
		}
	}
	return n, firstErr
}

// ---- 证件到期提醒----

// ExpiringRemindDays 是证件到期前提醒的档位（距实名失效还剩的天数）：30、7、1 天。
var ExpiringRemindDays = []int{30, 7, 1}

// RenewWindowDays 是证件「快到期、提示换证」的窗口（30 天内到期时状态接口给 expiring_on，界面提示换证）。
// 同一主体（同类型、同证件号）续期或补材料不再受这个窗口限制，任何时候提交原实名都保持有效直到新记录通过。
const RenewWindowDays = 30

// ExpireRemind 给 APPROVED、证件快到期的实名发站内信（30、7、1 天各一次，按「记录 + 档位」去重；任务停了几天再跑只发最近一档）。
// 已经提交了新的实名申请（审核中、待补充）的不再提醒。返回发出的条数。
func ExpireRemind(ctx context.Context, d *app.Deps, now time.Time) (int, error) {
	day := today(now)
	// seller：开通过或在开通卖出（卖出能力不是未申请），只有这些人的正文写「卖出能力暂停、挂牌暂停」（审查修正：纯买家不写）
	rows, err := d.DB.Query(ctx, `SELECT iv.id, iv.user_id, iv.kind, iv.valid_until,
		EXISTS (SELECT 1 FROM seller_profiles sp WHERE sp.user_id = iv.user_id AND sp.status <> $7)
		FROM identity_verifications iv
		WHERE iv.status = $1 AND iv.valid_until IS NOT NULL AND iv.valid_until >= $2 AND iv.valid_until < $3
		  AND NOT EXISTS (SELECT 1 FROM identity_verifications x WHERE x.user_id = iv.user_id AND x.status IN ($4, $5) AND x.submitted_at > iv.submitted_at)
		ORDER BY iv.valid_until, iv.id LIMIT $6`,
		enum.KYCApproved, day, day.AddDate(0, 0, ExpiringRemindDays[0]), enum.KYCPending, enum.KYCNeedMore, expireBatch, enum.SellerNone)
	if err != nil {
		return 0, err
	}
	type rec struct {
		id, uid int64
		kind    int16
		until   time.Time
		seller  bool
	}
	var list []rec
	for rows.Next() {
		var r rec
		if err := rows.Scan(&r.id, &r.uid, &r.kind, &r.until, &r.seller); err != nil {
			rows.Close()
			return 0, err
		}
		list = append(list, r)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return 0, err
	}
	n := 0
	for _, r := range list {
		left := int(r.until.Sub(day)/(24*time.Hour)) + 1 // valid_until 当天仍有效，次日起失效
		step := 0
		for _, t := range ExpiringRemindDays {
			if left <= t {
				step = t
			}
		}
		if step == 0 {
			continue
		}
		off := r.until.AddDate(0, 0, 1).Format("2006-01-02")
		body := fmt.Sprintf("你的%s实名证件有效期到 %s，%s 起实名失效。请在到期前提交新证件：同一主体换证，新证件在到期前审核通过的，实名不中断。",
			kindLabel(r.kind), r.until.Format("2006-01-02"), off)
		if r.seller {
			body = fmt.Sprintf("你的%s实名证件有效期到 %s，%s 起实名失效，卖出能力暂停、在售挂牌全部暂停。请在到期前提交新证件：同一主体换证，新证件在到期前审核通过的，实名和挂牌不中断。",
				kindLabel(r.kind), r.until.Format("2006-01-02"), off)
		}
		id, err := notify.Send(ctx, d.DB, notify.Message{UserID: r.uid, Kind: notify.KindKYCExpiring, Title: fmt.Sprintf("实名证件还有 %d 天到期", left),
			Body: body, Target: "/account?tab=kyc", DedupeKey: fmt.Sprintf("kyc:%s:expiring:%d", ids.Format(ids.IdentityVerify, r.id), step)})
		if err != nil {
			return n, err
		}
		if id != 0 {
			n++
		}
	}
	return n, nil
}

// ---- POST /api/callback/kyc/{provider}（第三方实名核验的异步结果）----

// NotifyParser 由支持异步回调的实名渠道实现：验签并解析出业务侧 Ref（kyc_…）与核验结果。
// 开发替身 ManualOnly 不实现它（不调第三方，没有回调），所以开发环境该接口一律 404。
type NotifyParser interface {
	ParseNotify(r *http.Request) (ref string, res kycprovider.Result, err error)
}

func (h *handlers) callback(w http.ResponseWriter, r *http.Request) error {
	name := r.PathValue("provider")
	if h.d.KYC == nil || h.d.KYC.Name() != name {
		return httpx.NotFound("未知的实名渠道")
	}
	p, ok := h.d.KYC.(NotifyParser)
	if !ok {
		return httpx.NotFound("该实名渠道没有异步回调")
	}
	ref, res, err := p.ParseNotify(r)
	if err != nil {
		return httpx.Wrap(httpx.CodeUnauthorized, "回调验签失败", err)
	}
	id, err := ids.Parse(ids.IdentityVerify, ref)
	if err != nil {
		return httpx.NotFound("实名记录不存在")
	}
	ctx := r.Context()
	now := h.now()
	var uid int64
	if err := h.d.DB.QueryRow(ctx, `SELECT user_id FROM identity_verifications WHERE id = $1`, id).Scan(&uid); db.IsNoRows(err) {
		return httpx.NotFound("实名记录不存在")
	} else if err != nil {
		return err
	}
	err = db.InTx(ctx, h.d.DB, func(tx pgx.Tx) error {
		if _, err := lockUser(ctx, tx, uid); err != nil {
			return err
		}
		rec, err := getRecord(ctx, tx, id, true)
		if err != nil {
			return err
		}
		// 只处理仍在审核中、渠道结果还没回来的记录；重复回调、人工已处理的一律忽略（幂等）
		if rec.Status != enum.KYCPending || rec.ProviderResult != enum.ProviderNotCalled {
			return nil
		}
		// 走与提交时同一套判断：渠道回调说明调过渠道；企业另看经办人是否法定代表人本人
		call := verifyCall{called: true, res: normalizeResult(rec.Kind, res)}
		if call.res.Provider == "" {
			call.res.Provider = name
		}
		hits, err := relatedHits(ctx, tx, rec.UserID, rec.IDNoHash, rec.LegalPersonHash)
		if err != nil {
			return err
		}
		manual, detail, err := route(ctx, tx, routeIn{kind: rec.Kind, uid: rec.UserID, submittedAt: rec.SubmittedAt, legalName: deref(rec.LegalPersonName),
			operatorName: deref(rec.OperatorName), legalHash: rec.LegalPersonHash, call: call, hits: len(hits)}, now)
		if err != nil {
			return err
		}
		var mr any
		if manual != "" {
			mr = manual
		}
		if _, err := tx.Exec(ctx, `UPDATE identity_verifications SET provider_result = $2, provider_ref = COALESCE($3, provider_ref),
			manual_reason = $4, provider_detail = $6, updated_at = $5 WHERE id = $1`, id, res.Outcome, optStr(res.ProviderRef), mr, now, detail.json()); err != nil {
			return err
		}
		if err := event(ctx, tx, id, "provider_result", ptr16(enum.KYCPending), enum.KYCPending, enum.ActorSystem, 0,
			enum.ProviderResult(res.Outcome).Code(), now); err != nil {
			return err
		}
		if manual != "" {
			return nil
		}
		if dup, err := otherApprovedSameSubject(ctx, tx, rec.UserID, rec.Kind, rec.IDNoHash); err != nil || dup {
			return err // 重复主体留给人工
		}
		if err := markApproved(ctx, tx, rec, 0, autoOpinion(rec.Kind), true, now); err != nil {
			return err
		}
		if err := event(ctx, tx, id, "approve", ptr16(enum.KYCPending), enum.KYCApproved, enum.ActorSystem, 0, "auto", now); err != nil {
			return err
		}
		if _, err := syncSeller(ctx, tx, rec.UserID, now); err != nil {
			return err
		}
		return h.autoApproved(ctx, tx, rec, detail, now)
	})
	if err != nil {
		return err
	}
	httpx.OK(w, map[string]bool{"ok": true})
	return nil
}
