package report

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"net/http"
	"os"
	"sort"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/promauto"

	"speedtoken/server/internal/app"
	"speedtoken/server/internal/notify"
	"speedtoken/server/internal/platform/auth"
	"speedtoken/server/internal/platform/botwebhook"
	"speedtoken/server/internal/platform/chancfg"
	"speedtoken/server/internal/platform/clock"
	"speedtoken/server/internal/platform/enum"
	"speedtoken/server/internal/platform/httpx"
	"speedtoken/server/internal/platform/ids"
)

// 告警转发。
//
// 原来 Alertmanager 直接推到 secrets/alert_webhook_url* 文件里的机器人地址（改地址要上服务器改文件、重启）。现在：
//
//	Alertmanager ──webhook──▶ api 内部监听 POST /internal/alerts/{ops|finance}（只在 engine 网段可达，
//	                        另校验 Authorization: Bearer <ST_ALERT_FORWARD_TOKEN>，与 /internal/* 的共享密钥头口径一致）
//	             ──▶ 后台「渠道与站点 › 告警与员工通知机器人」配置的值班群 / 财务群机器人（企业微信、钉钉、飞书，botwebhook）
//
// finance 路由没配财务群时发到值班群。消息只有告警名、级别、摘要与时间（告警规则的注解本身不含用户数据）。
//
// 机器人不可用时的兜底（告警机器人仍按为可选）：
//   - 铃铛：每条正在告警的运行告警（不论机器人是否配置）都写进后台铃铛（staff_notifications kind = ops_alert「运行告警」），
//     发给启用的超管，ops 路由另给运营、finance 路由另给财务；同一告警（告警名 + 开始时间）每人只写一次，Alertmanager 重复推送不重复写。
//   - 邮件：机器人没配（或渠道没打开）、或机器人接口发送失败时，改用已配置的「邮件推送」渠道发到告警接收邮箱
//     （邮件渠道的「运行告警接收邮箱」，未填时用运营主体的联系邮箱）。邮件发出计 result="email"、返回 200；
//     机器人没配且邮件也发不出时返回 200 并打 ERROR 日志、计 result="unconfigured"（不让 Alertmanager 无限重试；preflight 会 WARN）；
//     机器人接口失败且邮件也发不出时返回 502，Alertmanager 按自己的节奏重试。
//     同一告警同时命中 ops、finance 两个路由时 Alertmanager 推两次，邮件按收件地址去重（10 分钟内同地址同内容只发一封）。
//   - api 自己宕掉时这里收不到告警：Alertmanager 另有不经过 api 的严重告警兜底接收方（alertmanager.yml 的 critical-direct），
//     整机宕机靠 VM 之外的外部拨测（docs/06 第 4.4 节）。

var alertForwardTotal = promauto.NewCounterVec(prometheus.CounterOpts{
	Name: "st_alert_forward_total", Help: "Alertmanager 告警经 api 转发到后台配置的群机器人的次数",
}, []string{"route", "result"})

// AlertRoutes 是告警转发的路由：ops 值班群，finance 财务群。
var AlertRoutes = []string{"ops", "finance"}

// alertForwardToken 读 ST_ALERT_FORWARD_TOKEN（或 _FILE，文件优先）。
func alertForwardToken(get func(string) string) string {
	if f := strings.TrimSpace(get("ST_ALERT_FORWARD_TOKEN_FILE")); f != "" {
		b, err := os.ReadFile(f)
		if err != nil {
			return ""
		}
		return strings.TrimSpace(string(b))
	}
	return strings.TrimSpace(get("ST_ALERT_FORWARD_TOKEN"))
}

// RobotTarget 是一个机器人（种类、地址、加签密钥）。
type RobotTarget struct{ Kind, URL, Secret string }

// AlertRobot 返回告警路由对应的机器人：后台没打开或没配时 ok=false。finance 没配时回落到值班群。
func AlertRobot(ctx context.Context, st *chancfg.Store, route string) (RobotTarget, bool, error) {
	if st == nil {
		return RobotTarget{}, false, nil
	}
	c, err := st.Load(ctx, chancfg.Robots)
	if err != nil {
		return RobotTarget{}, false, err
	}
	if !c.Ready() {
		return RobotTarget{}, false, nil
	}
	ops := RobotTarget{Kind: c.Get("alert_kind"), URL: c.Get("alert_url"), Secret: c.Get("alert_secret")}
	if route == "finance" {
		if fin := (RobotTarget{Kind: c.Get("finance_kind"), URL: c.Get("finance_url"), Secret: c.Get("finance_secret")}); fin.Kind != "" && fin.URL != "" {
			return fin, true, nil
		}
	}
	return ops, ops.Kind != "" && ops.URL != "", nil
}

