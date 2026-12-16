SET LOCAL lock_timeout = '5s';

-- 调价跨过预算时提醒，可独立于普通报价提醒订阅。缺货不抹去上一次在售版本。
ALTER TABLE buyer_quote_pins
    ADD COLUMN repeat_budget_alerts_enabled boolean NOT NULL DEFAULT false,
    ADD COLUMN repeat_budget_price_id bigint,
    ADD CONSTRAINT repeat_budget_alert_state CHECK (
        (repeat_budget_alerts_enabled AND repeat_budget_micros IS NOT NULL AND repeat_days IS NOT NULL)
        OR (NOT repeat_budget_alerts_enabled AND repeat_budget_price_id IS NULL)
    );
CREATE INDEX buyer_quote_budget_alerts_idx ON buyer_quote_pins(user_id, listing_id) WHERE repeat_budget_alerts_enabled;

COMMENT ON COLUMN buyer_quote_pins.repeat_budget_alerts_enabled IS '买家订阅原报价调价后超预算或回到预算内的站内提醒';
COMMENT ON COLUMN buyer_quote_pins.repeat_budget_price_id IS '上次观察的有效在售价格版本，比较新旧版本时使用同一批用量';
