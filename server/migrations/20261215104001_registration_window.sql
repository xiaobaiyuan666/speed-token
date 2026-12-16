-- 复用现有注册审计，不再持久化另一份来源地址。
SET LOCAL lock_timeout = '5s';
CREATE INDEX IF NOT EXISTS audit_logs_registration_ip_time_idx
    ON audit_logs(ip, created_at DESC) WHERE action='user.register';
