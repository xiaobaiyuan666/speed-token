package risk

import (
	"context"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"

	"speedtoken/server/internal/automation"
	"speedtoken/server/internal/notify"
	"speedtoken/server/internal/platform/clock"
	"speedtoken/server/internal/platform/db"
	"speedtoken/server/internal/platform/enum"
	"speedtoken/server/internal/platform/ids"
	"speedtoken/server/internal/risk/riskcore"
)

const spikeWindow = time.Hour

var (
	ruleSpikeLimit = automation.Define(automation.Rule{Name: "risk.key_spike_limit", Version: 1, Adverse: true,
		Label: "消费突增临时限速", Desc: "单 Key 消费突增时，按风险设置限制一小时内的每分钟请求数。同一事件不续期，反复出现交人工复核。"})
	ruleSpikeRestore = automation.Define(automation.Rule{Name: "risk.key_spike_restore", Version: 1,
		Label: "消费突增临时限速结束", Desc: "到期或关闭策略后移除临时上限，保留用户设置和停用状态。"})
)

// 告警、可能的限速及通知在一个事务内。已发告警后才启用策略时允许升级，同一事件最多限速一次。
func (s *Service) recordSpike(ctx context.Context, now time.Time, key, rpm int64, evidence map[string]any) (bool, error) {
	var created bool
	err := db.InTx(ctx, s.DB, func(tx pgx.Tx) error {
		id, fresh, err := riskcore.RecordEvent(ctx, tx, riskcore.Event{
			RuleCode: riskcore.RuleKeySpike, SubjectType: enum.SubjectKey, SubjectID: key, Action: enum.RiskAlert,
			DedupeKey: fmt.Sprintf("%d:%s", key, now.Format("2006010215")), Evidence: evidence})
		if err != nil {
			return err
		}
		created = fresh
		if rpm > 0 {
			limited, err := s.limitSpike(ctx, tx, now, key, id, rpm, evidence)
			if err != nil || limited {
				return err
			}
		}
		if fresh {
			_, err = keySpikeNotice(ctx, tx, id, key)
		}
		return err
	})
	return created, err
}

