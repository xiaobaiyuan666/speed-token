// Package stepup 处理新设备登录后的敏感操作验证。
package stepup

import (
	"context"
	"errors"
	"net/http"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	"speedtoken/server/internal/app"
	"speedtoken/server/internal/platform/auth"
	"speedtoken/server/internal/platform/httpx"
)

const Window = 24 * time.Hour
const CodeHeader = "X-ST-Verification-Code"

func Deadline(s *auth.Session) time.Time {
	if s.DeviceUntil != nil {
		return *s.DeviceUntil
	}
	return s.CreatedAt.Add(Window) // 已有会话未记录设备时按本次登录时间计算
}

func Required(ctx context.Context, d *app.Deps) (bool, error) {
	if d == nil || d.Settings == nil {
		return false, nil
	}
	s := auth.UserSession(ctx)
	if s == nil {
		return false, httpx.E(httpx.CodeUnauthorized, "请先登录")
	}
	now := time.Now()
	if d.Clock != nil {
		now = d.Clock.Now()
	}
	if !now.Before(Deadline(s)) {
		return false, nil
	}
	return d.Settings.Bool(ctx, "new_device_verification")
}

// KeyCheck 在真正创建时执行，不改变已成功请求的幂等重放。
func KeyCheck(r *http.Request, d *app.Deps) func(pgx.Tx) error {
	return func(tx pgx.Tx) error { return Verify(r, d, tx, auth.PurposeKeyCreate) }
}

// Verify 在用户行已锁定后读取绑定手机号。验证码不进入业务请求体、幂等摘要或审计。
func Verify(r *http.Request, d *app.Deps, tx pgx.Tx, purpose auth.CodePurpose) error {
	ctx := r.Context()
	needed, err := Required(ctx, d)
	if err != nil || !needed {
		return err
	}
	if !d.Codes.Available() {
		return auth.ErrSMSUnavailable
	}
	code := strings.TrimSpace(r.Header.Get(CodeHeader))
	if code == "" {
		return httpx.E(httpx.CodeForbidden, "新设备登录后 24 小时内需验证已绑定的手机号").WithNext(string(purpose))
	}
	var phone string
	if err := tx.QueryRow(ctx, `SELECT phone FROM users WHERE id=$1`, auth.UserSession(ctx).SubjectID).Scan(&phone); err != nil {
		return err
	}
	err = d.Codes.Verify(ctx, phone, purpose, code)
	if errors.Is(err, auth.ErrCodeInvalid) {
		return httpx.BadRequest("验证码错误或已失效").WithNext(string(purpose))
	}
	return err
}
