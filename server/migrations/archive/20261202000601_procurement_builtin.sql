-- 平台采购内置自动化（00 D84，《方案-内置自动化》第 4 节第 3 批「采购与银行回单」）。
--
-- （1）上线前暂挂抵扣的人工核对清单（po_hold_consumed_review，A122（4））下线：核对接口、逾期自动抵扣与手工暂挂抵扣前的拦截已删除。
--      未核对完的行在这里一次性标为已处理（resolved_by 为空 = 系统，note 写明原因）；表与已核对的记录只留历史，
--      第 13 项不变式对列入清单的台账照旧不比消耗明细（那些台账的消耗明细本来就认不全）。
-- （2）两个复核门槛只在多人模式下用：单管理员模式下提交即发出、登记即生效（approval.OneStep），说明里写清楚。
-- 两步改一步的存量中间状态（采购单待复核 / 待审批、付款登记待复核、追加预付待审批、售价待复核、扣款待超管审批、供应商申请待复核）
-- 不在 SQL 里改（要写时间线、按当前数据重做校验、走台账），由 procurement.monitor 在单管理员模式下一次性处理（legacy_d84.go）。

SET LOCAL lock_timeout = '5s';

UPDATE po_hold_consumed_review
   SET resolved_at = now(),
       note = 'D84 一次性清理：人工核对清单下线，暂挂收入恢复参与追偿抵扣（核对差额见 expected / matched）'
 WHERE resolved_at IS NULL;

UPDATE system_settings
   SET description = 'D33 采购单预付总额超过该值（5 万元）时须超管审批；D84 起单管理员模式下提交即发出（审批人记提交人），只在多人模式下生效'
 WHERE key = 'po_review_threshold';

UPDATE system_settings
   SET description = 'D33 单笔付款、到账登记超过该值（5 万元）需第二位财务（或超管）复核；D84 起单管理员模式下登记即生效，只在多人模式下生效'
 WHERE key = 'po_payment_review_threshold';
