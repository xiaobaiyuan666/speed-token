-- 库里已存的说明文字正式化（2026-11-21）。
--
-- 20261129000301 只改了迁移执行时已有的行；之后从同一个导入文件复核通过的数据导入，仍把文件原文写进了费率备注，
-- 并自动生成「数据导入 imp_…」这类复核意见（管理端「费率与限价」「官方端点」直接显示原始单号）。
-- 代码已改为：复核意见不再自动生成（导入单号只记审计 after.init_import），费率备注写正式说明。
-- 这里只改仍等于原值的行；导入单的 payload、digest 与审计记录不动。三列均可为 NULL。

SET LOCAL lock_timeout = '5s';

-- 1. 平台默认服务费规则备注去掉内部编号
UPDATE service_fee_rules
   SET note = '平台服务费 0.6%（覆盖支付与交易成本）'
 WHERE note = '平台服务费 0.6%（覆盖支付与交易成本）；00 A410';

-- 2. 导入自动生成的复核意见（「数据导入 imp_…」「初始化导入 imp_…」）清空；人工填写的意见不动
UPDATE service_fee_rules
   SET review_opinion = NULL
 WHERE review_opinion ~ '^(数据导入|初始化导入) imp_[0-9a-z]+$';

UPDATE official_endpoints
   SET review_note = NULL
 WHERE review_note ~ '^(数据导入|初始化导入) imp_[0-9a-z]+$';

-- 3. 导入单备注里的「上线首批：…（00 A410）」改为正式说明
UPDATE init_import_requests
   SET note = '境内模型目录与官方端点、平台服务费 0.6%、用户服务协议、卖家服务协议、隐私政策（2026-11-21 版）、中转隐私披露'
 WHERE note LIKE '上线首批：%（00 A410）';
