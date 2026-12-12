package contentsafety

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"

	"speedtoken/server/internal/apikey"
	"speedtoken/server/internal/automation"
	"speedtoken/server/internal/notify"
	"speedtoken/server/internal/platform/clock"
	"speedtoken/server/internal/platform/db"
	"speedtoken/server/internal/platform/enum"
	"speedtoken/server/internal/platform/httpx"
	"speedtoken/server/internal/platform/ids"
	"speedtoken/server/internal/platform/settings"
	"speedtoken/server/internal/risk/riskcore"
)

// ruleAutoDisableKey 是重复命中自动停用 Key（系统自动动作有独立开关、记规则名与版本、
// 对用户不利的结论可申请人工复核）。内置规则，没有开关（原 auto_content_safety_disable_key 已删除）。
var ruleAutoDisableKey = automation.Define(automation.Rule{Name: "content_safety.disable_key", Version: 1,
	Desc: "同一 Key 在统计窗口内内容安全重复命中达到次数上限的，系统自动停用该 Key（冻结账号仍由人工处理）。", Label: "内容安全重复命中自动停用 Key", Adverse: true})

// evidenceMaxHits 是风控事件证据里最多列的命中记录 ID 数。
const evidenceMaxHits = 20

// escalate 是重复命中升级，在命中行提交之后单独一个事务里做（见 Record）：
//
//  1. 按用户取事务级 advisory lock（同一用户并发命中排队；命中行都已提交，后一个一定能看到前一个）；
//  2. 统计该用户 content_safety_repeat_window_hours 内、截至现在的命中（按买家请求 ID 去重：一次请求只算一次；
//     不按本条的 created_at 截止——并发时 created_at 先后与拿锁先后可能相反，截止会让两条互相看不见）；
//  3. 达到 content_safety_repeat_max 时：该用户已有待处理的内容安全事件就复用它（只把事件 ID 写回新行）；没有才新建 L3 风控事件
//     （RuleContentSafety、主体用户、动作拦截 Key = L3 须人工结论；去重键带本条命中 ID，已结论或关闭的事件不会吞掉之后的升级），
//     证据只放命中记录 ID 与次数；
//  4. 这条命中有 Key 时平台停用该 Key（内置，没有开关）（apikey.PlatformLock，买家不能自行重新启用）、
//     记系统自动动作、在事件证据里记 key_disabled、发站内信（写原因与人工复核入口，不引用命中原文）。
//
// 系统停用了 Key 的，事件以「系统已停用 Key」关闭（closeAfterDisable），不进待办；没停用成（命中没有 Key、Key 已删除）的、
// 以及停用之后 7 天内该用户在另一个 Key 上再次达到阈值的，留在风控待办，由人决定是否冻结账号（冻结只由人做）。
func (s *Store) escalate(ctx context.Context, tx pgx.Tx, h *Hit) error {
	cs := settings.DefaultContentSafety()
	if s.settings != nil {
		cs = s.settings.ContentSafety(ctx)
	}
	if cs.RepeatMax <= 0 {
		return nil
	}
	if _, err := tx.Exec(ctx, `SELECT pg_advisory_xact_lock(hashtext($1))`, fmt.Sprintf("content_safety:user:%d", h.UserID)); err != nil {
		return err
	}
	since := h.CreatedAt.Add(-cs.RepeatWindow)
	var count int64
	if err := tx.QueryRow(ctx, `SELECT count(DISTINCT request_id) FROM content_hits WHERE user_id = $1 AND created_at > $2`,
		h.UserID, since).Scan(&count); err != nil {
		return err
	}
	if count < int64(cs.RepeatMax) {
		return nil
	}
	rows, err := tx.Query(ctx, `SELECT id FROM content_hits WHERE user_id = $1 AND created_at > $2
		ORDER BY created_at DESC, id DESC LIMIT $3`, h.UserID, since, evidenceMaxHits)
	if err != nil {
		return err
	}
	hitIDs := []string{}
	for rows.Next() {
		var id int64
		if err := rows.Scan(&id); err != nil {
			rows.Close()
			return err
		}
		hitIDs = append(hitIDs, ids.Format(ids.ContentHit, id))
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return err
	}
	day := h.CreatedAt.In(clock.Shanghai).Format("20060102")
	var eventID int64
	// 这条命中的 Key 已被平台停用（系统按本规则停用后，在途请求又命中）——处置已做过，挂到该用户最近一条内容安全事件上，不另建事件
	if h.APIKeyID != 0 {
		err = tx.QueryRow(ctx, `SELECT e.id FROM risk_events e, api_keys k WHERE k.id = $4 AND k.platform_locked_at IS NOT NULL
			AND e.rule_code = $1 AND e.subject_type = $2 AND e.subject_id = $3 AND e.evidence->>'disabled_key_id' = $5
			ORDER BY e.created_at DESC, e.id DESC LIMIT 1`, riskcore.RuleContentSafety, enum.SubjectUser, h.UserID, h.APIKeyID,
			ids.Format(ids.APIKey, h.APIKeyID)).Scan(&eventID)
		if err == nil {
			if _, err := tx.Exec(ctx, `UPDATE content_hits SET risk_event_id = $2 WHERE id = $1`, h.ID, eventID); err != nil {
				return err
			}
			h.RiskEventID = eventID
			return nil
		}
		if !db.IsNoRows(err) {
			return err
		}
	}
	err = tx.QueryRow(ctx, `SELECT id FROM risk_events WHERE rule_code = $1 AND subject_type = $2 AND subject_id = $3 AND status = $4
		ORDER BY created_at DESC, id DESC LIMIT 1`, riskcore.RuleContentSafety, enum.SubjectUser, h.UserID, enum.RiskPending).Scan(&eventID)
	if db.IsNoRows(err) {
		eventID, _, err = riskcore.RecordEvent(ctx, tx, riskcore.Event{RuleCode: riskcore.RuleContentSafety, SubjectType: enum.SubjectUser,
			SubjectID: h.UserID, Action: enum.RiskBlockKey, DedupeKey: fmt.Sprintf("user:%d:%s:%s", h.UserID, day, ids.Format(ids.ContentHit, h.ID)),
			Evidence: map[string]any{"hit_ids": hitIDs, "count": count, "window_hours": int(cs.RepeatWindow / time.Hour), "repeat_max": cs.RepeatMax,
				"key_disabled": false}})
	}
	if err != nil {
		return err
	}
	if _, err := tx.Exec(ctx, `UPDATE content_hits SET risk_event_id = $2 WHERE id = $1`, h.ID, eventID); err != nil {
		return err
	}
	h.RiskEventID = eventID
	if h.APIKeyID == 0 {
		return nil
	}
	now := s.now()
	disabled, err := autoDisableKey(ctx, tx, h, eventID, count, cs, day, now)
	if err != nil || !disabled {
		return err
	}
	return closeAfterDisable(ctx, tx, h, eventID, now)
}

