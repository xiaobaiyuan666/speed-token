package notify

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"strings"
	"time"

	"speedtoken/server/internal/app"
	"speedtoken/server/internal/platform/db"
	"speedtoken/server/internal/platform/enum"
	"speedtoken/server/internal/platform/ids"
	"speedtoken/server/internal/platform/outbox"
)

// 邮件通知可由用户选择，站内信始终发送。
//
//   - 只有 emailKinds 里的事件发邮件：余额预警、Key 额度用尽 / 将用尽、在用挂牌涨价或下架、对账单待确认（生成与提醒）。
//     其余事件的邮件开关不显示（email_available=false），存量开关保留在库里但不发。
//   - Send 在调用方事务里写站内信；用户为该事件打开了邮件开关时，同一事务入队 outbox 任务 notify.email（object_id = msg_xxx，
//     与站内信原子提交，回滚则不发）。worker 领取后读站内信与用户绑定的邮箱（users.email，仅作通知绑定）现取现发，
//     发送前再查一次开关（用户可能已关掉）；失败按 outbox 指数退避重试（上限 8 次），用完进入 failed 由管理端人工重试。
//   - 发送方是适配器 EmailSender：开发 / 测试环境默认 DevEmail（写 email_dev_inbox 表与一行脱敏日志，不对外发请求）；
//     生产 ST_EMAIL_PROVIDER=aliyun 用阿里云邮件推送 SingleSendMail（aliyundm.go）；生产未配置时 noneEmail（记「渠道未配置」跳过）。
//   - email_deliveries 每条站内信一行（message_id 唯一），只存脱敏收件地址与标题；邮件正文与站内信相同（站内信本身不含上游原文、Key、证件号）。

// TaskEmail 是 outbox 任务种类（engine_sync_tasks.kind）。
const TaskEmail = "notify.email"

// email_deliveries.status
const (
	EmailSent    int16 = 1
	EmailSkipped int16 = 2
	EmailFailed  int16 = 3
)

// emailKinds 是会发邮件的事件。
var emailKinds = map[Kind]bool{
	KindBalanceAlert:      true,
	KindKeyQuotaOut:       true,
	KindKeyQuotaLow:       true,
	KindListingRaiseBuyer: true,
	KindListingGoneBuyer:  true,
	KindStatementReady:    true,
	KindStatementRemind:   true,
	// Key 周期额度预警 / 用尽
	KindKeyPeriodLow: true,
	KindKeyPeriodOut: true,
	// 项目预算预警 / 用尽
	KindProjectBudgetLow: true,
	KindProjectBudgetOut: true,
}

// EmailAvailable 表示该事件有邮件渠道。
func (k Kind) EmailAvailable() bool { return emailKinds[k] }

// EmailMsg 是一封待发邮件（纯文本）。
type EmailMsg struct {
	To        string
	Subject   string
	Text      string
	MessageID int64 // 站内信 ID，渠道侧幂等 / 追踪用
}

// EmailSender 是邮件发送适配器。返回的 ref 是渠道回执号（可空）。
type EmailSender interface {
	Name() string
	SendEmail(ctx context.Context, m EmailMsg) (ref string, err error)
}

// ErrEmailPermanent 包装不可重试的发送错误（地址被拒、参数错误）。
type ErrEmailPermanent struct{ Err error }

func (e ErrEmailPermanent) Error() string { return e.Err.Error() }
func (e ErrEmailPermanent) Unwrap() error { return e.Err }

// DevEmail 是开发 / 测试环境的假发件：写 email_dev_inbox，日志只打脱敏地址。
type DevEmail struct {
	Q   db.Querier
	Log *slog.Logger
}

func (d DevEmail) Name() string { return "dev" }

func (d DevEmail) SendEmail(ctx context.Context, m EmailMsg) (string, error) {
	id := ids.New()
	if d.Q != nil {
		if _, err := d.Q.Exec(ctx, `INSERT INTO email_dev_inbox (id, message_id, to_addr, subject, body) VALUES ($1, $2, $3, $4, $5)`,
			id, m.MessageID, m.To, m.Subject, m.Text); err != nil {
			return "", err
		}
	}
	if d.Log != nil {
		d.Log.Info("notify.email（开发假发件，未对外发送）", "to", MaskEmail(m.To), "subject", m.Subject)
	}
	return fmt.Sprintf("dev-%d", id), nil
}

