package notify

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"unicode/utf8"

	"speedtoken/server/internal/platform/db"
	"speedtoken/server/internal/platform/ids"
	"speedtoken/server/internal/platform/outbox"
)

// Message 是一条待发送的站内信。
type Message struct {
	UserID int64
	Kind   Kind
	Title  string // ≤ 100 字
	Body   string // ≤ 2000 字；不放上游原文、内部地址、Key、证件号
	Target string // 可选：点击跳转的前端路由，须与 web/src/router/routes.ts 一致，如 /sell/assets/ast_xxx、/sell/new
	// DedupeKey 可选：同一用户同键只写一条（定时任务的提醒类消息用，如 "stm_x:remind:3"）。
	DedupeKey string
	// Event 可选：同时推给买家 Webhook 的事件码（如 key.quota_threshold、balance.low），EventData 是它的数据
	// （只放金额、Key 名与 ID、模型、时间，不放密钥与上游原文）。只在站内信真正写入（去重未命中）时经 EventHook 入队，
	// 所以「同一阈值每周期只推一次」由 DedupeKey 统一保证。
	Event     string
	EventData map[string]any
	// EventKey 可选（实施细则 2.8）：非空时 Webhook 事件按它幂等（与站内信去重键分开），站内信去重命中也照样调 EventHook。
	// 用于「站内信按 7 天合并、Webhook 每个版本照发」（涨价通知：DedupeKey raise:<挂牌>:<7 天分桶>，EventKey raise:prc_<版本>）。
	EventKey string
}

// EventHook 由 webhook 模块在初始化时设置：在 Send 的同一事务里为买家的 Webhook 入队投递。
// eventKey 是事件的幂等键（站内信去重键；没有去重键时用站内信 ID）。为 nil 时不推（notify 自己的测试、没装配 webhook 的进程）。
var EventHook func(ctx context.Context, q db.Querier, userID int64, event, eventKey string, data map[string]any) error

// Send 在调用方的事务里写一条站内信（附 A：站内信必发，不受通知设置影响）。
// 在同一事务入队已订阅的邮件或短信，worker 发送前再次核对偏好。
// 有 DedupeKey 且已写过时静默成功。返回消息 ID（去重命中时为 0）。
func Send(ctx context.Context, q db.Querier, m Message) (int64, error) {
	if m.UserID == 0 {
		return 0, errors.New("notify: user_id 必填")
	}
	if !m.Kind.Valid() {
		return 0, errors.New("notify: 未定义的事件类型")
	}
	m.Title = clip(strings.TrimSpace(m.Title), 100)
	m.Body = clip(strings.TrimSpace(m.Body), 2000)
	if m.Title == "" {
		m.Title = m.Kind.Label()
	}
	id := ids.New()
	var target, dedupe any
	if m.Target != "" {
		target = clip(m.Target, 300)
	}
	if m.DedupeKey != "" {
		dedupe = clip(m.DedupeKey, 200)
	}
	tag, err := q.Exec(ctx, `
		INSERT INTO messages (id, user_id, kind, title, body, target, dedupe_key)
		VALUES ($1, $2, $3, $4, $5, $6, $7)
		ON CONFLICT (user_id, dedupe_key) WHERE dedupe_key IS NOT NULL DO NOTHING`,
		id, m.UserID, int16(m.Kind), m.Title, m.Body, target, dedupe)
	if err != nil {
		return 0, err
	}
	if tag.RowsAffected() == 0 {
		// 站内信去重命中：有独立事件幂等键时 Webhook 照发（同一 EventKey 由 webhook 侧幂等）
		if m.Event != "" && m.EventKey != "" && EventHook != nil {
			if err := EventHook(ctx, q, m.UserID, m.Event, m.Kind.Code()+":"+clip(m.EventKey, 200), m.EventData); err != nil {
				return 0, err
			}
		}
		return 0, nil
	}
	if err := enqueueNotices(ctx, q, id, m.UserID, m.Kind); err != nil {
		return 0, err
	}
	if m.Event != "" && EventHook != nil {
		key := m.DedupeKey
		if m.EventKey != "" {
			key = clip(m.EventKey, 200)
		} else if key == "" {
			key = ids.Format(ids.Message, id)
		}
		if err := EventHook(ctx, q, m.UserID, m.Event, m.Kind.Code()+":"+key, m.EventData); err != nil {
			return 0, err
		}
	}
	return id, nil
}

func clip(s string, n int) string {
	if utf8.RuneCountInString(s) <= n {
		return s
	}
	r := []rune(s)
	return string(r[:n])
}

// 队列只带站内信编号，收件人和通知正文均不进任务。
func enqueueNotices(ctx context.Context, q db.Querier, msgID, uid int64, k Kind) error {
	if !k.EmailAvailable() && smsKinds[k] == "" {
		return nil
	}
	prefs, err := loadPrefs(ctx, q, uid)
	if err != nil {
		return err
	}
	pref := prefs[k.Code()]
	if !pref.Email && !pref.SMS {
		return nil
	}
	payload, _ := json.Marshal(map[string]int64{"message_id": msgID})
	enqueue := func(kind string) error {
		_, err := outbox.Enqueue(ctx, q, outbox.Task{Kind: kind, ObjectID: ids.Format(ids.Message, msgID), ObjectVersion: 1, Payload: payload})
		return err
	}
	if pref.Email && k.EmailAvailable() {
		if err := enqueue(TaskEmail); err != nil {
			return err
		}
	}
	if pref.SMS && smsKinds[k] != "" {
		return enqueue(TaskSMS)
	}
	return nil
}