// repeatAfterDisableDays：停用之后这么多天内，该用户在另一个 Key 上又达到阈值的，事件不自动关闭（内置的例外，由人决定是否冻结账号）。
const repeatAfterDisableDays = 7

// closeAfterDisable 是系统停用 Key 之后关闭风控事件：处置已经做完（停用可撤销、用户可申请人工复核），事件以
// 「系统已停用 Key」关闭，不进待办；停用之后 7 天内该用户在另一个 Key 上再次达到阈值的不关，留在风控待办由人决定是否冻结账号。
func closeAfterDisable(ctx context.Context, tx pgx.Tx, h *Hit, eventID int64, now time.Time) error {
	keyExt := ids.Format(ids.APIKey, h.APIKeyID)
	var again bool
	if err := tx.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM auto_actions WHERE rule = $1 AND outcome = $2 AND user_id = $3 AND object_id <> $4
		AND created_at > $5)`, ruleAutoDisableKey.Name, automation.OutcomeDone, h.UserID, keyExt,
		now.AddDate(0, 0, -repeatAfterDisableDays)).Scan(&again); err != nil {
		return err
	}
	if again {
		_, err := tx.Exec(ctx, `UPDATE risk_events SET evidence = evidence || jsonb_build_object('repeat_after_disable', true) WHERE id = $1`, eventID)
		return err
	}
	_, err := tx.Exec(ctx, `UPDATE risk_events SET status = $2, review_note = $3, reviewed_at = $4, auto_rule = $5, updated_at = $4
		WHERE id = $1 AND status = $6`, eventID, enum.RiskConfirmed, "系统已停用 Key（"+keyExt+"）", now, ruleAutoDisableKey.Name, enum.RiskPending)
	return err
}

// autoDisableKey 是重复命中后的系统自动停用（PlatformLock 幂等：已停用的不重复记动作、不重复发信）。返回这次是否停用了 Key。
func autoDisableKey(ctx context.Context, tx pgx.Tx, h *Hit, eventID, count int64, cs settings.ContentSafety, day string, now time.Time) (bool, error) {
	evt := ids.Format(ids.RiskEvent, eventID)
	keyExt := ids.Format(ids.APIKey, h.APIKeyID)
	uid, name, prefix, tail, changed, err := apikey.PlatformLock(ctx, tx, h.APIKeyID, "内容安全重复命中自动停用（风控事件 "+evt+"）")
	if e := (*httpx.Error)(nil); errors.As(err, &e) && (e.Code == httpx.CodeConflict || e.Code == httpx.CodeNotFound) {
		return false, nil // Key 已被买家删除：没有可停用的，命中与风控事件照常记
	}
	if err != nil || !changed {
		return false, err
	}
	// 事件的「系统处置」按实际做了什么显示（Key 已删除等没停用成的只记事件）
	if _, err := tx.Exec(ctx, `UPDATE risk_events SET evidence = evidence || jsonb_build_object('key_disabled', true, 'disabled_key_id', $2::text)
		WHERE id = $1`, eventID, keyExt); err != nil {
		return false, err
	}
	hours := int(cs.RepeatWindow / time.Hour)
	if _, err := automation.Done(ctx, tx, automation.Action{Rule: ruleAutoDisableKey, ObjectType: "api_key", ObjectID: keyExt, UserID: uid,
		AuditAction: "api_key.auto_disable",
		Basis: map[string]any{"hit_count": count, "window_hours": hours,
			"repeat_max": cs.RepeatMax, "risk_event_id": evt, "hit_id": ids.Format(ids.ContentHit, h.ID)},
		Before: map[string]any{"status": "enabled"}, After: map[string]any{"status": "disabled"}}, now); err != nil {
		return false, err
	}
	m := automation.WithReviewEntry(notify.Message{UserID: uid, Kind: notify.KindContentSafety, Title: "API Key 已因内容安全重复命中被停用",
		Body: fmt.Sprintf("您的 API Key「%s」（%s…%s）在 %d 小时内有 %d 次请求未通过内容安全检查，平台已按规则自动停用该 API Key，平台停用的 API Key 不可自行重新启用。"+
			"命中内容不在消息里展示；对应请求在「用量明细」里标为「内容安全拦截」，可按请求 ID 查看。", name, prefix, tail, hours, count),
		DedupeKey: "cs_disable:" + keyExt + ":" + day}, "api_key", keyExt)
	if _, err = notify.Send(ctx, tx, m); err != nil {
		return false, err
	}
	return true, nil
}