// StaffRobotSecret 返回员工通知机器人的加签密钥：后台填了用后台的，否则 ST_STAFF_WEBHOOK_SECRET。
func StaffRobotSecret(ctx context.Context, st *chancfg.Store, envSecret string) string {
	if st != nil {
		if c, err := st.Load(ctx, chancfg.Robots); err == nil && len(c.Problems) == 0 {
			if v := c.Get("staff_secret"); v != "" {
				return v
			}
		}
	}
	return envSecret
}

// amPayload 是 Alertmanager webhook 的正文（只取用得到的字段）。
type amPayload struct {
	Status string `json:"status"`
	Alerts []struct {
		Status      string            `json:"status"`
		Labels      map[string]string `json:"labels"`
		Annotations map[string]string `json:"annotations"`
		StartsAt    time.Time         `json:"startsAt"`
	} `json:"alerts"`
}

// maxRobotBytes 是一条机器人消息的上限（企业微信文本消息 2048 字节，留余量）。
const maxRobotBytes = 1800

// AlertText 把 Alertmanager 的一批告警排成纯文本（按开始时间排序，超长截断）。
func AlertText(p amPayload) string {
	var b strings.Builder
	firing := 0
	for _, a := range p.Alerts {
		if a.Status == "firing" {
			firing++
		}
	}
	head := fmt.Sprintf("【SpeedToken 告警】%d 条告警中", firing)
	if firing == 0 {
		head = "【SpeedToken 告警】已恢复"
	}
	b.WriteString(head)
	alerts := p.Alerts
	sort.SliceStable(alerts, func(i, j int) bool { return alerts[i].StartsAt.Before(alerts[j].StartsAt) })
	for _, a := range alerts {
		state := "告警"
		if a.Status == "resolved" {
			state = "恢复"
		}
		line := fmt.Sprintf("\n[%s] %s", state, a.Labels["alertname"])
		if sev := a.Labels["severity"]; sev != "" {
			line += "（" + sev + "）"
		}
		if s := firstNonEmpty(a.Annotations["summary"], a.Annotations["description"]); s != "" {
			line += "：" + s
		}
		if !a.StartsAt.IsZero() {
			line += "  " + a.StartsAt.In(clock.Shanghai).Format("01-02 15:04")
		}
		if b.Len()+len(line) > maxRobotBytes {
			b.WriteString("\n……另有告警未列出，见 Alertmanager / Grafana")
			break
		}
		b.WriteString(line)
	}
	return truncateBytes(b.String(), maxRobotBytes+120)
}

func firstNonEmpty(xs ...string) string {
	for _, x := range xs {
		if x = strings.TrimSpace(x); x != "" {
			return x
		}
	}
	return ""
}

func truncateBytes(s string, n int) string {
	if len(s) <= n {
		return s
	}
	s = s[:n]
	for !utf8.ValidString(s) {
		s = s[:len(s)-1]
	}
	return s
}

// alertForwarder 处理 POST /internal/alerts/{route}。
type alertForwarder struct {
	d    *app.Deps
	hc   *http.Client
	dev  bool
	now  func() time.Time
	send func(ctx context.Context, t RobotTarget, text string) error
	// mail 用已配置的邮件渠道把告警发到告警接收邮箱；ok=false 表示邮件渠道或接收邮箱没配（没有发）。
	mail func(ctx context.Context, subject, text string) (ok bool, err error)
	// mailSent 按收件地址去重兜底邮件：同一告警同时命中 ops 与 finance 两个路由时，Alertmanager 分两次推送，
	// 但收件邮箱只有一个，同一地址同样内容在 alertMailDedupeTTL 内只发一封。
	mailSent mailDedupe
}

// alertMailDedupeTTL 是兜底邮件按收件地址去重的时长：远短于 Alertmanager 的 repeat_interval（1h / 4h），
// 只合并同一次推送分到两个路由的那两份，不影响之后的重复提醒。
const alertMailDedupeTTL = 10 * time.Minute

