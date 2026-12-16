# 供应商兼容性记录

在本地记录和对比流式响应、工具调用、用量与错误处理。可以手动录入，也可以从脱敏的模拟响应提取观察项。脚本只读写本地文件，不连接供应商，不需要启动 SpeedToken，也无需提供账号或 API Key。内置的供应商、模型与结果均为虚构数据。

## 先看一个差异

使用 Python 3.10 或更高版本，从仓库根目录执行。

```sh
cd tools/compatibility
python3 -I compat.py check --complete
python3 -I compat.py compare samples/reef-v1.json samples/reef-v2.json
```

两条记录来自同一虚构供应商的同一模型和协议。15 项可比较的观察结果中有 5 项变化。

| 字段 | v1 | v2 | 接入时需要关注 |
| --- | --- | --- | --- |
| `stream.end` | `eof` | `done` | 前者读到连接关闭，后者还发出 `[DONE]`。 |
| `usage.placement` | `non_stream_only` | `last_event` | 流式调用能否在最后一个事件读到用量。 |
| `usage.total` | `omitted` | `matches` | 是否能按相同口径核对总量。 |
| `errors.retry_after` | `missing` | `seconds` | 限流响应是否提供等待时间。 |
| `errors.stream_failure` | `truncated` | `error_chunk` | 流中断时能否识别明确的错误数据块。 |

## 比较供应商和模型

以下命令均在 `tools/compatibility` 目录执行。第一个文件是基准，后面的文件逐一与它比较。可传多个文件或目录。目录只读取第一层的 `*.json`，按文件名排序，其中的基准文件会被跳过。

```sh
# 同一模型、同一协议、两家供应商
python3 -I compat.py compare samples/meadow-v1.json samples/reef-v1.json

# 以一条记录为基准比较整个目录，输出便于程序读取的 JSON
python3 -I compat.py compare samples/meadow-v1.json samples --json

# 单独查看另一个模型的 Responses 行为
python3 -I compat.py compare samples/meadow-v1.json samples/meadow-responses.json
```

复查供应商变更时，尽量固定模型、版本、协议和观察场景。跨模型或跨协议会同时改变多个因素，报告只列现象，无法据此判断原因。工具不会把某种结束标记自动判成兼容性故障。

- `differences` 列出两侧都测过、结果不同的字段及两边的值。
- `unmeasured` 表示至少一侧未测。不能将未测当作不支持。
- `not_applicable` 表示至少一侧不适用。例如供应商不支持工具调用时，比较 `tools.calls`，跳过参数格式和工具结果。
- `compared` 是双方实际可以比较的字段数。若为零，不能推断两边一致。

## 从模拟响应提取记录

`extract` 接收本地 Chat Completions 的 SSE 响应体和普通 JSON 响应体，兼容仓库中 `tools/mockupstream` 的格式。只使用事先脱敏的模拟数据。**请勿输入真实请求、HTTP 头、生产日志、用户内容或凭据。** 脚本不会自动脱敏，输出只包含指定的公开代号、版本、日期和固定观察项。响应中的文本、标识、工具名称与参数、错误详情、具体用量均不写入报告。

在 `tools/compatibility` 下执行。下面在临时目录内创建两份模拟响应，第一份用两个片段返回文本，第二份返回工具调用。

```sh
demo=$(mktemp -d)
cat > "$demo/chat.sse" <<'SSE'
data: {"choices":[{"index":0,"delta":{"content":"A"}}]}

data: {"choices":[{"index":0,"delta":{"content":"B"}}]}

data: {"choices":[{"index":0,"delta":{},"finish_reason":"stop"}]}

data: {"choices":[],"usage":{"prompt_tokens":7,"completion_tokens":2,"total_tokens":9}}

data: [DONE]

SSE
cat > "$demo/tools.json" <<'JSON'
{"choices":[{"index":0,"message":{"role":"assistant","tool_calls":[{"type":"function","function":{"name":"demo","arguments":"{}"}}]},"finish_reason":"tool_calls"}],"usage":{"prompt_tokens":9,"completion_tokens":3,"total_tokens":12}}
JSON
python3 -I compat.py extract "$demo/observed.json" --stream "$demo/chat.sse" \
  --response "$demo/tools.json" --provider ridge --model stone-chat --version v1 --date 2026-12-15
python3 -I compat.py check "$demo/observed.json"
python3 -I compat.py compare samples/meadow-v1.json "$demo/observed.json"
```

结果会标明模拟渠道 `mock-ridge`，已测 9 项、未测 6 项。工具传回结果是否被接受、限流行为等仍是 `null`。没有调用真实供应商。示例文件只作本地输入，请将提取出的记录与原始响应分目录存放。

- 至少提供 `--stream`、`--response` 之一。每份文件只放一个候选的一次响应，使用 UTF-8，大小不超过 1 MiB。流式工具调用按 `tool_calls[].index` 分别拼接参数，首块空字符串不算片段。多个工具参数格式不一致时，该项留空。
- 两份文件应来自同一模拟渠道、模型与版本。按组优先使用流式观察，普通响应补充未观测到的整组结果。只提供普通响应时，不推断是否支持流式或用量是否仅出现在非流式响应。普通响应既无用量又无工具调用时，单独输入无法生成观察项。
- 如果模拟场景已开启 `stream_options.include_usage`，可加 `--expect-stream-usage`。仅在明确指定这个选项且同时提供完整的流式和普通响应时，才会将流中未出现用量的情况记为 `non_stream_only` 或 `missing`，其他情况留空。用量在多块中出现时以最后一份计数核对总量。
- 文本片段按相邻前缀判断。后一段包含完整前段且有增长时记为累计，出现不延续前缀的片段时记为增量。只有一段、完全重复或仅有工具调用时留空。模拟片段应避免歧义，判断只反映该份样例。
- `[DONE]` 记为 `done`，收到 `finish_reason` 后文件结束记为 `eof`，两者都未出现记为 `missing`。流中已有候选后收到 `event: error` 或错误块时只记录失败信号，不将其当作正常流的结束方式。
- 模拟渠道代号默认 `local`，最长 35 位，统一加 `mock-` 前缀。模型代号默认 `mock-chat`。协议固定为 `chat_completions`。与手工录入一样，写入前校验且不覆盖已有文件。要补测其他字段，可编辑生成的 JSON 后用 `check --complete` 复查。

