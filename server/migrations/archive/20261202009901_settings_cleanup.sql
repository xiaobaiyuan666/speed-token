-- 内置自动化收尾：系统设置两项（00 D84，《方案-内置自动化》第 4 节）。
--
-- （1）删除 listing_audit_ratio_new_seller_ppm：新卖家免审上架抽查改为内置的 100%（不再按比例，也不能被调低），
--      代码已不再读取该键，管理端不再显示。
-- （2）新增 suspect_review_min_amount：有成交的疑似关联账户达到该金额才进「疑似关联待确认」待办（代码默认 500 元，

SET LOCAL lock_timeout = '5s';

DELETE FROM system_settings WHERE key = 'listing_audit_ratio_new_seller_ppm';

INSERT INTO system_settings (key, value, description) VALUES
  ('suspect_review_min_amount', '500000000', '00 D84：有成交的疑似关联账户，成交金额达到该值（微元，500 元）才进待办；0 表示全部进待办')
ON CONFLICT (key) DO NOTHING;