// mailDedupe 记录最近发过的兜底邮件（收件地址 + 标题 + 正文）。
type mailDedupe struct {
	mu   sync.Mutex
	sent map[string]time.Time
}

// claim 占用一个键：在 ttl 内已占用过返回 false（不再发）；否则占用并返回 true。发送失败时调 release 让下一次还能发。
func (m *mailDedupe) claim(key string, now time.Time, ttl time.Duration) bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.sent == nil {
		m.sent = map[string]time.Time{}
	}
	for k, at := range m.sent {
		if now.Sub(at) >= ttl {
			delete(m.sent, k)
		}
	}
	if _, ok := m.sent[key]; ok {
		return false
	}
	m.sent[key] = now
	return true
}

func (m *mailDedupe) release(key string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	delete(m.sent, key)
}

// AlertEmailTo 返回运行告警的接收邮箱：邮件渠道里填的「运行告警接收邮箱」，未填时用运营主体的联系邮箱；都没有时为空。
func AlertEmailTo(ctx context.Context, d *app.Deps, email chancfg.Config) string {
	if to := strings.TrimSpace(email.Get("alert_to")); validAlertEmail(to) {
		return to
	}
	if d != nil && d.Settings != nil {
		if to := d.Settings.Operator(ctx).Email; validAlertEmail(to) {
			return to
		}
	}
	return ""
}

func validAlertEmail(s string) bool {
	at := strings.LastIndex(s, "@")
	return at > 0 && at < len(s)-1 && len(s) <= 200 && !strings.ContainsAny(s, " \r\n,;")
}

// mailByChannel 是 alertForwarder.mail 的默认实现：后台「邮件推送」渠道已打开且配置完整时用它发；
// 没打开时沿用服务器环境变量的阿里云邮件推送（ST_EMAIL_PROVIDER=aliyun）；都没有时不发。
func (f *alertForwarder) mailByChannel(ctx context.Context, subject, text string) (bool, error) {
	var c chancfg.Config
	if f.d.Channels != nil {
		var err error
		if c, err = f.d.Channels.Load(ctx, chancfg.Email); err != nil {
			return false, err
		}
	}
	to := AlertEmailTo(ctx, f.d, c)
	if to == "" {
		return false, nil
	}
	var sender notify.EmailSender
	proxy := strings.TrimSpace(os.Getenv("ST_EGRESS_BIZ_PROXY"))
	switch {
	case c.Ready():
		s, err := notify.EmailFromChannel(c, proxy)
		if err != nil {
			return false, err
		}
		sender = s
	case strings.TrimSpace(os.Getenv("ST_EMAIL_PROVIDER")) == "aliyun":
		s, err := notify.EmailSenderFromEnv(f.d, os.Getenv)
		if err != nil {
			return false, err
		}
		sender = s
	default:
		return false, nil
	}
	// 同一地址同样内容（ops、finance 两个路由各推一次）只发一封；另一路由视为已发出
	key := strings.ToLower(to) + "\x00" + subject + "\x00" + text
	if !f.claimMail(ctx, key) {
		return true, nil
	}
	if _, err := sender.SendEmail(ctx, notify.EmailMsg{To: to, Subject: subject, Text: text}); err != nil {
		f.releaseMail(ctx, key)
		return true, err
	}
	return true, nil
}

// alertMailRedisPrefix：兜底邮件去重的 Redis 键前缀。生产有 api-a、api-b 两个实例，Alertmanager 分两次推的
// ops、finance 两份可能落在不同实例，进程内去重挡不住，所以有 Redis 时按 Redis 去重（键是内容摘要，不存收件地址与正文）。
const alertMailRedisPrefix = "st:alertmail:"

func alertMailRedisKey(key string) string {
	sum := sha256.Sum256([]byte(key))
	return alertMailRedisPrefix + hex.EncodeToString(sum[:16])
}

// claimMail 占用一封兜底邮件：有 Redis 时 SETNX（两个实例共用），Redis 出错或没有 Redis 时退回进程内去重。
func (f *alertForwarder) claimMail(ctx context.Context, key string) bool {
	if f.d != nil && f.d.Redis != nil {
		ok, err := f.d.Redis.SetNX(ctx, alertMailRedisKey(key), "1", alertMailDedupeTTL).Result()
		if err == nil {
			return ok
		}
	}
	return f.mailSent.claim(key, f.now(), alertMailDedupeTTL)
}

