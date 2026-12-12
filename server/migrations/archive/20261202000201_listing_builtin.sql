-- 上架与验真内置自动化（00 D84，《方案-内置自动化》第 2 批「上架」）。
--
-- （1）删除 auto_approve_min_days：上架前「开通不满 14 天转人工」删掉，新卖家先上架，改由上架后 100% 抽查 + 2 小时指纹抽检
--      + 抽查期内不结算（listing_new_seller_days 天）把关；该键的系统设置复核单一并删除（外键指向 system_settings，记录在审计日志）。
-- （2）listing_audits 由系统按抽检结果自动出结论（review.listing_followups）：handled_by 可以为空（系统），
--      加 auto_extends 记「样本不足 / 有异常顺延」的次数（最多 3 次）；新卖家抽查期限改为上架后 listing_new_seller_days 天，
--      与指纹抽检加密、结算暂挂同一个窗口——存量未出结论的新卖家抽查把期限顺延到同一口径。
-- （3）平台自营托管账号的挂牌不再抽查：存量未出结论的由系统标「无问题」（说明写明原因）。
-- （4）listing_auto_retests 加 human_reason：指纹、附加量暂停改为系统自动重测，只有例外（30 天内第二次、复测灰区或失败、
--      有进行中的认定程序、卖家等级为观察、附加量不固定、买家承担附加量且仍偏大）写明原因、停止自动重测，转「暂停待复核」。
-- 加锁照 00 A80（7）：lock_timeout 5 秒；新约束 NOT VALID；加的列不带易变默认。

SET LOCAL lock_timeout = '5s';

DELETE FROM setting_change_requests WHERE key = 'auto_approve_min_days';
DELETE FROM system_settings WHERE key = 'auto_approve_min_days';

ALTER TABLE listing_audits DROP CONSTRAINT IF EXISTS listing_audits_check;
ALTER TABLE listing_audits ADD CONSTRAINT listing_audits_handled_chk CHECK (result IS NULL OR handled_at IS NOT NULL) NOT VALID;
ALTER TABLE listing_audits ADD COLUMN auto_extends SMALLINT NOT NULL DEFAULT 0;
COMMENT ON COLUMN listing_audits.handled_by IS '处理人；系统按抽检结果自动出结论时为空（D84）';
COMMENT ON COLUMN listing_audits.auto_extends IS 'D84 系统自动出结论时因样本不足或有异常顺延的次数（最多 3 次，之后按现有结果出结论）';

UPDATE listing_audits la SET due_at = GREATEST(la.due_at, COALESCE(l.listed_at, la.created_at) + make_interval(days =>
       COALESCE((SELECT (value #>> '{}')::int FROM system_settings WHERE key = 'listing_new_seller_days'), 14)))
  FROM listings l WHERE l.id = la.listing_id AND la.reason = 1 AND la.result IS NULL;

UPDATE listing_audits la SET result = 1, handled_at = now(), note = '平台自营挂牌不抽查（D84），系统标记无问题'
  FROM users u LEFT JOIN seller_profiles sp ON sp.user_id = u.id
 WHERE u.id = la.seller_id AND la.result IS NULL AND u.managed_by_platform AND COALESCE(sp.is_self_operated, false);

ALTER TABLE listing_auto_retests ADD COLUMN human_reason TEXT;
COMMENT ON COLUMN listing_auto_retests.human_reason IS 'D84 指纹、附加量暂停不再自动重测、转人工复核的原因（为空 = 系统自动重测中）';
