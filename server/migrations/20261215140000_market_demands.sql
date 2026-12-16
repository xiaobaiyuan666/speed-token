-- 需求只表达单价上限，不生成订单、锁价或修改路由。过期由 expires_at 判断。
SET LOCAL lock_timeout = '5s';

CREATE TABLE market_demands (
    id          bigint PRIMARY KEY,
    buyer_id    bigint NOT NULL REFERENCES users(id),
    model_code  text NOT NULL REFERENCES models_catalog(model_code),
    kind        smallint NOT NULL CHECK (kind IN (1, 2, 3)),
    max_in      bigint NOT NULL CHECK (max_in BETWEEN 1 AND 1000000000000),
    max_out     bigint NOT NULL CHECK (max_out BETWEEN 0 AND 1000000000000),
    created_at  timestamptz NOT NULL,
    expires_at  timestamptz NOT NULL,
    closed_at   timestamptz,
    CHECK ((kind = 1) = (max_out > 0)),
    CHECK (expires_at > created_at),
    CHECK (closed_at IS NULL OR (closed_at >= created_at AND closed_at < expires_at))
);
CREATE INDEX market_demands_buyer_idx ON market_demands (buyer_id, created_at DESC);
CREATE INDEX market_demands_open_idx ON market_demands (expires_at, model_code) WHERE closed_at IS NULL;
CREATE INDEX market_demands_created_idx ON market_demands (created_at);

-- 每个卖家同一时间只有一份回应。旧报价失效后保留原记录，避免影响历史成交核对。
CREATE TABLE market_demand_offers (
    id            bigint PRIMARY KEY,
    demand_id     bigint NOT NULL REFERENCES market_demands(id),
    seller_id     bigint NOT NULL REFERENCES users(id),
    listing_id    bigint NOT NULL REFERENCES listings(id),
    price_id      bigint NOT NULL REFERENCES listing_prices(id),
    price_in      bigint NOT NULL CHECK (price_in >= 0),
    price_out     bigint NOT NULL CHECK (price_out >= 0),
    created_at    timestamptz NOT NULL,
    superseded_at timestamptz,
    CHECK (superseded_at IS NULL OR superseded_at >= created_at),
    UNIQUE (demand_id, seller_id, price_id)
);
CREATE UNIQUE INDEX market_demand_offers_latest_idx ON market_demand_offers (demand_id, seller_id) WHERE superseded_at IS NULL;
CREATE INDEX market_demand_offers_seller_idx ON market_demand_offers (seller_id, demand_id) WHERE superseded_at IS NULL;

COMMENT ON TABLE market_demands IS '买家求购，7 天有效，主动关闭后提前结束。仅表达意向';
COMMENT ON COLUMN market_demands.kind IS '发布时模型类型。1 对话，2 和 3 仅按输入计价';
COMMENT ON COLUMN market_demands.max_in IS '输入单价上限，微元 / 百万 Token';
COMMENT ON COLUMN market_demands.max_out IS '输出单价上限，微元 / 百万 Token。仅按输入计价的模型填 0';
COMMENT ON TABLE market_demand_offers IS '卖家以已验真挂牌的生效价格版本回应求购。保留旧版本便于核对成交';
COMMENT ON COLUMN market_demand_offers.price_in IS '回应时的输入单价，微元 / 百万 Token';
COMMENT ON COLUMN market_demand_offers.price_out IS '回应时的输出单价，微元 / 百万 Token';
COMMENT ON COLUMN market_demand_offers.superseded_at IS '同一卖家的新回应替换此记录的时刻。为空时仍需复核挂牌和现价';