// noneEmail：生产没有配置邮件渠道时使用，一律跳过（不报错，不重试）。
type noneEmail struct{}

func (noneEmail) Name() string { return "none" }
func (noneEmail) SendEmail(context.Context, EmailMsg) (string, error) {
	return "", errEmailUnconfigured
}

var errEmailUnconfigured = errors.New("邮件渠道未配置")

// EmailSenderFromEnv 按环境变量选发件适配器：ST_EMAIL_PROVIDER = aliyun 用阿里云邮件推送；
// 为空时开发 / 测试环境用 DevEmail、生产不发（noneEmail）；其他取值返回错误。
func EmailSenderFromEnv(d *app.Deps, env func(string) string) (EmailSender, error) {
	if env == nil {
		env = os.Getenv
	}
	switch p := strings.TrimSpace(env("ST_EMAIL_PROVIDER")); p {
	case "aliyun":
		cfg, err := AliyunDMConfigFromEnv(env)
		if err != nil {
			return nil, err
		}
		return NewAliyunDM(cfg)
	case "":
		if d != nil && d.Config != nil && !d.Config.IsDev() {
			return noneEmail{}, nil
		}
		var log *slog.Logger
		if d != nil {
			log = d.Log
		}
		var q db.Querier
		if d != nil && d.DB != nil {
			q = d.DB
		}
		return DevEmail{Q: q, Log: log}, nil
	case "none":
		return noneEmail{}, nil
	default:
		return nil, fmt.Errorf("notify: ST_EMAIL_PROVIDER=%q 只接受 aliyun、none 或留空", p)
	}
}

// MaskEmail 脱敏：保留首字符与域名（a***@example.com）。
func MaskEmail(s string) string {
	at := strings.LastIndex(s, "@")
	if at <= 0 {
		if s == "" {
			return ""
		}
		return "***"
	}
	r := []rune(s[:at])
	return string(r[0]) + "***" + s[at:]
}

// enqueueEmail 在 Send 的同一事务里按用户开关入队邮件任务。
func enqueueEmail(ctx context.Context, q db.Querier, msgID, userID int64, k Kind) error {
	if !emailKinds[k] {
		return nil
	}
	on, err := EmailEnabled(ctx, q, userID, k)
	if err != nil || !on {
		return err
	}
	payload, _ := json.Marshal(map[string]int64{"message_id": msgID})
	_, err = outbox.Enqueue(ctx, q, outbox.Task{Kind: TaskEmail, ObjectID: ids.Format(ids.Message, msgID), ObjectVersion: 1, Payload: payload})
	return err
}

// emailWorker 是 notify.email 的处理函数。
type emailWorker struct {
	q      db.Querier
	sender EmailSender
	now    func() time.Time
	web    string // ST_PUBLIC_WEB_BASE：邮件里「查看详情」的站点地址，空则只写站内路径
}

