package asset

import (
	"encoding/json"
	"strconv"

	"context"
	"net/netip"
	"speedtoken/server/internal/platform/httpx"
	"strings"
	"time"

	"speedtoken/server/internal/app"
	"speedtoken/server/internal/platform/auth"
	"speedtoken/server/internal/platform/enum"
	"speedtoken/server/internal/platform/ids"
	"speedtoken/server/internal/platform/settings"
)

func nowOf(d *app.Deps) time.Time {
	if d != nil && d.Clock != nil {
		return d.Clock.Now().UTC()
	}
	return time.Now().UTC()
}

func settingInt(ctx context.Context, s *settings.Store, key string, def int64) int64 {
	if s == nil {
		return def
	}
	v, err := s.Int64(ctx, key)
	if err != nil {
		return def
	}
	return v
}

// testResolver 让测试替换 DNS 解析（nil 用系统解析）；devHostsOverride 让测试替换开发白名单。
var (
	testResolver     Resolver
	devHostsOverride map[string]string
)

// checkerFor 按系统设置与配置构造地址校验器。开发白名单只在非生产环境生效。
func checkerFor(ctx context.Context, d *app.Deps) *Checker {
	c := &Checker{Resolver: testResolver, AllowedPorts: []int{443}}
	if d.Settings != nil {
		var ports []int
		if err := d.Settings.Get(ctx, settings.AllowedPorts, &ports); err == nil && len(ports) > 0 {
			c.AllowedPorts = ports
		}
	}
	if d.Config != nil {
		// 平台自己 = 出口 IP + 入口 / 负载均衡 IP + 平台域名（防把平台自己的 API 挂成上游回环转卖）
		for _, s := range strings.Split(d.Config.PlatformIPList(), ",") {
			if a, err := netip.ParseAddr(strings.TrimSpace(s)); err == nil {
				c.PlatformIPs = append(c.PlatformIPs, a)
			}
		}
		c.PlatformHosts = d.Config.PlatformHostnames()
		if d.Config.IsDev() {
			c.DevHosts = devHostsFromEnv()
			if devHostsOverride != nil {
				c.DevHosts = devHostsOverride
			}
		}
	}
	return c
}

func uidOf(ctx context.Context) int64 {
	uid, _ := auth.UserID(ctx)
	return uid
}

func staffOf(ctx context.Context) int64 {
	if s := auth.StaffSession(ctx); s != nil {
		return s.SubjectID
	}
	return 0
}

func fmtID(k ids.Kind, id int64) string { return ids.Format(k, id) }

func fmtIDPtr(k ids.Kind, id *int64) *string {
	if id == nil {
		return nil
	}
	s := ids.Format(k, *id)
	return &s
}

// maskKey 把 Key 指纹显示成「****9xQ2」（只给后四位）。
func maskKey(fp string) string {
	if i := strings.LastIndex(fp, "…"); i >= 0 {
		return "****" + fp[i+len("…"):]
	}
	if len(fp) > 4 {
		return "****" + fp[len(fp)-4:]
	}
	return "****"
}

// inReview 表示「审核中」（界面标签覆盖验真中、待审核两态）。
func inReview(s int16) bool { return s == enum.ListingVerifying || s == enum.ListingPendingReview }

func strPtr(s string) *string {
	if s == "" {
		return nil
	}
	return &s
}

func itoa(n int) string { return strconv.Itoa(n) }

func jsonUnmarshal(b []byte, v any) error { return json.Unmarshal(b, v) }

var notFoundAsset = httpx.NotFound("资产不存在")

const (
	enumListed = enum.ListingListed
	enumPaused = enum.ListingPaused
)
