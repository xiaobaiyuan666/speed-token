package wiring

import (
	"context"
	"net/http/httptest"
	"strings"
	"testing"

	"speedtoken/server/internal/platform/config"
	"speedtoken/server/internal/platform/paychan"
)

func TestMockpayDevOnly(t *testing.T) {
	d := testDeps(t)
	d.Pay = paychan.NewDevRegistry(paychan.NewMock([]byte("s"), nil))
	d.Config.Env = "dev" // IsDev 改为白名单后，空 Env 按生产处理
	ctx := context.Background()
	if _, err := d.DB.Exec(ctx, `INSERT INTO users (id, phone) VALUES (77, '13800000077')`); err != nil {
		t.Fatal(err)
	}
	if _, err := d.DB.Exec(ctx, `INSERT INTO recharge_orders (id, order_no, user_id, amount, channel) VALUES (1, 'RCTEST1', 77, 10000000, 1)`); err != nil {
		t.Fatal(err)
	}

	h := BuildHTTP(d, false).Public
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest("GET", "/api/dev/mockpay/RCTEST1", nil))
	// 支付页存在；回调经完整中间件链投递到 /api/callback/pay/mockpay（payment 模块注册前是 404，页面如实显示）
	if rec.Code != 200 || !strings.Contains(rec.Body.String(), "RCTEST1") || !strings.Contains(rec.Body.String(), "HTTP ") {
		t.Fatalf("%d %s", rec.Code, rec.Body.String())
	}

	// 生产环境不注册
	d2 := testDeps(t)
	d2.Pay = d.Pay
	d2.Config = &config.Config{Env: "prod", EngineCallbackHeader: "x-st-callback-secret", EngineCallbackToken: "s"}
	rec = httptest.NewRecorder()
	BuildHTTP(d2, false).Public.ServeHTTP(rec, httptest.NewRequest("GET", "/api/dev/mockpay/RCTEST1", nil))
	if rec.Code != 404 {
		t.Fatalf("prod should not expose mockpay page: %d", rec.Code)
	}
}
