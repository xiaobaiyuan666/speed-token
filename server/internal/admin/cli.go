package admin

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"unicode/utf8"

	"github.com/jackc/pgx/v5"

	"speedtoken/server/internal/platform/audit"
	"speedtoken/server/internal/platform/auth"
	"speedtoken/server/internal/platform/db"
	"speedtoken/server/internal/platform/enum"
	"speedtoken/server/internal/platform/httpx"
	"speedtoken/server/internal/platform/ids"
)

// CLIStaff 是 `speedtoken admin-create` 的输入。
type CLIStaff struct {
	Username    string
	DisplayName string
	Role        enum.StaffRole
	Password    string // 从标准输入读，不进命令行参数与环境变量
}

// ErrStaffExists 是账号名重复。
var ErrStaffExists = errors.New("账号名已存在")

// CreateStaffCLI 在服务器上直接建一个后台账号（生产初始化首个超管的唯一途径）。
//
// 与管理端「新建后台账号」同一套规则：账号名格式、密码策略（至少 10 位、字母加数字）、
// must_change_password = true（首次登录先改密）、不生成 TOTP（totp_secret_enc 为空，首次登录强制绑定，
// 走管理端现有的 totp_setup_required 流程）。审计操作人记为系统（after.via = "cli"），密码不进审计。
// 账号名重复返回 ErrStaffExists，不覆盖已有账号（重置密码请在管理端由另一位超管操作）。
func CreateStaffCLI(ctx context.Context, b db.Beginner, in CLIStaff) (int64, error) {
	username := normUsername(in.Username)
	if !usernameRe.MatchString(username) {
		return 0, errors.New("账号名为 3–32 位小写字母、数字、下划线、点或短横线，以字母开头")
	}
	if !in.Role.Valid() {
		return 0, errors.New("--role 取 super、ops、finance")
	}
	name := strings.TrimSpace(in.DisplayName)
	if utf8.RuneCountInString(name) > 32 {
		return 0, errors.New("显示名不能超过 32 字")
	}
	if err := checkPasswordPolicy(in.Password); err != nil {
		var he *httpx.Error
		msg := err.Error()
		if errors.As(err, &he) {
			msg = strings.TrimPrefix(he.Message, "新")
		}
		return 0, fmt.Errorf("密码不符合要求：%s", msg)
	}
	if strings.EqualFold(in.Password, username) {
		return 0, errors.New("密码不能与账号名相同")
	}
	hash, err := auth.HashPassword(in.Password)
	if err != nil {
		return 0, err
	}
	id := ids.New()
	err = db.InTx(ctx, b, func(tx pgx.Tx) error {
		_, err := tx.Exec(ctx, `INSERT INTO staff (id, username, display_name, password_hash, role, status, must_change_password, created_by)
			VALUES ($1, $2, NULLIF($3, ''), $4, $5, $6, true, NULL)`, id, username, name, hash, int16(in.Role), enum.StaffActive)
		if db.IsUniqueViolation(err, "") {
			return ErrStaffExists
		}
		if err != nil {
			return err
		}
		st, err := loadStaff(ctx, tx, `id = $1`, id)
		if err != nil {
			return err
		}
		after := staffSnapshot(st)
		after["via"] = "cli"
		return audit.Write(ctx, tx, audit.Entry{ActorType: enum.ActorSystem, Action: "staff.create", ObjectType: "staff",
			ObjectID: ids.Format(ids.Staff, id), After: after})
	})
	if err != nil {
		return 0, err
	}
	return id, nil
}
