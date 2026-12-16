<div align="center">

<img src="web/public/favicon.svg" width="64" height="64" alt="SpeedToken">

# SpeedToken

**极速词元 · 自托管的模型 API 市场与网关**<br>
调用前比较各家报价，调用后逐笔对账。

SpeedToken 还在**试验阶段**。<br>
期待和你一起建设、长期维护这个项目。

[导览](docs/github/tour.md) · [快速开始](#快速开始) · [路线图](ROADMAP.md) · [共建](#参与共建) · [English](README.en.md)

</div>

![在线体验中，同一个问题分别发给两家供应商，逐栏显示回复、首字延迟、用量和费用](docs/github/compare.jpg)

上图把同一个问题发给两家模拟供应商。两边的用量相同，右侧的输入单价更高，但输出更便宜，整笔少付了 **¥0.000026**。[并排查看两张账单 →](docs/github/tour.md#逐笔对账)

## 界面预览

| [模型比价](docs/github/tour.md#选择模型) | [测试调用](docs/github/tour.md#测试调用) |
| :---: | :---: |
| ![模型市场的单价、供应数量和质量指标](docs/github/market.jpg) | ![快速开始中的测试结果、费用和接入示例](docs/github/first-call.jpg) |
| **[卖家收入](docs/github/tour.md#卖家中心)** | **[运营对账](docs/github/tour.md#管理端)** |
| ![卖出明细中的成交额、服务费和应结金额](docs/github/sales.jpg) | ![运行监控中的对账状态和差异记录](docs/github/reconciliation.jpg) |

[完整导览](docs/github/tour.md) · [手机端](docs/github/tour.md#手机端) · [官网](https://speedtoken.cn/) · [文档](https://speedtoken.cn/docs/) · [API 示例](#第一次调用)

截图来自独立的本地演示环境。账号、报价、支付和上游响应均为模拟数据，延迟与成功率仅供演示。

## 路线图

下载仓库后，可以单独体验下面三个场景。真实上游和支付渠道仍待验证。

| 想看什么 | 从哪里开始 |
| --- | --- |
| 多人审批和退款 | 用浏览器打开本地 [采购演示](tools/procurement-demo/index.html)，切换五个角色，核对 500 元首付、200 元追加和 700 元退款。也可[用五个账号连接本地后端](docs/github/tour.md#五个账号走完审批和退款) |
| 跨日请求如何补账 | 运行[固定时钟样例](docs/github/reconciliation.md)，检查跨午夜的分块响应、迟到回调和补账重跑 |
| 供应商行为有哪些差异 | 用 Python 从本地模拟响应提取流式、工具调用与用量信息，[对比不同版本](tools/compatibility/README.md) |

[查看路线图、验收条件和待讨论的方向 →](ROADMAP.md)

## 参与共建

欢迎用中文或英文[反馈问题、提出建议](https://github.com/xiaobaiyuan666/speed-token/issues/new/choose)。一段能复现计费差异的示例，或是对安装说明的一处修正，都很有帮助。

想长期维护某个模块，可以先在[已有讨论](https://github.com/xiaobaiyuan666/speed-token/issues)中看看大家的进展。提交改动前请阅读[贡献指南](CONTRIBUTING.md)，安全问题请[私下报告](SECURITY.md)。

## 核心能力

| 场景 | 可以做什么 |
| --- | --- |
| 比较供应商 | 看[履约与价格](docs/github/tour.md#履约与价格)，[按用量比价](docs/github/tour.md#按用量比价)，或按[单次调用](docs/github/tour.md#用历史账单比价)、[近 7 天或 30 天用量](docs/github/tour.md#历史用量比价)重算各家费用。常用报价失效时可[比较替代报价](docs/github/tour.md#常用报价失效) |
| 找长期合作的卖家 | 进[卖家店铺](docs/github/tour.md#卖家店铺)核对履约、调价与售后，收藏后可跨设备回访。卖家可[设置推荐挂牌](docs/github/tour.md#设置店铺推荐) |
| 关注模型 | 加入自选，供应恢复或降价达到设定幅度时，收到[站内信](docs/github/tour.md#自选提醒)并回到报价页。运营可按模型查看[提醒后成交](docs/github/tour.md#提醒后成交) |
| 控制路由 | 按项目分配密钥，指定卖家，配置优先级、权重和故障回退 |
| 接入上游 | 录入模型接口和密钥，导入分组，配置售价和代理，跟踪上架验真与持续抽检 |
| 再次选用 | 从[常用报价](docs/github/tour.md#常用报价)[按原单用量比价](docs/github/tour.md#按原单比价)，沿用原 Key 前按请求长度和能力做[供应预检](docs/github/tour.md#供应预检)。[调用中断后](docs/github/tour.md#中断后核对)先查是否扣费，再比较同模型报价 |
| 复购分析 | 卖家[看本店回访](docs/github/tour.md#买家回访)，运营[看同模型复购去向](docs/github/tour.md#买家复购)，分开统计 7 天、30 天复购和失败后成交 |
| 交付质量 | 买家按[完整交付率比价](docs/github/tour.md#完整交付优先)，卖家从[交付明细](docs/github/tour.md#交付明细)查已扣费断流，运营[按挂牌看交付结果](docs/github/tour.md#按挂牌查交付) |
| 长期采购 | 买家可[按整批用量比价](docs/github/tour.md#复购检查)和[订阅预算提醒](docs/github/tour.md#预算提醒)。卖家[跟踪恢复后的交付](docs/github/tour.md#恢复跟踪)，运营[查看线路恢复](docs/github/tour.md#线路恢复)和[复核持续断流](docs/github/tour.md#持续断流复核) |
| 中断扣费 | 买家查[原单与退款](docs/github/tour.md#中断扣费明细)，卖家复查[持续异常](docs/github/tour.md#持续异常)，运营核对[哪些请求仍有扣费](docs/github/tour.md#扣费未完整交付) |
| 重试与复购 | 买家[核对中断后的账单](docs/github/tour.md#中断后再选)，卖家查[首轮异常](docs/github/tour.md#首轮异常与重试)，运营看[哪些重试未恢复](docs/github/tour.md#查重试来源) |
| 按预算求购 | 买家[设定上限](docs/github/tour.md#发布需求)，按同一笔用量[比较卖家报价](docs/github/tour.md#比较求购报价)。原报价失效时可[按预算找替代](docs/github/tour.md#报价失效后再比价)，接入时可选[变价停止](docs/github/tour.md#核对价格版本)。卖家可[订阅匹配提醒](docs/github/tour.md#订阅求购提醒)，运营可[排查无人回应的需求](docs/github/tour.md#排查待回应需求) |
| 匹配供需 | 运营查看[哪些模型缺少供应](docs/github/tour.md#市场供需)，卖家从[市场机会](docs/github/tour.md#市场机会)找到自己能补充的报价 |
| 分析经营 | 在[经营分析](docs/github/tour.md#经营分析)查看扣费买家、跨日复购和收入趋势，比较[调价效果](docs/github/tour.md#调价前后)，从[逐笔对账](docs/github/tour.md#卖家逐笔对账)核对原应结、退款和跨月冲正 |
| 核对账单 | 按请求 ID 查用量和失败原因，[核对扣费](docs/github/tour.md#核对扣费)，从原账单[跟踪争议](docs/github/tour.md#跟踪争议) |
| 核算成交 | [分开核对第三方与自营](docs/github/tour.md#市场成交分析)的现金净额、赠金和退款，查看跨日复购与未计入的请求 |
| 管理交易 | 在运营总览[查看赠金流向](docs/github/tour.md#查看赠金流向)，生成对账单，登记付款，导入银行回单并处理退款与冲正 |
| 运营自营模型 | 管理采购单、分批预付与额度，跟踪采购成本，区分自营和第三方挂牌 |

Go 服务负责账号、市场、网关、计量和账务。LiteLLM 处理上游模型调用，PostgreSQL 存储业务数据，Redis 提供缓存。Vue 3、TypeScript 和 Arco Design 构建买家工作台、卖家中心和管理端。

## 快速开始

> [!IMPORTANT]
> 本预览版仅供本地试用。请使用**全新的独立空库**。此版本的迁移校验值经过重新生成，不能直接连接已有站点的数据库或备份。开发环境使用模拟上游、支付与实名服务，请勿暴露到公网。

准备 Go 1.27、Node.js 24、pnpm 9.15.9、Python 3.10+、Make、Git、curl、PostgreSQL 客户端 `psql` 和带 Compose v2 的 Docker。容器需要通过 `host.docker.internal:18080` 访问宿主机 API。

### 1. 启动本地依赖

```sh
git clone https://github.com/xiaobaiyuan666/speed-token.git
cd speed-token
make setup
make up
docker compose --env-file deploy/.env -f deploy/docker-compose.yml ps
curl -fsS --retry 30 --retry-all-errors --retry-delay 2 --max-time 5 http://127.0.0.1:14000/health/liveliness
```

`make setup` 只在首次运行时需要，会生成配对的 `server/.env` 和 `deploy/.env`。首次拉取镜像可能需要几分钟。等两个 PostgreSQL 服务健康、最后一条命令返回成功后再继续。遇到问题先看[常见问题](#常见问题)。

### 2. 跑通一笔模拟交易

在一次性的开发环境中运行以下两条命令。脚本自动建表、导入样例、申请本地验真密钥并启动 API、worker 和 probe。测试会修改审批设置并跳过管理端两步验证，请勿与手动启动的进程混用。

```sh
python3 verify/e2e.py up
python3 verify/e2e.py run a b c d
```

一次执行全部四个步骤。脚本创建买家与卖家、上架三个测试模型、模拟充值、创建密钥并发起流式与非流式请求。末尾出现四项 `PASS` 表示调用和记账检查通过。结果保存在 `server/var/log/e2e-result.json`。

**想看两家卖家给同一个模型报价？** 在全新环境执行 `up` 后，用下面这条命令替换 `run a b c d`。

```sh
python3 verify/e2e.py compare
```

脚本为 `gpt-4o` 创建云帆和远山两份报价，向两家发送同一个问题，并逐笔核对买家实付、卖家应结和平台服务费。结果写入 `server/var/log/compare-result.json`。保留数据重跑时会复用已完成的账单。进入[图文导览](docs/github/tour.md#对比两条线路)可再手动发起一次对比，每栏会产生一笔新的模拟费用。

### 3. 打开工作台

保留上述进程，在项目根目录另开终端。

```sh
cd web
pnpm install --frozen-lockfile
pnpm dev
```

打开[模型市场](http://127.0.0.1:15173/hall)。用虚构手机号[注册测试账号](http://127.0.0.1:15173/register)，开发验证码取自 `server/.env` 的 `ST_DEV_SMS_CODE`。在[钱包](http://127.0.0.1:15173/wallet)模拟充值后，进入[快速开始](http://127.0.0.1:15173/start)创建密钥并测试调用，再到[用量明细](http://127.0.0.1:15173/buy/usage)查看账单。

体验结束后停止前端，在项目根目录执行 `python3 verify/e2e.py down` 和 `make down`。数据卷会保留。

<details>
<summary>手动开发模式 · 不创建模拟交易</summary>

在独立环境完成第 1 步后执行 `make -C server migrate seed`。开发样例只有模型目录，没有在售挂牌。先在 `server/.env` 配置专用、限额的 `ST_VERIFY_INTERNAL_KEY`，否则探测进程虽然能启动，却无法通过引擎验真。详见[服务端说明](server/README.md)。分别在三个终端运行以下命令，再按第 3 步启动前端。

```sh
make -C server run-api
make -C server run-worker
make -C server run-probe
```

[管理端](http://127.0.0.1:15173/admin/login)账号为 `admin`，初始密码来自 `server/.env` 的 `ST_SEED_ADMIN_PASSWORD`。首次登录按提示绑定验证器。可通过 [API 健康检查](http://127.0.0.1:18080/healthz)确认启动状态。

</details>

## 常见问题

<details>
<summary>第一次启动时，健康检查一直失败怎么办？</summary>

在项目根目录运行以下命令，分别查看容器状态和引擎最近的启动记录。

```sh
docker compose --env-file deploy/.env -f deploy/docker-compose.yml ps -a
docker compose --env-file deploy/.env -f deploy/docker-compose.yml logs --tail 50 litellm
```

确认两个数据库都健康，`deploy/litellm/config.yaml` 能作为文件挂载。API 启动后，再检查容器能否访问宿主机的 `host.docker.internal:18080`。日志仅在本机查看，反馈时请摘录脱敏后的错误信息。

</details>

<details>
<summary>为什么市场里没有模型，或者同一模型只有一家报价？</summary>

单独执行 `seed` 只建目录。第 2 步的 A 到 D 会创建一家卖家和三个模型。同一模型的双卖家比价使用 `python3 verify/e2e.py compare`。如已跑过 A 到 D，市场中会同时保留原来的报价。

</details>

<details>
<summary>为什么不能用自己的买家密钥测试自己上架的模型？</summary>

网关会排除当前账号出售的挂牌。请用另一个测试账号下单。按请求 ID 查买家账单，再到提供该挂牌的卖家账号查看卖出明细。

</details>

<details>
<summary>重新启动要再执行 make setup 吗？</summary>

首次生成的两份配置需要配套使用。`make setup` 会保留已有文件并停止。正常重启请沿用原配置执行 `make up`，依赖就绪后再启动之前使用的进程。不要把现有站点的数据卷或备份接入演示环境。

</details>

## 第一次调用

将本地测试账号生成的密钥放入环境变量 `SPEEDTOKEN_API_KEY`。先查当前密钥可以使用的模型。示例使用模拟交易创建的 `gpt-4o` 挂牌，实际模型名以列表为准。

```sh
BASE_URL=http://127.0.0.1:18080/v1
curl -fsS "$BASE_URL/models" -H "Authorization: Bearer $SPEEDTOKEN_API_KEY"

curl -fsS "$BASE_URL/chat/completions" \
  -H "Authorization: Bearer $SPEEDTOKEN_API_KEY" \
  -H "Content-Type: application/json" \
  -d '{"model":"gpt-4o","messages":[{"role":"user","content":"你好"}],"max_tokens":64}'
```

| 用途 | 接口 |
| --- | --- |
| 对话与生成 | `POST /v1/chat/completions`、`POST /v1/responses` |
| Anthropic 消息 | `POST /v1/messages`、`POST /v1/messages/count_tokens` |
| 向量与重排 | `POST /v1/embeddings`、`POST /v1/rerank` |
| 模型与账务查询 | `GET /v1/models`、`GET /v1/credits`、`GET /v1/usage`、`GET /v1/generation` |

具体字段和鉴权方式见 [OpenAPI 3.1](web/public/openapi.json)。当前实现覆盖表中的接口，模型能力取决于对应挂牌。请求会发送给所选供应商及其上游，请使用无敏感信息的测试内容。

## 版本范围

- 普通个人及企业实名核验、银行账户核验与发票自动查验还需要生产渠道适配。账户信息匹配不能替代银行确认。
- 多人审批模式下，财务可复核采购单、售价和付款并审批追加预付，超级管理员可审批采购单和升级扣款。实际付款由财务处理。
- 业务短信默认关闭。启用前须配置对应通知模板，用户可在通知设置里分别订阅余额、额度和对账单提醒。开发环境不会发出真实短信。
- 本仓库提供本地开发环境。正式部署前请另行准备运营信息、协议、密钥、真实服务商和生产配置，参阅[安全说明](SECURITY.md)。

## 本地开发

| 命令 | 用途 |
| --- | --- |
| `make check` | 配置生成测试、Go 静态检查、生成类型校验与前端测试 |
| `make test` | 加跑 Go 测试。数据库与缓存用例需要隔离的 PostgreSQL 和 Redis |
| `make -C server test-integration` | 对本地 LiteLLM 与模拟上游运行集成测试，先按[服务端说明](server/README.md)指定开发环境文件 |
| `make build` | 构建服务端与前端 |

[前端开发](web/README.md) · [服务端开发](server/README.md) · [贡献指南](CONTRIBUTING.md) · [安全报告](SECURITY.md)

## 许可证

原创代码使用 [GNU AGPL v3](LICENSE)（`AGPL-3.0-only`）。如修改程序并通过网络向用户提供交互服务，请按[第 13 条](https://www.gnu.org/licenses/agpl-3.0.html#section13)向这些用户显著提供免费获取该运行版本完整对应源码的方式。第三方组件及数据见[第三方声明](THIRD_PARTY_NOTICES.md)。

可用 `make web-release SOURCE_ARCHIVE=/path/to/speedtoken-source.tar.gz` 把对应源码复制到 `web/dist/source.tar.gz` 并显示页脚链接，也可指定 `VITE_SOURCE_URL`。请使用与运行版本一致的源码，排除凭据和业务数据，并验证访客无需登录即可下载。
