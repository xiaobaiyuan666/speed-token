package report

import (
	"context"
	"strings"
	"time"

	"speedtoken/server/internal/notify"
	"speedtoken/server/internal/platform/ids"
	"speedtoken/server/internal/platform/sellerpolicy"
)

// 平台自己（平台自营、托管账号）名下的上游平台发出的通知——上游余额不足、成本变动（含自动调价、待确认、
// 同步状态异常）、成本高于净收入（亏损提醒、亏损暂停）——原来只进托管账号的站内信。这里每分钟把最近的这几类站内信同时写成
// 员工通知「上游平台」（发给启用的超管：成本、倍率、利润只给超管看）并推群机器人；点开落到管理端「上游平台」页。
// 一条站内信对每个超管只写一次（去重键 upm:<站内信 ID>）；只看最近 upstreamNoteLookback 内的站内信，任务停摆超过这个时长的不补发。

const upstreamNoteLookback = 2 * time.Hour

// upstreamNoteKinds 是要同步给员工的站内信类型（notify.KindUpstream*）。
var upstreamNoteKinds = []int16{int16(notify.KindUpstreamCost), int16(notify.KindUpstreamBalance), int16(notify.KindUpstreamLoss)}

// UpstreamNoteTarget 是「上游平台」类员工通知与「上游待确认」待办的落点（管理端上游平台页，web/src/router/routes.ts）。
const UpstreamNoteTarget = "/admin/upstream-platforms"

func (n *staffNotifier) upstreamNotes(ctx context.Context, staff []staffMember, now time.Time) ([]staffNote, error) {
	var to []int64
	for _, s := range staff {
		if viewOf(s.role).super {
			to = append(to, s.id)
		}
	}
	if len(to) == 0 {
		return nil, nil
	}
	since := now.Add(-upstreamNoteLookback)
	// 先排除已给每个超管都写过员工通知的站内信，再 LIMIT（否则前 200 条都已写过时，后面的新站内信一直轮不到）
	done, err := n.upstreamNotesDone(ctx, to, since)
	if err != nil {
		return nil, err
	}
	rows, err := n.h.d.DB.Query(ctx, `SELECT m.id, m.kind, m.title, m.body FROM messages m
		WHERE m.kind = ANY($1) AND m.created_at >= $2 AND m.id <> ALL($3) AND `+sellerpolicy.PlatformOwnedSQL("m.user_id")+`
		ORDER BY m.created_at, m.id LIMIT 200`, upstreamNoteKinds, since, done)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []staffNote
	for rows.Next() {
		var id int64
		var kind int16
		var title, body string
		if err := rows.Scan(&id, &kind, &title, &body); err != nil {
			return nil, err
		}
		dedupe := "upm:" + ids.Format(ids.Message, id)
		for _, sid := range to {
			out = append(out, staffNote{staff: sid, kind: "upstream", title: "上游平台：" + title, body: body, target: UpstreamNoteTarget, dedupe: dedupe})
		}
	}
	return out, rows.Err()
}

// upstreamNotesDone 返回 since 之后已给 to 里每个超管都写过员工通知（去重键 upm:<站内信 ID>）的站内信 ID。
// 员工通知写在站内信之后，created_at 不早于站内信，按 since 过滤不会漏。
func (n *staffNotifier) upstreamNotesDone(ctx context.Context, to []int64, since time.Time) ([]int64, error) {
	rows, err := n.h.d.DB.Query(ctx, `SELECT dedupe_key FROM staff_notifications
		WHERE kind = 'upstream' AND staff_id = ANY($1) AND created_at >= $2 AND starts_with(dedupe_key, 'upm:')
		GROUP BY dedupe_key HAVING count(DISTINCT staff_id) >= $3`, to, since, len(to))
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []int64{}
	for rows.Next() {
		var key string
		if err := rows.Scan(&key); err != nil {
			return nil, err
		}
		if id, err := ids.Parse(ids.Message, strings.TrimPrefix(key, "upm:")); err == nil {
			out = append(out, id)
		}
	}
	return out, rows.Err()
}
