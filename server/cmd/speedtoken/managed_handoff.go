package main

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"os"
	"strings"

	"speedtoken/server/internal/app"
	"speedtoken/server/internal/platform/audit"
	"speedtoken/server/internal/platform/auth"
	"speedtoken/server/internal/platform/config"
	"speedtoken/server/internal/platform/db"
	"speedtoken/server/internal/platform/enum"
	"speedtoken/server/internal/platform/ids"
)

// runManagedHandoff 在服务器上签发平台托管账号的一次性交接码（与管理端「托管账号 › 进入卖家中心」同一机制，60 秒、只能用一次；
// 只对 managed_by_platform 的账号有效）。有服务器 root 权限的运维不经两步验证即可签发，审计记 via=cli 与执行超管。
//
//	docker compose exec api-a speedtoken managed-handoff --by admin [--account usr_…]   # 不填 --account 时取唯一的平台自营托管账号
func runManagedHandoff(ctx context.Context, cfg *config.Config, args []string, stdout io.Writer) error {
	fs := flag.NewFlagSet("managed-handoff", flag.ContinueOnError)
	fs.SetOutput(os.Stderr)
	account := fs.String("account", "", "托管账号 usr_…（可选）")
	by := fs.String("by", "", "执行人后台账号名（须是在用超管）")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if strings.TrimSpace(*by) == "" {
		return errors.New("--by 必填")
	}
	d, cleanup, err := newDeps(ctx, cfg, slog.New(slog.NewTextHandler(io.Discard, nil)), app.ProcAPI)
	if err != nil {
		return err
	}
	defer cleanup()
	var staffID int64
	if err := d.DB.QueryRow(ctx, `SELECT id FROM staff WHERE username = $1 AND role = $2 AND status = $3`,
		strings.ToLower(strings.TrimSpace(*by)), enum.RoleSuper, enum.StaffActive).Scan(&staffID); err != nil {
		if db.IsNoRows(err) {
			return fmt.Errorf("没有在用超管 %q", *by)
		}
		return err
	}
	var uid int64
	if *account != "" {
		if uid, err = ids.Parse(ids.User, *account); err != nil {
			return errors.New("--account 不是用户 ID")
		}
	}
	err = d.DB.QueryRow(ctx, `SELECT u.id FROM users u LEFT JOIN seller_profiles sp ON sp.user_id = u.id
		WHERE u.managed_by_platform AND u.status = $1 AND ($2 = 0 OR u.id = $2) ORDER BY COALESCE(sp.is_self_operated, false) DESC, u.id LIMIT 1`,
		enum.UserActive, uid).Scan(&uid)
	if db.IsNoRows(err) {
		return errors.New("没有这个托管账号（真实用户的账号不能这样进入）")
	}
	if err != nil {
		return err
	}
	b := make([]byte, 32)
	if _, err := rand.Read(b); err != nil {
		return err
	}
	tok := hex.EncodeToString(b)
	if err := d.Redis.Set(ctx, auth.HandoffKey(tok), fmt.Sprintf("%d:%d", uid, staffID), auth.HandoffTTL).Err(); err != nil {
		return err
	}
	if err := audit.Write(ctx, d.DB, audit.Entry{ActorType: enum.ActorStaff, ActorID: staffID, Action: "user.managed_enter", ObjectType: "user",
		ObjectID: ids.Format(ids.User, uid), After: map[string]any{"via": "cli"}}); err != nil {
		return err
	}
	base := strings.TrimRight(strings.TrimSpace(os.Getenv("ST_PUBLIC_WEB_BASE")), "/")
	fmt.Fprintf(stdout, "%s/auth/handoff#%s\n", base, tok)
	return nil
}
