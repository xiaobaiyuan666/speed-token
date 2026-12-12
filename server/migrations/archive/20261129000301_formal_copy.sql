-- 界面文案正式化（00 A411，2026-11-21）。
--
-- 1. 上线首批数据导入单的备注：原备注带内部编号与口语（「上线首批：…（00 A410）」），管理端「模型目录 › 数据导入」直接显示。
--    只改仍等于原值的行（导入文件原文的摘要 digest 与 payload 不动，审计记录不变；payload 里的备注由接口展示前转写）。
-- 2. 同批写入的平台默认服务费规则备注「…；00 A410」去掉编号（只改仍等于原值的行）。
-- 3. agreement_clauses 的默认值（「恢复默认」用）仍带「（待律师复核）」「（待律师、税务师复核）」草稿标记，
--    20261128000601 只改了当前值；这里把默认值里的标记一并去掉（只去标记，其余文字不动）。
--
-- system_settings.description 不在这里改：说明原文里的编号是数据（自动化面板按 Z 编号归组、「待确认启用」与是否要复核按原文判断），
-- 管理端展示前由 formal.Clean 统一转成正式说明（server/internal/platform/formal）。

SET LOCAL lock_timeout = '5s';

UPDATE init_import_requests
   SET note = '境内模型目录与官方端点、平台服务费 0.6%、用户服务协议、卖家服务协议、隐私政策（2026-11-21 版）、中转隐私披露'
 WHERE note = '上线首批：境内模型目录与官方端点、平台默认服务费 0.6%、用户服务协议 / 卖家服务协议 / 隐私政策 2026-11-21 版、中转隐私披露（00 A410）';

UPDATE service_fee_rules
   SET note = '平台服务费 0.6%（覆盖支付与交易成本）'
 WHERE note = '平台服务费 0.6%（覆盖支付与交易成本）；00 A410';

UPDATE system_settings
   SET default_value = replace(replace(default_value::text, '（待律师、税务师复核）', ''), '（待律师复核）', '')::jsonb
 WHERE key = 'agreement_clauses'
   AND (default_value::text LIKE '%（待律师复核）%' OR default_value::text LIKE '%（待律师、税务师复核）%');

-- 4. 导入写入的官方端点、平台服务费规则的复核意见「初始化导入 imp_…」改为「数据导入 imp_…」（与界面名称一致）。
UPDATE official_endpoints SET review_note = '数据导入 ' || substr(review_note, 7)
 WHERE review_note LIKE '初始化导入 imp\_%';
UPDATE service_fee_rules SET review_opinion = '数据导入 ' || substr(review_opinion, 7)
 WHERE review_opinion LIKE '初始化导入 imp\_%';