func (s *Service) limitSpike(ctx context.Context, tx pgx.Tx, now time.Time, key, id, rpm int64, evidence map[string]any) (bool, error) {
	var pending bool
	if err := tx.QueryRow(ctx, `SELECT status=$2 AND auto_repeat_at IS NULL AND NOT (evidence ? 'temporary_rpm')
        FROM risk_events WHERE id=$1 FOR UPDATE`, id, enum.RiskPending).Scan(&pending); err != nil || !pending {
		return false, err
	}
	// 停用优先。锁住 Key，再检查是否已有窗口，防止跨小时的两轮扫描重复处理。
	var uid int64
	var name string
	err := tx.QueryRow(ctx, `SELECT user_id,name FROM api_keys WHERE id=$1 AND status=$2 AND (expires_at IS NULL OR expires_at>$3) FOR UPDATE`, key, enum.KeyEnabled, now).Scan(&uid, &name)
	if db.IsNoRows(err) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	var active bool
	if err := tx.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM api_key_spike_limits WHERE api_key_id=$1)`, key).Scan(&active); err != nil || active {
		return false, err
	}

	ref := ids.Format(ids.APIKey, key)
	event := ids.Format(ids.RiskEvent, id)
	until := now.Add(spikeWindow)
	act := automation.Action{Rule: ruleSpikeLimit, ObjectType: "api_key", ObjectID: ref, RepeatKey: ref, UserID: uid, AuditAction: "api_key.spike_limit",
		Basis: map[string]any{"event": event, "usage": evidence, "rpm": rpm, "expires_at": until}}
	info, err := automation.Repeated(ctx, tx, s.Settings, act.Rule, ref, now)
	if err != nil {
		return false, err
	}
	if info.Over() {
		if _, err = tx.Exec(ctx, `UPDATE risk_events SET auto_repeat_at=$2, updated_at=$2 WHERE id=$1`, id, now); err != nil {
			return false, err
		}
		return false, automation.Escalate(ctx, tx, act, info, now)
	}
	if _, err = tx.Exec(ctx, `INSERT INTO api_key_spike_limits(api_key_id,event_id,rpm,expires_at) VALUES($1,$2,$3,$4)`, key, id, rpm, until); err != nil {
		return false, err
	}
	if _, err = automation.Done(ctx, tx, act, now); err != nil {
		return false, err
	}
	if _, err = notify.Send(ctx, tx, notify.Message{UserID: uid, Kind: notify.KindKeySpike, Title: "API Key 消费突增，已临时限速",
		Body:   fmt.Sprintf("您的 API Key「%s」近 10 分钟消费明显高于平时。北京时间 %s 前，每分钟最多请求 %d 次。平台或自行设置的上限更低时按较低值执行。若非本人使用，请立即停用该 Key。", name, until.In(clock.Shanghai).Format("2006-01-02 15:04:05"), rpm),
		Target: "/buy/keys", DedupeKey: "spike-limit:" + event}); err != nil {
		return false, err
	}
	_, err = tx.Exec(ctx, `UPDATE risk_events SET evidence=evidence || jsonb_build_object('temporary_rpm',$2::int,'rpm_expires_at',$3::timestamptz,'owner_notified_at',$4::timestamptz) WHERE id=$1`, id, rpm, until, now)
	return err == nil, err
}

// 网关按 expires_at 即时恢复。定时任务只负责清理与通知，每轮最多 200 条，事务失败留待下轮。
func (s *Service) restoreSpikeLimits(ctx context.Context, now time.Time, disabled bool) error {
	return db.InTx(ctx, s.DB, func(tx pgx.Tx) error {
		rows, err := tx.Query(ctx, `SELECT l.api_key_id,l.event_id,l.rpm,l.expires_at,k.user_id,k.name
            FROM api_key_spike_limits l JOIN api_keys k ON k.id=l.api_key_id
            WHERE $2 OR l.expires_at <= $1 ORDER BY l.expires_at,l.api_key_id LIMIT 200 FOR UPDATE OF l SKIP LOCKED`, now, disabled)
		if err != nil {
			return err
		}
		type item struct {
			key, event, rpm int64
			until           time.Time
			uid             int64
			name            string
		}
		var due []item
		for rows.Next() {
			var i item
			if err := rows.Scan(&i.key, &i.event, &i.rpm, &i.until, &i.uid, &i.name); err != nil {
				rows.Close()
				return err
			}
			due = append(due, i)
		}
		rows.Close()
		if err := rows.Err(); err != nil {
			return err
		}
		for _, i := range due {
			if _, err = tx.Exec(ctx, `DELETE FROM api_key_spike_limits WHERE api_key_id=$1`, i.key); err != nil {
				return err
			}
			event := ids.Format(ids.RiskEvent, i.event)
			act := automation.Action{Rule: ruleSpikeRestore, ObjectType: "api_key", ObjectID: ids.Format(ids.APIKey, i.key), UserID: i.uid, AuditAction: "api_key.spike_restore",
				Basis: map[string]any{"event": event, "rpm": i.rpm, "expires_at": i.until, "policy_disabled": disabled}}
			if _, err = automation.Done(ctx, tx, act, now); err != nil {
				return err
			}
			if _, err = notify.Send(ctx, tx, notify.Message{UserID: i.uid, Kind: notify.KindKeySpike, Title: "API Key 临时限速已结束",
				Body:   fmt.Sprintf("您的 API Key「%s」因消费突增触发的临时限速已结束。平台限额、您设置的限额和 Key 启停状态保持不变。", i.name),
				Target: "/buy/keys", DedupeKey: "spike-restore:" + event}); err != nil {
				return err
			}
		}
		return nil
	})
}
