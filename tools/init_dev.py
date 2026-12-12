"""根据两个 .env.example 一次性生成配套的本地开发配置。"""

import base64
import os
from pathlib import Path
import re
import secrets
import subprocess
import sys


def sealbox_keys(server):
    """复用服务端的 X25519 密钥生成命令。该子命令不加载配置。"""
    result = subprocess.run(
        ["go", "run", "./cmd/speedtoken", "sealbox-keygen"],
        cwd=server, check=True, stdout=subprocess.PIPE, encoding="utf-8",
    )
    keys = {}
    for line in result.stdout.splitlines():
        name, _, value = line.partition("=")
        if name in ("ST_EGRESS_SEAL_KEYS", "ST_EGRESS_SEAL_PUBLIC") and value:
            keys[name] = value
    if len(keys) != 2:
        raise ValueError("未能生成完整的出站代理密钥对")
    return keys


def render(template, values):
    text = template.read_text(encoding="utf-8")
    for key, value in values.items():
        slot = f"<{key}>"
        if slot not in text:
            raise ValueError(f"{template} 缺少占位符 {slot}")
        text = text.replace(slot, value)
    if re.search(r"(?m)^[^#\n]*[<>]", text):
        raise ValueError(f"{template} 有未处理的占位符")
    return text


def initialize(root):
    deploy = root / "deploy" / ".env"
    server = root / "server" / ".env"
    for path in (deploy, server):
        if os.path.lexists(path):
            raise FileExistsError(f"{path} 已存在，保留现有配置")

    keys = sealbox_keys(server.parent)
    shared = {
        "BIZ_DB_PASSWORD": secrets.token_hex(24),
        "LITELLM_DB_PASSWORD": secrets.token_hex(24),
        "LITELLM_MASTER_KEY": "sk-" + secrets.token_hex(32),
        "ST_GATEWAY_SECRET": secrets.token_hex(32),
    }
    files = {
        deploy: render(deploy.with_name(".env.example"), {
            **shared,
            "LITELLM_SALT_KEY": secrets.token_hex(32),
            "ST_EGRESS_SEAL_KEYS": keys["ST_EGRESS_SEAL_KEYS"],
        }),
        server: render(server.with_name(".env.example"), {
            **shared,
            "ST_MASTER_KEY": base64.b64encode(secrets.token_bytes(32)).decode("ascii"),
            "ST_HASH_PEPPER": secrets.token_hex(32),
            "ST_EGRESS_SEAL_PUBLIC": keys["ST_EGRESS_SEAL_PUBLIC"],
            "ST_DEV_SMS_CODE": str(100000 + secrets.randbelow(900000)),
            "ST_SEED_ADMIN_PASSWORD": "Dev-7" + secrets.token_hex(20),
        }),
    }

    # 预检查后仍可能有并发写入。排他创建，失败时仅撤回本次创建的文件。
    created = {}
    try:
        for path, text in files.items():
            fd = os.open(path, os.O_CREAT | os.O_EXCL | os.O_WRONLY, 0o600)
            with os.fdopen(fd, "w", encoding="utf-8") as stream:
                created[path] = os.fstat(fd)
                stream.write(text)
    except BaseException:
        for path, original in created.items():
            try:
                if os.path.samestat(path.lstat(), original):
                    path.unlink()
            except FileNotFoundError:
                pass
        raise


if __name__ == "__main__":
    if len(sys.argv) != 1:
        sys.exit("用法：python3 -I tools/init_dev.py")
    try:
        initialize(Path(__file__).resolve().parents[1])
    except (OSError, ValueError, subprocess.CalledProcessError) as error:
        sys.exit(f"开发环境初始化失败，{error}")
    print("已创建 deploy/.env 和 server/.env。请勿提交或分享这两个文件。")
