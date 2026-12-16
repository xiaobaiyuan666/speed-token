-- 订阅开关与已提醒的需求分开存放，关闭后重新开启不会重复打扰。
SET LOCAL lock_timeout = '5s';

CREATE TABLE market_demand_alerts (
    seller_id    bigint PRIMARY KEY REFERENCES users(id),
    enabled      boolean NOT NULL DEFAULT false,
    last_sent_at timestamptz
);

CREATE TABLE market_demand_notified (
    seller_id  bigint NOT NULL REFERENCES market_demand_alerts(seller_id),
    demand_id  bigint NOT NULL REFERENCES market_demands(id),
    expires_at timestamptz NOT NULL,
    PRIMARY KEY (seller_id, demand_id)
);
CREATE INDEX market_demand_notified_expiry_idx ON market_demand_notified (expires_at);

COMMENT ON TABLE market_demand_alerts IS '卖家自行订阅可回应求购，默认关闭。站内信每小时至多一条';
COMMENT ON COLUMN market_demand_alerts.last_sent_at IS '上次合并提醒的发送时间，关闭订阅时保留';
COMMENT ON TABLE market_demand_notified IS '卖家已收到提醒的求购，需求到期后清理';
COMMENT ON COLUMN market_demand_notified.expires_at IS '沿用求购发布时的到期时间';
