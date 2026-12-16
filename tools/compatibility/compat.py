#!/usr/bin/env python3
"""只处理本地、结构化的供应商兼容性观察结果。"""

import argparse
import datetime as dt
import json
from pathlib import Path
import re
import sys


EXAMPLES = Path(__file__).resolve().parent / "samples"
META = ("provider", "model", "protocol", "version", "date")
PROTOCOLS = ("chat_completions", "responses", "messages")
# 固定选项同时用于录入、文件校验和比较，避免在样例里存放原始报文。
STATUS = range(200, 600)
FIELDS = {
    "stream": {
        "format": ("sse", "ndjson", "buffered", "unsupported"),
        "delta": ("incremental", "snapshot", "missing"),
        "end": ("done", "response.completed", "message_stop", "eof", "missing"),
    },
    "tools": {
        "calls": ("single", "parallel", "unsupported"),
        "arguments": ("json_string", "json_object", "json_fragments", "malformed", "missing"),
        "result": ("accepted", "rejected"),
    },
    "usage": {
        "placement": ("last_event", "start_end", "per_chunk", "non_stream_only", "missing"),
        "fields": ("prompt_completion", "input_output", "other"),
        "cache": ("included", "separate", "omitted"),
        "total": ("matches", "mismatch", "omitted"),
    },
    "errors": {
        "invalid_status": STATUS,
        "limit_status": STATUS,
        "limit_shape": ("error.code", "error.type", "detail", "text", "empty", "other"),
        "retry_after": ("seconds", "http_date", "missing", "invalid"),
        "stream_failure": ("error_event", "error_chunk", "truncated", "normal_end"),
    },
}


class Invalid(ValueError):
    """错误信息只展示已知字段，不回显未知的键或原始值。"""


def unique_object(pairs):
    obj = {}
    for key, value in pairs:
        if key in obj:
            raise Invalid("同一 JSON 对象里有重复字段")
        obj[key] = value
    return obj


def require_keys(obj, required, path):
    if not isinstance(obj, dict):
        raise Invalid(f"{path} 应为 JSON 对象")
    if obj.keys() - set(required):
        raise Invalid(f"{path} 含未知字段，只允许记录兼容性观察结果")
    missing = set(required) - obj.keys()
    if missing:
        raise Invalid(f"{path} 缺少 {', '.join(sorted(missing))}，未测试的字段请填 null")


def not_applicable(sample):
    """不支持某项能力时，相应的子项不计入待测数。"""
    skip = set()
    if sample["stream"]["format"] in ("buffered", "unsupported"):
        skip.update(("stream.delta", "stream.end", "errors.stream_failure"))
    if sample["tools"]["calls"] == "unsupported":
        skip.update(("tools.arguments", "tools.result"))
    if sample["usage"]["placement"] == "missing":
        skip.update(("usage.fields", "usage.cache", "usage.total"))
    return skip


def observations(sample):
    return {
        f"{group}.{field}": sample[group][field]
        for group, fields in FIELDS.items()
        for field in fields
    }


def validate(sample):
    require_keys(sample, ("schema_version", *META, *FIELDS), "$")
    if type(sample["schema_version"]) is not int or sample["schema_version"] != 1:
        raise Invalid("schema_version 只支持整数 1")
    for key in ("provider", "model", "version"):
        value = sample[key]
        pattern = r"v?[0-9][a-z0-9._-]{0,23}" if key == "version" else r"[a-z0-9][a-z0-9._-]{0,39}"
        if not isinstance(value, str) or not re.fullmatch(pattern, value) or value.startswith(("sk-", "sk_")):
            raise Invalid(f"{key} 需使用简短的公开代号，版本号需以数字或 v 加数字开头")
    if sample["protocol"] not in PROTOCOLS:
        raise Invalid(f"protocol 可选 {', '.join(PROTOCOLS)}")
    try:
        if dt.date.fromisoformat(sample["date"]).isoformat() != sample["date"]:
            raise ValueError
    except (TypeError, ValueError):
        raise Invalid("date 必须是有效的 YYYY-MM-DD 日期") from None
    for group, fields in FIELDS.items():
        require_keys(sample[group], fields, group)
        for field, options in fields.items():
            value = sample[group][field]
            if value is None:
                continue
            if options is STATUS:
                if type(value) is not int or value not in STATUS:
                    raise Invalid(f"{group}.{field} 须为 200 至 599 的 HTTP 状态码整数")
            elif value not in options:
                raise Invalid(f"{group}.{field} 可选 {', '.join(options)}")
    values = observations(sample)
    if all(v is None for v in values.values()):
        raise Invalid("至少填写一个已观察到的结果")
    for path in sorted(not_applicable(sample)):
        if values[path] is not None:
            raise Invalid(f"{path} 与当前能力不适用，请填 null")
    if sample["stream"]["format"] in ("buffered", "unsupported"):
        if sample["usage"]["placement"] not in (None, "non_stream_only", "missing"):
            raise Invalid("usage.placement 与 stream.format 冲突，未收到流时不能记录流内用量")


