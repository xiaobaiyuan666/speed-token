package asset

import (
	"context"
	"time"

	"speedtoken/server/internal/app"
	"speedtoken/server/internal/platform/enum"
	"speedtoken/server/internal/platform/ids"
	"speedtoken/server/internal/verification"
)

// 正在处理本轮暂停的任务。卖家可以重开页面查看进度，不必重复发起检测。
type recoveryTask struct {
	Kind   string `json:"kind"`
	Status string `json:"status"`
	ID     string `json:"id"`
}

// 仅返回归类后的结果。探针详情、上游报错和内部验真说明不出现在挂牌列表。
type recoveryResult struct {
	Kind       string    `json:"kind"`
	ID         string    `json:"id"`
	Result     string    `json:"result"`
	FinishedAt time.Time `json:"finished_at"`
}

func resumeResult(category string, state int16, connected bool) string {
	if connected {
		return "not_resumed"
	}
	switch category {
	case ErrCatAuth, ErrCatKey, ErrCatTimeout, ErrCatTLS, ErrCatUnreachable, ErrCatProxy, ErrCatUpstream:
		return category
	case ErrCatForbiddenIP, ErrCatNotFound, ErrCatRedirect:
		return "address"
	}
	if state == ProbeFailed {
		return "platform_error"
	}
	return "fail"
}

func reverifyResult(state, verdict int16, code string) string {
	switch verification.State(state) {
	case verification.StateFinished:
		switch verdict {
		case enum.VerdictPass, enum.VerdictFail, enum.VerdictGray:
			return enum.Verdict(verdict).Code()
		}
	case verification.StateCancelled:
		if code == "probe_budget" {
			return "budget"
		}
		return "canceled"
	}
	return "platform_error"
}

// fillRecovery 对当前页的暂停挂牌批量查进度，列表与资产详情使用同一组数据。
func fillRecovery(ctx context.Context, d *app.Deps, ls []*Listing, out []ListingDTO, sellerID int64) error {
	var paused []int64
	idx := make(map[int64]int)
	for i, l := range ls {
		if l.Status == enum.ListingPaused && l.PausedAt != nil {
			paused = append(paused, l.ID)
			idx[l.ID] = i
		}
	}
	if len(paused) == 0 {
		return nil
	}
	tracking, err := verification.AutoRetestsOf(ctx, d.DB, d.Settings, paused, nowOf(d))
	if err != nil {
		return err
	}
	for _, id := range paused {
		out[idx[id]].AutoRetest = tracking[id]
	}
	if sellerID == 0 {
		return nil
	}

	// 只认属于当前卖家、范围包含该挂牌、创建于本轮暂停后的任务。
	// 换 Key 的快速验真和日常抽检不代表恢复检测，不能据此屏蔽卖家操作。
	rows, err := d.DB.Query(ctx, `WITH paused AS (
		SELECT id,asset_id,seller_id,paused_at,pause_reason,paused_by FROM listings
		WHERE id=ANY($1) AND seller_id=$2 AND status=$3
	), tasks AS (
		SELECT l.id, l.paused_at,l.pause_reason,'resume' AS kind,t.id AS task_id,t.status,t.created_at,t.finished_at,
			t.status IN ($5,$6) AS active,coalesce(t.result->>'error_category','') AS code,0::smallint AS verdict,
			coalesce(t.result->>'connectivity'='pass',false) AS connected
		FROM paused l JOIN asset_probe_tasks t ON t.asset_id=l.asset_id AND t.seller_id=l.seller_id
		JOIN assets a ON a.id=l.asset_id AND a.seller_id=l.seller_id
		WHERE t.purpose=$4 AND (t.status IN ($5,$6) OR t.finished_at IS NOT NULL) AND l.id=ANY(t.listing_ids)
			AND t.resume_snapshot->(l.id::text)=`+resumeStampSQL+`
		UNION ALL
		SELECT l.id, l.paused_at,l.pause_reason,'reverify',r.id,r.state,r.created_at,r.finished_at,
			r.state IN ($8,$9),coalesce(r.error_code,''),coalesce(r.verdict,0),false
		FROM paused l JOIN verification_reports r ON r.listing_id=l.id
		JOIN assets a ON a.id=l.asset_id AND a.seller_id=l.seller_id
		WHERE a.current_version_id IS NOT DISTINCT FROM r.asset_version_id
			AND (r.recovery_reason IS NULL OR r.recovery_reason=l.pause_reason)
			AND r.scope=$7 AND ((r.state IN ($8,$9) AND r.finished_at IS NULL)
				OR (r.state NOT IN ($8,$9) AND r.finished_at>=l.paused_at)) AND r.created_at>=l.paused_at
			AND ((r.trigger=$10 AND (r.requested_by_type=$11 OR (r.requested_by_type=$12 AND r.requested_by=l.seller_id)))
			  OR (r.trigger=$13 AND r.requested_by_type=$14 AND r.note=$15))
	)
	SELECT DISTINCT ON(id) id,paused_at,pause_reason,kind,task_id,status,active,finished_at,code,verdict,connected
	FROM tasks ORDER BY id,active DESC,created_at DESC,task_id DESC`, paused, sellerID, enum.ListingPaused, ProbePurposeResume, ProbePending, ProbeRunning,
		verification.ScopeFull, verification.StateQueued, verification.StateRunning, enum.TriggerManual, enum.ActorStaff, enum.ActorUser,
		enum.TriggerSample, enum.ActorSystem, verification.AutoRetestNote)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var lid, tid int64
		var pausedAt time.Time
		var reason *string
		var state, verdict int16
		var active, connected bool
		var finished *time.Time
		var code string
		task := &recoveryTask{Status: "queued"}
		if err := rows.Scan(&lid, &pausedAt, &reason, &task.Kind, &tid, &state, &active, &finished, &code, &verdict, &connected); err != nil {
			return err
		}
		i, ok := idx[lid]
		if !ok || !ls[i].PausedAt.Equal(pausedAt) || reason == nil || ls[i].PauseReason == nil || *reason != *ls[i].PauseReason {
			continue
		}
		if task.Kind == "resume" {
			task.ID = ids.Format(ProbeTaskKind, tid)
			if state == ProbeRunning {
				task.Status = "running"
			}
		} else {
			task.ID = ids.Format(ids.VerifyReport, tid)
			task.Status = verification.State(state).Code()
		}
		if active {
			out[i].RecoveryTask = task
		} else if finished != nil {
			result := reverifyResult(state, verdict, code)
			if task.Kind == "resume" {
				result = resumeResult(code, state, connected)
			}
			out[i].RecoveryResult = &recoveryResult{Kind: task.Kind, ID: task.ID, Result: result, FinishedAt: finished.UTC()}
		}
	}
	return rows.Err()
}
