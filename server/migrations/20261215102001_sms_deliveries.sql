-- 业务通知不存手机号和短信正文。先在库中占位，再调用无幂等保证的短信渠道。
SET LOCAL lock_timeout = '5s';

CREATE TABLE IF NOT EXISTS sms_deliveries (
    message_id bigint PRIMARY KEY,
    user_id bigint NOT NULL,
    category text NOT NULL CHECK (category IN ('balance','quota','statement')),
    reserved_at timestamptz NOT NULL DEFAULT now(),
    status text NOT NULL DEFAULT 'reserved' CHECK (status IN ('reserved','accepted','unconfirmed'))
);
CREATE INDEX IF NOT EXISTS sms_deliveries_user_time ON sms_deliveries(user_id, category, reserved_at DESC);
COMMENT ON TABLE sms_deliveries IS '业务短信投递记录，accepted 表示渠道受理，不代表手机送达';
