-- 功能 A：附加提示词承担方式与实测附加量（00 D16、A46；design-overhead-proxy/FINAL-SPEC.md「A」）。
-- 已有挂牌回填 overhead_bearer = 1（seller）、附加量各列为 NULL：所有读取方把 NULL 当 0，计费与核对与改动前逐字节一致。
ALTER TABLE listings
  ADD COLUMN IF NOT EXISTS overhead_bearer              SMALLINT NOT NULL DEFAULT 1 CHECK (overhead_bearer IN (1, 2)),
  ADD COLUMN IF NOT EXISTS overhead_bearer_pending      SMALLINT CHECK (overhead_bearer_pending IN (1, 2)),
  ADD COLUMN IF NOT EXISTS overhead_bearer_effective_at TIMESTAMPTZ,
  ADD COLUMN IF NOT EXISTS overhead_in_tokens           BIGINT CHECK (overhead_in_tokens >= 0),
  ADD COLUMN IF NOT EXISTS overhead_baseline_tokens     BIGINT CHECK (overhead_baseline_tokens >= 0),
  ADD COLUMN IF NOT EXISTS overhead_last_tokens         BIGINT CHECK (overhead_last_tokens >= 0),
  ADD COLUMN IF NOT EXISTS overhead_measured_at         TIMESTAMPTZ,
  ADD COLUMN IF NOT EXISTS overhead_report_id           BIGINT;

ALTER TABLE listings DROP CONSTRAINT IF EXISTS listings_overhead_pending_chk;
ALTER TABLE listings ADD CONSTRAINT listings_overhead_pending_chk
  CHECK ((overhead_bearer_pending IS NULL) = (overhead_bearer_effective_at IS NULL));

COMMENT ON COLUMN listings.overhead_bearer IS '附加提示词由谁承担（enum.Overhead*）：1 seller 纯净计费（计费时扣除实测附加量）2 buyer（附加量计入，挂牌公示）；已有挂牌回填 1';
COMMENT ON COLUMN listings.overhead_bearer_pending IS '待生效承担方式（seller→buyer 公示期，到 overhead_bearer_effective_at 由 pricing.apply_scheduled 切换）';
COMMENT ON COLUMN listings.overhead_in_tokens IS '生效实测附加量：平台实测每次固定附加输入 token（V17 最短请求中位数），计费、路由、展示用；NULL = 未实测，按 0 处理；卖家不可填';
COMMENT ON COLUMN listings.overhead_baseline_tokens IS '附加量复测基线（首次实测或运营解除 overhead 暂停时确认）';
COMMENT ON COLUMN listings.overhead_last_tokens IS '最近一次实测附加量（明显变大暂停时不进生效值）';
COMMENT ON COLUMN listings.overhead_report_id IS '最近一次实测所在的 verification_reports.id';

CREATE INDEX IF NOT EXISTS listings_overhead_due_idx ON listings (overhead_bearer_effective_at) WHERE overhead_bearer_effective_at IS NOT NULL;

-- 暂停原因白名单加 overhead（本机库实查约束名为 listings_pause_reason_check，0001_init 列内联 CHECK 的默认名）。
ALTER TABLE listings DROP CONSTRAINT IF EXISTS listings_pause_reason_check;
ALTER TABLE listings ADD CONSTRAINT listings_pause_reason_check CHECK (pause_reason IN ('seller', 'operator', 'upstream_auth', 'unavailable',
  'low_success', 'metering', 'fingerprint', 'address', 'reconcile', 'idle', 'seller_frozen', 'account_disabled', 'price_cap', 'overhead'));