def read_sample(path):
    if path.suffix != ".json" or not path.is_file():
        raise Invalid(f"{path} 应为本地 .json 文件")
    try:
        with path.open("rb") as fh:
            raw = fh.read(65537)
        if len(raw) > 65536:
            raise Invalid("单条记录不得超过 64 KiB，请勿放入原始报文")
        sample = json.loads(raw.decode("utf-8"), object_pairs_hook=unique_object)
        validate(sample)
    except Invalid as exc:
        raise Invalid(f"{path} 的 {exc}") from None
    except json.JSONDecodeError as exc:
        raise Invalid(f"{path} 第 {exc.lineno} 行第 {exc.colno} 列 JSON 格式不正确") from None
    except (ValueError, RecursionError):
        raise Invalid(f"{path} 不是有效的 UTF-8 JSON 记录") from None
    return sample


def load(paths, baseline=None):
    samples = []
    seen = {}
    for src in paths:
        files = sorted(src.glob("*.json")) if src.is_dir() else [src]
        if not files:
            raise Invalid(f"{src} 没有 .json 样例")
        for path in files:
            # 允许把基准文件所在的整个目录作为对照集。其他重复记录仍须报错。
            if baseline is not None and src.is_dir() and path.resolve() == baseline.resolve():
                continue
            sample = read_sample(path)
            key = tuple(sample[k] for k in META)
            if key in seen:
                raise Invalid(f"{path} 与 {seen[key]} 的供应商、模型、协议、版本和日期完全重复")
            seen[key] = path
            samples.append(sample)
    return samples


def record(args):
    sample = {"schema_version": 1, **{k: getattr(args, k) for k in META}}
    for group, fields in FIELDS.items():
        sample[group] = {}
        for field, options in fields.items():
            value = getattr(args, f"{group}_{field}")
            if options is STATUS and value is not None:
                if not re.fullmatch(r"[0-9]{3}", value):
                    raise Invalid(f"{group}.{field} 须为三位 HTTP 状态码")
                value = int(value)
            sample[group][field] = value
    write_sample(args.output, sample)


def write_sample(output, sample):
    validate(sample)
    if output.suffix != ".json":
        raise Invalid("新记录须以 .json 结尾")
    try:
        with output.open("x", encoding="utf-8") as fh:
            json.dump(sample, fh, ensure_ascii=False, indent=2)
            fh.write("\n")
    except FileExistsError:
        raise Invalid("文件已存在，请选择其他文件名以保留历史记录") from None
    print(f"已写入 {output}")


def read_mock(path):
    if not path.is_file():
        raise Invalid("请输入本地模拟响应文件")
    with path.open("rb") as fh:
        raw = fh.read(1024 * 1024 + 1)
    if len(raw) > 1024 * 1024:
        raise Invalid("模拟响应文件不得超过 1 MiB")
    try:
        return raw.decode("utf-8-sig")
    except UnicodeDecodeError:
        raise Invalid("模拟响应必须使用 UTF-8") from None


PRIVATE_FIELDS = {"messages", "request", "headers", "prompt", "api_key", "authorization", "password",
                  "access_token", "cookie", "set_cookie", "x_api_key"}


def response_fields(pairs):
    if any(key.lower().replace("-", "_") in PRIVATE_FIELDS for key, _ in pairs):
        raise Invalid("请移除请求、凭据和 HTTP 头")
    return unique_object(pairs)


def invalid_number(_):
    raise Invalid("JSON 不允许非有限数值")


def mock_object(text, fields=response_fields):
    try:
        value = json.loads(text, object_pairs_hook=fields, parse_constant=invalid_number)
    except Invalid:
        raise
    except (ValueError, RecursionError):
        raise Invalid("模拟响应含无效或重复的 JSON 字段") from None
    if not isinstance(value, dict):
        raise Invalid("模拟响应需为 JSON 对象")
    return value


