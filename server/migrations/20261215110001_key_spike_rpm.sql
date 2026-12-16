-- 0 只告警。临时上限与用户配置分开，网关直接按过期时间判断。
SET LOCAL lock_timeout = '5s';

INSERT INTO system_settings (key, value, default_value, description)
VALUES ('key_spike_rpm', '0', '0', 'Key 消费突增时的临时每分钟请求上限，0 只提醒')
ON CONFLICT (key) DO NOTHING;

CREATE TABLE IF NOT EXISTS api_key_spike_limits (
    api_key_id bigint PRIMARY KEY REFERENCES api_keys(id) ON DELETE CASCADE,
    event_id bigint NOT NULL,
    rpm integer NOT NULL CHECK (rpm BETWEEN 1 AND 100000),
    expires_at timestamptz NOT NULL
);
CREATE INDEX IF NOT EXISTS api_key_spike_limits_expiry_idx ON api_key_spike_limits (expires_at);