func (w *emailWorker) handle(ctx context.Context, t outbox.Task) error {
	var p struct {
		MessageID int64 `json:"message_id"`
	}
	if err := json.Unmarshal(t.Payload, &p); err != nil || p.MessageID == 0 {
		return outbox.Permanent(errors.New("notify.email: payload 缺 message_id"))
	}
	var uid int64
	var kind int16
	var title, body string
	var target *string
	err := w.q.QueryRow(ctx, `SELECT user_id, kind, title, body, target FROM messages WHERE id = $1`, p.MessageID).
		Scan(&uid, &kind, &title, &body, &target)
	if db.IsNoRows(err) {
		return outbox.Permanent(errors.New("notify.email: 站内信不存在"))
	}
	if err != nil {
		return err
	}
	var done bool
	if err := w.q.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM email_deliveries WHERE message_id = $1 AND status IN ($2, $3))`,
		p.MessageID, EmailSent, EmailSkipped).Scan(&done); err != nil {
		return err
	}
	if done {
		return nil // 幂等：已发或已判定跳过
	}
	k := Kind(kind)
	subject := clip("【SpeedToken】"+title, 120)
	var email *string
	var status int16
	if err := w.q.QueryRow(ctx, `SELECT email, status FROM users WHERE id = $1`, uid).Scan(&email, &status); err != nil {
		if db.IsNoRows(err) {
			return w.record(ctx, p.MessageID, uid, kind, "", subject, EmailSkipped, "用户不存在", "", "", t.Attempts)
		}
		return err
	}
	to := ""
	if email != nil {
		to = strings.TrimSpace(*email)
	}
	if to == "" || !strings.Contains(to, "@") {
		return w.record(ctx, p.MessageID, uid, kind, "", subject, EmailSkipped, "未绑定邮箱", "", "", t.Attempts)
	}
	if status != enum.UserActive { // 禁用、注销的账号不再发邮件
		return w.record(ctx, p.MessageID, uid, kind, MaskEmail(to), subject, EmailSkipped, "账号不可用", "", "", t.Attempts)
	}
	if on, err := EmailEnabled(ctx, w.q, uid, k); err != nil {
		return err
	} else if !on || !emailKinds[k] {
		return w.record(ctx, p.MessageID, uid, kind, MaskEmail(to), subject, EmailSkipped, "邮件通知已关闭", "", "", t.Attempts)
	}
	text := body
	if target != nil && *target != "" {
		link := *target
		if w.web != "" {
			link = strings.TrimRight(w.web, "/") + link
		}
		text += "\n\n查看详情：" + link
	}
	text += "\n\n—— 本邮件由 SpeedToken 自动发送，请勿回复。可在「账号设置 → 通知设置」关闭邮件通知。"
	ref, err := w.sender.SendEmail(ctx, EmailMsg{To: to, Subject: subject, Text: text, MessageID: p.MessageID})
	if errors.Is(err, errEmailUnconfigured) {
		return w.record(ctx, p.MessageID, uid, kind, MaskEmail(to), subject, EmailSkipped, "邮件渠道未配置", "", "", t.Attempts)
	}
	if err != nil {
		msg := clip(strings.ReplaceAll(err.Error(), to, MaskEmail(to)), 300)
		if rerr := w.record(ctx, p.MessageID, uid, kind, MaskEmail(to), subject, EmailFailed, "", "", msg, t.Attempts); rerr != nil {
			return rerr
		}
		var perm ErrEmailPermanent
		if errors.As(err, &perm) {
			return outbox.Permanent(errors.New(msg))
		}
		return errors.New(msg)
	}
	return w.record(ctx, p.MessageID, uid, kind, MaskEmail(to), subject, EmailSent, "", ref, "", t.Attempts)
}

func (w *emailWorker) record(ctx context.Context, msgID, uid int64, kind int16, to, subject string, status int16, skip, ref, errMsg string, attempts int) error {
	now := w.now()
	var sentAt any
	if status == EmailSent {
		sentAt = now
	}
	_, err := w.q.Exec(ctx, `INSERT INTO email_deliveries (id, message_id, user_id, kind, to_masked, subject, provider, status, skip_reason, provider_ref, error, attempts, created_at, updated_at, sent_at)
		VALUES ($1, $2, $3, $4, $5, $6, $7, $8, NULLIF($9, ''), NULLIF($10, ''), NULLIF($11, ''), $12, $13, $13, $14)
		ON CONFLICT (message_id) DO UPDATE SET to_masked = EXCLUDED.to_masked, provider = EXCLUDED.provider, status = EXCLUDED.status,
		  skip_reason = EXCLUDED.skip_reason, provider_ref = EXCLUDED.provider_ref, error = EXCLUDED.error, attempts = EXCLUDED.attempts,
		  updated_at = EXCLUDED.updated_at, sent_at = COALESCE(EXCLUDED.sent_at, email_deliveries.sent_at)`,
		ids.New(), msgID, uid, kind, to, subject, w.sender.Name(), status, skip, ref, errMsg, attempts, now, sentAt)
	return err
}
