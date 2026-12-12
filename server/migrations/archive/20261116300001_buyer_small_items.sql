-- 平台自动化第一批「登录注册、买家小项」（00 D53、A148～A152；方案-自动化与体验优化 T-B2、T-B11（示例）、T-B13、T-B14、T-B15、T-B16、T-B9）。
--
-- （1）wallets.alert_configured_at、alert_auto（T-B15）：余额预警被设置过的时间——买家自己改过或关过（PUT /wallet/alert），或系统在首次充值到账时自动开过。
--      系统只在 alert_threshold 与 alert_configured_at 都为空（从没设置过）时自动开；买家关掉后（alert_threshold 为空、alert_configured_at 非空）不会再被打开。
--      不回填老数据：已有预警线的 alert_threshold 非空，本来就不会被自动改；老用户也早过了首次充值。wallets 是扣费热表，不做整表 UPDATE。
-- （2）identity_verifications.org_code（T-B16）：企业实名的统一社会信用代码明文，开票信息按它带出税号。只给企业存，个人证件号仍只存密文。
--      依据：统一社会信用代码是企业登记的公开信息（营业执照、国家企业信用信息公示系统公开），invoice_profiles.tax_no 本来就存明文；
--      api 进程只有证件号的加密权限（03 安全约定），不存明文就带不出税号。老记录不回填（解密只在 worker），这些企业只带出抬头、税号按哈希比对一致性。
--      「与实名不一致」只提示不落库。
-- （3）系统设置 auto_balance_alert_default（默认开；关掉后首次充值不再自动开预警）。
-- 加锁照 00 A80（7）：lock_timeout 5 秒；加的列不带默认。

SET LOCAL lock_timeout = '5s';

ALTER TABLE identity_verifications ADD COLUMN org_code TEXT;
COMMENT ON COLUMN identity_verifications.org_code IS 'T-B16 企业实名的统一社会信用代码明文（公开登记信息，开票信息带出税号用）；个人为空';

ALTER TABLE wallets ADD COLUMN alert_configured_at TIMESTAMPTZ, ADD COLUMN alert_auto BOOLEAN;
COMMENT ON COLUMN wallets.alert_auto IS 'T-B15 当前预警线是系统在首次充值时自动设的（true）；买家改过或关过为 false；为空 = 从没设置过';
COMMENT ON COLUMN wallets.alert_configured_at IS 'T-B15 余额预警最近一次被设置（买家改 / 关，或首次充值到账系统自动开）的时间；为空 = 从没设置过';

INSERT INTO system_settings (key, value, description) VALUES
  ('auto_balance_alert_default', 'true', 'D53 T-B15 首次充值到账时，余额预警从没设置过的，系统自动设为「充值金额的 20%」与常用模型低余额阈值中较大者（到元），站内信告知可改可关（关掉后首次充值不再自动开）')
ON CONFLICT (key) DO NOTHING;
