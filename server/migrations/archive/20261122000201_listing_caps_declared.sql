-- 挂牌能力声明的「是否声明」位（00 A391，《方案-对标补齐》第 2 波「挂牌能力声明与按能力路由」，R2 组）。
--
-- 协调人建的 cap_tools / cap_vision / cap_json（20261122000001）在核实后只留结论（2 支持 / 3 不支持），
-- 看不出卖家当初是否声明过；而验真规则是「声明了却实测不支持 → 功能声明组失败（卖家须改声明或修上游）；
-- 未声明的能力实测不支持不判失败」。所以另存卖家的声明本身，复测时据此判定。
-- 卖家改声明：声明且 cap = 0 → 1（待核实）；取消声明且 cap = 1 → 0；已核实的 2、3 保持，等下一次验真或复测改写。

ALTER TABLE listings
  ADD COLUMN IF NOT EXISTS declared_tools  BOOLEAN NOT NULL DEFAULT false,
  ADD COLUMN IF NOT EXISTS declared_vision BOOLEAN NOT NULL DEFAULT false,
  ADD COLUMN IF NOT EXISTS declared_json   BOOLEAN NOT NULL DEFAULT false;

COMMENT ON COLUMN listings.declared_tools  IS '卖家声明支持工具调用（00 A391）；核实结果在 cap_tools';
COMMENT ON COLUMN listings.declared_vision IS '卖家声明支持图片输入（00 A391）；核实结果在 cap_vision';
COMMENT ON COLUMN listings.declared_json   IS '卖家声明支持 JSON 模式（00 A391）；核实结果在 cap_json';
