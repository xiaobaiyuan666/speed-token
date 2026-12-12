-- 审计哈希链与每日根哈希（00 A390，《方案-对标补齐》第 1 波；03 5.8 audit_logs、7.7）。
--
-- （1）audit_logs 加 chain_seq、sealed_at、prev_hash、hash：
--      审计照旧在业务事务里 INSERT（audit.Write 不变，不在业务事务里抢全局锁，避免与业务行锁交叉死锁、长事务拖住全部审计写）；
--      worker 任务 admin.audit_chain 每 10 秒在一个全局 advisory 锁下按 (created_at, id) 取出已提交、未上链的行，
--      依次分配 chain_seq（从 1 连续递增）、sealed_at，hash = sha256(规范串 ‖ prev_hash)（规范串见 audit/chain.go Canonical，Go 计算）。
--      链序 = 上链顺序；同一锁下串行，没有并发分叉。迁移不回填：任务第一次运行就把存量行按同一规则补链（每轮 5000 行）。
-- （2）只追加触发器换成守卫：DELETE 一律禁止；UPDATE 只允许「上链」这一次——旧行 hash 为空、四个上链列从空写成非空、其余列一个不改。
-- （3）audit_chain_roots：北京时间每天一行，root_hash = 当天最后上链那一行的 hash（链是累积的，等于对此前全部历史的承诺），
--      当天没有新行时沿用上一天的 root_hash；写入对象存储（键 audit/roots/YYYY/MM/YYYY-MM-DD.json，生产 OSS 开 WORM 合规保留）后回填 storage_*。
--      本表只允许回填 storage_* 一次，其余列不可改、不可删。

ALTER TABLE audit_logs
  ADD COLUMN IF NOT EXISTS chain_seq BIGINT,
  ADD COLUMN IF NOT EXISTS sealed_at TIMESTAMPTZ,
  ADD COLUMN IF NOT EXISTS prev_hash TEXT,
  ADD COLUMN IF NOT EXISTS hash      TEXT;

CREATE UNIQUE INDEX IF NOT EXISTS audit_logs_chain_seq_uq ON audit_logs (chain_seq) WHERE chain_seq IS NOT NULL;
CREATE INDEX IF NOT EXISTS audit_logs_unsealed_idx ON audit_logs (created_at, id) WHERE hash IS NULL;
CREATE INDEX IF NOT EXISTS audit_logs_sealed_at_idx ON audit_logs (sealed_at) WHERE sealed_at IS NOT NULL;

COMMENT ON COLUMN audit_logs.chain_seq IS '哈希链序号（从 1 连续递增，上链时分配；空 = 尚未上链，00 A390）';
COMMENT ON COLUMN audit_logs.sealed_at IS '上链时间；每日根哈希按它的北京日期归属（00 A390）';
COMMENT ON COLUMN audit_logs.prev_hash IS '上一条（chain_seq − 1）的 hash；第一条为 64 个 0（00 A390）';
COMMENT ON COLUMN audit_logs.hash IS 'sha256(规范串 ‖ prev_hash) 十六进制；规范串见 server/internal/platform/audit/chain.go（00 A390）';

CREATE OR REPLACE FUNCTION st_audit_logs_guard() RETURNS trigger LANGUAGE plpgsql AS $$
DECLARE
  seal_cols text[] := ARRAY['chain_seq', 'sealed_at', 'prev_hash', 'hash'];
BEGIN
  IF TG_OP = 'UPDATE'
     AND OLD.hash IS NULL AND OLD.chain_seq IS NULL AND OLD.prev_hash IS NULL AND OLD.sealed_at IS NULL
     AND NEW.hash IS NOT NULL AND NEW.chain_seq IS NOT NULL AND NEW.prev_hash IS NOT NULL AND NEW.sealed_at IS NOT NULL
     AND (to_jsonb(NEW) - seal_cols) = (to_jsonb(OLD) - seal_cols) THEN
    RETURN NEW;
  END IF;
  RAISE EXCEPTION '% 是只追加的审计表，禁止 %（只允许上链时写一次 chain_seq、sealed_at、prev_hash、hash）', TG_TABLE_NAME, TG_OP
    USING ERRCODE = 'insufficient_privilege';
END $$;

DROP TRIGGER IF EXISTS audit_logs_append_only ON audit_logs;
CREATE TRIGGER audit_logs_append_only BEFORE UPDATE OR DELETE ON audit_logs
  FOR EACH ROW EXECUTE FUNCTION st_audit_logs_guard();

CREATE TABLE IF NOT EXISTS audit_chain_roots (
  day            DATE PRIMARY KEY,            -- 北京日期
  first_seq      BIGINT,                      -- 当天第一条上链的 chain_seq；当天没有新行为空
  last_seq       BIGINT NOT NULL DEFAULT 0,   -- 截至当天结束的最后一条 chain_seq（0 = 链还是空的）
  row_count      INT NOT NULL DEFAULT 0,      -- 当天上链行数
  root_hash      TEXT NOT NULL,               -- last_seq 那一行的 hash；链为空时为 64 个 0
  computed_at    TIMESTAMPTZ NOT NULL,
  storage_key    TEXT,                        -- 写入对象存储的键；空 = 尚未写入
  storage_sha256 TEXT,                        -- 写入对象的 sha256
  stored_at      TIMESTAMPTZ
);
COMMENT ON TABLE audit_chain_roots IS '审计哈希链每日根哈希（00 A390）：写入对象存储（生产 WORM）供事后自证；只允许回填一次 storage_*';

CREATE OR REPLACE FUNCTION st_audit_roots_guard() RETURNS trigger LANGUAGE plpgsql AS $$
DECLARE
  store_cols text[] := ARRAY['storage_key', 'storage_sha256', 'stored_at'];
BEGIN
  IF TG_OP = 'UPDATE' AND OLD.storage_key IS NULL AND NEW.storage_key IS NOT NULL
     AND (to_jsonb(NEW) - store_cols) = (to_jsonb(OLD) - store_cols) THEN
    RETURN NEW;
  END IF;
  RAISE EXCEPTION '% 只允许回填一次对象存储信息，禁止 %', TG_TABLE_NAME, TG_OP
    USING ERRCODE = 'insufficient_privilege';
END $$;

DROP TRIGGER IF EXISTS audit_chain_roots_guard ON audit_chain_roots;
CREATE TRIGGER audit_chain_roots_guard BEFORE UPDATE OR DELETE ON audit_chain_roots
  FOR EACH ROW EXECUTE FUNCTION st_audit_roots_guard();
