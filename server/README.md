# SpeedToken 服务端

需要 Go 1.27。先按[根目录说明](../README.md)准备开发配置和依赖服务。以下命令在 `server/` 下运行。

| 命令 | 工作内容 |
| --- | --- |
| `make build` | 构建 `bin/speedtoken` |
| `make migrate` | 在空库应用内嵌基线，按顺序运行后续迁移并校验已执行记录 |
| `make seed` | 载入开发用管理员、模型、端点、费率及协议样例 |
| `make run-api` | 提供控制台、管理端与模型 API |
| `make run-worker` | 执行定时任务和引擎同步队列 |
| `make run-probe` | 运行上游探测与验证 |
| `make test` | 运行 Go 测试。请使用隔离的 PostgreSQL 和 Redis，缺少依赖时部分测试会跳过 |
| `make test-integration` | 使用隔离的开发库、LiteLLM 和模拟上游，串行检查引擎、账号、后台、挂牌、计费、网关及验真 |
| `make tsgen-check` | 检查前端生成类型与 Go 响应定义一致 |

同时运行 worker 和 probe 时，本地 Make 目标分别使用 18091、18092 端口提供健康检查。可在启动命令中单独设置 `ST_HEALTH_ADDR` 覆盖。

集成测试需要项目的本地开发栈。在 `server/` 执行 `ST_ENV_FILE="$PWD/.env" make test-integration`。用例会创建测试账号、密钥与挂牌，切勿指向生产环境。确认输出包括 8 个通过的顶层用例。缺少引擎或数据库时会出现 `SKIP`，此时不能视为联调通过。

探测进程通过引擎验真需要 `ST_VERIFY_INTERNAL_KEY`，请使用专用且有预算限制的引擎密钥。只在独立的本地测试环境中，也可在 LiteLLM 就绪后用 `python3 verify/e2e.py up` 从项目根目录申请验真密钥并启动三个进程。此命令会执行迁移和开发种子初始化，测试进程会跳过管理员两步验证。请勿与手动启动的进程混用。用 `python3 verify/e2e.py down` 停止这些进程。

## 代码导航

程序入口在 `cmd/speedtoken`。业务模块通过 `internal/app/wiring` 注册路由与任务。通用配置、数据库、金额、加密、审计和消息队列实现集中在 `internal/platform`。

模型调用主要涉及 `gateway`、`engine` 和 `egress`。出口代理由本地 Compose 单独启动。支付、余额、计费、结算和争议分别由 `payment`、`wallet`、`billing`、`settlement` 和 `dispute` 处理。金额的单位以接口字段为准，`*_micros` 表示微元。

## 数据与配置

迁移基线和历史文件位于 `migrations/baseline` 与 `migrations/archive`。请为结构变化新增迁移，保留已发布文件及校验值。迁移不匹配时先确认发行版本和数据库，切勿手工改写已执行记录。

开发环境使用 `.env`，已设置的进程环境变量优先。请勿将测试进程指向生产数据库或缓存。管理员初次登录按页面提示绑定验证器，真实环境请单独准备密钥管理与运营配置。

## 复现一次供需撮合

配置隔离的 PostgreSQL 和 Redis 后，在 `server` 目录运行以下测试。检查输出中该用例为 `PASS`。数据库或 Redis 不可用时部分测试会跳过。

```sh
go test -v -count=1 -run '^TestMarketMatchingToCash$' ./internal/asset
```

测试账号关注一个没有已验真报价的模型。卖家看到市场机会，提交恢复申请。本地模拟上游通过连通检测后，连续两次运行自选提醒任务只产生一条站内信。测试向计费模块提交两次相同的网关计量，核对一笔扣费、卖家应结、平台服务费及三端报表。测试时钟推进到发信后第 7 天时，同一位扣费买家应从「观察中」移至「已满 7 天」。全程使用测试余额和本地上游。

## 验证价格切换与重新报价

用测试 PostgreSQL 和 Redis 运行以下回归。用例使用本地测试引擎。

```sh
go test -count=1 -run '^Test(QuoteMarketToPlayground|QuoteTime|QuoteGuarded|QuoteRecheck|Demand|AdminDemand|PlaygroundFlow)' ./internal/gateway ./internal/market ./internal/report ./internal/playground ./internal/asset
```

[从行情到钱包的回归](internal/gateway/quote_flow_test.go)中，旧版本被拒绝，刷新后只转发一次。模拟引擎返回输入 12 个 Token（含缓存命中 2 个），输入和缓存读取均为每百万 ¥4，输出 20 个 Token、每百万 ¥8。页面预估和钱包扣费均为 ¥0.000208。再次处理同批计量，余额不再变化。

