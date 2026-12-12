-- Key 周期额度 / 速率上限 / 预警阈值（00 A392；《方案-对标补齐》第 3 档）。
--
-- 买家给每把 API Key 设：
--   quota_period         周期：0 不设 1 按天 2 按周 3 按月（北京时间自然日 / 周一起的自然周 / 自然月）
--   period_limit_micros  每周期花费上限（微元，buyer_cost 口径）；NULL = 不限。quota_period=0 时忽略
--   rpm_limit            每分钟请求数上限；NULL = 不限（仍受平台/全局限流）
--   tpm_limit            每分钟 token 数上限；NULL = 不限
--   alert_thresholds_ppm 预警阈值（百万分比，升序），默认 80%、100%；周期额度与总额度（quota_limit）都按它发预警
-- 网关执行（K1 组）读这几列；Key 管理接口与预警（K2 组）写它们。

SET LOCAL lock_timeout = '5s';

ALTER TABLE api_keys
  ADD COLUMN quota_period SMALLINT NOT NULL DEFAULT 0 CHECK (quota_period BETWEEN 0 AND 3),
  ADD COLUMN period_limit_micros BIGINT NULL CHECK (period_limit_micros IS NULL OR period_limit_micros > 0),
  ADD COLUMN rpm_limit INT NULL CHECK (rpm_limit IS NULL OR rpm_limit > 0),
  ADD COLUMN tpm_limit INT NULL CHECK (tpm_limit IS NULL OR tpm_limit > 0),
  ADD COLUMN alert_thresholds_ppm INT[] NOT NULL DEFAULT '{800000,1000000}';
