package report

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"speedtoken/server/internal/app"
	"speedtoken/server/internal/platform/chancfg"
	"speedtoken/server/internal/platform/config"
	"speedtoken/server/internal/platform/crypto"
	"speedtoken/server/internal/platform/dbtest"
	"speedtoken/server/internal/platform/httpx"
	"speedtoken/server/internal/platform/settings"
)

// 机器人不可用时改发邮件；运行告警一律写进后台铃铛（ops_alert，超管 + 路由对应的角色，同一告警每人只写一次）。
func TestAlertForwardFallbackBellAndEmail(t *testing.T) {
	pool := dbtest.New(t)
	ctx := context.Background()
	k, err := crypto.NewLocalKMS("v1", crypto.GenerateKeyB64(), "")
	if err != nil {
		t.Fatal(err)
	}
	env := crypto.NewEnvelope(k)
	set := settings.New(pool)
	st := chancfg.New(set, pool, env, env)
	d := &app.Deps{Process: app.ProcAPI, Config: &config.Config{Env: "dev"}, Log: slog.New(slog.NewTextHandler(io.Discard, nil)), DB: pool,
		Settings: set, Channels: st}
	// 超管、运营、财务、停用的超管
	for _, s := range []struct {
		id           int64
		role, status int16
	}{{9101, 3, 1}, {9102, 1, 1}, {9103, 2, 1}, {9104, 3, 2}} {
		if _, err := pool.Exec(ctx, `INSERT INTO staff (id, username, password_hash, role, status) VALUES ($1, $2, 'x', $3, $4)`,
			s.id, fmt.Sprintf("r1_%d", s.id), s.role, s.status); err != nil {
			t.Fatal(err)
		}
	}
	var mails []string
	mailOK, mailErr, robotErr := true, error(nil), error(nil)
	f := &alertForwarder{d: d, now: func() time.Time { return time.Date(2026, 11, 27, 1, 0, 0, 0, time.UTC) },
		send: func(context.Context, RobotTarget, string) error { return robotErr },
		mail: func(_ context.Context, subject, text string) (bool, error) {
			if mailErr != nil {
				return true, mailErr
			}
			if mailOK {
				mails = append(mails, subject+"\n"+text)
			}
			return mailOK, nil
		}}
	h := httpx.Handle(f.handle)
	post := func(route string, body []byte) (int, string) {
		req := httptest.NewRequest(http.MethodPost, "/internal/alerts/"+route, bytes.NewReader(body))
		req.SetPathValue("route", route)
		req.Header.Set("Content-Type", "application/json")
		w := httptest.NewRecorder()
		h.ServeHTTP(w, req)
		return w.Code, w.Body.String()
	}
	bell := func(staff int64) int {
		var n int
		if err := pool.QueryRow(ctx, `SELECT count(*) FROM staff_notifications WHERE staff_id = $1 AND kind = 'ops_alert'`, staff).Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n
	}
	// 机器人没配：改发邮件，200
	if code, body := post("ops", amBody("firing", 1)); code != 200 || !strings.Contains(body, `"email"`) {
		t.Fatalf("没配机器人应改发邮件: %d %s", code, body)
	}
	if len(mails) != 1 || !strings.Contains(mails[0], "【SpeedToken 告警】1 条告警中") || !strings.Contains(mails[0], "WalletInvariantBroken") {
		t.Fatalf("邮件: %q", mails)
	}
	// 铃铛：超管、运营各 1 条；财务（ops 路由）、停用账号没有
	if bell(9101) != 1 || bell(9102) != 1 || bell(9103) != 0 || bell(9104) != 0 {
		t.Fatalf("铃铛: 超管 %d 运营 %d 财务 %d 停用 %d", bell(9101), bell(9102), bell(9103), bell(9104))
	}
	var title, target string
	if err := pool.QueryRow(ctx, `SELECT title, target FROM staff_notifications WHERE staff_id = 9101 AND kind = 'ops_alert'`).Scan(&title, &target); err != nil {
		t.Fatal(err)
	}
	if title != "运行告警：钱包不变量不成立，立即停止自动入账" || target != alertBellTarget {
		t.Fatalf("铃铛内容: %q %q", title, target)
	}
	// Alertmanager 重复推送同一告警：铃铛不重复写；finance 路由给财务
	post("ops", amBody("firing", 1))
	post("finance", amBody("firing", 1))
	if bell(9101) != 1 || bell(9102) != 1 || bell(9103) != 1 {
		t.Fatalf("重复推送不应重复写: %d %d %d", bell(9101), bell(9102), bell(9103))
	}
	// 恢复的不写铃铛
	post("ops", amBody("resolved", 1))
	if bell(9101) != 1 {
		t.Fatalf("恢复不应写铃铛: %d", bell(9101))
	}
	// 机器人没配、邮件也没配：200，不转发（不让 Alertmanager 无限重试）
	mailOK = false
	if code, body := post("ops", amBody("firing", 1)); code != 200 || !strings.Contains(body, `"forwarded":false`) {
		t.Fatalf("都没配应 200 不转发: %d %s", code, body)
	}
	// 配了机器人但发送失败：邮件兜底成功 200；邮件也失败 502（Alertmanager 重试）
	sp, _ := chancfg.SpecOf(chancfg.Robots)
	ch, err := chancfg.Normalize(sp, chancfg.Change{Enabled: true, Values: map[string]string{"alert_kind": "wecom"},
		SetSecrets: map[string]string{"alert_url": "https://qyapi.weixin.qq.com/cgi-bin/webhook/send?key=x"}})
	if err != nil {
		t.Fatal(err)
	}
	if err := st.Save(ctx, pool, sp, ch, 1); err != nil {
		t.Fatal(err)
	}
	st.Invalidate()
	robotErr, mailOK = errors.New("robot down"), true
	n := len(mails)
	if code, _ := post("ops", amBody("firing", 1)); code != 200 || len(mails) != n+1 {
		t.Fatalf("机器人失败应邮件兜底: %d %d", code, len(mails)-n)
	}
	mailErr = errors.New("smtp down")
	if code, _ := post("ops", amBody("firing", 1)); code != http.StatusBadGateway {
		t.Fatalf("机器人与邮件都失败应 502: %d", code)
	}
	// 机器人正常：不发邮件
	robotErr, mailErr = nil, nil
	n = len(mails)
	if code, _ := post("ops", amBody("firing", 1)); code != 200 || len(mails) != n {
		t.Fatalf("机器人正常不应发邮件: %d %d", code, len(mails)-n)
	}
}

// 告警接收邮箱：邮件渠道里填的优先，否则运营主体联系邮箱；格式不对的不用。
func TestAlertEmailTo(t *testing.T) {
	c := chancfg.Config{Values: map[string]string{"alert_to": "ops@example.com"}}
	if got := AlertEmailTo(context.Background(), nil, c); got != "ops@example.com" {
		t.Fatal(got)
	}
	for _, bad := range []string{"", "nope", "a@", "@b", "a@b.com,c@d.com", "a b@c.com"} {
		if got := AlertEmailTo(context.Background(), nil, chancfg.Config{Values: map[string]string{"alert_to": bad}}); got != "" {
			t.Fatalf("%q → %q", bad, got)
		}
	}
}
