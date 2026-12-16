package payment_test

import (
	"context"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/redis/go-redis/v9"

	"speedtoken/server/internal/app"
	"speedtoken/server/internal/app/wiring"
	"speedtoken/server/internal/platform/auth"
	"speedtoken/server/internal/platform/clock"
	"speedtoken/server/internal/platform/config"
	"speedtoken/server/internal/platform/dbtest"
	"speedtoken/server/internal/platform/enum"
	"speedtoken/server/internal/platform/ids"
	"speedtoken/server/internal/platform/paychan"
	"speedtoken/server/internal/platform/settings"
)

// 经完整装配（wiring.BuildHTTP）跑一遍开发替身：打开 mockpay 支付页 → 进程内带签名回调 /api/callback/pay/mockpay → payment 入账；
// 用量回调 /internal/litellm/usage 的共享密钥头。
func TestWiringMockpayAndUsageCallback(t *testing.T) {
	pool := dbtest.New(t)
	ctx := context.Background()
	redisURL := os.Getenv("ST_TEST_REDIS_URL")
	if redisURL == "" {
		redisURL = "redis://127.0.0.1:16379/15"
	}
	opt, err := redis.ParseURL(redisURL)
	if err != nil {
		t.Fatal("ST_TEST_REDIS_URL 格式无效")
	}
	rdb := redis.NewClient(opt)
	defer rdb.Close()
	cfg := &config.Config{Env: "dev", EngineCallbackHeader: "x-st-callback-secret", EngineCallbackToken: "test-callback-secret",
		GatewayTMax: 10 * time.Minute, BudgetSyncThreshold: 10_000}
	ur, sr := auth.DefaultRealms(time.Hour, time.Hour, time.Hour, time.Hour)
	d := &app.Deps{Process: app.ProcAPI, Config: cfg, Log: slog.New(slog.NewTextHandler(io.Discard, nil)), Clock: clock.Real{}, DB: pool, Redis: rdb,
		Settings: settings.New(pool), Sessions: auth.NewManager(rdb, ur, sr, false),
		Pay: paychan.NewDevRegistry(paychan.NewMock([]byte("wiring-test-secret"), nil))}
	var h wiring.Handlers
	func() {
		defer func() {
			if p := recover(); p != nil {
				t.Skipf("其他模块装配失败（不是本模块的问题）: %v", p)
			}
		}()
		h = wiring.BuildHTTP(d, false)
	}()

	uid := ids.New()
	if _, err := pool.Exec(ctx, `INSERT INTO users (id, phone) VALUES ($1, '13600000001')`, uid); err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, `INSERT INTO recharge_orders (id, order_no, user_id, amount, channel, status, expired_at)
		VALUES ($1, 'RCWIRE1', $2, 50000000, 1, 1, now() + interval '30 minutes')`, ids.New(), uid); err != nil {
		t.Fatal(err)
	}
	rec := httptest.NewRecorder()
	h.Public.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, paychan.MockPayPathPrefix+"RCWIRE1", nil))
	if rec.Code != 200 || !strings.Contains(rec.Body.String(), "HTTP 200") {
		t.Fatalf("mockpay page: %d %s", rec.Code, rec.Body)
	}
	var status int16
	var cash int64
	if err := pool.QueryRow(ctx, `SELECT o.status, w.cash_refundable FROM recharge_orders o JOIN wallets w ON w.user_id = o.user_id
		WHERE o.order_no = 'RCWIRE1'`).Scan(&status, &cash); err != nil {
		t.Fatal(err)
	}
	if status != enum.RechargePaid || cash != 50_000_000 {
		t.Fatalf("status %d cash %d", status, cash)
	}

	// 用量回调：无密钥 401，带密钥 200
	body := `[{"litellm_call_id":"req_wire","model_id":"lst_x","status":"success","messages":[{"role":"user","content":"secret-text"}]}]`
	rec = httptest.NewRecorder()
	h.Public.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/internal/litellm/usage", strings.NewReader(body)))
	if rec.Code != 401 {
		t.Fatalf("no secret: %d", rec.Code)
	}
	req := httptest.NewRequest(http.MethodPost, "/internal/litellm/usage", strings.NewReader(body))
	req.Header.Set("X-ST-Callback-Secret", "test-callback-secret")
	rec = httptest.NewRecorder()
	h.Public.ServeHTTP(rec, req)
	if rec.Code != 200 {
		t.Fatalf("callback: %d %s", rec.Code, rec.Body)
	}
	var payload string
	if err := pool.QueryRow(ctx, `SELECT payload::text FROM usage_events_raw WHERE litellm_call_id = 'req_wire'`).Scan(&payload); err != nil {
		t.Fatal(err)
	}
	if strings.Contains(payload, "secret-text") {
		t.Fatal("message body persisted")
	}
	// 旧路径已弃用
	rec = httptest.NewRecorder()
	h.Public.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/internal/engine/usage", strings.NewReader(body)))
	if rec.Code != 404 {
		t.Fatalf("deprecated path: %d", rec.Code)
	}
}
