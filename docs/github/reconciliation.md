# 跨日对账与漏记补账

[项目首页](../../README.md) · [路线图](../../ROADMAP.md) · [回归用例](../../server/internal/billing/reconcile_midnight_test.go)

一笔流式请求在上海时间 23:54 开始，次日 00:04 结束。**账单按开始时间归到前一天，观察期从结束时间起算。** 缺了回调，系统还能用引擎用量日志（SpendLogs）补账。迟到的回调和重投的网关记录都不能重复扣款。

## 本地复现

准备 [Go 项目要求的版本](../../server/go.mod) 和一次性 PostgreSQL 16 测试库。测试账号需要能创建 schema，并能使用 `btree_gist` 扩展。[测试工具](../../server/internal/platform/dbtest/dbtest.go)会为每个用例创建独立 schema，执行迁移，并在结束后删除该 schema。

将环境变量 `ST_TEST_DB_URL` 指向测试库。在刚按[首页](../../README.md)完成 `make setup` 和 `make up` 的一次性开发副本中，也可从该副本的 `server/.env` 读取 `ST_DB_URL`。请勿连接生产库。

在仓库根目录运行以下命令，确认三条 `TestReconcileShanghai` 用例都显示 `PASS`。数据库不可用时会显示 `SKIP`，这时包级别的 `ok` 不能证明已执行检查。

```sh
(
  set -eu
  cd server
  : "${ST_TEST_DB_URL:?请先设置一次性 PostgreSQL 测试库的连接串}"
  export ST_TEST_DB_URL
  go test -p 1 -count=1 -v ./internal/billing -run '^TestReconcileShanghai'
)
```

用例用固定时钟推进十分钟和两个账期，模拟网关记录、回调与 SpendLogs，实际执行 PostgreSQL 入账、钱包流水、结算明细和日对账。无需启动模型服务或等待午夜。真实上游的网络延迟、流连接稳定性和付款渠道需另行验证。

### 通过网关复现跨日流式调用

另将 `ST_TEST_REDIS_URL` 指向独立的 Redis 7 测试库，在仓库根目录运行[流式用例](../../server/internal/gateway/stream_midnight_test.go)。

```sh
(
  set -eu
  cd server
  : "${ST_TEST_DB_URL:?请设置 PostgreSQL 测试库}" "${ST_TEST_REDIS_URL:?请设置 Redis 测试库}"
  export ST_TEST_DB_URL ST_TEST_REDIS_URL
  go test -p 1 -count=1 -v ./internal/gateway -run '^TestStreamAcrossShanghaiMidnight$'
)
```

客户端、网关和模拟上游通过本机 HTTP 分块传输 SSE。客户端收到首片后，测试才把业务时钟从上海时间 23:54 推进到次日 00:04，放行尾片。SpendLogs 和回调由测试提供，连接无需实际保持十分钟。

看到 `TestStreamAcrossShanghaiMidnight` 显示 `PASS`，表示计量重投、两次迟到回调和日对账重跑后仍只扣 **184 微元**，其中服务费 15 微元、卖家应结 169 微元。买家通过 `/v1/usage` 查询，开始日 1 笔，结束日 0 笔。`SKIP` 表示未验证。

## 四笔请求如何入账

`TestReconcileShanghaiMidnight` 以 2026 年 11 月 12 日零点为界。前三笔都从 11 日 23:54 持续到 12 日 00:04，共 600 秒。两端都在 UTC 的 11 日，按 UTC 切日会得出错误结果。

| 请求 | 接收到的记录 | 12 日 03:00 日对账结束时 |
| --- | --- | --- |
| A | 网关正常返回用量 | 按网关计量入账，已对平 |
| B | 网关记录缺失，00:05 收到有效回调 | 结束满 2 分钟才按回调补录，已对平 |
| C | 网关和回调均缺失，00:20 才读到引擎日志 | 已错过 15 分钟增量窗口，日对账补录，已对平 |
| D | 12 日 00:00 整开始，00:04 结束 | 已入账，等 13 日 03:00 核对 12 日的账 |

12 日 02:59:59 触发常规日对账，C 仍未补录。03:00 的扫描覆盖 11 日零点至 12 日 00:15 前，读到 4 笔，补录 1 笔，**只对平 11 日的 3 笔**。C 的回调随后到达，再重投 A、C 的网关计量并强制重跑日对账，仍应只有 4 个幂等键、4 条用量记录和 4 条结算明细。

### 手算一笔账

每笔包含 12,345 个非缓存输入、4,000 个缓存读取和 678 个输出 token。三项单价依次为每百万 token 2 元、0.50 元和 8 元。每笔实付为 `12,345 × 2 + 4,000 × 0.50 + 678 × 8 = 32,114` 微元。平台按每笔 8% 取整计费。

| 口径（微元） | 买家实付 | 平台服务费 | 卖家应结 |
| --- | ---: | ---: | ---: |
| 每笔 | 32,114 | 2,569 | 29,545 |
| 11 日三笔 | 96,342 | 7,707 | 88,635 |
| 两日四笔 | 128,456 | 10,276 | 118,180 |

买家可退款余额从 1,000,000 微元降至 871,544 微元，与钱包流水合计一致。样例卖家的观察期为 8 天，四笔的 `release_at` 都是 11 月 20 日 00:04。已对平只表示完成账务核对，实际放款还需满足结算条件。

## 两个异常样例

### 回调到达但没有用量

`TestReconcileShanghaiMissingUsage` 让引擎先发一个空用量回调，再提供完整的 SpendLogs。回调处理后标记 `no_usage`。宽限期内补录数为 0，宽限期后补录数应为 1，随后重发有效回调仍只扣 32,114 微元。

若宽限期后仍出现 `Scanned:1 Backfilled:0 CallbackOnly:1`，检查[补录逻辑](../../server/internal/billing/reconcile.go)是否把已处理的空用量回调当成了可入账的回调。待处理的有效回调仍有优先权。

### 网关和引擎分属两个自然日

`TestReconcileShanghaiDelayedEngineStart` 让网关在 11 日 23:59:59 接到请求，引擎到 12 日 00:00:01 才开始处理。业务记录成本为 32,114 微元，SpendLogs 为 50,000 微元，差额 17,886 微元。日对账应只产生一条归属 11 日的挂牌汇总差异（`listing_sum`），其 `detail` 如下。

```json
{
  "day": "2026-11-11",
  "business_engine_cost_micros": 32114,
  "spendlogs_spend_micros": 50000
}
```

这笔结算明细应保持已入账待核对（`booked`），同一挂牌在 12 日零点开始的正常请求仍可在自己的账期对平（`reconciled`）。如果差异被记到 12 日，请检查扫描是否覆盖次日缓冲时间，以及汇总是否按 `usage_records.request_time` 归属账期。

反馈异常时请附上用例名、版本和脱敏后的期望值与实际值。请勿上传连接串、密钥、用户数据或请求正文。
