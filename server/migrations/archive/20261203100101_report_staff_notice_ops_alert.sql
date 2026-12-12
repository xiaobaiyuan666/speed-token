-- 评审 R1（2026-11-27）：服务器运行告警（服务中断、磁盘将满、引擎异常等，来自 Alertmanager）也写进后台铃铛。
-- 原来告警机器人没配时这些告警只打一行 ERROR 日志就丢掉了。staff_notifications 增加一类 ops_alert「运行告警」，
-- 由 api 的 POST /internal/alerts/{route}（report/alertforward.go）写入：发给启用的超管，ops 路由另给运营、finance 路由另给财务。
-- 加锁照 00 A80（7）：lock_timeout 5 秒；只改 CHECK。

SET LOCAL lock_timeout = '5s';

ALTER TABLE staff_notifications DROP CONSTRAINT IF EXISTS staff_notifications_kind_check;
ALTER TABLE staff_notifications ADD CONSTRAINT staff_notifications_kind_check
  CHECK (kind IN ('new_todo', 'overdue', 'mismatch', 'reviewed', 'alert', 'ops_alert'));
COMMENT ON TABLE staff_notifications IS 'D54 T-O5 员工通知中心：新待办、超期、核对不平、你发起的单被复核、风控告警（D84，任务 report.staff_notify 生成）、运行告警（评审 R1，Alertmanager 经 api 转发时写入）';