// releaseMail 发送失败时释放占用，让下一次推送还能发。
func (f *alertForwarder) releaseMail(ctx context.Context, key string) {
	if f.d != nil && f.d.Redis != nil {
		_ = f.d.Redis.Del(context.WithoutCancel(ctx), alertMailRedisKey(key)).Err()
	}
	f.mailSent.release(key)
}

// alertMailSubject 是兜底邮件的标题（正文与机器人消息相同）。
func alertMailSubject(p amPayload) string {
	firing := 0
	for _, a := range p.Alerts {
		if a.Status == "firing" {
			firing++
		}
	}
	if firing == 0 {
		return "【SpeedToken 告警】已恢复"
	}
	return fmt.Sprintf("【SpeedToken 告警】%d 条告警中", firing)
}

// writeBell 把正在告警的运行告警写进后台铃铛（kind = ops_alert）：发给启用的超管，ops 路由另给运营、finance 路由另给财务。
// 同一告警（告警名 + 开始时间）每人只写一次。写失败只记日志，不影响转发。返回写入的条数。
func (f *alertForwarder) writeBell(ctx context.Context, route string, p amPayload) int {
	if f.d.DB == nil {
		return 0
	}
	type note struct{ title, body, dedupe string }
	var notes []note
	seen := map[string]bool{}
	for _, a := range p.Alerts {
		if a.Status != "firing" {
			continue
		}
		name := strings.TrimSpace(a.Labels["alertname"])
		if name == "" {
			name = "未命名告警"
		}
		key := "am:" + name
		if !a.StartsAt.IsZero() {
			key += ":" + a.StartsAt.UTC().Format(time.RFC3339)
		}
		if seen[key] {
			continue
		}
		seen[key] = true
		title := "运行告警：" + truncateBytes(firstNonEmpty(a.Annotations["summary"], name), 300)
		body := name
		if sev := a.Labels["severity"]; sev != "" {
			body += "（" + sev + "）"
		}
		if d := strings.TrimSpace(a.Annotations["description"]); d != "" && d != a.Annotations["summary"] {
			body += "：" + truncateBytes(d, 600)
		}
		if !a.StartsAt.IsZero() {
			body += "  开始于 " + a.StartsAt.In(clock.Shanghai).Format("01-02 15:04")
		}
		notes = append(notes, note{title: title, body: body, dedupe: key})
	}
	if len(notes) == 0 {
		return 0
	}
	roles := []int16{enum.RoleSuper, enum.RoleOperator}
	if route == "finance" {
		roles = []int16{enum.RoleSuper, enum.RoleFinance}
	}
	rows, err := f.d.DB.Query(ctx, `SELECT id FROM staff WHERE status = $1 AND role = ANY($2)`, enum.StaffActive, roles)
	if err != nil {
		f.logBellErr(err)
		return 0
	}
	var staff []int64
	for rows.Next() {
		var id int64
		if err := rows.Scan(&id); err != nil {
			rows.Close()
			f.logBellErr(err)
			return 0
		}
		staff = append(staff, id)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		f.logBellErr(err)
		return 0
	}
	n, now := 0, f.now()
	for _, sid := range staff {
		for _, x := range notes {
			tag, err := f.d.DB.Exec(ctx, `INSERT INTO staff_notifications (id, staff_id, kind, title, body, target, dedupe_key, created_at)
				VALUES ($1, $2, 'ops_alert', $3, $4, $5, $6, $7) ON CONFLICT (staff_id, dedupe_key) DO NOTHING`,
				ids.New(), sid, x.title, x.body, alertBellTarget, x.dedupe, now)
			if err != nil {
				f.logBellErr(err)
				return n
			}
			n += int(tag.RowsAffected())
		}
	}
	return n
}

// alertBellTarget 是运行告警在铃铛里点开的页面（运行监控）。
const alertBellTarget = "/admin/system-status"

func (f *alertForwarder) logBellErr(err error) {
	if f.d.Log != nil {
		f.d.Log.Error("运行告警写入后台铃铛失败", "err", err)
	}
}