网关保留目录快照，按请求开始时间批量读取主模型和备用模型的生效价。报价无效时跳过该挂牌。指定挂牌可附带 `X-ST-Expected-Price`，值来自公开报价的 `price_id` 或上次的 `X-ST-Price-Id`。价格版本冲突返回 409 `quote_changed`。新旧客户端未传此头时沿用原指定挂牌规则。核对版本不锁定总费用，也不改变计费公式。

## 复现一次求购与报价

使用上节的隔离环境，在 `server` 目录运行以下测试。

```sh
go test -v -count=1 -run '^TestDemandToCharge$' ./internal/asset
go test -v -count=1 -run '^Test(DemandAlerts|DemandEligibility|AdminDemand|IncomeTrace|IncomeEntries)' ./internal/market ./internal/report ./internal/settlement
```

买家发布求购，卖家订阅后收到一封匹配提醒。卖家选定挂牌并重复提交同一价格版本，买家只收到一封报价通知。测试再把同一笔模拟网关计量提交两次。输入 20,000、输出 5,000 Token，按每百万 Token 输入 ¥1.80、输出 ¥7.20 计算，应有一笔 ¥0.072 的成交，其中平台服务费 ¥0.00576。关闭需求后，卖家无法追加报价，之后相同挂牌的新扣费不会混入原需求，运营仍能查到一条回应后成交。另测两项单价限制、首次匹配和合并提醒、冻结、重新报价、跨月冲正与暂挂。

## 按挂牌核对完整交付

在独立 PostgreSQL 和 Redis 测试环境设置 `ST_TEST_DB_URL` 和 `ST_TEST_REDIS_URL` 后，从 `server` 运行以下测试。核对每项实际执行，没有跳过。

```sh
go test -count=1 -v -run '^Test(MarketDeliveryToLogs|ListingDelivery|AdminMarketDelivery|SellerDeliveryLogs|QuoteRecheck|Return)' ./internal/asset ./internal/billing ./internal/report ./internal/market
```

`TestMarketDeliveryToLogs` 让第一家卖家返回失败，第二家重试成功。两次计量的开始时间相差一秒，成功计量再投递一次。测试通过公开、卖家和运营接口核对最终挂牌、明细及金额。应仅扣 0.072 元，平台服务费 0.00576 元。

