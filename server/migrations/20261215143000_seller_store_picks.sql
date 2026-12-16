-- 仅保存卖家主动选择的展示顺序，价格、资格和履约从挂牌与业务记录读取。
SET LOCAL lock_timeout = '5s';

CREATE TABLE seller_store_picks (
    seller_id  bigint NOT NULL REFERENCES seller_profiles(user_id) ON DELETE CASCADE,
    listing_id bigint NOT NULL REFERENCES listings(id) ON DELETE CASCADE,
    position   smallint NOT NULL CHECK (position BETWEEN 1 AND 3),
    PRIMARY KEY (seller_id, listing_id),
    UNIQUE (seller_id, position)
);

COMMENT ON TABLE seller_store_picks IS '卖家店铺的推荐挂牌。公开展示时重新核对归属和在售资格';
COMMENT ON COLUMN seller_store_picks.position IS '卖家指定的展示顺序，从 1 开始。与平台等级和选路无关';

-- 按既有 SellerRef 的 12 位十六进制摘要查店铺，不向公开接口传账号 ID。
CREATE INDEX seller_profiles_public_ref_idx ON seller_profiles
    (('sl_' || left(encode(sha256(('st-seller:' || user_id::text)::bytea), 'hex'), 12)));

CREATE TABLE user_store_favorites (
    user_id    bigint NOT NULL REFERENCES users(id) ON DELETE CASCADE,
    seller_id  bigint NOT NULL REFERENCES seller_profiles(user_id) ON DELETE CASCADE,
    created_at timestamptz NOT NULL DEFAULT now(),
    PRIMARY KEY (user_id, seller_id),
    CHECK (user_id <> seller_id)
);

COMMENT ON TABLE user_store_favorites IS '买家个人收藏的店铺。仅本人可见，不参与选路与评级';
