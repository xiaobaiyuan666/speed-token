SET LOCAL lock_timeout = '5s';

-- 保留原有 24 小时计量证据，低成功率恢复后单独累计新的服务样本。
ALTER TABLE listings ADD COLUMN quality_recovered_at timestamptz;
COMMENT ON COLUMN listings.quality_recovered_at IS '最近一次从低成功率暂停恢复的时间，仅供质量自动暂停划分观察期';

-- 同一资产的多个挂牌可以合并到一项恢复检测。每条挂牌各自绑定当时的暂停和资产版本。
ALTER TABLE asset_probe_tasks ADD COLUMN resume_snapshot jsonb;
COMMENT ON COLUMN asset_probe_tasks.resume_snapshot IS '申请恢复时各挂牌的暂停时间、原因、发起方及资产版本，不含凭据';

ALTER TABLE verification_reports ADD COLUMN recovery_reason text;
COMMENT ON COLUMN verification_reports.recovery_reason IS '暂停期间发起验真的暂停原因，配合创建时间防止旧报告解除新暂停';

-- 请求开始时的在售状态时间，旧探活即使晚到也不计入恢复后的连续失败。
ALTER TABLE verification_probe_calls ADD COLUMN liveness_epoch timestamptz;
COMMENT ON COLUMN verification_probe_calls.liveness_epoch IS '探活发出时的挂牌状态变更时间，其他探针及旧数据为空';