def sse_events(text):
    lines = []
    event = ""
    for line in [*text.replace("\r\n", "\n").replace("\r", "\n").split("\n"), ""]:
        if not line:
            if lines:
                yield event, "\n".join(lines)
            lines, event = [], ""
            continue
        key, _, value = line.partition(":")
        value = value.removeprefix(" ")
        if key == "data":
            lines.append(value)
        elif key == "event":
            event = value
        elif key not in ("", "id", "retry"):
            raise Invalid("只接收 SSE 响应体，请移除 HTTP 头与请求记录")


def token_count(value):
    if type(value) is not int or value < 0:
        raise Invalid("模拟响应的计数或索引必须是非负整数")
    return value


def usage_shape(usage):
    # 只归纳计数关系，输出中不保存任何 token 数值。
    if "prompt_tokens" in usage and "completion_tokens" in usage:
        fields, first, second, details = "prompt_completion", "prompt_tokens", "completion_tokens", "prompt_tokens_details"
    elif "input_tokens" in usage and "output_tokens" in usage:
        fields, first, second, details = "input_output", "input_tokens", "output_tokens", "input_tokens_details"
    else:
        return {"fields": "other"}
    total = token_count(usage[first]) + token_count(usage[second])
    cache = "omitted"
    detail = usage.get(details)
    if detail is not None and not isinstance(detail, dict):
        raise Invalid("用量明细格式错误")
    if detail and "cached_tokens" in detail:
        if token_count(detail["cached_tokens"]) > usage[first]:
            raise Invalid("缓存命中量超过输入量")
        cache = "included"
    separate = {"cache_read_input_tokens", "cache_creation_input_tokens"} & usage.keys()
    if separate:
        if cache == "included" or fields != "input_output":
            return {"fields": fields}
        total += sum(token_count(usage[k]) for k in separate)
        cache = "separate"
    elif any("cache" in k for k in usage):
        return {"fields": fields}
    result = "omitted"
    if "total_tokens" in usage:
        result = "matches" if token_count(usage["total_tokens"]) == total else "mismatch"
    return {"fields": fields, "cache": cache, "total": result}


def argument_shape(parts):
    if not parts:
        return "missing"
    if len(parts) == 1 and isinstance(parts[0], dict):
        return "json_object"
    if not all(isinstance(part, str) for part in parts):
        return "malformed"
    try:
        mock_object("".join(parts), unique_object)
    except Invalid:
        return "malformed"
    return "json_fragments" if len(parts) > 1 else "json_string"


def inspect_chat(text, streaming):
    """解析单个 Chat Completions 模拟响应，只返回固定选项。"""
    events = sse_events(text) if streaming else [("", text)]
    format_name = "chat.completion.chunk" if streaming else "chat.completion"
    stream = {"format": "sse"} if streaming else {}
    errors, tools, usage = {}, {}, {}
    chunks, usage_count, usage_position = 0, 0, 0
    done = finished = received_choice = False
    fragments, calls = [], {}
    for event, data in events:
        if streaming and not done and data.strip() == "[DONE]":
            done = True
            continue
        if done or errors:
            raise Invalid("结束标记或错误之后还有数据，请每个文件只放一次响应")
        obj = mock_object(data)
        if obj.keys() - {"id", "object", "created", "model", "choices", "usage", "system_fingerprint",
                         "service_tier", "error", "type", "message", "code"}:
            raise Invalid("只接收已脱敏的模拟响应体，请勿输入请求、凭据或日志")
        if streaming and (event == "error" or obj.get("error") is not None):
            errors["stream_failure"] = "error_event" if event == "error" else "error_chunk"
            continue
        choices = obj.get("choices")
        if obj.get("object", format_name) != format_name or not isinstance(choices, list) or len(choices) > 1:
            raise Invalid("仅支持单个候选的 Chat Completions 模拟响应")
        chunks += 1
        if obj.get("usage") is not None:
            if not isinstance(obj["usage"], dict) or not obj["usage"]:
                raise Invalid("用量字段需为非空对象")
            usage = usage_shape(obj["usage"])
            usage_count += 1
            usage_position = chunks
        if not choices:
            if not streaming or usage_position != chunks:
                raise Invalid("空 choices 只适用于流式用量事件")
            continue
        choice = choices[0]
        if finished or not isinstance(choice, dict) or token_count(choice.get("index", 0)) != 0:
            raise Invalid("只支持一次响应中的第一个候选")
        received_choice = True
        if choice.get("finish_reason") is not None and not isinstance(choice["finish_reason"], str):
            raise Invalid("结束原因格式错误")
        finished = bool(choice.get("finish_reason"))
        body = choice.get("delta" if streaming else "message")
        if not isinstance(body, dict) or body.get("role", "assistant") != "assistant":
            raise Invalid("请只输入模拟助手响应")
        content = body.get("content")
        if streaming and isinstance(content, str) and content:
            fragments.append(content)
        items = body.get("tool_calls")
        if items is None:
            continue
        if not isinstance(items, list):
            raise Invalid("工具调用需为数组")
        for position, item in enumerate(items):
            if not isinstance(item, dict) or not isinstance(item.get("function"), dict):
                raise Invalid("工具调用格式错误")
            index = token_count(item.get("index") if streaming else position)
            parts = calls.setdefault(index, [])
            part = item["function"].get("arguments")
            # mockupstream 在首块发出名称和空参数，后续块才有实参。
            if part is not None and part != "":
                parts.append(part)
    if not received_choice:
        raise Invalid("文件中没有可识别的 Chat Completions 响应")
    if streaming and not errors:
        stream["end"] = "done" if done else "eof" if finished else "missing"
        if len(fragments) > 1:
            pairs = list(zip(fragments, fragments[1:]))
            if any(not following.startswith(prev) for prev, following in pairs):
                stream["delta"] = "incremental"
            elif any(prev != following for prev, following in pairs):
                stream["delta"] = "snapshot"
        if (done or finished) and chunks > 1:
            if usage_count == 1 and usage_position == chunks:
                usage["placement"] = "last_event"
            elif usage_count == chunks:
                usage["placement"] = "per_chunk"
    if calls and not errors and (not streaming or done or finished):
        if max(calls) != len(calls) - 1:
            raise Invalid("工具调用索引需从 0 连续编号")
        tools["calls"] = "parallel" if len(calls) > 1 else "single"
        formats = {argument_shape(parts) for parts in calls.values()}
        if len(formats) == 1:
            tools["arguments"] = formats.pop()
    return {"stream": stream, "usage": usage, "tools": tools, "errors": errors}


