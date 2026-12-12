-- 功能 A：智能路由是否可选附加量计入（overhead_bearer = 2）的挂牌（00 A47）；只做账号级。
ALTER TABLE routing_prefs ADD COLUMN IF NOT EXISTS allow_overhead BOOLEAN NOT NULL DEFAULT false;
COMMENT ON COLUMN routing_prefs.allow_overhead IS '智能路由是否可选附加提示词计入（overhead_bearer=2）的挂牌；「模型@短码」指定不受限';
