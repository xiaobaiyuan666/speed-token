-- 「量大」没有固定合同值。样本下限可调，0 关闭，只向运营告警。
SET LOCAL lock_timeout = '5s';

INSERT INTO system_settings (key, value, default_value, description)
VALUES ('key_4xx_min_requests', '100', '100', '单 Key 近 10 分钟的 4xx 错误率告警最低样本数，0 关闭')
ON CONFLICT (key) DO NOTHING;
