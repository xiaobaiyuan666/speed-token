-- 协议渲染参数随版本固定（00 D71（10）；《法律与税务意见》第五节第 4 项）：
-- 改运营主体（operator_entity）或协议补充条款（agreement_clauses）属于修改协议，须登记新版本并公示，不能改了设置就直接生效。
-- 此前正文在读取时按「当前」系统设置渲染，改设置会立刻改变所有现行协议的展示文字。这里改成：
--   agreements.render_params_sha256：登记协议版本那一刻的渲染参数快照（agreement_render_params，触发器自动带上）；
--   GET /api/agreements/{id}/content 按这个版本自己的快照渲染；签署行的 render_params_sha256 也取协议版本的快照。
-- 于是改设置只影响之后登记的新版本，新版本照常按 effective_from 公示后生效；已有版本的文字不变。
-- 已有版本按迁移时的设置补快照（本迁移之前没有改过这两项的正式版本，补出来就是它们一直展示的文字）。

SET LOCAL lock_timeout = '5s';

ALTER TABLE agreements ADD COLUMN render_params_sha256 TEXT REFERENCES agreement_render_params(sha256);
COMMENT ON COLUMN agreements.render_params_sha256 IS '00 D71（10）：登记版本时的渲染参数快照（运营主体 + 补充条款）；正文按它渲染，改系统设置只影响之后登记的新版本';

-- 按当前系统设置取一份渲染参数快照（去重写入），返回哈希
CREATE OR REPLACE FUNCTION st_agreement_render_params_now() RETURNS TEXT LANGUAGE plpgsql AS $$
DECLARE
  p JSONB;
  h TEXT;
BEGIN
  p := jsonb_build_object(
    'operator', COALESCE((SELECT value FROM system_settings WHERE key = 'operator_entity'), '{}'::jsonb),
    'clauses',  COALESCE((SELECT value FROM system_settings WHERE key = 'agreement_clauses'), '{}'::jsonb));
  h := encode(sha256(convert_to(p::text, 'UTF8')), 'hex');
  INSERT INTO agreement_render_params (sha256, params) VALUES (h, p) ON CONFLICT (sha256) DO NOTHING;
  RETURN h;
END $$;

UPDATE agreements SET render_params_sha256 = st_agreement_render_params_now() WHERE render_params_sha256 IS NULL;

CREATE OR REPLACE FUNCTION st_agreement_render_params_fill() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
  IF NEW.render_params_sha256 IS NULL THEN
    NEW.render_params_sha256 := st_agreement_render_params_now();
  END IF;
  RETURN NEW;
END $$;
CREATE TRIGGER agreements_render_params BEFORE INSERT ON agreements
  FOR EACH ROW EXECUTE FUNCTION st_agreement_render_params_fill();

-- 版本登记后快照不能改（改了就等于不登记新版本直接改文字）
CREATE OR REPLACE FUNCTION st_agreement_render_params_frozen() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
  IF OLD.render_params_sha256 IS NOT NULL AND NEW.render_params_sha256 IS DISTINCT FROM OLD.render_params_sha256 THEN
    RAISE EXCEPTION 'agreements.render_params_sha256 登记后不能修改（改运营主体或补充条款须登记新版本协议，00 D71）';
  END IF;
  RETURN NEW;
END $$;
CREATE TRIGGER agreements_render_params_frozen BEFORE UPDATE ON agreements
  FOR EACH ROW EXECUTE FUNCTION st_agreement_render_params_frozen();

-- 签署行：渲染参数取协议版本的快照（版本没有快照时才按当前设置取）
CREATE OR REPLACE FUNCTION st_agreement_signature_hash() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
  IF NEW.content_sha256 IS NULL THEN
    SELECT COALESCE(a.content_sha256, f.sha256) INTO NEW.content_sha256
      FROM agreements a LEFT JOIN files f ON f.key = a.content_key
     WHERE a.id = NEW.agreement_id;
  END IF;
  IF NEW.render_params_sha256 IS NULL THEN
    SELECT a.render_params_sha256 INTO NEW.render_params_sha256 FROM agreements a WHERE a.id = NEW.agreement_id;
    IF NEW.render_params_sha256 IS NULL THEN
      NEW.render_params_sha256 := st_agreement_render_params_now();
    END IF;
  END IF;
  RETURN NEW;
END $$;

UPDATE system_settings SET description = replace(description,
    '改动会立刻改变所有现行协议的展示文字：须同时登记新版本协议',
    '改动只影响之后登记的协议版本（已登记版本按登记时的快照渲染，文字不变）：要让改动生效须登记新版本协议')
 WHERE key IN ('operator_entity', 'agreement_clauses');
