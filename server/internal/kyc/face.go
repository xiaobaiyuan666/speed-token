package kyc

// 个人实名的支付宝刷脸。
//
// 流程：个人提交实名时，后台「支付宝身份验证」可用（h.d.KYCFace.Live）就不再调二要素渠道，而是：
//  1. 照常建一条审核中的记录，face_state = 1（刷脸中），不进管理端待审队列；
//  2. 事务提交后调支付宝发起（StartFace），记下 certify_id；发起失败 → face_state = 4、转人工（不默认放行）；
//  3. 用户在支付宝里刷脸。页面每 3 秒查一次（GET /api/console/account/kyc/face），worker 每分钟补查一次（kyc.face_poll）；
//     查到通过 → 与第三方核验一致同一套自动通过（同主体已在别的账号实名的留给人工）；
//  4. 支付宝在「没做完」和「没通过」时都返回未通过，分不出来：发起后 30 分钟仍未通过 → 系统驳回「未完成刷脸」，可重新提交；
//     用户也可以主动取消（POST /api/console/account/kyc/face/cancel），同样驳回、可重新提交。
//
// 每个账号每天（北京时间）最多发起 3 次刷脸。证件号只在发起那一刻用明文（提交请求里带来的），不解密存量密文。

import (
	"context"
	"net/http"
	"strings"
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

// 刷脸状态（identity_verifications.face_state）。
const (
	FacePending     int16 = 1 // 刷脸中
	FacePassed      int16 = 2 // 已通过
	FaceIncomplete  int16 = 3 // 未完成（超时、未通过或用户取消）
	FaceUnavailable int16 = 4 // 渠道不可用，转人工
)

// FaceTimeout 是一次刷脸的时限；FaceDailyMax 是每个账号每天最多发起的次数。
const (
	FaceTimeout  = 30 * time.Minute
	FaceDailyMax = 3
)

// ManualDuplicate 是刷脸通过但同一主体已在其他账号实名、留给人工的原因。
const ManualDuplicate = "duplicate_subject"

var faceStateCode = map[int16]string{FacePending: "pending", FacePassed: "passed", FaceIncomplete: "incomplete", FaceUnavailable: "unavailable"}

// faceDTO 是记录里的刷脸信息（不含跳转地址：地址由 GET /kyc/face 现生成）。
type faceDTO struct {
	State     string     `json:"state"` // pending / passed / incomplete / unavailable
	StartedAt *time.Time `json:"started_at"`
	ExpiresAt *time.Time `json:"expires_at"`
}

func faceOf(r record) *faceDTO {
	if r.FaceState == nil {
		return nil
	}
	f := &faceDTO{State: faceStateCode[*r.FaceState], StartedAt: r.FaceStartedAt}
	if r.FaceStartedAt != nil {
		t := r.FaceStartedAt.Add(FaceTimeout)
		f.ExpiresAt = &t
	}
	return f
}

// faceLive 报告个人实名此刻是否走刷脸。
func (h *handlers) faceLive(ctx context.Context) bool {
	return h.d.KYCFace != nil && h.d.KYCFace.Live(ctx)
}

// bjDayStart 是北京时间当天 0 点（UTC 表示）。
func bjDayStart(now time.Time) time.Time {
	t := now.In(bjLoc)
	return time.Date(t.Year(), t.Month(), t.Day(), 0, 0, 0, 0, bjLoc).UTC()
}

var bjLoc = time.FixedZone("CST", 8*3600)

// faceAttemptsToday 统计账号今天（北京时间）已发起的刷脸次数。
func faceAttemptsToday(ctx context.Context, q db.Querier, uid int64, now time.Time) (int, error) {
	var n int
	err := q.QueryRow(ctx, `SELECT count(*) FROM identity_verifications WHERE user_id = $1 AND face_started_at >= $2`, uid, bjDayStart(now)).Scan(&n)
	return n, err
}

// startFace 在提交事务之后调支付宝发起刷脸，记下 certify_id；失败 → 渠道不可用、转人工。返回跳转地址（失败时空）。
func (h *handlers) startFace(ctx context.Context, rec record, name, idNo string) string {
	ext := ids.Format(ids.IdentityVerify, rec.ID)
	now := h.now()
	st, err := h.d.KYCFace.StartFace(ctx, kycprovider.FaceRequest{RealName: name, IDNo: idNo, Ref: ext, Now: now})
	if err == nil && strings.TrimSpace(st.CertifyID) == "" {
		err = kycprovider.ErrFaceUnavailable
	}
	if err != nil {
		if h.d.Log != nil {
			h.d.Log.Warn("支付宝刷脸发起失败，转人工", "ref", ext, "err", err)
		}
		d := providerDetail{Provider: h.d.KYCFace.Name(), Called: true, Unavailable: true, Error: "支付宝身份验证暂不可用",
			Outcome: enum.ProviderResult(enum.ProviderNotCalled).Code(), Checks: []kycprovider.Check{}, Route: "manual", Reason: ManualUnavailable,
			Rule: ruleIndividual.Name, Version: ruleIndividual.Version, At: now}
		if _, uerr := h.d.DB.Exec(ctx, `UPDATE identity_verifications SET face_state = $2, manual_reason = $3, provider_detail = $4, updated_at = $5
			WHERE id = $1 AND status = $6 AND face_state = $7`, rec.ID, FaceUnavailable, ManualUnavailable, d.json(), now, enum.KYCPending, FacePending); uerr != nil && h.d.Log != nil {
			h.d.Log.Error("记录刷脸发起失败出错", "ref", ext, "err", uerr)
		}
		return ""
	}
	if _, err := h.d.DB.Exec(ctx, `UPDATE identity_verifications SET face_certify_id = $2, provider_ref = $2, updated_at = $3
		WHERE id = $1 AND face_state = $4`, rec.ID, st.CertifyID, now, FacePending); err != nil {
		if h.d.Log != nil {
			h.d.Log.Error("记录支付宝 certify_id 失败", "ref", ext, "err", err)
		}
		return ""
	}
	return st.URL
}

// faceStatusDTO 是 GET /api/console/account/kyc/face 的响应。
type faceStatusDTO struct {
	Status    enum.KYCStatus `json:"status"` // 记录状态：pending / approved / rejected …
	Face      *faceDTO       `json:"face"`
	URL       string         `json:"url,omitempty"` // 刷脸中时的跳转地址（电脑端做成二维码）
	Opinion   *string        `json:"opinion"`
	Remaining int            `json:"remaining_today"` // 今天还能发起几次
}

// faceStatus 返回最近一条记录的刷脸状态；刷脸中时顺便查一次支付宝（通过 → 自动实名；超时 → 未完成）。
func (h *handlers) faceStatus(w http.ResponseWriter, r *http.Request) error {
	uid, err := currentUser(r)
	if err != nil {
		return err
	}
	ctx := r.Context()
	rec, has, err := latestRecord(ctx, h.d.DB, uid, false)
	if err != nil {
		return err
	}
	if !has || rec.FaceState == nil {
		return httpx.NotFound("没有刷脸中的实名申请")
	}
	if *rec.FaceState == FacePending {
		if err := h.checkFace(ctx, rec); err != nil {
			return err
		}
		if rec, err = getRecord(ctx, h.d.DB, rec.ID, false); err != nil {
			return err
		}
	}
	out := faceStatusDTO{Status: enum.KYCStatus(rec.Status), Face: faceOf(rec), Opinion: rec.Opinion}
	if *rec.FaceState == FacePending && rec.FaceCertifyID != nil && h.d.KYCFace != nil {
		if u, err := h.d.KYCFace.FaceURL(ctx, *rec.FaceCertifyID); err == nil {
			out.URL = u
		}
	}
	n, err := faceAttemptsToday(ctx, h.d.DB, uid, h.now())
	if err != nil {
		return err
	}
	out.Remaining = max(0, FaceDailyMax-n)
	httpx.OK(w, out)
	return nil
}

// faceCancel：用户主动取消刷脸中的申请（填错了、不想刷了），记为未完成，可重新提交。
func (h *handlers) faceCancel(w http.ResponseWriter, r *http.Request) error {
	uid, err := currentUser(r)
	if err != nil {
		return err
	}
	ctx := r.Context()
	rec, has, err := latestRecord(ctx, h.d.DB, uid, false)
	if err != nil {
		return err
	}
	if !has || rec.FaceState == nil || *rec.FaceState != FacePending || rec.Status != enum.KYCPending {
		return httpx.Conflict("没有刷脸中的实名申请")
	}
	if err := h.finishFace(ctx, rec.ID, false, "已取消刷脸，可重新提交", "cancel"); err != nil {
		return err
	}
	httpx.OK(w, map[string]bool{"ok": true})
	return nil
}

// checkFace 查一次支付宝：通过 → finishFace(passed)；没通过且已过时限 → finishFace(未完成)；渠道出错 → 等下次再查（过了时限照样按未完成）。
func (h *handlers) checkFace(ctx context.Context, rec record) error {
	if rec.FaceState == nil || *rec.FaceState != FacePending || rec.Status != enum.KYCPending {
		return nil
	}
	now := h.now()
	timedOut := rec.FaceStartedAt == nil || now.Sub(*rec.FaceStartedAt) >= FaceTimeout
	passed := false
	if rec.FaceCertifyID != nil && h.d.KYCFace != nil {
		ok, err := h.d.KYCFace.QueryFace(ctx, *rec.FaceCertifyID)
		if err != nil && h.d.Log != nil {
			h.d.Log.Warn("查询支付宝刷脸结果失败", "ref", ids.Format(ids.IdentityVerify, rec.ID), "err", err)
		}
		passed = err == nil && ok
	}
	switch {
	case passed:
		return h.finishFace(ctx, rec.ID, true, "", "pass")
	case timedOut:
		return h.finishFace(ctx, rec.ID, false, "30 分钟内没有完成支付宝刷脸验证（或验证未通过），可重新提交", "timeout")
	}
	return nil
}

// finishFace 在一个事务里落刷脸结果。passed：与第三方核验一致同一套自动通过；否则驳回为「未完成」（系统驳回，可重新提交）。
// 只处理仍在审核中、刷脸中的记录（重复调用、已被处理的忽略，幂等）。
func (h *handlers) finishFace(ctx context.Context, id int64, passed bool, opinion, how string) error {
	var uid int64
	if err := h.d.DB.QueryRow(ctx, `SELECT user_id FROM identity_verifications WHERE id = $1`, id).Scan(&uid); err != nil {
		return err
	}
	now := h.now()
	ext := ids.Format(ids.IdentityVerify, id)
	return db.InTx(ctx, h.d.DB, func(tx pgx.Tx) error {
		if _, err := lockUser(ctx, tx, uid); err != nil {
			return err
		}
		rec, err := getRecord(ctx, tx, id, true)
		if err != nil {
			return err
		}
		if rec.Status != enum.KYCPending || rec.FaceState == nil || *rec.FaceState != FacePending {
			return nil
		}
		provider := "alipay_face"
		if h.d.KYCFace != nil {
			provider = h.d.KYCFace.Name()
		}
		if !passed {
			d := providerDetail{Provider: provider, Called: true, Outcome: enum.ProviderResult(enum.ProviderNotCalled).Code(), Checks: []kycprovider.Check{},
				Note: opinion, Route: "face", Reason: how, Rule: ruleIndividual.Name, Version: ruleIndividual.Version, At: now}
			if _, err := tx.Exec(ctx, `UPDATE identity_verifications SET status = $2, face_state = $3, opinion = $4, decided_at = $5, updated_at = $5,
				provider_detail = $6 WHERE id = $1`, id, enum.KYCRejected, FaceIncomplete, opinion, now, d.json()); err != nil {
				return err
			}
			if how != "cancel" {
				if _, err := notify.Send(ctx, tx, notify.Message{UserID: rec.UserID, Kind: notify.KindKYCRejected, Title: "实名认证未完成",
					Body: opinion + "。", Target: "/account?tab=kyc"}); err != nil {
					return err
				}
			}
			if err := event(ctx, tx, id, "reject", ptr16(enum.KYCPending), enum.KYCRejected, enum.ActorSystem, 0, "face_"+how, now); err != nil {
				return err
			}
			if _, err := syncSeller(ctx, tx, rec.UserID, now); err != nil {
				return err
			}
			return audit.Write(ctx, tx, audit.Entry{Action: "kyc.face_incomplete", ObjectType: "identity_verification", ObjectID: ext,
				After: map[string]any{"status": "rejected", "reason": how, "user_id": ids.Format(ids.User, rec.UserID)}})
		}
		checks := []kycprovider.Check{
			{Item: "name", Label: "姓名", Match: true, Submitted: MaskName(rec.RealName), Registered: MaskName(rec.RealName)},
			{Item: "id_no", Label: "身份证号", Match: true, Submitted: MaskIDTail(rec.IDNoTail), Registered: MaskIDTail(rec.IDNoTail)},
			{Item: "face", Label: "支付宝刷脸（本人）", Match: true},
		}
		d := providerDetail{Provider: provider, Called: true, Outcome: enum.ProviderResult(enum.ProviderPassed).Code(), Checks: checks,
			Note: "支付宝身份验证通过", Route: "auto", Rule: ruleIndividual.Name, Version: ruleIndividual.Version, At: now}
		dup, err := otherApprovedSameSubject(ctx, tx, rec.UserID, rec.Kind, rec.IDNoHash)
		if err != nil {
			return err
		}
		var mr any
		if dup {
			d.Route, d.Reason, mr = "manual", ManualDuplicate, ManualDuplicate // 同一主体已在其他账号实名：留给人工
		}
		if _, err := tx.Exec(ctx, `UPDATE identity_verifications SET face_state = $2, provider = $3, provider_result = $4, manual_reason = $5,
			provider_detail = $6, updated_at = $7 WHERE id = $1`, id, FacePassed, provider, enum.ProviderPassed, mr, d.json(), now); err != nil {
			return err
		}
		if err := event(ctx, tx, id, "provider_result", ptr16(enum.KYCPending), enum.KYCPending, enum.ActorSystem, 0,
			enum.ProviderResult(enum.ProviderPassed).Code(), now); err != nil {
			return err
		}
		if dup {
			return nil
		}
		rec.ProviderResult = enum.ProviderPassed
		if err := markApproved(ctx, tx, rec, 0, "支付宝身份验证通过（本人刷脸），系统自动通过", true, now); err != nil {
			return err
		}
		if err := event(ctx, tx, id, "approve", ptr16(enum.KYCPending), enum.KYCApproved, enum.ActorSystem, 0, "auto", now); err != nil {
			return err
		}
		if _, err := syncSeller(ctx, tx, rec.UserID, now); err != nil {
			return err
		}
		return h.autoApproved(ctx, tx, rec, d, now)
	})
}

// facePollBatch 是 kyc.face_poll 每轮最多处理的记录数。
const facePollBatch = 200

// FacePoll（kyc.face_poll）：补查刷脸中的记录（用户扫码后关了页面也能出结果），超过时限的记为未完成。返回处理（落了结果）的条数。
func FacePoll(ctx context.Context, d *app.Deps) (int, error) {
	h := &handlers{d: d}
	rows, err := d.DB.Query(ctx, `SELECT `+recordCols+` FROM identity_verifications WHERE face_state = $1 AND status = $2
		ORDER BY face_started_at LIMIT $3`, FacePending, enum.KYCPending, facePollBatch)
	if err != nil {
		return 0, err
	}
	var todo []record
	for rows.Next() {
		r, err := scanRecord(rows)
		if err != nil {
			rows.Close()
			return 0, err
		}
		todo = append(todo, r)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return 0, err
	}
	n := 0
	var firstErr error
	for _, r := range todo {
		if err := h.checkFace(ctx, r); err != nil {
			if firstErr == nil {
				firstErr = err
			}
			continue
		}
		var st int16
		if err := d.DB.QueryRow(ctx, `SELECT COALESCE(face_state, 0) FROM identity_verifications WHERE id = $1`, r.ID).Scan(&st); err == nil && st != FacePending {
			n++
		}
	}
	return n, firstErr
}
