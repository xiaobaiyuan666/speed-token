package notify

import (
	"context"
	"encoding/json"
	"errors"
	"os"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"speedtoken/server/internal/app"
	"speedtoken/server/internal/platform/auth"
	"speedtoken/server/internal/platform/chancfg"
	"speedtoken/server/internal/platform/chancfg/chanbuild"
	"speedtoken/server/internal/platform/config"
	"speedtoken/server/internal/platform/db"
	"speedtoken/server/internal/platform/enum"
	"speedtoken/server/internal/platform/outbox"
)

const TaskSMS = "notify.sms"

// 同类事件合用无变量模板，每位用户每类每小时最多发一条。
var smsKinds = map[Kind]string{
	KindBalanceAlert: "balance",
	KindKeyQuotaOut:  "quota", KindKeyQuotaLow: "quota",
	KindKeyPeriodLow: "quota", KindKeyPeriodOut: "quota",
	KindProjectBudgetLow: "quota", KindProjectBudgetOut: "quota",
	KindStatementReady: "statement", KindStatementRemind: "statement",
}

type noticeSender interface {
	SendNotice(ctx context.Context, phone, template string) error
}
type smsChannel struct {
	sender    noticeSender
	templates map[string]string
}

func (c smsChannel) available(k Kind) bool {
	return c.sender != nil && smsKinds[k] != "" && c.templates[smsKinds[k]] != ""
}

// 只使用后台明确配置的业务模板。开发环境与验证码环境变量均不会触发业务短信。
func smsFromChannels(ctx context.Context, d *app.Deps) smsChannel {
	if d.Channels == nil || d.Config == nil || d.Config.Env != config.EnvProd {
		return smsChannel{}
	}
	c, err := d.Channels.Load(ctx, chancfg.SMS)
	if err != nil || !c.Enabled || len(c.Problems) > 0 {
		return smsChannel{}
	}
	templates := map[string]string{}
	for _, category := range []string{"balance", "quota", "statement"} {
		if code := c.Get("notice_" + category); code != "" {
			templates[category] = code
		}
	}
	if len(templates) == 0 {
		return smsChannel{}
	}
	s, err := chanbuild.SMS(c, chanbuild.EnvFrom(os.Getenv, d.Log))
	if err != nil {
		return smsChannel{}
	}
	return smsChannel{sender: s, templates: templates}
}

func smsHandler(d *app.Deps) outbox.Handler {
	if d.DB == nil {
		return nil
	}
	return func(ctx context.Context, t outbox.Task) error {
		return deliverSMS(ctx, d.DB, t, smsFromChannels(ctx, d))
	}
}

func deliverSMS(ctx context.Context, q *pgxpool.Pool, t outbox.Task, c smsChannel) error {
	var p struct {
		MessageID int64 `json:"message_id"`
	}
	if json.Unmarshal(t.Payload, &p) != nil || p.MessageID <= 0 {
		return outbox.Permanent(errors.New("notify.sms: 无效站内信编号"))
	}
	var uid int64
	var kind int16
	var phone string
	// 发送前重查订阅、账户状态与时效，重放队列不能发给已经退订的人。
	err := q.QueryRow(ctx, `SELECT u.id,m.kind,u.phone FROM messages m JOIN users u ON u.id=m.user_id
        WHERE m.id=$1 AND u.status=$2 AND m.created_at > now()-interval '1 hour'`, p.MessageID, enum.UserActive).Scan(&uid, &kind, &phone)
	if db.IsNoRows(err) {
		return nil
	}
	if err != nil {
		return err
	}
	k := Kind(kind)
	if !c.available(k) {
		return nil
	}
	if n, err := auth.NormalizePhone(phone); err != nil || n != phone {
		return nil
	}
	// 同一用户的并发任务先在独立事务中串行占位。调用渠道前提交，不在事务中等待网络。
	category := smsKinds[k]
	claimed, err := claimSMS(ctx, q, p.MessageID, uid, phone, k)
	if err != nil || !claimed {
		return err
	}
	sendErr := c.sender.SendNotice(ctx, phone, c.templates[category])
	status := "accepted"
	if sendErr != nil {
		status = "unconfirmed"
	}
	if _, err = q.Exec(ctx, `UPDATE sms_deliveries SET status=$2 WHERE message_id=$1`, p.MessageID, status); err != nil {
		return outbox.Permanent(errors.New("notify.sms: 受理结果未写入，请核对渠道记录"))
	}
	if sendErr != nil {
		return outbox.Permanent(errors.New("notify.sms: 渠道未确认受理，为避免重复发送不自动重试"))
	}
	return nil
}

func claimSMS(ctx context.Context, pool *pgxpool.Pool, msgID, uid int64, phone string, k Kind) (bool, error) {
	category := smsKinds[k]
	claimed := false
	err := db.InTx(ctx, pool, func(tx pgx.Tx) error {
		var valid bool
		err := tx.QueryRow(ctx, `SELECT phone=$2 AND status=$3 FROM users WHERE id=$1 FOR UPDATE`, uid, phone, enum.UserActive).Scan(&valid)
		if db.IsNoRows(err) {
			return nil
		}
		if err != nil || !valid {
			return err
		}
		pref, err := loadPrefs(ctx, tx, uid)
		if err != nil || !pref[k.Code()].SMS {
			return err
		}
		tag, err := tx.Exec(ctx, `INSERT INTO sms_deliveries(message_id,user_id,category)
            SELECT $1,$2,$3 WHERE NOT EXISTS (
                SELECT 1 FROM sms_deliveries WHERE user_id=$2 AND category=$3 AND reserved_at>now()-interval '1 hour'
            ) ON CONFLICT DO NOTHING`, msgID, uid, category)
		claimed = tag.RowsAffected() == 1
		return err
	})
	return claimed, err
}
