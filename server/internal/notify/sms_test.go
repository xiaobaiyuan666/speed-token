package notify

import (
	"bytes"
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"sync/atomic"
	"testing"

	"speedtoken/server/internal/platform/chancfg"
	"speedtoken/server/internal/platform/config"
	"speedtoken/server/internal/platform/crypto"
	"speedtoken/server/internal/platform/outbox"
	"speedtoken/server/internal/platform/settings"
)

type fakeNotice struct {
	calls atomic.Int64
	fail  bool
}

func (f *fakeNotice) SendNotice(_ context.Context, phone, template string) error {
	f.calls.Add(1)
	if f.fail || phone != "13800001081" || template != "SMS_100000009" {
		return errors.New("private vendor detail")
	}
	return nil
}

func TestNotificationTemplatesAndOptIn(t *testing.T) {
	e := newEnv(t)
	uid, c := e.user("13800001081")
	key, err := crypto.NewLocalKMS("v1", base64.StdEncoding.EncodeToString(bytes.Repeat([]byte{1}, 32)), "")
	if err != nil {
		t.Fatal(err)
	}
	env := crypto.NewEnvelope(key)
	st := chancfg.New(settings.New(e.d.DB), e.d.DB, env, env)
	e.d.Channels = st
	sp, _ := chancfg.SpecOf(chancfg.SMS)
	change, err := chancfg.Normalize(sp, chancfg.Change{Enabled: true, Values: map[string]string{"access_key_id": "test-ak", "sign_name": "速令", "template_code": "SMS_100000001", "notice_balance": "SMS_100000009"}, SetSecrets: map[string]string{"access_key_secret": "test-secret"}})
	if err != nil {
		t.Fatal(err)
	}
	if err = st.Save(e.ctx, e.d.DB, sp, change, 1); err != nil {
		t.Fatal(err)
	}
	if smsFromChannels(e.ctx, e.d).available(KindBalanceAlert) {
		t.Fatal("非生产不得启用真实短信")
	}
	// 仅构造客户端，所有发件用例都注入假发送器。
	e.d.Config.Env = config.EnvProd
	ch := smsFromChannels(e.ctx, e.d)
	if !ch.available(KindBalanceAlert) || ch.available(KindStatementReady) {
		t.Fatal("仅应提供已配置模板的事件")
	}
	put := func(event string, props map[string]any, want int) {
		props["event"] = event
		var dto settingsDTO
		code, ec := e.do(c, "PUT", "/api/console/account/notify-settings", map[string]any{"items": []any{props}}, &dto)
		if code != want {
			t.Fatalf("保存设置 %d %s", code, ec)
		}
	}
	put(KindStatementReady.Code(), map[string]any{"sms": true}, 400)
	put(KindBalanceAlert.Code(), map[string]any{"sms": true}, 200)
	put(KindBalanceAlert.Code(), map[string]any{"email": true}, 200)
	prefs, err := loadPrefs(e.ctx, e.d.DB, uid)
	if err != nil || !prefs[KindBalanceAlert.Code()].SMS || !prefs[KindBalanceAlert.Code()].Email {
		t.Fatal("旧客户端改邮件不能意外退订短信")
	}
	mid, err := Send(e.ctx, e.d.DB, Message{Kind: KindBalanceAlert, UserID: uid, Title: "余额", Body: "private message", DedupeKey: "balance:1"})
	if err != nil {
		t.Fatal(err)
	}
	var payload []byte
	if err = e.d.DB.QueryRow(e.ctx, `SELECT payload FROM engine_sync_tasks WHERE kind=$1`, TaskSMS).Scan(&payload); err != nil {
		t.Fatal(err)
	}
	if string(payload) != fmt.Sprintf(`{"message_id": %d}`, mid) {
		t.Fatal("队列只应包含站内信编号")
	}
	put(KindBalanceAlert.Code(), map[string]any{"sms": false}, 200)
	sender := &fakeNotice{}
	ch.sender = sender
	if err = deliverSMS(e.ctx, e.d.DB, outbox.Task{Payload: payload}, ch); err != nil || sender.calls.Load() != 0 {
		t.Fatal("已退订仍发短信")
	}
}

func TestSMSConcurrentReplayAndUnconfirmed(t *testing.T) {
	e := newEnv(t)
	uid, _ := e.user("13800001081")
	_, err := e.d.DB.Exec(e.ctx, `INSERT INTO notify_settings(user_id,settings) VALUES ($1,'{"balance_alert":{"sms":true}}')`, uid)
	if err != nil {
		t.Fatal(err)
	}
	makeTask := func() outbox.Task {
		id, err := Send(e.ctx, e.d.DB, Message{Kind: KindBalanceAlert, UserID: uid, Title: "余额", Body: "提醒"})
		if err != nil {
			t.Fatal(err)
		}
		return outbox.Task{Payload: []byte(fmt.Sprintf(`{"message_id":%d}`, id))}
	}
	tasks := []outbox.Task{makeTask(), makeTask()}
	f := &fakeNotice{}
	ch := smsChannel{sender: f, templates: map[string]string{"balance": "SMS_100000009"}}
	results := make(chan error, 6)
	for i := 0; i < 6; i++ {
		go func(i int) { results <- deliverSMS(e.ctx, e.d.DB, tasks[i%2], ch) }(i)
	}
	for i := 0; i < 6; i++ {
		if err := <-results; err != nil {
			t.Fatal(err)
		}
	}
	if f.calls.Load() != 1 {
		t.Fatal("并发重放只应发一次")
	}
	if _, err = e.d.DB.Exec(e.ctx, `UPDATE sms_deliveries SET reserved_at=now()-interval '2 hours'`); err != nil {
		t.Fatal(err)
	}
	f.fail = true
	next := makeTask()
	if err := deliverSMS(e.ctx, e.d.DB, next, ch); err == nil || bytes.Contains([]byte(err.Error()), []byte("private")) {
		t.Fatal("未知结果必须报告并去掉上游原文")
	}
	if err := deliverSMS(e.ctx, e.d.DB, next, ch); err != nil || f.calls.Load() != 2 {
		t.Fatal("渠道已调用但超时时不能重复发件")
	}
}
