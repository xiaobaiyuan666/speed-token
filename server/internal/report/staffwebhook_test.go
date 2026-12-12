package report

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"speedtoken/server/internal/platform/enum"
	"speedtoken/server/internal/platform/ids"
	"speedtoken/server/internal/platform/outbox"
)

// 员工通知同步推群机器人——同一件事只推一次（与员工人数无关），个人消息不进群，经 outbox 处理函数真实 POST。
func TestStaffWebhookViaOutbox(t *testing.T) {
	f := setup(t)
	bg := context.Background()
	p := f.d.DB
	var mu sync.Mutex
	var got []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		var m struct {
			Text struct {
				Content string `json:"content"`
			} `json:"text"`
		}
		_ = json.Unmarshal(b, &m)
		mu.Lock()
		got = append(got, m.Text.Content)
		mu.Unlock()
		if r.URL.Query().Get("key") != "k1" {
			w.WriteHeader(404)
			return
		}
		_, _ = w.Write([]byte(`{"errcode":0,"errmsg":"ok"}`))
	}))
	defer srv.Close()
	if _, err := p.Exec(bg, `UPDATE system_settings SET value = $1 WHERE key = 'staff_notify_webhook'`,
		`{"kind": "wecom", "url": "`+srv.URL+`/cgi-bin/webhook/send?key=k1"}`); err != nil {
		t.Fatal(err)
	}
	f.d.Settings.Invalidate()

	fin := staffRow(t, f, "wfin", enum.RoleFinance)
	staffRow(t, f, "wsup1", enum.RoleSuper)
	staffRow(t, f, "wsup2", enum.RoleSuper)
	n := &staffNotifier{h: f.h}
	if err := n.Run(bg); err != nil { // 基线
		t.Fatal(err)
	}
	adj := ids.New()
	if _, err := p.Exec(bg, `INSERT INTO adjustments (id, target_type, target_id, ledger, amount, reason, applicant_id, status, created_at)
		VALUES ($1, 1, $2, 1, 100000, '测试', $3, 1, $4)`, adj, f.buyer, fin, f.now.Add(-50*time.Hour)); err != nil {
		t.Fatal(err)
	}
	if err := n.Run(bg); err != nil {
		t.Fatal(err)
	}
	if err := n.Run(bg); err != nil {
		t.Fatal(err)
	}
	var notes, tasks int
	_ = p.QueryRow(bg, `SELECT count(*) FROM staff_notifications WHERE kind IN ('new_todo', 'overdue')`).Scan(&notes)
	_ = p.QueryRow(bg, `SELECT count(*) FROM engine_sync_tasks WHERE kind = $1`, TaskStaffWebhook).Scan(&tasks)
	if notes < 4 || tasks != 2 {
		t.Fatalf("two supers × (new_todo + overdue) = %d notes, want 2 group tasks, got %d", notes, tasks)
	}
	// 复核结论是个人消息，不进群
	if _, err := p.Exec(bg, `UPDATE adjustments SET status = 2, decided_at = $2 WHERE id = $1`, adj, f.now); err != nil {
		t.Fatal(err)
	}
	if err := n.Run(bg); err != nil {
		t.Fatal(err)
	}
	var reviewed int
	_ = p.QueryRow(bg, `SELECT count(*) FROM staff_notifications WHERE kind = 'reviewed'`).Scan(&reviewed)
	_ = p.QueryRow(bg, `SELECT count(*) FROM engine_sync_tasks WHERE kind = $1`, TaskStaffWebhook).Scan(&tasks)
	if reviewed != 1 || tasks != 2 {
		t.Fatalf("reviewed %d tasks %d", reviewed, tasks)
	}

	h := SyncHandlers(f.d)[TaskStaffWebhook]
	if h == nil {
		t.Fatal("no handler")
	}
	rows, err := p.Query(bg, `SELECT id, kind, object_id, payload FROM engine_sync_tasks WHERE kind = $1 ORDER BY id`, TaskStaffWebhook)
	if err != nil {
		t.Fatal(err)
	}
	var ts []outbox.Task
	for rows.Next() {
		var x outbox.Task
		var pl []byte
		if err := rows.Scan(&x.ID, &x.Kind, &x.ObjectID, &pl); err != nil {
			t.Fatal(err)
		}
		if strings.Contains(string(pl), srv.URL) || strings.Contains(string(pl), "k1") {
			t.Fatalf("payload carries address/key: %s", pl)
		}
		x.Payload = pl
		ts = append(ts, x)
	}
	rows.Close()
	for _, x := range ts {
		if err := h(bg, x); err != nil {
			t.Fatal(err)
		}
	}
	if len(got) != 2 || !strings.HasPrefix(got[0], "【SpeedToken 员工通知】") {
		t.Fatalf("sent %q", got)
	}
	// 地址被拒（404）→ 永久失败；关掉配置后不再发
	if _, err := p.Exec(bg, `UPDATE system_settings SET value = $1 WHERE key = 'staff_notify_webhook'`,
		`{"kind": "wecom", "url": "`+srv.URL+`/cgi-bin/webhook/send?key=bad"}`); err != nil {
		t.Fatal(err)
	}
	f.d.Settings.Invalidate()
	if err := h(bg, ts[0]); err == nil || !strings.Contains(err.Error(), "404") {
		t.Fatalf("404 %v", err)
	}
	if _, err := p.Exec(bg, `UPDATE system_settings SET value = '{"kind": "", "url": ""}' WHERE key = 'staff_notify_webhook'`); err != nil {
		t.Fatal(err)
	}
	f.d.Settings.Invalidate()
	before := len(got)
	if err := h(bg, ts[0]); err != nil || len(got) != before {
		t.Fatalf("disabled %v %d", err, len(got))
	}
}
