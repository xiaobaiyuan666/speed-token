package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"os"
	"strings"

	"speedtoken/server/internal/admin"
	"speedtoken/server/internal/app"
	"speedtoken/server/internal/platform/config"
	"speedtoken/server/internal/platform/db"
	"speedtoken/server/internal/platform/enum"
	"speedtoken/server/internal/platform/ids"
)

// runPlatformSeller 建（或升级）平台自营卖家（admin.CreatePlatformSeller）。在 api 容器里执行：
//
//	docker compose exec api-a speedtoken platform-seller --by admin                       # 平台托管账号（不能登录，管理端「托管账号」进入）
//	docker compose exec api-a speedtoken platform-seller --phone 13800000000 --by admin   # 用该手机号短信登录的账号
func runPlatformSeller(ctx context.Context, cfg *config.Config, args []string, stdout io.Writer) error {
	fs := flag.NewFlagSet("platform-seller", flag.ContinueOnError)
	fs.SetOutput(os.Stderr)
	phone := fs.String("phone", "", "可选：用手机号短信登录的账号；不填 = 平台托管账号")
	by := fs.String("by", "", "执行人后台账号名（须是在用超管）")
	limit := fs.Int("listing-limit", 200, "挂牌上限（不低于现值）")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if strings.TrimSpace(*by) == "" {
		return errors.New("--by 必填（在用超管的后台账号名）")
	}
	ids.SetNode(-1) // 在 api 容器里 exec 时与正在运行的 api 错开节点号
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
	r, err := admin.CreatePlatformSeller(ctx, d, admin.PlatformSellerInput{Phone: *phone, StaffID: staffID, ListingLimit: *limit, Via: "cli"})
	if err != nil {
		return err
	}
	state := map[bool]string{true: "已新建", false: "已升级"}[r.Created]
	how := "平台托管账号：在管理端「托管账号」里进入它的卖家中心"
	if *phone != "" {
		how = "用该手机号短信验证码登录"
	}
	fmt.Fprintf(stdout, "平台自营卖家 %s %s：企业实名「%s」已通过、卖家协议已签、自营、挂牌上限 ≥ %d、可卖出=%v；po_platform_seller 已指向它。%s。\n",
		ids.Format(ids.User, r.UserID), state, r.Operator, *limit, r.CanSell, how)
	return nil
}
