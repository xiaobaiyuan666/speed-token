-- 单独的来源变化只提醒。两个条件同时满足时也默认只提醒，由管理员决定是否暂停。
SET LOCAL lock_timeout = '5s';
INSERT INTO system_settings (key, value, default_value, description)
VALUES ('key_ip_spike_pause', 'false', 'false', '来源 IP 过多且消费突增时暂停该 Key')
ON CONFLICT (key) DO NOTHING;
