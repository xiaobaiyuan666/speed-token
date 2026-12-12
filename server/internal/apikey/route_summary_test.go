package apikey

import (
	"strings"
	"testing"

	"speedtoken/server/internal/platform/enum"
)

// Key 列表的「生效路由」摘要把账号级、Key 级与自定义路由叠加后写清楚。
func TestRouteSummary(t *testing.T) {
	k := &Key{RouteSource: enum.RouteAny}
	s := routeSummary(k, acctPrefs{RouteSource: enum.RouteAny})
	if s.Source.Code() != "any" || s.SourceFrom != "none" || s.Text != "官方直连与中转都可能命中；全部使用智能路由" {
		t.Fatalf("default %+v", s)
	}
	s = routeSummary(k, acctPrefs{RouteSource: enum.RouteOfficialOnly, SelfOnly: true})
	if s.Source.Code() != "official_only" || s.SourceFrom != "account" || !strings.Contains(s.Text, "只用官方直连（账户设置）") ||
		!strings.Contains(s.Text, "只用自营挂牌（账户设置）") {
		t.Fatalf("account %+v", s)
	}
	k = &Key{RouteSource: enum.RouteOfficialOnly, CustomRoutes: []RouteModel{{Model: "gpt-4o"}, {Model: "claude-sonnet-4"}}}
	s = routeSummary(k, acctPrefs{RouteSource: enum.RouteAny, AllowOverhead: true})
	if s.SourceFrom != "key" || s.CustomModels != 2 || !strings.Contains(s.Text, "该 Key 设置") || !strings.Contains(s.Text, "2 个模型使用自定义路由") ||
		!strings.Contains(s.Text, "允许附加提示词") {
		t.Fatalf("key %+v", s)
	}
	if s = routeSummary(k, acctPrefs{RouteSource: enum.RouteOfficialOnly}); s.SourceFrom != "both" {
		t.Fatalf("both %+v", s)
	}
}