def extract(args):
    if not args.stream and not args.response:
        raise Invalid("请指定 --stream 或 --response")
    if args.expect_stream_usage and not args.stream:
        raise Invalid("--expect-stream-usage 需要提供 --stream")
    if not re.fullmatch(r"[a-z0-9][a-z0-9._-]{0,34}", args.provider) or args.provider.startswith(("sk-", "sk_")):
        raise Invalid("请使用不超过 35 位的模拟渠道代号")
    sample = {"schema_version": 1, "provider": "mock-" + args.provider, "model": args.model,
              "protocol": "chat_completions", "version": args.version, "date": args.date}
    for group, fields in FIELDS.items():
        sample[group] = dict.fromkeys(fields)
    streamed = inspect_chat(read_mock(args.stream), True) if args.stream else None
    plain = inspect_chat(read_mock(args.response), False) if args.response else None
    for group in FIELDS:
        # 一组只取一个来源，避免把两种传输形式拼成没有实际观察到的结果。
        result = (streamed and streamed[group]) or (plain and plain[group])
        if result:
            sample[group].update(result)
    # 不从未提供的请求体猜测 include_usage。只有明确要求了流式用量才判断缺失。
    if (args.expect_stream_usage and plain and streamed["stream"].get("end") in ("done", "eof")
            and not streamed["usage"]):
        sample["usage"]["placement"] = "non_stream_only" if plain["usage"] else "missing"
    write_sample(args.output, sample)


def label(sample):
    return " / ".join(sample[k] for k in META)


def check(samples, complete):
    incomplete = False
    for sample in samples:
        values = observations(sample)
        skip = not_applicable(sample)
        pending = [k for k, value in values.items() if value is None and k not in skip]
        measured = len(values) - len(skip) - len(pending)
        print(f"{label(sample)}　已测 {measured} 项，未测 {len(pending)} 项，不适用 {len(skip)} 项")
        if pending:
            incomplete = True
            print("  未测字段 " + ", ".join(pending))
    if complete and incomplete:
        raise Invalid("有适用但尚未测试的字段")
    print(f"校验通过，共 {len(samples)} 条")


def compare(base, sample):
    first, second = observations(base), observations(sample)
    skip = not_applicable(base) | not_applicable(sample)
    differences, pending = [], []
    for field, left in first.items():
        if field in skip:
            continue
        right = second[field]
        row = {"field": field, "baseline": left, "candidate": right}
        if left is None or right is None:
            pending.append(row)
        elif left != right:
            differences.append(row)
    return {
        "candidate": {k: sample[k] for k in META},
        "compared": len(first) - len(skip) - len(pending),
        "differences": differences,
        "unmeasured": pending,
        "not_applicable": sorted(skip),
    }


