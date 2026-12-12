package auth

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"sync/atomic"
	"testing"
	"time"

	"speedtoken/server/internal/platform/httpx"
)

// fakeSender 记录调用次数，按 err 返回。
type fakeSender struct {
	calls atomic.Int64
	err   error
}

func (f *fakeSender) SendCode(context.Context, string, string, CodePurpose) error {
	f.calls.Add(1)
	return f.err
}

func clearCodeKeys(t *testing.T, c *Codes, phone string) {
	t.Helper()
	cst := time.Now().In(time.FixedZone("CST", 8*3600))
	keys := []string{"st:auth:code_day:" + cst.Format("20060102") + ":" + phone, "st:auth:code_hour:" + cst.Format("2006010215") + ":" + phone}
	for _, p := range []CodePurpose{PurposeRegister, PurposeLogin, PurposeReset, PurposeBind} {
		keys = append(keys, "st:auth:code:"+string(p)+":"+phone, "st:auth:code_cd:"+string(p)+":"+phone)
	}
	c.rdb.Del(context.Background(), keys...)
	t.Cleanup(func() { c.rdb.Del(context.Background(), keys...) })
}

// 短信平台限频（alisms.ErrRateLimited 带 429「发送太频繁」）原样透出，不再一律 503；
// 普通错误仍是 503；生产按自然小时每号 5 条，第 6 条本地就拒绝、不发请求。
func TestCodesSenderErrorsAndHourlyCap(t *testing.T) {
	rdb := testRedis(t)
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	ctx := context.Background()

	t.Run("限频透出", func(t *testing.T) {
		s := &fakeSender{err: errors.Join(errors.New("alisms: isv.BUSINESS_LIMIT_CONTROL"), httpx.E(httpx.CodeTooManyRequests, "发送太频繁，请稍后再试"))}
		c := NewCodes(rdb, false, "", s, log)
		clearCodeKeys(t, c, "13900000101")
		err := c.Send(ctx, "13900000101", PurposeLogin)
		var he *httpx.Error
		if !errors.As(err, &he) || he.Code != httpx.CodeTooManyRequests || he.Message != "发送太频繁，请稍后再试" || he.HTTPStatus() != 429 {
			t.Fatalf("应透出 429: %v", err)
		}
		if he.Cause == nil {
			t.Fatal("内部原因应保留给日志")
		}
	})

	t.Run("其他错误仍是 503", func(t *testing.T) {
		s := &fakeSender{err: errors.New("dial tcp: connection refused")}
		c := NewCodes(rdb, false, "", s, log)
		clearCodeKeys(t, c, "13900000102")
		err := c.Send(ctx, "13900000102", PurposeLogin)
		var he *httpx.Error
		if !errors.As(err, &he) || he.Code != httpx.CodeUnavailable {
			t.Fatalf("应为 503: %v", err)
		}
	})

	t.Run("生产每小时 5 条", func(t *testing.T) {
		s := &fakeSender{}
		c := NewCodes(rdb, false, "", s, log)
		phone := "13900000103"
		clearCodeKeys(t, c, phone)
		for i := 0; i < 5; i++ {
			if err := c.Send(ctx, "13900000103", PurposeLogin); err != nil {
				t.Fatalf("第 %d 条: %v", i+1, err)
			}
			c.rdb.Del(ctx, "st:auth:code_cd:login:"+phone) // 跳过 60 秒冷却（不依赖 TTL 实时过期）
		}
		err := c.Send(ctx, "13900000103", PurposeLogin)
		var he *httpx.Error
		if !errors.As(err, &he) || he.Code != httpx.CodeTooManyRequests {
			t.Fatalf("第 6 条应被拒: %v", err)
		}
		if n := s.calls.Load(); n != 5 {
			t.Fatalf("发送器调用 %d 次，应为 5", n)
		}
	})

	t.Run("开发环境不受小时限制", func(t *testing.T) {
		c := NewCodes(rdb, true, "", nil, log)
		phone := "13900000104"
		clearCodeKeys(t, c, phone)
		for i := 0; i < 7; i++ {
			if err := c.Send(ctx, "13900000104", PurposeLogin); err != nil {
				t.Fatalf("第 %d 条: %v", i+1, err)
			}
			c.rdb.Del(ctx, "st:auth:code_cd:login:"+phone) // 跳过 60 秒冷却（不依赖 TTL 实时过期）
		}
	})
}

// 全平台验证码短信日预算——换号码也绕不过，超量拒绝且不再调短信平台；开发环境不生效。
func TestCodesGlobalDailyBudget(t *testing.T) {
	rdb := testRedis(t)
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	ctx := context.Background()
	day := time.Now().In(time.FixedZone("CST", 8*3600)).Format("20060102")
	gk := "st:auth:code_global_day:" + day
	rdb.Del(ctx, gk)
	t.Cleanup(func() { rdb.Del(context.Background(), gk) })

	s := &fakeSender{}
	c := NewCodes(rdb, false, "", s, log)
	c.GlobalDailyMax = 2
	phones := []string{"13900000201", "13900000202", "13900000203"}
	for _, p := range phones {
		clearCodeKeys(t, c, p)
	}
	for _, p := range phones[:2] {
		if err := c.Send(ctx, p, PurposeRegister); err != nil {
			t.Fatalf("预算内应放行: %v", err)
		}
	}
	err := c.Send(ctx, phones[2], PurposeRegister)
	var he *httpx.Error
	if !errors.As(err, &he) || he.Code != httpx.CodeUnavailable {
		t.Fatalf("超过全平台日预算应拒绝: %v", err)
	}
	if n := s.calls.Load(); n != 2 {
		t.Fatalf("超量后不应再调短信平台: calls=%d", n)
	}

	// 开发环境不计全平台预算
	dev := NewCodes(rdb, true, "", nil, log)
	dev.GlobalDailyMax = 1
	clearCodeKeys(t, dev, "13900000204")
	if err := dev.Send(ctx, "13900000204", PurposeRegister); err != nil {
		t.Fatalf("开发环境不受全平台预算限制: %v", err)
	}
}
