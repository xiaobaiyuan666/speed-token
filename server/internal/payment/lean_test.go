package payment

import (
	"errors"
	"slices"
	"testing"

	"speedtoken/server/internal/platform/enum"
	"speedtoken/server/internal/platform/httpx"
	"speedtoken/server/internal/platform/paychan"
)

// 精简上线：在线渠道一个都没接时，在线下单直接 503「在线支付暂未开通」，不建订单；对公转账照常；
// recharge-limits 的 online_channels 只列接入了的渠道。
func TestLeanLaunchNoOnlineChannel(t *testing.T) {
	f := newFx(t)
	if got := f.s.onlineChannels(); !slices.Equal(got, []string{"wechat", "alipay"}) {
		t.Fatalf("开发注册表两个都有: %v", got)
	}
	f.s.Pay = paychan.NewRegistry()
	if got := f.s.onlineChannels(); got == nil || len(got) != 0 {
		t.Fatalf("没接渠道应为空数组（JSON []）: %#v", got)
	}
	before := f.scalar(`SELECT count(*) FROM recharge_orders`)
	for _, ch := range []int16{enum.ChannelWechat, enum.ChannelAlipay} {
		_, err := f.s.Create(f.ctx, CreateRequest{UserID: f.user, Amount: 20_000_000, Channel: ch})
		var he *httpx.Error
		if !errors.As(err, &he) || he.Code != httpx.CodeUnavailable || he.Message != OnlinePayUnavailableMessage {
			t.Fatalf("channel %d: %v", ch, err)
		}
	}
	if n := f.scalar(`SELECT count(*) FROM recharge_orders`); n != before {
		t.Fatalf("没接渠道不应建订单：%d → %d", before, n)
	}
	// 只接了支付宝
	f.s.Pay.Register(enum.ChannelAlipay, f.mock)
	if got := f.s.onlineChannels(); !slices.Equal(got, []string{"alipay"}) {
		t.Fatal(got)
	}
	if _, err := f.s.Create(f.ctx, CreateRequest{UserID: f.user, Amount: 20_000_000, Channel: enum.ChannelAlipay}); err != nil {
		t.Fatal(err)
	}
	if _, err := f.s.Create(f.ctx, CreateRequest{UserID: f.user, Amount: 20_000_000, Channel: enum.ChannelWechat}); err == nil {
		t.Fatal("微信没接应拒绝")
	}
}
