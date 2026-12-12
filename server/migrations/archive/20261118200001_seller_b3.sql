-- 平台自动化第三批「卖家与目录」（00 D61、A300～A319；方案-自动化与体验优化 Z04 / T-S11、Z05 / T-O14、Z30、T-S18）。
--
-- （1）listing_price_rules（Z04）：卖家给挂牌设的「自动调价规则」，一个挂牌一条。
--      mode 1 = 按平台指导价的比例（ratio_ppm，950000 = 指导价的 95%）；2 = 按市场最低价减 x%（ratio_ppm 是减掉的比例，10000 = 减 1%）。
--      floor_in / floor_out 是卖家设的底价（必填），系统代调永远不低于它。
--      系统每天最多代调一次（last_run_day，北京自然日）；跟市场最低价时参考的是前一日收盘（北京 0 点）时他人的价格，不含自己。
--      last_outcome：1 已代调 2 价格不变 3 算出的价低于限价下限、没代调（等卖家） 4 今天改价次数已用完 5 7 天内已代调 3 次、这次转卖家确认
--                    6 没有参考价（暂无指导价、没有其他卖家在售） 7 挂牌不在售 8 开关关着；suggest_* 是 3、5 时系统算出的建议价。
-- （2）catalog_gaps / catalog_gap_sellers（Z05）：卖家检测接口时发现、目录里没有的模型名，以及卖家主动申请加入目录的模型名。
--      status 1 待处理 2 已加入目录（建了同名模型或别名） 3 已忽略。只读汇总，不影响上架；系统不自动建模型。
-- （3）contact_requests（T-S18）：用户点「联系平台」发给运营的留言，自动带上当时所在页面和对象编号；运营回复以站内信发给用户。
-- （4）po_renewals（Z30）：采购单到期前系统起草续采单的记录（一单一行，防重复起草）；outcome 1 已起草 2 没能起草（skipped 写原因）。
-- 加锁照 00 A80（7）：lock_timeout 5 秒；新表无存量数据；不改已有表的列。

SET LOCAL lock_timeout = '5s';

CREATE TABLE listing_price_rules (
  listing_id     BIGINT PRIMARY KEY REFERENCES listings(id),
  seller_id      BIGINT NOT NULL REFERENCES users(id),
  mode           SMALLINT NOT NULL CHECK (mode IN (1, 2)),
  ratio_ppm      INT NOT NULL CHECK (ratio_ppm >= 0 AND ratio_ppm <= 2000000),
  floor_in       BIGINT NOT NULL CHECK (floor_in > 0),
  floor_out      BIGINT NOT NULL CHECK (floor_out > 0),
  enabled        BOOLEAN NOT NULL,
  last_run_day   DATE,
  last_run_at    TIMESTAMPTZ,
  last_outcome   SMALLINT CHECK (last_outcome BETWEEN 1 AND 8),
  last_note      TEXT,
  suggest_in     BIGINT,
  suggest_out    BIGINT,
  suggest_at     TIMESTAMPTZ,
  created_at     TIMESTAMPTZ NOT NULL,
  updated_at     TIMESTAMPTZ NOT NULL
);
CREATE INDEX listing_price_rules_seller_idx ON listing_price_rules (seller_id);
CREATE INDEX listing_price_rules_due_idx ON listing_price_rules (last_run_day) WHERE enabled;
COMMENT ON TABLE listing_price_rules IS 'D61 Z04 卖家自动调价规则：按指导价比例或市场最低价减 x%，必设底价；系统每天最多代调一次，照 6.3 规则提交';

CREATE TABLE catalog_gaps (
  name           TEXT PRIMARY KEY CHECK (name = lower(name) AND length(name) BETWEEN 1 AND 200),
  status         SMALLINT NOT NULL CHECK (status IN (1, 2, 3)),
  occurrences    BIGINT NOT NULL,
  requested      BOOLEAN NOT NULL,
  first_seen_at  TIMESTAMPTZ NOT NULL,
  last_seen_at   TIMESTAMPTZ NOT NULL,
  model_code     TEXT,
  handled_by     BIGINT,
  handled_at     TIMESTAMPTZ,
  note           TEXT
);
CREATE INDEX catalog_gaps_open_idx ON catalog_gaps (status, last_seen_at DESC);
COMMENT ON TABLE catalog_gaps IS 'D61 Z05 目录缺口：卖家检测接口发现、目录里没有的模型名（含卖家申请加入目录）；只读汇总，系统不自动建模型';

CREATE TABLE catalog_gap_sellers (
  name           TEXT NOT NULL REFERENCES catalog_gaps(name),
  seller_id      BIGINT NOT NULL REFERENCES users(id),
  occurrences    BIGINT NOT NULL,
  requested      BOOLEAN NOT NULL,
  request_note   TEXT,
  first_seen_at  TIMESTAMPTZ NOT NULL,
  last_seen_at   TIMESTAMPTZ NOT NULL,
  PRIMARY KEY (name, seller_id)
);

CREATE TABLE contact_requests (
  id           BIGINT PRIMARY KEY,
  user_id      BIGINT NOT NULL REFERENCES users(id),
  topic        TEXT NOT NULL,
  page         TEXT NOT NULL,
  object_ref   TEXT,
  body         TEXT NOT NULL CHECK (length(body) BETWEEN 1 AND 2000),
  status       SMALLINT NOT NULL CHECK (status IN (1, 2, 3)),
  reply        TEXT,
  handled_by   BIGINT,
  handled_at   TIMESTAMPTZ,
  created_at   TIMESTAMPTZ NOT NULL
);
CREATE INDEX contact_requests_open_idx ON contact_requests (status, created_at);
CREATE INDEX contact_requests_user_idx ON contact_requests (user_id, created_at DESC);
COMMENT ON TABLE contact_requests IS 'D61 T-S18 用户「联系平台」留言（自动带页面与对象编号）；status 1 待回复 2 已回复 3 已关闭';

CREATE TABLE po_renewals (
  po_id        BIGINT PRIMARY KEY REFERENCES purchase_orders(id),
  draft_po_id  BIGINT REFERENCES purchase_orders(id),
  outcome      SMALLINT NOT NULL CHECK (outcome IN (1, 2)),
  skipped      JSONB NOT NULL DEFAULT '[]',
  note         TEXT,
  created_at   TIMESTAMPTZ NOT NULL
);
COMMENT ON TABLE po_renewals IS 'D61 Z30 采购单到期前 po_renewal_lead_days 天系统起草续采单（只起草不提交）；一单一行防重复';

INSERT INTO system_settings (key, value, description) VALUES
  ('auto_listing_price_rule', 'true', 'D61 Z04 卖家设了自动调价规则的挂牌，系统每天最多代调一次（照 6.3：降价下个整分钟生效、涨价公示后生效、占每日改价次数；关掉后规则不执行，卖家手动改价）'),
  ('auto_po_renewal_draft',   'true', 'D61 Z30 采购单到期前系统按原单起草续采单（只起草不提交，运营核对后照常提交审批；关掉回到运营自己发起）'),
  ('po_renewal_lead_days',    '30',   'D61 Z30 采购单到期前多少天起草续采单')
ON CONFLICT (key) DO NOTHING;
