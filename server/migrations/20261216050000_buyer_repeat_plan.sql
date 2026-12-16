SET LOCAL lock_timeout = '5s';

-- 复购偏好随个人置顶移除。只记录试算条件与保存时看到的价格版本，不持有凭据或账单明细。
ALTER TABLE buyer_quote_pins
    ADD COLUMN repeat_days smallint,
    ADD COLUMN repeat_budget_micros bigint,
    ADD COLUMN repeat_price_id bigint,
    ADD COLUMN repeat_saved_at timestamptz,
    ADD COLUMN repeat_version text NOT NULL DEFAULT '0',
    ADD CONSTRAINT buyer_quote_pins_repeat_period CHECK (repeat_days IN (7, 30)),
    ADD CONSTRAINT buyer_quote_pins_repeat_budget CHECK (repeat_budget_micros >= 0),
    ADD CONSTRAINT buyer_quote_pins_repeat_consistent CHECK (
        (repeat_days IS NOT NULL AND repeat_saved_at IS NOT NULL)
        OR (repeat_days IS NULL AND repeat_budget_micros IS NULL AND repeat_price_id IS NULL AND repeat_saved_at IS NULL)
    );

COMMENT ON COLUMN buyer_quote_pins.repeat_days IS '复购试算窗口，7 或 30 个北京自然日，空表示未保存';
COMMENT ON COLUMN buyer_quote_pins.repeat_budget_micros IS '整批试算预算（微元），不参与扣款或额度控制';
COMMENT ON COLUMN buyer_quote_pins.repeat_price_id IS '保存时原挂牌的生效价格版本，暂时缺货时为空';
COMMENT ON COLUMN buyer_quote_pins.repeat_saved_at IS '保存试算条件的时间，用于识别此后按原价重新上架的报价';
COMMENT ON COLUMN buyer_quote_pins.repeat_version IS '置顶及复购偏好修改版本，防止跨设备覆盖';
