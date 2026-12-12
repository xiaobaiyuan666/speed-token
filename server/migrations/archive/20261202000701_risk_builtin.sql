-- 内置自动化第 1 批·风控、内容安全与平台运维（00 D84，《方案-内置自动化》第 4 节；逐项清单第 6 组）。
--
-- （1）员工通知新增一类 alert「风控告警」：告警类（L1）风控事件只通知运营、不进待办，每条推一次（report.staff_notify）。
-- （2）单管理员模式开着时（生产默认），一个人只点一次：以下几处发起即生效，不再有「待复核 / 待审批」中间状态。
--      存量的中间状态行在这里一次性处理（单管理员模式关着时不动，照旧等另一人复核）：
--      · 关联交易线索「已发起确认 / 排除、待超管复核」：退回「待处理」（清掉待复核的操作），财务再点一次即生效；
--        发起的依据（requested_note）与审计记录保留。不在迁移里执行冲正或释放暂挂（这些要走业务代码）。
--      · 命中正文查看申请「待审批」：记为驳回（审批人记为申请人），说明「请重新申请」——单管理员模式下重新申请即批准；
--      · 系统设置修改「待复核」：记为驳回（复核人记为发起人），说明「请重新提交」——单管理员模式下保存即生效；
--      · 服务费率「待复核」：记为驳回（复核人记为发起人），说明「请重新发起」——单管理员模式下发起即生效；
--      · 官方端点「待复核」：新增的记为停用、修改的丢弃待复核内容（与复核驳回同一写法），说明「请重新发起」。
--      原发起记录都在审计日志里。
-- 加锁照 00 A80（7）：lock_timeout 5 秒；只改 CHECK 与少量行。

SET LOCAL lock_timeout = '5s';

ALTER TABLE staff_notifications DROP CONSTRAINT IF EXISTS staff_notifications_kind_check;
ALTER TABLE staff_notifications ADD CONSTRAINT staff_notifications_kind_check
  CHECK (kind IN ('new_todo', 'overdue', 'mismatch', 'reviewed', 'alert'));
COMMENT ON TABLE staff_notifications IS 'D54 T-O5 员工通知中心：新待办、超期、核对不平、你发起的单被复核、风控告警（D84，任务 report.staff_notify 生成）';

DO $$
BEGIN
  IF COALESCE((SELECT value FROM system_settings WHERE key = 'approval_single_admin'), 'true'::jsonb) <> 'true'::jsonb THEN
    RETURN;
  END IF;

  UPDATE related_party_links
     SET pending_action = NULL, applicant_id = NULL, requested_at = NULL
   WHERE status = 1 AND pending_action IS NOT NULL;

  UPDATE content_hit_view_requests
     SET status = 3, reviewer = applicant, reviewed_at = now(),
         review_note = '00 D84：单管理员模式下填写理由即可查看，原待审批申请关闭，请重新申请'
   WHERE status = 1;

  UPDATE setting_change_requests
     SET status = 3, reviewed_by = requested_by, reviewed_at = now(),
         review_opinion = '00 D84：单管理员模式下保存即生效，原待复核修改关闭，如仍需修改请重新提交'
   WHERE status = 1;

  UPDATE service_fee_rules
     SET status = 3, reviewed_by = created_by, reviewed_at = now(), updated_at = now(),
         review_opinion = '00 D84：单管理员模式下发起即生效，原待复核规则关闭，如仍需调整请重新发起'
   WHERE status = 1;

  UPDATE official_endpoints
     SET status = CASE WHEN pending_action = 'create' THEN 3 ELSE status END,
         reviewed_by = requested_by, reviewed_at = now(),
         review_note = '00 D84：单管理员模式下发起即生效，原待复核变更关闭，如仍需变更请重新发起',
         last_requested_by = requested_by, pending_action = NULL, pending_payload = NULL, requested_by = NULL, requested_at = NULL
   WHERE pending_action IS NOT NULL;
END $$;
