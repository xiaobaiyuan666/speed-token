-- 功能模块开关（00 D79 第 2 批 / A413）：管理端侧栏里上线初期用不到的模块默认收在「更多」里，
-- 打开后回到所属分组常驻显示；关闭时仍收在「更多」中，有待办时照常显示到所属分组。只影响菜单展示，不影响权限与接口。
-- 键：procurement 平台采购与供应商、accounting 会计分录、bank_files 银行文件、account_links 关联账户、cases 违约认定。默认全部关闭。

SET LOCAL lock_timeout = '5s';

INSERT INTO system_settings (key, value, description) VALUES
  ('admin_modules', '{"procurement": false, "accounting": false, "bank_files": false, "account_links": false, "cases": false}',
   '管理端功能模块：打开的模块在侧栏所属分组常驻显示；关闭时收在「更多」中，有待办时仍显示。只影响菜单展示，不影响权限')
ON CONFLICT (key) DO NOTHING;