[完整交付](../docs/github/tour.md#完整交付优先)按每个买家的平台请求号取最终结果，计入限流和客户端断开，排除探针和拦截。原有挂牌成功率按计费统计并排除限流。两个指标分别展示，不改变结算与路由权重。公开统计缓存最长 1 分钟，在售范围每次检查。核价发现变动会尝试清掉旧版报价缓存。

## 检查交付与复购

在同一套隔离 PostgreSQL 和 Redis 环境下，从 `server` 执行。请检查输出里没有跳过以下测试。

```sh
go test -v -count=1 -run '^Test(Return|RequestFit|RoutePreview|MessagesSmartRetryAfterNativeFailure|SmartRecovery|PreferredSupply|NestedSupply|ReplayWindow|CustomRecovery|GatewayBuyerReceipt|KeyDelivery|GenerationReceipts|BuyerReceipt|BuyerQuotes|RecentQuality|SellQuality|RetryOrigin|AdminMarketDelivery|RollupPartialDelivery)' ./internal/gateway ./internal/billing ./internal/market ./internal/report
```

升级先执行 `migrate`，确认 `20261216020000_buyer_quote_pins` 和 `20261216030000_retry_origins` 已应用，再更新 API、worker 和前端。前者保存个人置顶，后者为包含重试快照的用量记录建立部分索引。对已有大表建索引期间写入可能等待，升级前请在副本上测量建索引耗时并安排维护窗口。完整交付的判定也用于重新汇总的小时和日用量。历史汇总由既有任务按原回看范围更新，不会自动覆盖更早的历史报表。该判定不更改扣款、分账或退款。

回访报表使用既有明细，按北京时间自然日取最近 2 × N 天，不含今天。30 天报表最多回看 60 天。测试会在隔离数据库创建所需的历史分区。留存天数不足的实例无法还原缺失的历史。接口不返回买家身份，卖家查询只展示本店结果。见[回访与复购示例](../docs/github/tour.md#买家复购)。

可在[导览](../docs/github/tour.md#供应预检)核对预检、失败回执、再次选用、卖家质量和运营交付分析。预检不访问上游，不能验证实际模型可用性。

## 复查断流与退款归属

在隔离的 PostgreSQL 和 Redis 上配置 `ST_TEST_DB_URL` 与 `ST_TEST_REDIS_URL`，从 `server/` 执行以下测试。

```sh
go test -count=1 -run '^Test(StreamEnd|Interrupted|ProvenRefund|CompensateOnlyThisDispute|BuyerDisputeWindow|BuyerQuoteInterruptedCharges|RecentQuality|AdminDeliveryChargeReview)' ./internal/gateway ./internal/dispute ./internal/billing ./internal/report ./internal/market
```

`TestStreamEndReconcilesOnce` 使用本地模拟上游。断流后不重放，缺失用量超时补录，重复执行仍只有一笔扣费。买家可按同一请求号[核对断流费用](../docs/github/tour.md#核对断流费用)。

`TestProvenRefundTargetsOnlyProvenItems` 合并一笔 10 元的断流与一笔已证明误计费的 5 元错误请求。自营和卖家超时两条路径都只退后者。复核覆盖已经部分退款、已被财务全额冲正和超时前计费证据变化。示例均为测试账本。

## 核对卖家店铺

在 `server` 目录使用同一套隔离环境，确认用例实际执行。

```sh
go test -v -count=1 -run '^Test(PublicStorefront|SellerStore|StoreHistory|StoreFavorites|AdminStoreSummary|StorefrontDirectoryProbes)' ./internal/market
```

覆盖推荐顺序、各入口的店铺标识、下架后立即刷新目录、价格覆盖和样本门槛、跨账号收藏隔离、收藏上限并发写入。卖家等级按评定快照读取，店铺表现只统计当前在售挂牌。

## 复现一次扣费争议

使用上节的隔离环境，在 `server` 目录执行以下回归。

```sh
go test -v -count=1 -run '^TestChargeDisputeToReceipt$' ./internal/asset
```

测试用模拟网关计量记录一次失败后重试成功的交易。买家沿原请求号核对估算偏差并提交争议。卖家先退 ¥0.018，买家请求平台裁决，运营补退 ¥0.054。原账单净支出归零。测试还检查重复操作、账号隔离和同秒同金额的另一笔交易。

## 业务通知与风险设置

自选提醒依赖迁移 `20261215130000_watch_alerts` 和 worker 任务 `market.watch_alerts`。任务随行情刷新周期运行，`ST_MARKET_REFRESH_SECONDS` 默认 60。自选模型从没有有效报价变为有报价、或纯净计费最低综合单价较上次检查下降达到门槛时，买家收到站内信。两项默认开启，降幅默认 1%，用户可在「账号 → 通知设置 → 自选提醒」修改。

首次检查存量自选只建立基准。检查间隔内出现又消失的变化不会补发。发信和更新基准在同一事务内，站内信不触发短信、邮件或 Webhook。可通过 worker 的任务最后成功时间核对检查是否运行。

卖家求购提醒依赖迁移 `20261216010000_market_demand_alerts` 和 worker 任务 `market.demand_alerts`。卖家在「市场机会 → 买家求购」自行开启，默认关闭。每次随行情周期检查当前可回应的需求，首次开启时包含已经匹配的需求。每小时最多一封站内信，同一轮匹配对同一卖家只提醒一次。成功提交新回应才重置这条需求的标记。原报价失效且有合格替代时可再提醒，已按本人该需求的任一报价匹配扣费则不再催报。旧标记保留至重新回应或需求到期。关闭再开启会保留已提醒记录，需求到期后清理。不发邮件、短信或 Webhook。任务不代替卖家报价。

开发环境仅使用测试替身。业务短信只读取管理端启用的短信渠道，余额、额度和对账单分别使用 `notice_balance`、`notice_quota`、`notice_statement`。各填一份已审核的无变量通知模板，不可复用验证码模板。用户在「账号 → 通知设置」单独订阅，关掉模板后仍能退订。每人每类一小时最多一条，待发送超过一小时的消息不补发。

`sms_deliveries` 只记录消息编号、用户编号、类别、占位时间和受理状态。渠道超时或受理情况不明时不自动重复提交。核对供应商记录时注意区分渠道受理和终端送达。

| 管理端设置 | 默认行为 | 启用或调整后的效果 |
| --- | --- | --- |
| `reg_per_ip` | 同一 IP 滚动 24 小时最多注册 5 个账号 | 只计成功注册。共享出口较多的站点可调整，0 关闭 |
| `ip_count_max` | 最近 1 小时成功调用的来源 IP 数超过 20 时通知 | 只保留计数，不在通知里显示地址清单 |
| `key_ip_spike_pause` | 关闭 | 来源过多且同一 Key 消费突增时暂停 |
| `key_spike_rpm` | 0，仅提醒 | 正数表示临时每分钟请求数上限，最多持续 1 小时。取现有和临时限制中的较小值 |
| `key_4xx_min_requests` | 10 分钟内至少 100 个请求且客户端错误率超过 90% 时提示运营 | 最低请求数可改，设为 0 关闭。不自动停用 Key |
| `new_device_verification` | 关闭 | 首次在该设备登录后 24 小时内，创建 Key、首次开通在线体验或修改通知邮箱需验证绑定手机号。启用前确认登录短信渠道可用 |

「风控事件 → 行情样本试算」对比直接归属到第三方挂牌的调用，展示短回答集中和双向采购对统计的影响。试算不改报价、实际路由和账务。探测差异任务每小时按挂牌对比买家与平台都有样本的时段，在样本充分且差异明显时记录提醒。复测受现有探测预算和排队限制。

## 项目预算与并发请求

同一项目的多把 Key 共享周期预算。网关先检查已入账金额和正在执行的请求，再在 Redis 预留时复核一次。两台网关同时看到最后一点余额时，先完成预留的一方可以继续。入账后，下一次查询从数据库读到新的项目入账序号，旧序号下的已用金额缓存随即失效。

预算用于决定是否接受下一笔请求。已经开始的请求可以继续输出，实际费用可能大于剩余额度。计量尚未入账、Redis 不可用或网关与数据库之间出现延迟时，仍可能超支。

在独立 PostgreSQL 和 Redis 测试环境设置好 `ST_TEST_DB_URL` 和 `ST_TEST_REDIS_URL` 后，从 `server` 目录运行以下回归。确认每个测试均实际执行。

```sh
go test -race -count=1 -v ./internal/gateway -run '^Test(ProjectBudget|ProjectUsedVersion|A393Project)'
```

[双网关回归](internal/gateway/project_budget_multi_test.go)在同一进程内使用独立网关、数据库连接池和 Redis 客户端，模型响应来自本地测试服务。多机延迟与真实供应商的长流仍需另行验证。

## 供给异常和恢复

升级开发库时先执行 `make migrate`，再更新 API、worker 和 probe。`20261216040000_listing_recovery.sql` 为在售观察期、恢复检测、验真和连续探活添加可空字段。旧的无快照恢复检测无法解除暂停，需重新申请。模型一致性复核从有匹配原因和版本的验真报告累计。

`20261216050000_buyer_repeat_plan.sql` 和 `20261216051000_repeat_alerts.sql` 扩展已有置顶记录。旧置顶不会自动开启提醒。`report.repeat_alerts` 每 5 分钟按买家和挂牌分批检查订阅，观察基准和站内信一起提交。预算提醒默认关闭。仅当订阅者的原报价生效价格版本变化时，才对同一批账单逐笔复算，不调用模型。取消置顶会删除设置。

本轮新增 `20261216060000_repeat_budget_alerts.sql` 和 `20261216061000_listing_recovery_index.sql`。历史置顶的周期、预算、普通订阅和版本均保留。卖家恢复跟踪只读已解除的挂牌拦截记录，不补造早期暂停原因。

网关通过同一 Redis 共享按挂牌、调用类型、流式模式区分的短时状态，最多 4096 组。存在健康备选时以原子更新限制恢复试用，预检不占用恢复名额。共享读取超时会回退到本机最近观测，降级期间不能保证跨实例互斥。`st_gateway_line_cooldown_total` 的 `event` 可查看进入冷却、限流、绕行、试回、恢复、再次冷却以及本机降级 `local` 和容量不足 `full`。

`asset.quality_pause` 用首次预警后两个全新小时段复查。两段仍差进入待人工复核，样本不足或表现不一继续观察。两段达标且无人接管时通知卖家，风控任务按原有重复告警规则处理结案。预警本身不暂停或调账。

运营页按共享状态更新成功的结果分桶，每分钟一个 Redis 哈希，65 分钟过期。统计键仅包含固定事件和分钟序号。`trial_success` / (`trial_success` + `trial_failed`) 为明确结果的恢复成功率，`trial_released` 不计入。`relapse` 表示恢复后两分钟内复发。Prometheus 的兼容项 `recovered` 已包括 `trial_success`，`reopen` 已包括 `trial_failed` 和 `relapse`，不要重复相加。升级窗口内旧网关还不会写入分钟统计。

配置好隔离测试数据库和 Redis 后，可以运行以下回归。

```sh
go test -race -count=1 -run '^Test(SupplyCooldown|RecoveryReport|RoutePreview|RecoveryCycle|ReviewPause|QualityRecovery|StreamDeliveryWarning|StreamFollowup|StreamReviewQueues|SellQualityStreamIsolation|ResumeCycle|SellerRecovery|SellerRecheck|BuyerQuote|PausedReview)' ./internal/asset ./internal/verification ./internal/report ./internal/gateway ./internal/review ./internal/risk
```