## 手动新建记录

每个 JSON 文件只存一次观察。用本地模拟结果录入，选取简短的公开代号。**不要传入请求或响应正文、工具名称与参数、错误原文、真实地址、用户标识或任何凭据**。工具要求固定字段与枚举值，代号仍需在提交前人工核对。

```sh
python3 -I compat.py record ridge-example.json \
  --provider ridge-demo --model stone-chat --protocol messages \
  --version v1.2 --date 2026-12-02 \
  --stream-format sse --stream-delta incremental --stream-end message_stop \
  --tools-calls unsupported \
  --usage-placement start_end --usage-fields input_output \
  --usage-cache separate --usage-total omitted \
  --errors-invalid-status 400 --errors-limit-status 429 \
  --errors-limit-shape error.type --errors-retry-after seconds \
  --errors-stream-failure error_event
python3 -I compat.py check --complete ridge-example.json
```

`record` 不覆盖已有文件。也可以复制 [完整示例](samples/meadow-v1.json) 后手动修改。不同记录的供应商、模型、协议、版本、日期这五项组合不能重复。每条记录至少填写一项结果。省略的观察项会写成 `null`。手动编辑时请保留所有字段，包括未测项。

### 记录约定

`schema_version` 固定为整数 `1`。供应商和模型使用不超过 40 位的小写字母、数字、点、下划线或短横线，以字母或数字开头。版本使用不超过 24 位的同类字符，以数字或 `v` 加数字开头。日期为实际观察日，格式 `YYYY-MM-DD`。协议取 `chat_completions`、`responses` 或 `messages`。每次记录只选择一种协议。

| 字段 | 记录什么 | 可选结果 |
| --- | --- | --- |
| `stream.format` | 请求流式输出时的传输方式 | `sse`、`ndjson`、`buffered`（一次性返回）、`unsupported` |
| `stream.delta` | 正常流中文本的传递方式 | `incremental`（增量）、`snapshot`（累计）、`missing` |
| `stream.end` | 正常流的结束信号 | `done`（[DONE]）、`response.completed`、`message_stop`、`eof`、`missing` |
| `tools.calls` | 使用同一组模拟工具时观察到的调用形式 | `single`、`parallel`、`unsupported` |
| `tools.arguments` | 参数传输形式或解析结果 | `json_string`、`json_object`、`json_fragments`、`malformed`、`missing` |
| `tools.result` | 模拟工具结果回传后能否继续 | `accepted`、`rejected` |
| `usage.placement` | 在哪里读到用量 | `last_event`、`start_end`、`per_chunk`、`non_stream_only`、`missing` |
| `usage.fields` | 输入和输出计数字段 | `prompt_completion`、`input_output`、`other` |
| `usage.cache` | 缓存用量与输入用量的关系 | `included`（计入输入）、`separate`（单独计算）、`omitted` |
| `usage.total` | 总量与按该协议口径计算的分项和是否一致 | `matches`、`mismatch`、`omitted` |
| `errors.invalid_status` | 模拟无效参数时返回的 HTTP 状态 | 200–599 的整数，允许错误被包在成功响应中 |
| `errors.limit_status` | 模拟限流时返回的 HTTP 状态 | 同上 |
| `errors.limit_shape` | 限流响应中错误类型的位置 | `error.code`、`error.type`、`detail`、`text`、`empty`、`other` |
| `errors.retry_after` | 限流时 Retry-After 的表示方式 | `seconds`、`http_date`、`missing`、`invalid` |
| `errors.stream_failure` | 模拟流中途失败时收到的信号 | `error_event`、`error_chunk`、`truncated`、`normal_end` |

下列不适用项保持 `null`，不计为漏测。

- 非流式或不支持流式时，`stream.delta`、`stream.end`、`errors.stream_failure` 不适用，用量位置只能是 `non_stream_only`、`missing` 或尚未测试。
- 不支持工具时，`tools.arguments`、`tools.result` 不适用。
- 没有任何用量时，`usage.fields`、`usage.cache`、`usage.total` 不适用。

`missing`、`omitted`、`unsupported`、`mismatch` 都是实际观测结果。校验只检查记录格式和字段关系，不核实供应商行为。JSON 须使用 UTF-8，单文件不超过 64 KiB。

## 检查与回归

```sh
python3 -I compat.py record --help
python3 -I compat.py check samples
python3 -I compat.py compare samples/reef-v1.json samples/reef-v2.json --fail-on-diff
```

默认输出 Markdown 对比表。若用于自动检查，先执行 `check --complete` 排除漏测，再执行 `compare --fail-on-diff`。上面最后一条会因示例中的五处差异返回 1。

| 退出码 | 含义 |
| --- | --- |
| 0 | 校验或写入成功，或已生成普通对比报告 |
| 1 | 启用 `--fail-on-diff` 且发现双方均已测试的字段存在差异 |
| 2 | 参数、文件、格式或字段组合无效，或启用 `--complete` 后发现未测项 |

运行离线测试。

```sh
python3 -I -B test_compat.py
```
