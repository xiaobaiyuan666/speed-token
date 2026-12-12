package notify

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strconv"
	"strings"
	"testing"
	"time"

	"speedtoken/server/internal/app"
	"speedtoken/server/internal/platform/config"
	"speedtoken/server/internal/platform/outbox"
)

// 邮件渠道——Send 按开关入队 notify.email，worker 用假发件写 email_dev_inbox，记 email_deliveries。
func TestEmailEnqueueAndDeliver(t *testing.T) {
	e := newEnv(t)
	on, _ := e.user("13800002001")
	off, _ := e.user("13800002002")
	nomail, _ := e.user("13800002003")
	for _, u := range []int64{on, nomail} {
		if _, err := e.d.DB.Exec(e.ctx, `INSERT INTO notify_settings (user_id, settings) VALUES ($1, '{"balance_alert": {"email": true}, "recharge_paid": {"email": true}}')`, u); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := e.d.DB.Exec(e.ctx, `UPDATE users SET email = 'alice@example.com' WHERE id = $1`, on); err != nil {
		t.Fatal(err)
	}
	if _, err := e.d.DB.Exec(e.ctx, `UPDATE users SET email = 'bob@example.com' WHERE id = $1`, off); err != nil {
		t.Fatal(err)
	}
	send := func(uid int64, k Kind, dedupe string) int64 {
		id, err := Send(e.ctx, e.d.DB, Message{UserID: uid, Kind: k, Title: "余额预警", Body: "余额低于 ¥10.00", Target: "/wallet", DedupeKey: dedupe})
		if err != nil {
			t.Fatal(err)
		}
		return id
	}
	m1 := send(on, KindBalanceAlert, "ba:1")
	send(on, KindBalanceAlert, "ba:1")       // 去重：不再入队
	send(on, KindRechargePaid, "")           // 没有邮件渠道的事件：存量开关不生效
	send(off, KindBalanceAlert, "")          // 没开开关
	m4 := send(nomail, KindBalanceAlert, "") // 开了但没绑邮箱：入队，worker 判跳过
	var n int
	_ = e.d.DB.QueryRow(e.ctx, `SELECT count(*) FROM engine_sync_tasks WHERE kind = $1`, TaskEmail).Scan(&n)
	if n != 2 {
		t.Fatalf("tasks %d", n)
	}

	w := &emailWorker{q: e.d.DB, sender: DevEmail{Q: e.d.DB, Log: e.d.Log}, now: time.Now, web: "https://st.example.com"}
	rows, err := e.d.DB.Query(e.ctx, `SELECT id, kind, object_id, object_version, payload FROM engine_sync_tasks WHERE kind = $1 ORDER BY id`, TaskEmail)
	if err != nil {
		t.Fatal(err)
	}
	var tasks []outbox.Task
	for rows.Next() {
		var x outbox.Task
		var p []byte
		if err := rows.Scan(&x.ID, &x.Kind, &x.ObjectID, &x.ObjectVersion, &p); err != nil {
			t.Fatal(err)
		}
		x.Payload, x.Attempts = p, 1
		tasks = append(tasks, x)
	}
	rows.Close()
	for _, x := range tasks {
		if err := w.handle(e.ctx, x); err != nil {
			t.Fatal(err)
		}
		if err := w.handle(e.ctx, x); err != nil { // 幂等
			t.Fatal(err)
		}
	}
	var to, subject, body string
	if err := e.d.DB.QueryRow(e.ctx, `SELECT to_addr, subject, body FROM email_dev_inbox WHERE message_id = $1`, m1).Scan(&to, &subject, &body); err != nil {
		t.Fatal(err)
	}
	if to != "alice@example.com" || subject != "【SpeedToken】余额预警" || !strings.Contains(body, "https://st.example.com/wallet") {
		t.Fatalf("mail %s %s %s", to, subject, body)
	}
	_ = e.d.DB.QueryRow(e.ctx, `SELECT count(*) FROM email_dev_inbox`).Scan(&n)
	if n != 1 {
		t.Fatalf("inbox %d (idempotent)", n)
	}
	var st int16
	var masked string
	if err := e.d.DB.QueryRow(e.ctx, `SELECT status, to_masked FROM email_deliveries WHERE message_id = $1`, m1).Scan(&st, &masked); err != nil || st != EmailSent || masked != "a***@example.com" {
		t.Fatalf("delivery %d %s %v", st, masked, err)
	}
	var reason string
	if err := e.d.DB.QueryRow(e.ctx, `SELECT status, skip_reason FROM email_deliveries WHERE message_id = $1`, m4).Scan(&st, &reason); err != nil || st != EmailSkipped || reason != "未绑定邮箱" {
		t.Fatalf("skip %d %s %v", st, reason, err)
	}

	// 入队后用户关掉开关：worker 发送前再查一次，跳过
	m5 := send(on, KindBalanceAlert, "ba:2")
	if _, err := e.d.DB.Exec(e.ctx, `UPDATE notify_settings SET settings = '{}' WHERE user_id = $1`, on); err != nil {
		t.Fatal(err)
	}
	if err := w.handle(e.ctx, outbox.Task{Kind: TaskEmail, Payload: []byte(`{"message_id": ` + itoa(m5) + `}`)}); err != nil {
		t.Fatal(err)
	}
	if err := e.d.DB.QueryRow(e.ctx, `SELECT status, skip_reason FROM email_deliveries WHERE message_id = $1`, m5).Scan(&st, &reason); err != nil || st != EmailSkipped || reason != "邮件通知已关闭" {
		t.Fatalf("turned off %d %s %v", st, reason, err)
	}

	// 发送失败：记失败并返回错误交给 outbox 重试；永久错误包成 Permanent
	if _, err := e.d.DB.Exec(e.ctx, `UPDATE notify_settings SET settings = '{"balance_alert": {"email": true}}' WHERE user_id = $1`, on); err != nil {
		t.Fatal(err)
	}
	m6 := send(on, KindBalanceAlert, "ba:3")
	w.sender = failSender{err: errors.New("boom alice@example.com")}
	err = w.handle(e.ctx, outbox.Task{Kind: TaskEmail, Payload: []byte(`{"message_id": ` + itoa(m6) + `}`), Attempts: 2})
	if err == nil || strings.Contains(err.Error(), "alice@example.com") {
		t.Fatalf("retryable err %v", err)
	}
	var em string
	if err := e.d.DB.QueryRow(e.ctx, `SELECT status, error FROM email_deliveries WHERE message_id = $1`, m6).Scan(&st, &em); err != nil || st != EmailFailed || strings.Contains(em, "alice@") {
		t.Fatalf("failed row %d %s %v", st, em, err)
	}
	w.sender = failSender{err: ErrEmailPermanent{errors.New("bad address")}}
	if err := w.handle(e.ctx, outbox.Task{Kind: TaskEmail, Payload: []byte(`{"message_id": ` + itoa(m6) + `}`)}); err == nil || !strings.Contains(err.Error(), "bad address") {
		t.Fatalf("permanent %v", err)
	}
	w.sender = DevEmail{Q: e.d.DB}
	if err := w.handle(e.ctx, outbox.Task{Kind: TaskEmail, Payload: []byte(`{"message_id": ` + itoa(m6) + `}`)}); err != nil {
		t.Fatal(err)
	}
	if err := e.d.DB.QueryRow(e.ctx, `SELECT status FROM email_deliveries WHERE message_id = $1`, m6).Scan(&st); err != nil || st != EmailSent {
		t.Fatalf("retry ok %d %v", st, err)
	}
}

type failSender struct{ err error }

func (failSender) Name() string { return "fail" }
func (f failSender) SendEmail(context.Context, EmailMsg) (string, error) {
	return "", f.err
}

func itoa(n int64) string { return strconv.FormatInt(n, 10) }

func TestEmailSenderFromEnv(t *testing.T) {
	envOf := func(m map[string]string) func(string) string { return func(k string) string { return m[k] } }
	dev := &app.Deps{Config: &config.Config{Env: "dev"}, Log: slog.New(slog.NewTextHandler(io.Discard, nil))}
	prod := &app.Deps{Config: &config.Config{Env: "prod"}}
	if s, err := EmailSenderFromEnv(dev, envOf(nil)); err != nil || s.Name() != "dev" {
		t.Fatalf("dev %v %v", s, err)
	}
	if s, err := EmailSenderFromEnv(prod, envOf(nil)); err != nil || s.Name() != "none" {
		t.Fatalf("prod default %v %v", s, err)
	}
	if _, err := EmailSenderFromEnv(prod, envOf(map[string]string{"ST_EMAIL_PROVIDER": "smtp"})); err == nil {
		t.Fatal("unknown provider")
	}
	if _, err := EmailSenderFromEnv(prod, envOf(map[string]string{"ST_EMAIL_PROVIDER": "aliyun"})); err == nil {
		t.Fatal("aliyun missing config")
	}
	s, err := EmailSenderFromEnv(prod, envOf(map[string]string{"ST_EMAIL_PROVIDER": "aliyun", "ST_EMAIL_ACCOUNT_NAME": "notice@mail.example.com",
		"ST_EMAIL_ACCESS_KEY_ID": "id", "ST_EMAIL_ACCESS_KEY_SECRET": "sec"}))
	if err != nil || s.Name() != "aliyun" {
		t.Fatalf("aliyun %v %v", s, err)
	}
	if strings.Contains((AliyunDMConfig{AccessKeySecret: "sec"}).String(), "sec}") {
		t.Fatal("secret leaked in String()")
	}
	if _, err := (noneEmail{}).SendEmail(context.Background(), EmailMsg{}); !errors.Is(err, errEmailUnconfigured) {
		t.Fatal("none")
	}
	if MaskEmail("alice@example.com") != "a***@example.com" || MaskEmail("x") != "***" || MaskEmail("") != "" {
		t.Fatal("mask")
	}
}

// 阿里云 DirectMail 适配器：假服务端重算签名、核对参数；4xx 不重试，5xx 重试。
func TestAliyunDM(t *testing.T) {
	var status = 200
	var got url.Values
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = r.ParseForm()
		got = r.PostForm
		params := map[string]string{}
		for k := range r.PostForm {
			if k != "Signature" {
				params[k] = r.PostForm.Get(k)
			}
		}
		if popSign("POST", params, "secret-x") != r.PostForm.Get("Signature") {
			w.WriteHeader(400)
			_, _ = w.Write([]byte(`{"Code":"SignatureDoesNotMatch"}`))
			return
		}
		w.WriteHeader(status)
		if status == 200 {
			_, _ = w.Write([]byte(`{"EnvId":"env-1","RequestId":"r-1"}`))
		} else {
			_, _ = w.Write([]byte(`{"Code":"InvalidToAddress","Message":"x"}`))
		}
	}))
	defer srv.Close()
	a, err := NewAliyunDM(AliyunDMConfig{Endpoint: srv.URL, AccountName: "notice@mail.example.com", AccessKeyID: "AK", AccessKeySecret: "secret-x",
		HTTPClient: srv.Client(), Timeout: time.Second})
	if err != nil {
		t.Fatal(err)
	}
	ref, err := a.SendEmail(context.Background(), EmailMsg{To: "alice@example.com", Subject: "【SpeedToken】余额 预警*~", Text: "正文 a+b", MessageID: 1})
	if err != nil || ref != "env-1" {
		t.Fatalf("send %s %v", ref, err)
	}
	if got.Get("Action") != "SingleSendMail" || got.Get("ToAddress") != "alice@example.com" || got.Get("AccountName") != "notice@mail.example.com" ||
		got.Get("AddressType") != "1" || got.Get("TextBody") != "正文 a+b" || got.Get("AccessKeyId") != "AK" || got.Get("SignatureMethod") != "HMAC-SHA1" {
		t.Fatalf("params %v", got)
	}
	status = 400
	_, err = a.SendEmail(context.Background(), EmailMsg{To: "alice@example.com", Subject: "s", Text: "t"})
	var perm ErrEmailPermanent
	if !errors.As(err, &perm) {
		t.Fatalf("4xx permanent %v", err)
	}
	status = 503
	_, err = a.SendEmail(context.Background(), EmailMsg{To: "alice@example.com", Subject: "s", Text: "t"})
	if err == nil || errors.As(err, &perm) {
		t.Fatalf("5xx retryable %v", err)
	}
	if _, err := a.SendEmail(context.Background(), EmailMsg{To: "not-an-email", Subject: "s", Text: "t"}); !errors.As(err, &perm) {
		t.Fatal("bad address permanent")
	}
	// 生产地址必须 https
	if _, err := NewAliyunDM(AliyunDMConfig{Endpoint: "http://dm.aliyuncs.com", AccountName: "n@mail.example.com", AccessKeyID: "a", AccessKeySecret: "b"}); err == nil {
		t.Fatal("http endpoint")
	}
	// 阿里云文档算例的编码规则：空格 %20、* %2A、~ 不编码
	if popEscape("a b*~") != "a%20b%2A~" {
		t.Fatal(popEscape("a b*~"))
	}
}
