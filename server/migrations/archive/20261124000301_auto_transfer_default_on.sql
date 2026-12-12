-- 余额不足时自动转入卖出收入：平台总开关默认打开（00 A393（补齐））。
--
-- 原迁移 20261122000501 把 income_auto_transfer_enabled 默认设为 false，功能装好后用不了。
-- 卖家要在「收入与结算 › 转入记录」逐人开启，转入走与手动「随时转」相同的规则（前置校验、关联方暂挂、集中度复核、
-- 单笔下限、平台单日上限），不新增资金风险，因此默认打开；该键保留为运营的紧急关停开关（关掉后任务不跑、页面不能开启）。
-- 默认值改成 true（界面「恢复默认」按新值）；当前值只在还等于原默认值（没人改过）时改成 true，运营已手动改过的保留。

SET LOCAL lock_timeout = '5s';

UPDATE system_settings
   SET value = CASE WHEN value = COALESCE(default_value, 'false'::jsonb) AND value = 'false'::jsonb THEN 'true'::jsonb ELSE value END,
       default_value = 'true'::jsonb,
       description = '00 A391 余额不足时自动转入卖出收入：平台总开关（00 A393（补齐）起默认打开，作运营紧急关停用）。卖家在「收入与结算 › 转入记录」自行开启并设置阈值、每次金额、每天上限'
 WHERE key = 'income_auto_transfer_enabled';
