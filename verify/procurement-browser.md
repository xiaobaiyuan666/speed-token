# 五角色采购审批与退款演练

[演练脚本](procurement_browser.py)在本机创建一次性 PostgreSQL 实例、Redis、API 和前端预览服务。脚本预置模拟供应商、收款账户与挂牌，随后由采购运营、财务甲、财务乙、超级管理员和供应商分别登录 Chromium，完成[采购审批与签署](procurement-browser.cjs)、[预付与退款](procurement-payments.cjs)。

首次点击「保存并提交」和首次退回后读取草稿时，浏览器各模拟一次网络中断。检查保存失败保留输入，读取失败禁用提交，重试后总额和每批金额仍为 1,000 元与 500 元。采购单每次流转都由本地后端处理。

演练使用临时账号、测试验证码和模拟回单，管理端跳过两步验证。脚本退出时会清理临时服务和数据库。无需启动现有站点或提供真实凭证。演练不发真实短信、不转账，也不验证银行到账、收款账户归属或外部签约渠道。

## 运行

在仓库根目录用普通用户执行。准备 Go 1.27、Node.js 24、npm、pnpm 9.15.9、Python 3.10+、Make 和 PostgreSQL 16（含 `btree_gist`）。确保 `initdb`、`pg_ctl`、`psql` 都在 `PATH` 中。脚本优先启动本机 `redis-server`，找不到时会通过 Docker（请使用本机的 Docker 环境）启动独立的 Redis 7.4 容器。

```sh
pnpm --dir web install --frozen-lockfile
make build

pw=$(mktemp -d)
npm install --prefix "$pw" --no-save --no-package-lock playwright
export NODE_PATH="$pw/node_modules${NODE_PATH:+:$NODE_PATH}"
export PLAYWRIGHT_BROWSERS_PATH="$pw/browsers"
"$pw/node_modules/.bin/playwright" install chromium
```

Playwright 和浏览器装在临时目录中。已有 Chromium 时，也可跳过最后一行，把 `PLAYWRIGHT_CHROMIUM_EXECUTABLE_PATH` 设为其可执行文件的绝对路径。首次安装依赖或拉取镜像可能需要联网。

在同一终端选择一种方式运行。只看终端结果可执行 `make procurement-browser`。要保留截图和核账结果，指定一个**尚不存在的新目录**，不要提前创建。

```sh
out="$HOME/speedtoken-po-$(date +%Y%m%d-%H%M%S)"
python3 -I -B verify/procurement_browser.py --out "$out"
```

## 判定

**命令退出码为 0 且末尾出现 `PASS` 才算通过。** 过程中的 `✓` 表示阶段检查或截图已完成。脚本还会核对待办接口，财务复核、超管审批、追加审批和流水复核在对应步骤各有 1 条待办，退款到账复核后流水待办清零。

使用 `--out` 时可查看各阶段 PNG 和最终的 `ledger.json`。金额以微元计，1 元等于 1,000,000 微元。

| 核对项 | 预期结果 |
| --- | --- |
| 采购单 | `orders = closed = 1`。财务和超管各退回一次，同一张单共提交 3 次，`returned = 2`、`submissions = 3`。 |
| 双人复核 | 首笔登记被驳回一次，更正后通过。财务甲登记，财务乙复核，含追加和退款共 `payment_reviews = 4`，有回单且生效的记录 `dual_reviews = 3`。 |
| 资金台账 | 首付 500 元、追加 200 元、终止后退回 700 元。共 `postings = 3`，`paid = refunded = 700000000`，`balance = net = 0`。 |

发生错误时先看终端中的页面路径、报错或台账差异。失败时可能只留下部分截图，重试请换一个新目录。