def markdown(report):
    print(f"# 兼容性对比\n\n基准　{label(report['baseline'])}")
    for item in report["comparisons"]:
        print(f"\n## {label(item['candidate'])}\n")
        print(f"可比较 {item['compared']} 项，差异 {len(item['differences'])} 项，"
              f"未测 {len(item['unmeasured'])} 项，不适用 {len(item['not_applicable'])} 项。")
        if item["differences"] or item["unmeasured"]:
            print("\n| 字段 | 基准 | 对照 | 结论 |\n| --- | --- | --- | --- |")
        for key, status in (("differences", "不同"), ("unmeasured", "未测")):
            for row in item[key]:
                print(f"| `{row['field']}` | {row['baseline'] or '未测'} | {row['candidate'] or '未测'} | {status} |")
        if item["not_applicable"]:
            print("\n至少一侧不适用的字段有 " + "、".join(item["not_applicable"]) + "。")


class LocalParser(argparse.ArgumentParser):
    def error(self, message):
        # 参数可能误带了不应提交的原文，不把未知参数回显到终端或流水线日志。
        self.print_usage(sys.stderr)
        self.exit(2, "参数无效，请用 --help 查看可选字段。\n")


def parser():
    root = LocalParser(description=__doc__, allow_abbrev=False)
    commands = root.add_subparsers(dest="command", required=True)
    new = commands.add_parser("record", help="新建样例，不覆盖历史文件", allow_abbrev=False)
    new.add_argument("output", type=Path)
    for key in META:
        new.add_argument(f"--{key}", required=True, help=", ".join(PROTOCOLS) if key == "protocol" else None)
    for group, fields in FIELDS.items():
        section = new.add_argument_group(group)
        for field, options in fields.items():
            option = f"--{group}-{field.replace('_', '-')}"
            allowed = "HTTP 状态码 200–599" if options is STATUS else ", ".join(options)
            section.add_argument(option, metavar="值", help=allowed)
    mock = commands.add_parser("extract", help="从本地已脱敏的模拟 Chat Completions 响应归纳观察项", allow_abbrev=False)
    mock.add_argument("output", type=Path)
    mock.add_argument("--stream", type=Path, help="单次 SSE 响应体")
    mock.add_argument("--response", type=Path, help="单次非流式 JSON 响应体")
    mock.add_argument("--expect-stream-usage", action="store_true", help="确认模拟请求已要求流式返回用量")
    mock.add_argument("--provider", default="local", help="模拟渠道代号，写入时自动添加 mock-")
    mock.add_argument("--model", default="mock-chat", help="公开模型代号，不从报文读取")
    mock.add_argument("--version", required=True)
    mock.add_argument("--date", required=True)
    verify = commands.add_parser("check", help="校验一个或多个文件、目录", allow_abbrev=False)
    verify.add_argument("paths", type=Path, nargs="*", default=[EXAMPLES])
    verify.add_argument("--complete", action="store_true", help="拒绝包含未测项的记录")
    diff = commands.add_parser("compare", help="以首个文件为基准逐条对比", allow_abbrev=False)
    diff.add_argument("baseline", type=Path)
    diff.add_argument("paths", type=Path, nargs="+")
    diff.add_argument("--json", action="store_true", help="输出 JSON，默认输出 Markdown")
    diff.add_argument("--fail-on-diff", action="store_true", help="存在可证实的差异时退出码为 1")
    return root


def main(argv=None):
    args = parser().parse_args(argv)
    try:
        if args.command == "record":
            record(args)
        elif args.command == "extract":
            extract(args)
        elif args.command == "check":
            check(load(args.paths), args.complete)
        else:
            if args.baseline.is_dir():
                raise Invalid("请指定单个基准文件")
            base, *others = load([args.baseline, *args.paths], baseline=args.baseline)
            if not others:
                raise Invalid("至少需要一条与基准不同的对照记录")
            report = {"baseline": {k: base[k] for k in META}, "comparisons": [compare(base, s) for s in others]}
            if args.json:
                print(json.dumps(report, indent=2, ensure_ascii=False))
            else:
                markdown(report)
            if args.fail_on_diff and any(row["differences"] for row in report["comparisons"]):
                return 1
        return 0
    except Invalid as exc:
        print(f"校验失败，{exc}", file=sys.stderr)
    except OSError as exc:
        print(f"无法读写本地文件，{exc.strerror}", file=sys.stderr)
    return 2


if __name__ == "__main__":
    sys.exit(main())
