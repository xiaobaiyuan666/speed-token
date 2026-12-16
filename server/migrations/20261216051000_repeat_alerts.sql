SET LOCAL lock_timeout = '5s';

-- 个人报价只在明确订阅时记录最近一次供给基准，不改变保存的采购预算与原始参考价。
ALTER TABLE buyer_quote_pins
    ADD COLUMN repeat_alerts_enabled boolean NOT NULL DEFAULT false,
    ADD COLUMN repeat_alert_price_id bigint,
    ADD COLUMN repeat_alert_at timestamptz,
    ADD CONSTRAINT repeat_alert_state CHECK (
        (repeat_alerts_enabled AND repeat_days IS NOT NULL AND repeat_alert_at IS NOT NULL)
        OR (NOT repeat_alerts_enabled AND repeat_alert_price_id IS NULL AND repeat_alert_at IS NULL)
    );
CREATE INDEX buyer_quote_alerts_idx ON buyer_quote_pins(user_id, listing_id) WHERE repeat_alerts_enabled;

COMMENT ON COLUMN buyer_quote_pins.repeat_alerts_enabled IS '买家订阅本条报价的供货及生效价格版本变动站内信';
COMMENT ON COLUMN buyer_quote_pins.repeat_alert_price_id IS '提醒基准的生效价格版本，订阅中为空表示缺货';
COMMENT ON COLUMN buyer_quote_pins.repeat_alert_at IS '本次订阅或最近一次供给状态变化的观察时点';
