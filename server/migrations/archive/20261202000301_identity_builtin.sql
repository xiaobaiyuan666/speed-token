-- 内置自动化：卖家身份与信用（00 D84，《方案-内置自动化》逐项清单第 2 组）。
--
-- （1）实名：自动核验改为内置（接了核验渠道就调，没接按「未接入核验渠道」转人工，人工审核一次即生效）；关联检查命中只记进详情、
--      不再单独转人工；删除「个人实名核验一致自动通过」开关 kyc_individual_auto_pass。实名事后抽查取消：删除抽查比例与处理期限
--      kyc_audit_ratio_ppm、kyc_audit_workdays；kyc_audits 只留历史，当时未处理的记为 4（抽查已取消、未检查），不再进待办。
--      这些键的系统设置复核单一并删除（setting_change_requests.key 外键指向 system_settings，原记录仍在审计日志）。
-- （2）卖家申诉：提交即由系统受理，出结论一次生效（原「初审 → 另一人复核」合成一步）。存量「待受理」（1）与「待复核」（6）
--      一律转为「处理中」（5）：待复核的初审草案保留在 proposal，管理员打开即预填，确认一次生效。
--      系统直接出结论的裁定人为空（= 系统），更正 / 驳回的约束改为只要求依据与时间。
-- （3）等级人工调整：超管发起或单管理员模式下发起即生效。存量「待审批」（1）作废（5，end_reason = canceled），需要的重新发起即生效
--      （生效要按实时数据重算等级、校验硬规则，不能在迁移里直接改成生效）。
-- （4）卖家档案修改：超管发起或单管理员模式下发起即生效。存量「待复核」（1）记为已驳回（3）并注明原因，需要的重新发起即生效
--      （发起后档案可能已变，不在迁移里直接套用）。复核人记发起人本人（00 D77 已去掉「复核人 <> 发起人」的库约束）。
-- （5）认定程序：超管出结论或单管理员模式下出结论即结案。存量「已出结论待复核」（4）按复核退回的口径回到出结论前的状态
--      （pre_conclude_status，缺省为已申诉 3），由管理员再出一次结论即结案（结案要冲正或解除暂挂，不能在迁移里做）。
-- 迁移只改状态，不补写审计（每张单的发起、复核记录仍在审计日志与各自的时间线里）。

SET LOCAL lock_timeout = '5s';

-- （1）实名
DELETE FROM setting_change_requests WHERE key IN ('kyc_individual_auto_pass', 'kyc_audit_ratio_ppm', 'kyc_audit_workdays');
DELETE FROM system_settings WHERE key IN ('kyc_individual_auto_pass', 'kyc_audit_ratio_ppm', 'kyc_audit_workdays');

ALTER TABLE kyc_audits DROP CONSTRAINT IF EXISTS kyc_audits_result_check;
ALTER TABLE kyc_audits ADD CONSTRAINT kyc_audits_result_check CHECK (result IN (1, 2, 3, 4)) NOT VALID;
COMMENT ON COLUMN kyc_audits.result IS '1 无问题 2 有问题、已撤销实名 3 有问题、记录早已失效且无依赖它生效的实名，无可撤销 4 抽查已取消（00 D84，未检查）';
COMMENT ON TABLE kyc_audits IS 'D60 Z06/Z07 实名事后抽查；00 D84 取消，只留历史';
-- 「有结论就有处理人」改为不含 4（取消是系统做的，没有处理人）
ALTER TABLE kyc_audits DROP CONSTRAINT IF EXISTS kyc_audits_check;
ALTER TABLE kyc_audits ADD CONSTRAINT kyc_audits_handled_check
  CHECK (result IS NULL OR result = 4 OR (handled_by IS NOT NULL AND handled_at IS NOT NULL)) NOT VALID;
UPDATE kyc_audits SET result = 4, handled_at = now(), note = '00 D84 取消实名事后抽查，未检查' WHERE result IS NULL;

-- （2）卖家申诉
UPDATE trust_appeals SET status = 5, handled_at = COALESCE(handled_at, now()), updated_at = now()
 WHERE status IN (1, 6);
-- 系统直接出结论（平台故障时段自动更正）时裁定人为空（= 系统）：原「更正 / 驳回必须有裁定人」放宽为必须有依据与时间
ALTER TABLE trust_appeals DROP CONSTRAINT IF EXISTS trust_appeals_check;
ALTER TABLE trust_appeals ADD CONSTRAINT trust_appeals_decided_check
  CHECK (status NOT IN (2, 3) OR (decision_basis IS NOT NULL AND decided_at IS NOT NULL)) NOT VALID;

-- （3）等级人工调整
UPDATE seller_grade_overrides SET status = 5, ended_at = now(), end_reason = 'canceled',
       end_note = '00 D84：调整改为发起即生效，未审批的作废，需要的请重新发起', updated_at = now()
 WHERE status = 1;

-- （4）卖家档案修改
UPDATE seller_profile_change_requests SET status = 3, reviewed_by = requested_by, reviewed_at = now(),
       review_opinion = '00 D84：卖家档案修改改为发起即生效，未复核的关闭，需要的请重新发起'
 WHERE status = 1;

-- （5）认定程序
UPDATE seller_cases SET status = COALESCE(pre_conclude_status, 3), updated_at = now()
 WHERE status = 4;
