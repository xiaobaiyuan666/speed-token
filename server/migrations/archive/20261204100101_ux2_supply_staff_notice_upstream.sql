-- 评审 M2（2026-11-27）：平台自己（自营、托管账号）名下的上游平台发出的通知——上游余额不足、成本变动、亏损暂停、降幅待确认——
-- 原来只进托管账号的站内信，管理员的铃铛、群机器人都收不到。staff_notifications 增加一类 upstream「上游平台」，
-- 由任务 report.staff_notify 每分钟把这几类站内信（notify kind 37、38、39）同时写成员工通知（发给启用的超管）并推群机器人。
-- 加锁照 00 A80（7）：lock_timeout 5 秒；只改 CHECK。

SET LOCAL lock_timeout = '5s';

ALTER TABLE staff_notifications DROP CONSTRAINT IF EXISTS staff_notifications_kind_check;
ALTER TABLE staff_notifications ADD CONSTRAINT staff_notifications_kind_check
  CHECK (kind IN ('new_todo', 'overdue', 'mismatch', 'reviewed', 'alert', 'ops_alert', 'upstream'));
COMMENT ON TABLE staff_notifications IS 'D54 T-O5 员工通知中心：新待办、超期、核对不平、你发起的单被复核、风控告警（D84，任务 report.staff_notify 生成）、运行告警（评审 R1，Alertmanager 经 api 转发时写入）、上游平台（评审 M2，平台自营与托管账号的上游通知同步给超管）';
