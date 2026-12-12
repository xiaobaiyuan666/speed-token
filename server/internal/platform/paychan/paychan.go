// Package paychan 是支付渠道的接口、注册表与开发替身 mockpay。
//
// payment 模块只依赖 Channel 接口：下单拿支付地址、回调验签解析、主动查单；退款、关单、查退款是 refund.go 的可选接口。
// 生产注册表（cmd/speedtoken prod.go）：api、worker 注册 wechatpay 与 alipay，不注册 mockpay；probe 为空注册表。
// 开发环境的注册表把微信、支付宝都指向 Mock。
//
// mockpay 流程（只在非生产环境）：
//
//	下单 Create → PayURL = /api/dev/mockpay/{order_no}
//	浏览器打开该地址（底座在 app/wiring 注册，非生产才有）→ 模拟支付成功：
//	  按真实回调流程 POST /api/callback/pay/mockpay（带签名头，经完整中间件链在进程内投递）→ payment 模块验签入账
//	payment 主动查单 Query → 读 Redis 里 mockpay 记下的支付结果
package paychan

import (
	"context"
	"errors"
	"net/http"
	"time"

	"speedtoken/server/internal/platform/enum"
	"speedtoken/server/internal/platform/money"
)

// CreateRequest 是下单请求。
type CreateRequest struct {
	OrderNo  string       // recharge_orders.order_no
	Amount   money.Micros // 实付，到分
	Subject  string       // 商品描述，如「SpeedToken 充值」
	ClientIP string
	ExpireAt time.Time
}

// Payment 是下单结果。
type Payment struct {
	PayURL string // 前端跳转或生成二维码的地址
}

// Notify 是验签通过后的支付结果（回调或主动查单）。
type Notify struct {
	OrderNo        string
	ChannelTradeNo string       // 渠道流水号，写 recharge_orders.channel_trade_no（按渠道幂等）
	Amount         money.Micros // 渠道实收，payment 必须与订单金额核对
	Paid           bool
	PaidAt         time.Time
	PayerAccount   string // 付款账户标识（明文），payment 自己哈希后写 payer_account_hash，不落明文
}

// Channel 是一个支付渠道。
type Channel interface {
	Name() string // 回调路径名：/api/callback/pay/{Name}
	Create(ctx context.Context, req CreateRequest) (Payment, error)
	// ParseNotify 验签并解析回调；验签失败返回 ErrBadSignature（payment 返回 401，不入账）。
	ParseNotify(r *http.Request, body []byte) (Notify, error)
	// AckNotify 写渠道要求的成功应答（入账事务提交后调用）。
	AckNotify(w http.ResponseWriter)
	// Query 主动查单；没有支付结果时 Paid=false。
	Query(ctx context.Context, orderNo string) (Notify, error)
}

// ErrNotConfigured 表示该渠道没有接入。
var ErrNotConfigured = errors.New("paychan: 支付渠道尚未接入")

// ErrBadSignature 表示回调验签失败。
var ErrBadSignature = errors.New("paychan: 回调验签失败")

// Registry 按 recharge_orders.channel 和回调路径名查渠道。
//
// 生产另有一个动态来源（SetResolver）——后台「系统设置 › 渠道与站点」里打开的微信支付、支付宝。
// 每次查都先问它（它按配置指纹缓存客户端，改了配置自动换新客户端，回调验签用的就是新密钥），它没有再用启动时按环境变量登记的。
type Registry struct {
	byChannel map[int16]Channel
	byName    map[string]Channel
	mock      *Mock

	resolve Resolver
	names   map[string]int16
}

// Resolver 返回后台配置的渠道客户端；ok=false 表示后台没打开或配置不可用。
type Resolver func(channel int16) (Channel, bool)

// SetResolver 设置动态来源。names 是回调路径名 → 渠道（wechat → ChannelWechat、alipay → ChannelAlipay）。
func (r *Registry) SetResolver(names map[string]int16, f Resolver) {
	r.resolve, r.names = f, names
}

func (r *Registry) dynamic(channel int16) (Channel, bool) {
	if r.resolve == nil {
		return nil, false
	}
	return r.resolve(channel)
}

// NewRegistry 创建空注册表（生产：渠道接入前为空）。
func NewRegistry() *Registry {
	return &Registry{byChannel: map[int16]Channel{}, byName: map[string]Channel{}}
}

// Register 登记渠道：channel 是 enum.ChannelWechat / ChannelAlipay。
func (r *Registry) Register(channel int16, c Channel) {
	r.byChannel[channel] = c
	r.byName[c.Name()] = c
}

// NewDevRegistry 返回开发环境注册表：微信、支付宝都走 mockpay。
func NewDevRegistry(m *Mock) *Registry {
	r := NewRegistry()
	r.Register(enum.ChannelWechat, m)
	r.Register(enum.ChannelAlipay, m)
	r.mock = m
	return r
}

// ForChannel 返回订单渠道对应的实现；对公转账（ChannelOffline）没有在线渠道。
func (r *Registry) ForChannel(channel int16) (Channel, error) {
	if c, ok := r.dynamic(channel); ok {
		return c, nil
	}
	if c, ok := r.byChannel[channel]; ok {
		return c, nil
	}
	return nil, ErrNotConfigured
}

// Has 表示该在线渠道已接入（生产可以一个都没接）。nil 注册表一律 false。
func (r *Registry) Has(channel int16) bool {
	if r == nil {
		return false
	}
	if _, ok := r.dynamic(channel); ok {
		return true
	}
	_, ok := r.byChannel[channel]
	return ok
}

// HasStatic 表示该渠道有启动时登记的（按环境变量构造的）客户端，不看后台配置（管理端显示「当前生效来源」）。
func (r *Registry) HasStatic(channel int16) bool {
	if r == nil {
		return false
	}
	_, ok := r.byChannel[channel]
	return ok
}

// ByName 按回调路径名查渠道（/api/callback/pay/{name}）。
func (r *Registry) ByName(name string) (Channel, bool) {
	if ch, ok := r.names[name]; ok {
		if c, ok := r.dynamic(ch); ok {
			return c, true
		}
	}
	c, ok := r.byName[name]
	return c, ok
}

// Mock 返回开发替身；生产注册表返回 nil。
func (r *Registry) Mock() *Mock {
	if r == nil {
		return nil
	}
	return r.mock
}
