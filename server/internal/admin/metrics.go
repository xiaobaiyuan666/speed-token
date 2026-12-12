package admin

import "github.com/prometheus/client_golang/prometheus"

// st_admin_login_failed_total：后台登录失败（密码错、缺两步验证码、验证码错或重放）。
// 不带账号、IP 标签（明细在审计日志与 Redis 计数里）。
var loginFailedTotal = prometheus.NewCounter(prometheus.CounterOpts{
	Name: "st_admin_login_failed_total",
	Help: "后台登录失败次数（密码错误、缺两步验证码、验证码错误或重放）。",
})

// Collectors 返回本包的指标（api 注册）。
func Collectors() []prometheus.Collector { return []prometheus.Collector{loginFailedTotal} }
