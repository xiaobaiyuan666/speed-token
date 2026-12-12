package report

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"net/http"
	"os"
	"strings"
	"time"

	"speedtoken/server/internal/app"
	"speedtoken/server/internal/platform/botwebhook"
	"speedtoken/server/internal/platform/clock"
	"speedtoken/server/internal/platform/outbox"
)

// 员工群机器人真实发送（原「只写日志」的配置位 staff_notify_webhook）。
//
//   - report.staff_notify 每写一条新的员工通知，配置了机器人时入队 outbox 任务 staff.webhook；
//     群里是一个频道，同一件事（kind + 去重键，与员工无关）只推一次：object_id = 二者哈希，(kind, object_id, version) 唯一。
//   - 只推「有新待办 / 已超期 / 核对不平」；「你发起的单被复核」是个人消息，不进群。
//   - worker 发送时现读 staff_notify_webhook（kind / url，只接受官方机器人域名，见 botwebhook.Validate），
//     加签密钥：后台「渠道与站点 › 告警与员工通知机器人」的员工通知加签密钥（加密存放），没填时读 ST_STAFF_WEBHOOK_SECRET；超时 5 秒；失败由 outbox 指数退避重试（上限 8 次，
//     用完进入 failed，管理端「引擎同步任务」可人工重试），地址被拒等 4xx 直接 failed。
//   - payload 只有消息文本（待办名称、件数、到期时间），不含地址与密钥。

// TaskStaffWebhook 是 outbox 任务种类。
const TaskStaffWebhook = "staff.webhook"

type webhookCfg struct {
	Kind string `json:"kind"`
	URL  string `json:"url"`
}

func loadWebhookCfg(ctx context.Context, d *app.Deps) (webhookCfg, bool) {
	var cfg webhookCfg
	if d.Settings == nil {
		return cfg, false
	}
	if err := d.Settings.Get(ctx, "staff_notify_webhook", &cfg); err != nil {
		return cfg, false
	}
	cfg.Kind, cfg.URL = strings.TrimSpace(cfg.Kind), strings.TrimSpace(cfg.URL)
	return cfg, cfg.Kind != "" && cfg.URL != ""
}

// webhookText 是推到群里的文本。
func webhookText(x staffNote) string {
	s := "【SpeedToken 员工通知】" + x.title
	if x.body != "" {
		s += "\n" + x.body
	}
	if x.target != "" {
		s += "\n管理端：" + x.target
	}
	return s
}

// enqueueWebhook 入队一条群机器人消息（未配置、或是个人消息时不入队）。
func (n *staffNotifier) enqueueWebhook(ctx context.Context, x staffNote) error {
	if x.kind == "reviewed" {
		return nil
	}
	if _, ok := loadWebhookCfg(ctx, n.h.d); !ok {
		return nil
	}
	sum := sha256.Sum256([]byte(x.kind + "\x00" + x.dedupe + "\x00" + x.title))
	payload, _ := json.Marshal(map[string]string{"text": webhookText(x)})
	_, err := outbox.Enqueue(ctx, n.h.d.DB, outbox.Task{Kind: TaskStaffWebhook, ObjectID: "snt:" + hex.EncodeToString(sum[:12]),
		ObjectVersion: 1, Payload: payload})
	return err
}

// webhookSender 是 staff.webhook 的处理函数。
type webhookSender struct {
	d      *app.Deps
	hc     *http.Client
	secret string
	dev    bool
	now    func() time.Time
}

func newWebhookSender(d *app.Deps) (*webhookSender, error) {
	hc, err := botwebhook.Client(5*time.Second, strings.TrimSpace(os.Getenv("ST_EGRESS_BIZ_PROXY")))
	if err != nil {
		return nil, err
	}
	dev := d.Config != nil && d.Config.IsDev()
	return &webhookSender{d: d, hc: hc, secret: strings.TrimSpace(os.Getenv("ST_STAFF_WEBHOOK_SECRET")), dev: dev,
		now: func() time.Time { return (&handlers{d: d}).now() }}, nil
}

func (s *webhookSender) handle(ctx context.Context, t outbox.Task) error {
	var p struct {
		Text string `json:"text"`
	}
	if err := json.Unmarshal(t.Payload, &p); err != nil || p.Text == "" {
		return outbox.Permanent(errors.New("staff.webhook: payload 缺 text"))
	}
	cfg, ok := loadWebhookCfg(ctx, s.d)
	if !ok {
		return nil // 入队后被关掉：不再发
	}
	secret := StaffRobotSecret(ctx, s.d.Channels, s.secret) // 后台填的加签密钥优先
	err := botwebhook.Send(ctx, s.hc, cfg.Kind, cfg.URL, secret, p.Text, s.now().In(clock.Shanghai), s.dev)
	var be *botwebhook.Error
	if errors.As(err, &be) && be.Permanent {
		return outbox.Permanent(err)
	}
	return err
}
