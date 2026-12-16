SET LOCAL lock_timeout = '5s';

-- 记录买家置顶时的成交归属，供给或卖家变更后不能把置顶移交给新的卖家。
CREATE TABLE buyer_quote_pins (
    user_id bigint NOT NULL REFERENCES users(id) ON DELETE CASCADE,
    listing_id bigint NOT NULL REFERENCES listings(id) ON DELETE CASCADE,
    seller_id bigint NOT NULL,
    model_code text NOT NULL,
    created_at timestamptz NOT NULL DEFAULT now(),
    PRIMARY KEY (user_id, listing_id)
);

COMMENT ON TABLE buyer_quote_pins IS '买家常用报价置顶，仅影响个人列表，不参与选路或计费';