// mailFallback 机器人不可用时改发邮件；返回是否已发出。
func (f *alertForwarder) mailFallback(ctx context.Context, route string, p amPayload) bool {
	if f.mail == nil {
		return false
	}
	ok, err := f.mail(ctx, alertMailSubject(p), AlertText(p))
	switch {
	case err != nil:
		alertForwardTotal.WithLabelValues(route, "email_failed").Inc()
		if f.d.Log != nil {
			f.d.Log.Error("告警兜底邮件发送失败", "route", route, "err", err)
		}
		return false
	case !ok:
		return false
	}
	alertForwardTotal.WithLabelValues(route, "email").Inc()
	return true
}

func newAlertForwarder(d *app.Deps) (*alertForwarder, error) {
	hc, err := botwebhook.Client(5*time.Second, strings.TrimSpace(os.Getenv("ST_EGRESS_BIZ_PROXY")))
	if err != nil {
		return nil, err
	}
	f := &alertForwarder{d: d, hc: hc, dev: d.Config != nil && d.Config.IsDev(), now: func() time.Time { return (&handlers{d: d}).now() }}
	f.send = func(ctx context.Context, t RobotTarget, text string) error {
		return botwebhook.Send(ctx, f.hc, t.Kind, t.URL, t.Secret, text, f.now(), f.dev)
	}
	f.mail = f.mailByChannel
	return f, nil
}

func (f *alertForwarder) handle(w http.ResponseWriter, r *http.Request) error {
	route := r.PathValue("route")
	if route != "ops" && route != "finance" {
		return httpx.NotFound("未知的告警路由")
	}
	var p amPayload
	if err := httpx.ReadJSON(w, r, &p, 1<<20); err != nil {
		return err
	}
	if len(p.Alerts) == 0 {
		httpx.OK(w, map[string]any{"forwarded": false})
		return nil
	}
	ctx := r.Context()
	f.writeBell(ctx, route, p) // 铃铛不论机器人是否配置都写
	t, ok, err := AlertRobot(ctx, f.d.Channels, route)
	if err != nil {
		alertForwardTotal.WithLabelValues(route, "error").Inc()
		if f.mailFallback(ctx, route, p) {
			httpx.OK(w, map[string]any{"forwarded": true, "via": "email"})
			return nil
		}
		return httpx.Wrap(httpx.CodeUnavailable, "读机器人配置失败", err)
	}
	if !ok {
		if f.mailFallback(ctx, route, p) {
			httpx.OK(w, map[string]any{"forwarded": true, "via": "email"})
			return nil
		}
		alertForwardTotal.WithLabelValues(route, "unconfigured").Inc()
		if f.d.Log != nil {
			f.d.Log.Error("告警没有转发出去：后台「系统设置 › 渠道与站点 › 告警与员工通知机器人」没打开或没填值班群机器人，"+
				"邮件推送渠道或告警接收邮箱也没配；已写入后台铃铛",
				"route", route, "alerts", len(p.Alerts))
		}
		httpx.OK(w, map[string]any{"forwarded": false})
		return nil
	}
	if err := f.send(ctx, t, AlertText(p)); err != nil {
		alertForwardTotal.WithLabelValues(route, "failed").Inc()
		if f.mailFallback(ctx, route, p) {
			httpx.OK(w, map[string]any{"forwarded": true, "via": "email"})
			return nil
		}
		var be *botwebhook.Error
		msg := "机器人发送失败"
		if errors.As(err, &be) {
			msg = be.Msg
		}
		return httpx.E(httpx.CodeUpstreamError, msg)
	}
	alertForwardTotal.WithLabelValues(route, "ok").Inc()
	httpx.OK(w, map[string]any{"forwarded": true})
	return nil
}

// registerAlertForward 注册告警转发接口（只在内部监听上；没设 ST_ALERT_FORWARD_TOKEN 时一律 401）。
func registerAlertForward(r *app.Router, d *app.Deps) {
	f, err := newAlertForwarder(d)
	if err != nil {
		if d.Log != nil {
			d.Log.Error("report: 告警转发客户端构造失败", "err", err)
		}
		return
	}
	want := ""
	if tok := alertForwardToken(os.Getenv); tok != "" {
		want = "Bearer " + tok // 空口令时 want 为空：RequireSecretHeader 一律拒绝
	}
	r.Internal("POST /internal/alerts/{route}", auth.RequireSecretHeader("Authorization", want)(httpx.Handle(f.handle)))
}
