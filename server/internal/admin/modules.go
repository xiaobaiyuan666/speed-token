package admin

// 功能模块开关：系统设置 admin_modules（迁移 20261129000401_admin_modules.sql），
// {"procurement","accounting","bank_files","account_links","cases"} → bool，默认全部 false。
// 只决定管理端侧栏里这些模块常驻所属分组还是收在「更多」里（有待办时总会显示），不影响权限与接口。
// 所有员工都要用它画菜单，所以随 /auth/me 与登录响应下发（modules），系统设置接口仍只给超管。

import (
	"bytes"
	"context"
	"encoding/json"

	"speedtoken/server/internal/platform/db"
	"speedtoken/server/internal/platform/httpx"
)

// AdminModulesKey 是系统设置键名。
const AdminModulesKey = "admin_modules"

// adminModuleNames 是全部模块（顺序即界面顺序）。
var adminModuleNames = []string{"procurement", "accounting", "bank_files", "account_links", "cases"}

// adminModuleLabels 是模块的界面名称（校验提示用）。
var adminModuleLabels = map[string]string{
	"procurement": "平台采购与供应商", "accounting": "会计分录", "bank_files": "银行文件", "account_links": "关联账户", "cases": "违约认定",
}

// loadAdminModules 读模块开关；没有这一行或读失败按全部关闭。返回的 map 恒含全部模块。
func loadAdminModules(ctx context.Context, q db.Querier) map[string]bool {
	out := map[string]bool{}
	for _, k := range adminModuleNames {
		out[k] = false
	}
	if q == nil {
		return out
	}
	var raw []byte
	if err := q.QueryRow(ctx, `SELECT value FROM system_settings WHERE key = $1`, AdminModulesKey).Scan(&raw); err != nil {
		return out
	}
	var m map[string]bool
	if json.Unmarshal(raw, &m) != nil {
		return out
	}
	for _, k := range adminModuleNames {
		out[k] = m[k]
	}
	return out
}

// validAdminModules 校验并规范化 admin_modules：只认已知模块、值为开关；没写的模块按关闭补齐。
func validAdminModules(val []byte) ([]byte, error) {
	var m map[string]json.RawMessage
	if err := json.NewDecoder(bytes.NewReader(val)).Decode(&m); err != nil {
		return nil, httpx.BadRequest("「功能模块」的格式不正确")
	}
	out := map[string]bool{}
	for _, k := range adminModuleNames {
		out[k] = false
	}
	for k, raw := range m {
		if _, ok := adminModuleLabels[k]; !ok {
			return nil, httpx.BadRequest("「功能模块」中有未知的模块，请刷新页面后重试")
		}
		var b bool
		if err := json.Unmarshal(raw, &b); err != nil {
			return nil, httpx.BadRequest("「功能模块」中「" + adminModuleLabels[k] + "」须为开或关")
		}
		out[k] = b
	}
	return json.Marshal(out)
}

// modulesFlag 给 /auth/me 与登录响应。
func (h *handler) modulesFlag(ctx context.Context) map[string]bool {
	if h.d == nil || h.d.DB == nil {
		return nil
	}
	return loadAdminModules(ctx, h.d.DB)
}
