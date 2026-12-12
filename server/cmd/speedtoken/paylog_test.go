package main

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"strings"
	"testing"

	"speedtoken/server/internal/platform/chancfg"
)

type fakePayEnabled struct {
	on  map[string]bool
	err error
}

func (f fakePayEnabled) Enabled(_ context.Context, code string) (bool, error) {
	return f.on[code], f.err
}

// 就绪报告 C4：环境变量没配支付时，启动日志按管理端渠道开关判断，不再在管理端已启用时仍报「一个都没开通」。
func TestLogPayChannelsFollowsAdminConfig(t *testing.T) {
	ctx := context.Background()
	run := func(st payEnabledReader, envOff bool) (slog.Level, string) {
		var buf bytes.Buffer
		lv := logPayChannels(ctx, st, envOff, slog.New(slog.NewTextHandler(&buf, nil)))
		return lv, buf.String()
	}
	if lv, out := run(fakePayEnabled{}, false); lv != slog.LevelInfo || out != "" {
		t.Fatalf("环境变量已配支付时不该打日志: %v %q", lv, out)
	}
	if lv, out := run(fakePayEnabled{}, true); lv != slog.LevelWarn || !strings.Contains(out, "也都未启用") {
		t.Fatalf("管理端也没启用应 WARN: %v %q", lv, out)
	}
	lv, out := run(fakePayEnabled{on: map[string]bool{chancfg.Alipay: true}}, true)
	if lv != slog.LevelInfo || strings.Contains(out, "一个都没开通") || !strings.Contains(out, "支付宝") {
		t.Fatalf("管理端启用了支付宝应 INFO 并写明: %v %q", lv, out)
	}
	if lv, out := run(fakePayEnabled{err: errors.New("db down")}, true); lv != slog.LevelWarn || strings.Contains(out, "一个都没开通") || !strings.Contains(out, "以管理端") {
		t.Fatalf("读开关失败应提示以管理端为准: %v %q", lv, out)
	}
	if lv, out := run(nil, true); lv != slog.LevelWarn || !strings.Contains(out, "不读管理端") {
		t.Fatalf("没有渠道配置存储时: %v %q", lv, out)
	}
}

// 短信启动日志同样按管理端开关判断：管理端已启用时不再报「短信未接入」。
func TestLogSMSChannelFollowsAdminConfig(t *testing.T) {
	ctx := context.Background()
	run := func(st payEnabledReader, envOff bool) (slog.Level, string) {
		var buf bytes.Buffer
		lv := logSMSChannel(ctx, st, envOff, slog.New(slog.NewTextHandler(&buf, nil)))
		return lv, buf.String()
	}
	if lv, out := run(fakePayEnabled{}, false); lv != slog.LevelInfo || out != "" {
		t.Fatalf("环境变量已配短信时不该打日志: %v %q", lv, out)
	}
	if lv, out := run(fakePayEnabled{}, true); lv != slog.LevelWarn || !strings.Contains(out, "短信也未启用") {
		t.Fatalf("管理端也没启用应 WARN: %v %q", lv, out)
	}
	if lv, out := run(fakePayEnabled{on: map[string]bool{chancfg.SMS: true}}, true); lv != slog.LevelInfo || strings.Contains(out, "未接入") {
		t.Fatalf("管理端启用了短信应 INFO: %v %q", lv, out)
	}
	if lv, out := run(fakePayEnabled{err: errors.New("db down")}, true); lv != slog.LevelWarn || !strings.Contains(out, "以管理端") {
		t.Fatalf("读开关失败应提示以管理端为准: %v %q", lv, out)
	}
}
