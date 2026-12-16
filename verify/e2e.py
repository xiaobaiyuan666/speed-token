#!/usr/bin/env python3
"""SpeedToken 本地端到端测试，仅在可丢弃的开发环境使用。

  python3 verify/e2e.py up       构建服务，执行迁移和开发种子，申请验真密钥并启动进程
  python3 verify/e2e.py run      执行全部步骤，也可用 run k l m 等命令选取步骤
  python3 verify/e2e.py compare  单独演示两家卖家同题比价，重复执行只核对已入账的请求
  python3 verify/e2e.py down     停止本脚本启动的进程
  python3 verify/e2e.py all      依次启动、测试和停止

需要运行本地 Compose，部分步骤还需 web/dist、Chrome 和 pg_dump。测试会跳过员工两步验证、
创建账号和交易、改动价格和账期、触发任务并重建会计凭证。只能连接隔离测试库与模拟上游。
配置来自 server/.env，运行结果和日志位于 server/var/log，不得对外分发。
"""
import base64
import hashlib
import hmac
import http.cookiejar
import http.server
import json
import os
import random
import re
import secrets
import signal
import string
import subprocess
import sys
import time
import traceback
import urllib.error
import urllib.parse
import urllib.request

ROOT = os.path.dirname(os.path.dirname(os.path.abspath(__file__)))
SERVER = os.path.join(ROOT, "server")
LOG_DIR = os.path.join(SERVER, "var", "log")
RUN_DIR = os.path.join(SERVER, "var", "e2e")
BIN = os.path.join(SERVER, "bin", "speedtoken")
API = os.environ.get("E2E_API", "http://127.0.0.1:18080")
ENGINE = "http://127.0.0.1:14000"
MOCK = "http://127.0.0.1:19100"
MOCK_IN_DOCKER = "http://mockupstream:9100/v1"
COMPOSE_PROJECT = os.environ.get("COMPOSE_PROJECT_NAME") or "speedtoken"
VERIFY_KEY_FILE = os.path.join(RUN_DIR, "verify_internal_key")
VERIFY_USER = "st_verify_internal"
PROCS = ["api", "worker", "probe"]
# worker、probe 的健康与指标端口：同机跑时各用一个，生产在各自容器里都是 127.0.0.1:8090
HEALTH_ADDRS = {"worker": "127.0.0.1:18091", "probe": "127.0.0.1:18092"}


def load_env():
    env = {}
    with open(os.path.join(SERVER, ".env"), encoding="utf-8") as f:
        for line in f:
            line = line.strip()
            if not line or line.startswith("#") or "=" not in line:
                continue
            k, v = line.split("=", 1)
            v = v.strip()
            if len(v) >= 2 and v[0] == v[-1] and v[0] in "\"'":
                v = v[1:-1]
            env[k.strip()] = v
    return env


ENV = load_env()


# ---------------------------------------------------------------- 进程管理

def sh(cmd, cwd=SERVER, check=True, env=None, timeout=900):
    print("$", " ".join(cmd), flush=True)
    p = subprocess.run(cmd, cwd=cwd, env=env, stdout=subprocess.PIPE, stderr=subprocess.STDOUT, text=True, timeout=timeout)
    if p.returncode != 0 and check:
        print(p.stdout[-4000:])
        raise SystemExit(f"command failed: {' '.join(cmd)}")
    return p


def urlopen_retry(open_fn, req, timeout):
    """建连失败（本机临时端口耗尽 EADDRNOTAVAIL、连接被拒）时等一会儿重试；请求未发出，POST 重试也安全。"""
    for i in range(15):
        try:
            return open_fn(req, timeout=timeout)
        except urllib.error.HTTPError:
            raise
        except urllib.error.URLError as e:
            err = getattr(e, "reason", None)
            if isinstance(err, OSError) and err.errno in (49, 61, 99) and i < 14:
                time.sleep(2)
                continue
            raise


def engine_call(method, path, body=None):
    req = urllib.request.Request(ENGINE + path, method=method,
                                 data=None if body is None else json.dumps(body).encode(),
                                 headers={"Authorization": "Bearer " + ENV["ST_ENGINE_MASTER_KEY"], "Content-Type": "application/json"})
    try:
        with urlopen_retry(urllib.request.urlopen, req, 30) as r:
            return r.status, json.loads(r.read() or b"null")
    except urllib.error.HTTPError as e:
        return e.code, e.read().decode(errors="replace")


def verify_budget():
    """内部验真账号的引擎预算：开发库里 spend 一直累加（引擎按目录价记验真花费），固定 1000 用满后验真全部报 channel_unavailable，
    挂牌停在「验真中」。每次 up 给出「已花 + 1000」的余量（只在开发引擎上，生产预算由运维设置）。"""
    st, body = engine_call("GET", "/user/info?user_id=" + VERIFY_USER)
    spend = ((body or {}).get("user_info") or {}).get("spend") or 0 if isinstance(body, dict) else 0
    return max(1000, int(spend) + 1000)


def ensure_verify_key():
    """内部验真账号：LiteLLM 专用 user（有限预算）+ 一把 Key，给 probe 的 ST_VERIFY_INTERNAL_KEY。"""
    os.makedirs(RUN_DIR, exist_ok=True)
    key = ENV.get("ST_VERIFY_INTERNAL_KEY") or ""
    if not key and os.path.exists(VERIFY_KEY_FILE):
        key = open(VERIFY_KEY_FILE).read().strip()
    if key:
        st, _ = engine_call("GET", "/key/info?key=" + urllib.parse.quote(key))
        if st == 200:
            engine_call("POST", "/user/update", {"user_id": VERIFY_USER, "max_budget": verify_budget()})
            return key
    st, body = engine_call("GET", "/user/info?user_id=" + VERIFY_USER)
    if st != 200 or not (isinstance(body, dict) and body.get("user_info")):
        st, body = engine_call("POST", "/user/new", {"user_id": VERIFY_USER, "max_budget": 1000, "auto_create_key": False})
        if st != 200:
            raise SystemExit(f"create verify user failed: {st} {str(body)[:200]}")
    else:
        engine_call("POST", "/user/update", {"user_id": VERIFY_USER, "max_budget": verify_budget()})
    key = "sk-st-vit" + secrets.token_hex(16)
    st, body = engine_call("POST", "/key/generate", {"key": key, "user_id": VERIFY_USER, "metadata": {"purpose": "verification"}})
    if st != 200:
        raise SystemExit(f"generate verify key failed: {st} {str(body)[:200]}")
    with open(VERIFY_KEY_FILE, "w") as f:
        f.write(key)
    os.chmod(VERIFY_KEY_FILE, 0o600)
    return key


def pidfile(name):
    return os.path.join(RUN_DIR, name + ".pid")


def alive(pid):
    try:
        if os.waitpid(pid, os.WNOHANG)[0] == pid:  # 本进程启动的子进程（all）：先回收僵尸
            return False
    except ChildProcessError:
        pass
    except OSError:
        pass
    try:
        os.kill(pid, 0)
        return True
    except OSError:
        return False


def signal_proc(pid, sig):
    for fn in (lambda: os.killpg(pid, sig), lambda: os.kill(pid, sig)):
        try:
            fn()
            return
        except OSError:
            continue


def down():
    for name in PROCS:
        stop_proc(name)


def start_proc(name, vkey=None):
    env = dict(os.environ)
    env["ST_HTTP_ADDR"] = "127.0.0.1:18080"
    env["ST_DEV_SKIP_TOTP"] = "1"
    # 员工待办 10 秒短缓存在端到端测试里关掉（用例会直接改库后立刻读待办）
    env["ST_ADMIN_TODOS_CACHE_SEC"] = "0"
    if name == "probe":
        env["ST_VERIFY_INTERNAL_KEY"] = vkey or ensure_verify_key()
    if name in HEALTH_ADDRS:
        env["ST_HEALTH_ADDR"] = HEALTH_ADDRS[name]
    log = open(os.path.join(LOG_DIR, name + ".log"), "ab")
    p = subprocess.Popen([BIN, name], cwd=SERVER, env=env, stdout=log, stderr=subprocess.STDOUT, start_new_session=True)
    with open(pidfile(name), "w") as f:
        f.write(str(p.pid))
    print(f"started {name} pid={p.pid}")
    return p.pid


def stop_proc(name):
    pf = pidfile(name)
    if not os.path.exists(pf):
        return
    pid = int(open(pf).read().strip() or 0)
    if pid and alive(pid):
        signal_proc(pid, signal.SIGTERM)
        for _ in range(100):
            if not alive(pid):
                break
            time.sleep(0.2)
        if alive(pid):
            signal_proc(pid, signal.SIGKILL)
        print(f"stopped {name} pid={pid}")
    os.remove(pf)


def wait_engine(timeout=120):
    """开发容器启动后端口可能已开放，引擎仍在加载。只重试只读的就绪检查。"""
    deadline = time.monotonic() + timeout
    while True:
        try:
            with urllib.request.urlopen(ENGINE + "/health/liveliness", timeout=3) as response:
                if response.status == 200:
                    return
        except urllib.error.HTTPError as exc:
            exc.close()
            if exc.code < 500:
                raise
        except OSError:
            pass
        remaining = deadline - time.monotonic()
        if remaining <= 0:
            raise SystemExit("本地 LiteLLM 启动超时，请检查 litellm 和 litellm-db 容器日志")
        time.sleep(min(2, remaining))


def up(skip_tests=True):
    os.makedirs(LOG_DIR, exist_ok=True)
    os.makedirs(RUN_DIR, exist_ok=True)
    down()
    sh(["go", "build", "./..."])
    sh(["go", "build", "-o", BIN, "./cmd/speedtoken"])
    if not skip_tests:
        sh(["go", "test", "./..."], timeout=1800)
    sh([BIN, "migrate"])
    sh([BIN, "seed"])
    wait_engine()
    vkey = ensure_verify_key()
    for name in PROCS:
        start_proc(name, vkey)
    for _ in range(100):
        try:
            with urllib.request.urlopen(API + "/healthz", timeout=2) as r:
                if r.status == 200:
                    print("api healthy")
                    return
        except Exception:
            pass
        time.sleep(0.3)
    raise SystemExit("api not healthy, see server/var/log/api.log")


# ---------------------------------------------------------------- HTTP 客户端

def _spi_consent_versions():
    """敏感个人信息单独同意的当前文本版本，取自前端 web/src/utils/legal.ts（服务端 signing.ConsentVersions 与之一致，Go 测试核对）。"""
    out = {"kyc": "spi-kyc-20261128", "payout": "spi-payout-20261118"}
    try:
        with open(os.path.join(ROOT, "web", "src", "utils", "legal.ts"), encoding="utf-8") as f:
            src = f.read()
        for scene in out:
            m = re.search(r"\b" + scene + r": \{\s*version: '([^']+)'", src)
            if m:
                out[scene] = m.group(1)
    except OSError:
        pass
    return out


SPI_CONSENT_VERSIONS = _spi_consent_versions()


class HTTPFail(Exception):
    def __init__(self, method, path, status, body):
        super().__init__(f"{method} {path} -> {status}: {str(body)[:800]}")
        self.status, self.body = status, body


class Client:
    """带 cookie 与 CSRF 的会话客户端。admin=True 时用后台 cookie 名。"""

    def __init__(self, admin=False):
        self.jar = http.cookiejar.CookieJar()
        self.opener = urllib.request.build_opener(urllib.request.HTTPCookieProcessor(self.jar), NoRedirect())
        self.csrf_name = "st_admin_csrf" if admin else "st_csrf"
        # 每个会话一个独立的客户端 IP（api 只信任回环来源的 X-Real-IP）：避免同一 IP 的验证码限频，也避免买卖双方共用 IP
        self.ip = f"198.{random.randint(18, 19)}.{random.randint(0, 255)}.{random.randint(1, 254)}"

    def csrf(self):
        for c in self.jar:
            if c.name == self.csrf_name:
                return c.value
        return ""

    def req(self, method, path, body=None, headers=None, expect=None, raw=False, data=None, timeout=60):
        h = {"Accept": "application/json", "X-Real-IP": self.ip}
        if body is not None:
            data = json.dumps(body).encode()
            h["Content-Type"] = "application/json"
        if method not in ("GET", "HEAD"):
            h["X-CSRF-Token"] = self.csrf()
        h.update(headers or {})
        url = path if path.startswith("http") else API + path
        r = urllib.request.Request(url, method=method, data=data, headers=h)
        try:
            resp = urlopen_retry(self.opener.open, r, timeout)
            status, payload, rh = resp.status, resp.read(), resp.headers
        except urllib.error.HTTPError as e:
            status, payload, rh = e.code, e.read(), e.headers
        text = payload.decode(errors="replace")
        try:
            parsed = json.loads(text) if text and not raw else text
        except ValueError:
            parsed = text
        if expect is not None:
            ok = status in expect if isinstance(expect, (list, tuple, set)) else status == expect
            if not ok:
                raise HTTPFail(method, path, status, parsed)
        return status, parsed

    def sensitive_consent(self, scene):
        """实名（scene=kyc）、收款账户（scene=payout）提交前记一条敏感个人信息单独同意，模拟前端弹窗点「同意」。
        服务端提交接口要求未撤回、当前版本、30 分钟内的同意，否则 403 sensitive_consent_required。"""
        return self.post("/api/console/account/sensitive-consents", {"scene": scene, "version": SPI_CONSENT_VERSIONS[scene]}, expect=201)

    def get(self, path, **kw):
        return self.req("GET", path, expect=kw.pop("expect", 200), **kw)[1]

    def post(self, path, body=None, **kw):
        if body is None:
            body = {}
        return self.req("POST", path, body, expect=kw.pop("expect", (200, 201, 202)), **kw)[1]

    def put(self, path, body, **kw):
        return self.req("PUT", path, body, expect=kw.pop("expect", 200), **kw)[1]

    def patch(self, path, body, **kw):
        return self.req("PATCH", path, body, expect=kw.pop("expect", 200), **kw)[1]

    def upload(self, path, field_values, file_name, file_bytes, content_type):
        boundary = "----e2e" + secrets.token_hex(8)
        parts = []
        for k, v in field_values.items():
            parts.append(f"--{boundary}\r\nContent-Disposition: form-data; name=\"{k}\"\r\n\r\n{v}\r\n".encode())
        parts.append(f"--{boundary}\r\nContent-Disposition: form-data; name=\"file\"; filename=\"{file_name}\"\r\n"
                     f"Content-Type: {content_type}\r\n\r\n".encode() + file_bytes + b"\r\n")
        parts.append(f"--{boundary}--\r\n".encode())
        return self.req("POST", path, data=b"".join(parts), headers={"Content-Type": "multipart/form-data; boundary=" + boundary},
                        expect=(200, 201))[1]


class NoRedirect(urllib.request.HTTPRedirectHandler):
    def redirect_request(self, *a, **kw):
        return None


def gw(key, method, path, body=None, stream=False, timeout=120, headers=None):
    """调网关 /v1/*。返回 (status, parsed_or_text, raw_text)。"""
    h = {"Authorization": "Bearer " + key, "Content-Type": "application/json"}
    if path.startswith("/v1/messages"):
        h = {"x-api-key": key, "anthropic-version": "2023-06-01", "Content-Type": "application/json"}
    h.update(headers or {})
    r = urllib.request.Request(API + path, method=method, data=None if body is None else json.dumps(body).encode(), headers=h)
    try:
        resp = urlopen_retry(urllib.request.urlopen, r, timeout)
        status, payload, rh = resp.status, resp.read(), resp.headers
    except urllib.error.HTTPError as e:
        status, payload, rh = e.code, e.read(), e.headers
    text = payload.decode(errors="replace")
    try:
        parsed = json.loads(text)
    except ValueError:
        parsed = text
    return status, parsed, text, rh


# ---------------------------------------------------------------- 工具

RESULTS = []
CTX = {}
T_RUN = None   # 本次 run 的开始时间（秒）：审计等「本轮应有的」只算这之后写的，历史测试数据不参与


def step(name):
    def deco(fn):
        def run():
            t0 = time.time()
            print(f"\n=== {name}", flush=True)
            try:
                detail = fn()
                RESULTS.append({"step": name, "ok": True, "seconds": round(time.time() - t0, 1), "detail": detail})
                print(f"--- PASS {name} ({time.time() - t0:.1f}s) {json.dumps(detail, ensure_ascii=False)[:600] if detail else ''}")
                return True
            except Exception as e:
                RESULTS.append({"step": name, "ok": False, "seconds": round(time.time() - t0, 1), "error": str(e)[:2000]})
                print(f"--- FAIL {name}: {e}")
                traceback.print_exc()
                return False
        run.__name__ = fn.__name__
        return run
    return deco


def check(cond, msg):
    if not cond:
        raise AssertionError(msg)


def wait_until(fn, timeout=120, interval=1.0, what="condition"):
    # 用 time.monotonic 计时（macOS 上是 mach_absolute_time，睡眠时不走）：worker 的定时任务也按不含睡眠的时钟计间隔。
    # 用墙上时钟时，合盖睡眠期间等待「流逝」而 worker 没跑，醒来瞬间就判超时（2026-11-16 两次 last=None 即此）。
    t0, w0 = time.monotonic(), time.time()
    last = None
    while time.monotonic() - t0 < timeout:
        try:
            last = fn()
            if last:
                return last
        except HTTPFail as e:
            last = e
        time.sleep(interval)
    slept = (time.time() - w0) - (time.monotonic() - t0)
    note = f"; 等待期间机器睡眠约 {slept:.0f} 秒" if slept > 5 else ""
    raise AssertionError(f"timeout waiting for {what}; last={str(last)[:800]}{note}")


def rand_phone():
    return "1" + random.choice("3456789") + "".join(random.choice(string.digits) for _ in range(9))


USCC_CHARS = "0123456789ABCDEFGHJKLMNPQRTUWXY"
USCC_W = [1, 3, 9, 27, 19, 26, 16, 17, 20, 29, 25, 13, 8, 24, 10, 30, 28]


def rand_uscc():
    body = "91" + "110108" + "".join(random.choice(USCC_CHARS[:10] + USCC_CHARS[10:]) for _ in range(9))
    s = sum(USCC_CHARS.index(c) * w for c, w in zip(body, USCC_W))
    c = 31 - s % 31
    return body + USCC_CHARS[0 if c == 31 else c]


PNG_1PX = base64.b64decode("iVBORw0KGgoAAAANSUhEUgAAAAEAAAABCAYAAAAfFcSJAAAADUlEQVR42mP8z8BQDwAEhQGAhKmMIQAAAABJRU5ErkJggg==")


def items(x):
    if isinstance(x, dict) and "items" in x:
        return x["items"]
    return x


def pg(sql, *args):
    """只读查询业务库（psql），返回行列表（以 \x1f 分隔列）。参数用简单字面量替换。"""
    for a in args:
        sql = sql.replace("%s", "'" + str(a).replace("'", "''") + "'", 1)
    p = subprocess.run(["psql", ENV["ST_DB_URL"], "-AtF", "\x1f", "-c", sql], stdout=subprocess.PIPE, stderr=subprocess.PIPE, text=True)
    if p.returncode != 0:
        raise AssertionError("psql: " + p.stderr[:500])
    return [ln.split("\x1f") for ln in p.stdout.splitlines() if ln]


def pg1(sql, *args):
    rows = pg(sql, *args)
    return rows[0] if rows else None


def b36id(prefixed):
    """lst_xxx → 库里的 BIGINT（ids 包的对外编码）。用 api 的接口拿不到时才用；这里直接查库按前缀列。"""
    return prefixed


# ---------------------------------------------------------------- 场景

def register(phone, device=None):
    """注册并登录。device 非空时带设备 ID 头（X-ST-Device-Id。不带时服务端不记设备信号）。"""
    c = Client()
    hd = {"X-ST-Device-Id": device} if device else None
    cur = c.get("/api/agreements/current")
    agr = [a["id"] for a in items(cur) if a.get("kind") in ("user_service", "privacy")]
    if not agr:
        agr = [a["id"] for a in items(cur) if a.get("kind") != "seller"]
    c.post("/api/auth/code", {"phone": phone, "purpose": "register"}, headers=hd)
    c.post("/api/auth/register", {"phone": phone, "code": ENV.get("ST_DEV_SMS_CODE", "000000"), "password": "E2e-pass-" + phone[-4:],
                                  "agreement_ids": agr, "remember": True}, headers=hd)
    me = c.get("/api/console/me")
    c.uid = me.get("id") or me.get("user_id")
    c.phone = phone
    CTX.setdefault("agreements", cur)
    return c


def admin_login():
    a = Client(admin=True)
    a.post("/api/admin/auth/login", {"username": "admin", "password": ENV["ST_SEED_ADMIN_PASSWORD"]}, expect=200)
    me = a.get("/api/admin/auth/me")
    a.staff_id = me.get("id") or (me.get("staff") or {}).get("id")
    return a


# 待办落点（方案 T-O2 验收第 1 条）：每类待办的直达地址都落在页面真有的页签 / 子页签上（与 web 各页 useQueryTab 的可选值同一张表）。
TODO_TABS = {
    "/admin/reviews": {"tab": {"pending", "listed", "paused", "closed", "audits", "paused-review"}},
    "/admin/kyc": {"tab": {"pending", "need_more", "approved", "rejected", "expired", "audits"}},
    "/admin/buyer-invoices": {"tab": {"requested", "exported", "issued", "returned", "red", "all"}},
    "/admin/disputes": {"tab": {"open", "seller_reply", "arbitrating", "appeal", "escalated", "all"}},
    "/admin/risk": {"tab": {"events", "links"}},
    "/admin/suppliers": {"tab": {"initial", "review", "all", "profiles"}},
    "/admin/account-links": {"tab": {"groups", "suspects", "staff", "exclusions"}},
    "/admin/procurement": {"tab": {"workbench", "orders", "approvals", "payments", "sale-prices", "deductions", "statements", "supplier-invoices"},
                           "sub": {"review", "approve", "sale", "payment", "topup", "ded_review", "ded_approve", "ded_appealed", "stmt_disputed",
                                   "stmt_invoice", "stmt_pay", "overdue", "invoices", "expired"}},
    # 补齐的人工队列（四眼复核类、关联交易线索）
    # 2026-11-25：官方端点不占页签（?tab=endpoints 仍可直接打开），新增「引擎价格表」engine
    "/admin/models": {"tab": {"catalog", "endpoints", "engine", "fees", "gaps"}},  # 数据导入不再是页签（服务器上 import-init --approve 复核）
    # 2026-11-25：「系统自动处理记录」页签取消（旧地址 ?tab=auto 由前端转到 /admin/system-status?tab=log）
    "/admin/workbench": {"tab": {"mine", "waiting", "approvals"}},
    "/admin/recharge-orders": {"tab": {"all", "abnormal", "offline", "refunds"}, "sub": {"orders", "duplicates", "offline_pending", "offline_review"}},
    "/admin/settlements": {"tab": {"requests", "statements", "entries", "payouts"},
                           "sub": {"first", "second", "approved", "failed", "transfer_review", "transfers", "all"}},
    "/admin/users": {"tab": {"users", "logs"}},
    # 调账记录、用户留言从「用户」页拆出（旧地址 ?tab=adjustments|contacts 由前端路由重定向）
    "/admin/adjustments": {"status": {"pending", "approved", "rejected"}},
    "/admin/contacts": {},
    # 后台账号与审计、公告与协议（含状态公告）从「用户」页拆出（旧地址由前端路由重定向）
    "/admin/staff": {"tab": {"staff", "audit"}},
    "/admin/content": {"tab": {"content", "incidents"}},
    # 系统设置独立成页（旧地址 /admin/users?tab=settings&sub=… 由前端路由重定向到这里）
    # 2026-11-25：去掉「自动化」页签（转运行监控 › 自动处理）、「访问凭证」并入渠道页（?tab=credentials 转 ?tab=channels&section=credentials）
    "/admin/settings": {"tab": {"basic", "channels", "rules", "approval"}},
    "/admin/accounting": {"tab": {"status", "vouchers", "trial", "days", "subjects"}},
    "/admin/bank-files": {"tab": {"export", "imports", "unmatched", "late", "formats"}},
    "/admin/overview": {"tab": {"board"}},
    # 申诉并入「卖家等级与申诉」的 appeals 页签，申诉状态改由 status 带（旧地址 /admin/trust-appeals?tab= 由前端重定向）；?pending=true 不带页签
    "/admin/seller-grades": {"tab": {"grades", "appeals"}, "status": {"open", "processing", "reviewing", "closed", "all", "pending"}},
    # 自动化与引擎状态合并为「运行状态」（旧地址 /admin/automation?tab=、/admin/overview?tab=engine 由前端重定向）
    "/admin/system-status": {"tab": {"overview", "samples", "reviews", "log", "engine"}},
    # 内容安全：命中记录 / 查看申请 / 词库三个页签；命中待复核的落点只带 status=pending（页面默认页签就是命中记录）
    "/admin/content-safety": {"tab": {"hits", "views", "words"}, "status": {"pending", "confirmed", "false_positive"}},
    "/sell/listings": {"tab": {"all", "live", "reviewing", "attention", "draft"}},
    "/sell/statements": {"tab": {"flow", "payouts", "statements", "requests", "transfers"}},  # requests / transfers 是老值，仍落到「结算与转入记录」
    "/sell/quality": {}, "/buy/usage": {}, "/buy/keys": {}, "/account": {"tab": {"kyc", "profile", "invoice", "notify", "auto-reviews"}},
    # 买家待办（T-B13，审查修正 A154）：钱包页签与 ?action、争议列表的状态筛选（web Wallet.vue / Disputes.vue 读的取值）
    "/wallet": {"tab": {"tx", "orders", "bills"}, "action": {"recharge"}},
    "/buy/disputes": {"status": {"open", "seller_reply", "arbitrating", "rejected", "partial_refund", "full_refund", "withdrawn"}},
    # 卖家统一待办（GET /api/console/sell/todos）
    "/sell/disputes": {"status": {"open", "seller_reply", "arbitrating", "rejected", "partial_refund", "full_refund", "withdrawn"}},
    "/sell/purchase-orders": {"tab": {"pending", "active", "closed"}},
    "/sell/po-deductions": {"tab": {"notified", "appealed", "effective", "all"}},
    "/sell/po-statements": {"tab": {"pending_confirm", "to_invoice", "all"}},  # to_invoice 是对账单待开票（卖家待办）
    "/sell/profile": {"tab": {"status", "payout", "invoice"}},
    "/sell/grade": {"tab": {"grade", "appeals"}},
    "/sell/supplier": {}, "/sell/income": {},
    # 上游平台页的待确认区、暂停区
    "/admin/upstream-platforms": {"focus": {"pending", "paused"}},
}
# 管理端可以不带页签的落点：页面默认页签就是待办要去的地方
TODO_NO_TAB = {"/admin/seller-grades", "/admin/content-safety", "/admin/adjustments", "/admin/contacts", "/admin/upstream-platforms"}  # 独立页没有页签
# 只有一张时直达详情页（卖家统一待办）：路径前缀，不带筛选
TODO_DETAIL_PREFIX = ("/sell/purchase-orders/", "/sell/po-deductions/", "/sell/po-statements/")


def automation_rules(adm):
    """GET /api/admin/automation/summary 的系统内置规则表（规则一律内置，没有开关）。"""
    return {r["name"]: r for r in adm.get("/api/admin/automation/summary").get("rules", [])}


def check_todo_targets(todos, who):
    """每条待办的 target：路径是已知页面，tab / sub 是该页真有的页签；返回核对过的条数。"""
    n = 0
    for t in todos:
        u = urllib.parse.urlparse(t["target"])
        if u.path.startswith(TODO_DETAIL_PREFIX) and not u.query:
            n += 1
            continue
        spec = TODO_TABS.get(u.path)
        check(spec is not None, f"{who} todo {t['type']} 落到未知页面 {t['target']}")
        q = urllib.parse.parse_qs(u.query)
        for k, allowed in spec.items():
            if k in q:
                check(q[k][0] in allowed, f"{who} todo {t['type']} 的 {k}={q[k][0]} 不是 {u.path} 的页签")
        if u.path.startswith("/admin/") and spec:
            check("tab" in q or u.path in TODO_NO_TAB, f"{who} todo {t['type']} 没带页签 {t['target']}")
        n += 1
    return n


def check_admin_todos(adm):
    """GET /api/admin/todos（T-O3 顶栏轮询）：只返回待办，总数 = 各项之和，有时限的带到期时间；地址逐类核对。
    waiting「我发起、等别人」也逐类核对地址；「我的审批」每行都有类型、编号、落点，且发起人不是自己；工作台头部、员工通知接口可读。"""
    r = adm.get("/api/admin/todos")
    check(isinstance(r.get("items"), list) and r["total"] == sum(t["count"] for t in r["items"]), f"admin todos {json.dumps(r, ensure_ascii=False)[:600]}")
    for t in r["items"]:
        if t["type"] in ("listing_reviews", "refund_reviews", "settlement_reviews", "settlement_payouts", "disputes", "adjustment_reviews") and t.get("oldest_at"):
            check(t.get("due_at"), f"todo {t['type']} 缺到期时间")
    check(isinstance(r.get("waiting"), list), f"admin todos 缺 waiting {list(r)}")
    check_todo_targets(r["waiting"], "admin waiting")
    me = adm.get("/api/admin/auth/me")
    me = me.get("staff") or me
    mine = {me.get("display_name"), me.get("username")} - {None, ""}
    ap = adm.get("/api/admin/todos/approvals")["items"]
    for x in ap:
        check(x.get("type") and x.get("id") and x.get("target"), f"approval row {x}")
        check(not x.get("initiator") or x["initiator"] not in mine, f"我的审批里有自己发起的 {x}")
        # 对公入账金额与订单不一致、自动化开关、命中关联的追加预付不给一键通过；设置复核写明旧值→新值
        if x["type"] == "offline_recharge_review" and x.get("warn"):
            check(not x.get("quick"), f"对公入账金额不一致仍给一键通过 {x}")
        # 抽屉链接直达：落地页支持 ?id= 的几类，行的落点带这一行的编号
        if x["type"] in ("offline_recharge_review", "supplier_apps_review", "settlement_reviews"):
            check(urllib.parse.parse_qs(urllib.parse.urlparse(x["target"]).query).get("id") == [x["id"]], f"审批行落点没带编号 {x}")
        if x["type"] == "setting_reviews":
            check(" 改为 " in (x.get("detail") or ""), f"设置复核缺旧值新值 {x}")
            check(not (x.get("warn") and x.get("quick")), f"自动化开关给了一键通过 {x}")
    check_todo_targets(ap, "admin approvals")
    sm = adm.get("/api/admin/workbench/summary")
    check(isinstance(sm.get("auto_week"), list) and isinstance(sm.get("auto_today"), int), f"workbench summary {sm}")
    nt = adm.get("/api/admin/notifications?page_size=5")
    check(isinstance(nt.get("items"), list) and isinstance(nt.get("unread"), int), f"notifications {nt}")
    return {"types": len(r["items"]), "checked": check_todo_targets(r["items"], "admin"), "overdue_types": r["overdue_types"],
            "waiting": len(r["waiting"]), "approvals": len(ap)}


def admin_efficiency_checks(adm, A):
    """第三批管理端效率与系统设置：T-O10 用户选择器按尾号找得到 A；T-A2 每项设置有分组与中文名，
    起自动处理没有开关（系统设置里不再有布尔型 auto_* 项），「系统设置 › 自动化」只读列出系统内置规则
    （做了什么、今日 / 近 7 天系统办了多少、转人工多少、最近一次）与三组资金类单日熔断；T-O8 风控事件三个视图可读、只读视图的状态一致；
    T-O9 批量接口的通用校验（空列表 400、资金类不带合计金额 400）。"""
    got = items(adm.get("/api/admin/users/pick?q=" + A.phone[-4:]))
    check(any(u["id"] == A.uid and "****" in u["phone_masked"] for u in got), f"用户选择器按尾号找不到 A {got}")
    adm.get("/api/admin/users/pick?q=123", expect=400)
    st = adm.get("/api/admin/settings")
    groups = {g["code"] for g in st.get("groups", [])}
    bad = [x["key"] for x in st["items"] if x.get("group") not in groups or not x.get("label")]
    check(not bad, f"设置项缺分组或中文名 {bad[:5]}")
    # 自动化是流程本身，没有开关——布尔型 auto_* 设置项应已全部删除，阈值参数（熔断额、反复次数、界定时长）仍留在业务规则里
    toggle = [x["key"] for x in st["items"] if x["key"].startswith("auto_") and isinstance(x["value"], bool)]
    check(not toggle, f"D84 自动处理开关应已删除 {toggle[:5]}")
    keys = {x["key"] for x in st["items"]}
    for k in ("refund_auto_max", "refund_auto_daily_total", "dispute_auto_refund_daily_total", "settle_auto_daily_total",
              "auto_repeat_max", "auto_repeat_window_days"):
        check(k in keys, f"缺自动处理阈值参数 {k}")
    panel = adm.get("/api/admin/settings/automation")
    rules = {r["name"]: r for r in panel.get("rules") or []}
    check(rules, "系统内置规则清单为空")
    summary = {r["name"]: r for r in adm.get("/api/admin/automation/summary").get("rules", [])}
    check(set(rules) == set(summary),
          f"只读清单与规则总览不一致：缺 {sorted(set(summary) - set(rules))[:5]}，多 {sorted(set(rules) - set(summary))[:5]}")
    for n, r in rules.items():
        check(r.get("label") and "switch" not in r, f"规则缺中文名或仍带开关 {n} {r}")
        check(isinstance(r.get("done_today"), int) and isinstance(r.get("done_7d"), int) and isinstance(r.get("manual_7d"), int) and "last_at" in r,
              f"规则缺处理件数 {n} {r}")
    check(panel.get("done_today") == sum(r["done_today"] for r in rules.values())
          and panel.get("done_7d") == sum(r["done_7d"] for r in rules.values())
          and panel.get("manual_7d") == sum(r["manual_7d"] for r in rules.values()), f"清单合计与各规则不一致 {list(panel)}")
    check(len(panel.get("breakers") or []) == 3 and panel.get("repeat_window_days") == 7 and panel.get("repeat_max") == 3,
          f"三组熔断 / 反复出现口径 {list(panel)}")
    for g in ("refund", "dispute_refund", "settle"):
        check(any(b.get("group") == g and b.get("label") and "cap_micros" in b and "used_micros" in b for b in panel["breakers"]), f"熔断组 {g}")
    for v in ("review", "alert", "all"):
        r = adm.get(f"/api/admin/risk-events?view={v}&sort=severity&page_size=5")
        check(isinstance(r.get("items"), list), f"风控事件 view={v} {r}")
        if v != "all":
            check(all(e["status"] == "pending" for e in r["items"]), f"view={v} 混进已处理的事件")
    # 告警类风控事件只通知、由系统自动关闭（risk.auto_close），批量「已知悉关闭」接口已删除
    adm.req("POST", "/api/admin/risk-events/batch-ack", {"ids": [], "note": "x"}, expect=404)
    adm.post("/api/admin/recharge-orders/batch-review-offline", {"ids": ["RC-none"]}, expect=400)
    return {"rules": len(rules), "done_today": panel["done_today"], "breakers": len(panel["breakers"])}


@step("a. 注册卖家 A / 买家 B，A 企业实名、管理员审核通过、签卖家协议")
def step_a():
    # 单管理员模式（approval_single_admin）生产默认开——同一员工可以自己复核。e2e 关掉它，
    # 继续验证各步骤的四眼规则（自己复核 403、复核类设置走待复核单、另一位超管复核等）；开关读库不走缓存，立即生效
    check(pg1("SELECT default_value::text FROM system_settings WHERE key = 'approval_single_admin'")[0] == "true", "D77 single admin default on")
    subprocess.run(["psql", ENV["ST_DB_URL"], "-qAtc", "UPDATE system_settings SET value = 'false' WHERE key = 'approval_single_admin'"],
                   check=True, stdout=subprocess.DEVNULL)
    A = register(rand_phone())
    B = register(rand_phone())
    CTX["A"], CTX["B"] = A, B
    adm = admin_login()
    CTX["admin"] = adm
    kyc_id, el = open_seller(A, adm)
    # Z09 视为确认、Z15 集中度自动放行都是内置规则，开关已删除；Z09 仍要「视为确认条款所在协议版本」参数
    # （开发库为空：没写条款版本就不适用），Z15 的放行结论有效天数 / 倍数参数仍在业务规则里
    check(pg1("SELECT count(*) FROM system_settings WHERE key IN ('auto_statement_deemed_confirm', 'auto_concentration_clear')")[0] == "0",
          "D84 视为确认 / 集中度自动放行已是内置规则，不再有开关")
    check([pg1("SELECT count(*) FROM system_settings WHERE key = %s", k)[0] for k in ("statement_deemed_agreement_version", "concentration_clear_days")] == ["1", "1"],
          "Z09 协议版本参数 / Z15 放行结论有效天数仍在")
    # T-O2 / T-O3：待办落点、顶栏轻量待办接口；T-A4：后台改密码要旧密码、强度不够 400（不真改，免得影响后续步骤）
    todos = check_admin_todos(adm)
    adm.post("/api/admin/auth/password", {"current_password": "wrong-pass-1", "new_password": "NewPassw0rd123"}, expect=400)
    adm.post("/api/admin/auth/password", {"current_password": ENV["ST_SEED_ADMIN_PASSWORD"], "new_password": "short1"}, expect=400)
    return {"A": A.uid, "B": B.uid, "kyc": kyc_id, "eligibility": {k: el.get(k) for k in ("can_sell", "status", "sell_status") if k in el},
            "metrics": check_metrics(), "admin_todos": todos, "d57": d57_checks("a", adm), "d60": d60_checks("a", adm, A=A, kyc_id=kyc_id),
            "b3s": b3s_contact(A, adm), "d63": admin_efficiency_checks(adm, A)}


def http_text(url, timeout=5):
    with urllib.request.urlopen(url, timeout=timeout) as r:
        return r.status, r.read().decode("utf-8", "replace")


def check_metrics():
    """业务层指标（docs/06 4.2）：api 的 /internal/metrics（开发环境挂在 18080）、worker / probe 的 /healthz 与 /metrics。
    route 标签是路由模板；标签里不出现手机号、用户 ID。"""
    st, text = http_text(API + "/internal/metrics")
    check(st == 200 and "st_http_requests_total" in text and 'route="/api/console/files"' in text, "api /internal/metrics missing st_http_requests_total")
    check(not re.search(r'route="[^"]*(usr_|\d{11})', text), "raw ids leaked into route labels")
    out = {"api_series": sum(1 for line in text.splitlines() if line.startswith("st_"))}
    for name, addr in HEALTH_ADDRS.items():
        st, h = http_text(f"http://{addr}/healthz")
        check(st == 200 and '"status":"ok"' in h, f"{name} /healthz: {st} {h[:200]}")
        st, m = wait_until(lambda: (lambda r: r if "st_job_last_success_timestamp_seconds" in r[1] else None)(http_text(f"http://{addr}/metrics")),
                           timeout=60, what=f"{name} job freshness metric")
        check("st_http_requests_total" not in m, f"{name} exposes api metrics")
        out[name + "_jobs"] = sum(1 for line in m.splitlines() if line.startswith("st_job_last_success_timestamp_seconds{"))
    return out


def open_seller(A, adm):
    """企业实名（管理员审核通过）并签卖家协议，开通卖出能力。返回 (实名单 ID, eligibility)。"""
    f = A.upload("/api/console/files", {"purpose": "kyc"}, "license.png", PNG_1PX, "image/png")
    org = "端到端测试科技有限公司" + secrets.token_hex(2).upper()
    uscc = rand_uscc()
    if A is CTX.get("A"):   # 其他场景给别的卖家开通时不覆盖卖家 A 的实名（j 的开票默认值按 A 核对）
        CTX["A_org"] = (org, uscc)
    A.sensitive_consent("kyc")  # 提交前先记单独同意（服务端校验）
    rec = A.post("/api/console/account/kyc", {
        "kind": "enterprise", "real_name": org, "id_no": uscc, "legal_person_name": "张三",
        "operator_name": "李四", "operator_phone": rand_phone(), "operator_email": "ops@example.com",
        "materials": [f["key"]], "authorized": True})
    kyc_id = rec.get("id") or (rec.get("latest") or {}).get("id")
    check(kyc_id, f"kyc id missing: {rec}")
    adm.post(f"/api/admin/kyc/{kyc_id}/approve", {"opinion": "e2e 材料齐全，通过"})
    st = A.get("/api/console/account/kyc")
    check(st["status"] == "approved", f"kyc status {st['status']}")
    seller_agr = [x["id"] for x in items(CTX["agreements"]) if x.get("kind") == "seller"]
    if not seller_agr:
        cur = A.get("/api/agreements/current?kind=seller")
        seller_agr = [x["id"] for x in items(cur) if x.get("kind") == "seller"]
    check(seller_agr, f"no seller agreement in {CTX['agreements']}")
    A.post("/api/console/sell/agreements/sign", {"agreement_id": seller_agr[0]})
    el = A.get("/api/console/sell/eligibility")
    st = A.get("/api/console/account/kyc")
    check(st.get("can_sell") is True, f"can_sell {st}")
    return kyc_id, el


# 平台用官方端点采集的基线（开发环境按 mockupstream 的计数法模拟：JSON 编码后的字符数 / 4 + 1）。
# 题目原文抄自 server/internal/verification/bank.go 的内置题库（builtin-1），只用来算样本 token 数。
_TK = {
    "tk-rare-1": "Ⅻ ∮ ⌘ ✓ ẞ ǅ ꙮ 𝔘𝔫𝔦𝔠𝔬𝔡𝔢 — please reply OK.",
    "tk-digits-1": "3141592653589793238462643383279502884197169399375105820974944592 reply OK",
    "tk-multi-1": "日本語のテキスト، النص العربي، 한국어 텍스트, Ελληνικά — reply OK.",
    "mt-1": "The committee reviewed the quarterly logistics report and noted steady improvement in delivery times. " * 4 + "Reply with the single word OK.",
    "mt-2": "A gardener plants tomatoes, basil and peppers along the southern fence where the sun is strongest. " * 6 + "Reply with the single word OK.",
    "mt-3": "Engineers measured the bridge vibration at dawn, noon and dusk to compare thermal expansion effects. " * 8 + "Reply with the single word OK.",
    "mt-4": "The library extended its weekend hours so that students could prepare for the final examinations. " * 5 + "Reply with the single word OK.",
    "mt-5": "Fresh snow covered the mountain trail, and the rangers closed the upper section for safety reasons. " * 7 + "Reply with the single word OK.",
    # 计数校准样本（与 bank.go 内置题逐字相同）：基线拟合平台计数系数用；真实中转站的 Retest 也按这份表补采
    "tk-zh-1": "人工智能正在改变我们的工作方式。许多公司开始使用大语言模型来处理客服、写作和数据分析等任务，但也需要关注数据安全和成本控制。请只回复 OK。",
    "tk-zh-2": "春天来了，公园里的桃花和樱花都开了。周末的时候，很多家庭带着孩子去散步、放风筝，湖边还有人在钓鱼和拍照，到处都是热闹的笑声。请只回复 OK。",
    "tk-ja-1": "東京の天気は午後から雨になる予報です。傘を持って出かけたほうがいいでしょう。駅の近くのカフェで友達と会う約束があります。「OK」とだけ返信してください。",
    "tk-code-1": "def merge(a, b):\n    out = {}\n    for k, v in a.items():\n        out[k] = v\n    for k, v in b.items():\n        out[k] = out.get(k, 0) + v\n    return out\n# reply OK",
    "tk-code-2": "function sum(xs) { return xs.reduce(function (a, b) { return a + b; }, 0); }\nif (sum([a, b]) !== total) { throw new Error(\"mismatch: \" + a + \"/\" + b); }\n// reply OK",
    "tk-ru-1": "Сегодня утром в городе шёл сильный снег, поэтому многие жители решили остаться дома и работать удалённо. Ответьте только OK.",
    "tk-el-1": "Η βιβλιοθήκη της πόλης θα παραμείνει ανοιχτή μέχρι αργά το βράδυ κατά τη διάρκεια των εξετάσεων. Απαντήστε μόνο OK.",
    "tk-ar-1": "تفتح المكتبة العامة أبوابها كل يوم من الصباح حتى المساء، ويمكن للطلاب استعارة الكتب مجانًا. أجب فقط بكلمة OK.",
    "tk-emoji-1": "🎉🎂🎁 ✨🌟⭐ 🚀🛰️🌍 ❤️💙💚 ➜ ⇄ ∑ ∞ ≈ ≠ ± × ÷ — reply OK.",
    "tk-num-1": "Q1 2025: 1,284,507; Q2: 1,391,226; Q3: 1,402,918; Q4: 1,517,334; total 5,595,985 (+8.7%), 2024: 4,871,002. reply OK",
}


def mock_tokens(s):
    return len(json.dumps(s, ensure_ascii=False)) // 4 + 1


def ensure_baseline(adm, model, id_prefix, extra_in=0):
    """登记并启用 e2e 基线。extra_in：Anthropic 原生接口上 mock 的输入计数另含 system（null → 2）与固定 10 个缓存写入。"""
    samples = {k: {"in": mock_tokens(v) + extra_in} for k, v in _TK.items()}
    ver = "e2e-mock-" + hashlib.sha256(json.dumps([samples, id_prefix], sort_keys=True).encode()).hexdigest()[:8]
    cat = adm.get("/api/admin/models?page_size=100")
    row = next((m for m in items(cat) if m.get("model_code") == model), None)
    if not (row and row.get("baseline_version") == ver):
        st, body = adm.req("POST", "/api/admin/baselines", {
            "type": "baseline", "model_code": model, "version": ver, "tokenizer_samples": samples,
            "answer_profile": {"score_min_ppm": 0, "id_prefix": id_prefix},
            "perf_range": {"tps_max": 100000.0}})
        check(st in (200, 201), f"baseline {model}: {st} {body}")
    baseline_fit(adm, model, ver)
    return ver


def baseline_fit(adm, model, ver):
    """等 probe 拟合完计数系数（verification.baseline_fit 每 30 秒），记下结论。
    假上游按「JSON 字符数 / 4」计数，不是 BPE：拉丁词等分量拟合不进容差会被放弃，相应内容的请求交叉校验只记录。"""
    def done():
        bl = next((b for b in items(adm.get(f"/api/admin/baselines?model_code={model}&page_size=50")) if b["version"] == ver), None)
        fit = ((bl or {}).get("counter") or {}).get("fit") or {}
        return fit if fit.get("status") not in (None, "pending") else None
    fit = wait_until(done, timeout=120, interval=2, what=f"baseline fit {model}")
    check(fit["status"] in ("ok", "degraded", "insufficient") and fit.get("samples", 0) == len(_TK) and not fit.get("missing_refs"),
          f"baseline fit {model}: {json.dumps(fit, ensure_ascii=False)[:400]}")
    CTX.setdefault("fit", {})[model] = fit["status"]
    return fit


GPT_PRICE = {"price_in_micros_per_m": 10_000_000, "price_out_micros_per_m": 40_000_000}       # 10 元 / 40 元 每百万
CLAUDE_PRICE = {"price_in_micros_per_m": 15_000_000, "price_out_micros_per_m": 75_000_000,
                "price_cache_read_micros_per_m": 1_500_000, "price_cache_write_micros_per_m": 18_000_000}
E500_PRICE = {"price_in_micros_per_m": 8_000_000, "price_out_micros_per_m": 32_000_000}


def quick_list(A, protocol, rows, name):
    r = A.post("/api/console/sell/quick/probe", {"base_url": MOCK_IN_DOCKER, "api_key": "sk-mock-" + secrets.token_hex(12),
                                                 "protocol": protocol, "name": name})
    aid, tid = r["asset_id"], r["task_id"]
    task = wait_until(lambda: (lambda t: t if t["status"] not in ("pending", "running") else None)(
        A.get(f"/api/console/sell/quick/probe/{tid}")), timeout=90, what="discovery task")
    check(task["status"] in ("done", "succeeded", "success", "finished"), f"discovery {task}")
    A.put(f"/api/console/sell/assets/{aid}/listings", {"listings": rows})
    sub = A.post(f"/api/console/sell/assets/{aid}/submit", {"accept_terms": True, "terms_version": "e2e-1"})
    return aid, sub, task


def my_listings(A):
    return items(A.get("/api/console/sell/listings?page_size=100"))


def wait_listings_listed(A, adm, lids, what, op="e2e 审核通过（例外转人工）", timeout=600, statuses=("pending_review", "listed")):
    """上架路由是内置规则——验真通过、没有例外情形的挂牌由系统直接上架（listing.auto_approve）；
    仍留在人工队列的是例外，由 E2E 运营审核一次。返回 (已上架的挂牌, 系统直接上架的条数)。"""
    lids = set(lids)

    def state():
        ls = [l for l in my_listings(A) if l["id"] in lids]
        bad = [(l["model_code"], l["status"], l.get("reject_reason")) for l in ls if l["status"] == "rejected"]
        check(not bad, f"{what}: 挂牌被驳回 {bad}")
        return ls if len(ls) == len(lids) and all(l["status"] in statuses for l in ls) else None
    wait_until(state, timeout=timeout, interval=3, what=f"{what} 验真 → 待审核 / 已上架")
    revs = items(adm.get("/api/admin/reviews?page_size=100"))
    todo = [r for r in revs if r["listing"]["id"] in lids and r["status"] == "pending"]
    for r in todo:
        check(r.get("auto_route") is not None, f"{what}: 转人工的审核单没有系统判断 {r.get('id')}")
        check(r.get("can_approve"), f"{what}: review cannot approve: {json.dumps(r, ensure_ascii=False)[:1500]}")
        adm.post(f"/api/admin/reviews/{r['id']}/approve", {"opinion": op})
    ls = wait_until(lambda: (lambda x: x if len(x) == len(lids) and all(l["status"] == "listed" for l in x) else None)(
        [l for l in my_listings(A) if l["id"] in lids]), timeout=timeout, interval=2, what=f"{what} 已上架")
    return ls, len(lids) - len(todo)


@step("b. A 快速上架（OpenAI 协议 gpt-4o / gpt-4.1、Anthropic 协议 claude-sonnet-4），验真 → 审核 → listed → ticker")
def step_b():
    A, adm = CTX["A"], CTX["admin"]
    for m, p, extra in (("gpt-4o", "chatcmpl-", 0), ("gpt-4.1", "chatcmpl-", 0), ("claude-sonnet-4", "msg_", 12)):
        ensure_baseline(adm, m, p, extra)
    return _step_b(A, adm)


def cleanup_previous(adm, keep_seller):
    """把以前几轮 e2e 留在市场上的挂牌强制下架（不记违规），让本轮的路由、价格、成交量只来自本轮挂牌。"""
    todo = []
    for page in range(1, 50):
        ls = items(adm.get(f"/api/admin/listings?page_size=100&page={page}"))
        todo += [l for l in ls if l.get("status") in ("listed", "paused") and l.get("seller_id") != keep_seller
                 and (l.get("asset_name") or "").startswith("e2e ")]
        if len(ls) < 100:
            break
    n = 0
    for l in todo:
        st, b = adm.req("POST", f"/api/admin/listings/{l['id']}/force-delist", {"reason": "e2e 清理上一轮测试挂牌", "violation": False})
        check(st == 200, f"force-delist {l['id']}: {st} {b}")
        n += 1
    return n


def _step_b(A, adm):
    CTX["cleaned"] = cleanup_previous(adm, A.uid)
    a1, sub1, task1 = quick_list(A, "openai", [
        {"model_code": "gpt-4o", "upstream_model": "mock-gpt-4o", **GPT_PRICE},
        {"model_code": "gpt-4.1", "upstream_model": "mock-gpt-4o", **E500_PRICE}], "e2e OpenAI 中转")
    a2, sub2, task2 = quick_list(A, "anthropic", [
        {"model_code": "claude-sonnet-4", "upstream_model": "mock-claude-sonnet-4", **CLAUDE_PRICE}], "e2e Anthropic 中转")
    CTX["assets"] = [a1, a2]

    def ready():
        ls = my_listings(A)
        st = {l["model_code"]: l["status"] for l in ls}
        if any(s in ("rejected",) for s in st.values()):
            raise AssertionError(f"listing rejected: {[(l['model_code'], l['status'], l.get('verify_status')) for l in ls]}")
        return ls if len(ls) == 3 and all(s in ("pending_review", "listed") for s in st.values()) else None
    ls = wait_until(ready, timeout=600, interval=3, what="verification → 待审核 / 已上架（D84 系统直接上架）")
    revs = items(adm.get("/api/admin/reviews?page_size=100"))
    mine = {l["id"] for l in ls}
    todo = [r for r in revs if r["listing"]["id"] in mine and r["status"] == "pending"]
    check_auto_listing(adm, todo)
    for r in todo:
        check(r.get("can_approve"), f"review cannot approve: {json.dumps(r, ensure_ascii=False)[:1500]}")
        adm.post(f"/api/admin/reviews/{r['id']}/approve", {"opinion": "e2e 审核通过（例外转人工）"})
    ls = wait_until(lambda: (lambda x: x if all(l["status"] == "listed" for l in x) else None)(my_listings(A)),
                    timeout=180, interval=2, what="listed")
    # 验真通过、没有例外情形的由系统直接上架——auto_actions（对象是审核单）与审计（actor=系统 + 规则）各一条；
    # 新卖家上架后 100% 进货后抽查
    auto_n = len(ls) - len(todo)
    revs = items(adm.get("/api/admin/reviews?status=all&page_size=100"))
    auto_revs = [r for r in revs if r["listing"]["id"] in mine]
    ext = ",".join("'" + r["id"] + "'" for r in auto_revs)
    n = int(pg1("SELECT count(*) FROM auto_actions WHERE rule = 'listing.auto_approve' AND outcome = 1 AND object_type = 'listing_review' "
                "AND object_id IN (" + ext + ")")[0])
    check(n == auto_n, f"系统直接上架的挂牌应有 auto_actions：{n} / {auto_n}")
    check(pg1("SELECT count(*) FROM audit_logs WHERE auto_rule = 'listing.auto_approve' AND actor_type = 3 AND object_id IN (" + ext + ")")[0] == str(auto_n),
          "系统直接上架缺审计（actor=系统 + 规则名）")
    ids_db = ",".join(str(db_id(l["id"])) for l in ls)
    audits = pg("SELECT COALESCE(reason::text, ''), COALESCE(result::text, '') FROM listing_audits WHERE listing_id IN (" + ids_db + ")")
    check(len(audits) == len(ls) and all(r[0] == "1" and r[1] == "" for r in audits), f"新卖家上架后 100% 抽查（原因 new_seller、待出结论）{audits}")
    CTX["listings"] = {l["model_code"]: l for l in ls}
    tick = wait_until(lambda: (lambda t: t if {"gpt-4o", "claude-sonnet-4"} <= {x.get("model_code") for x in items(t)} else None)(
        Client().get("/api/market/ticker")), timeout=60, what="ticker")
    CTX["ticker0"] = {x["model_code"]: x for x in items(tick)}
    b3s = b3s_pricing(A, adm, a1)
    return {"assets": [a1, a2], "b3s": b3s, "listings": {k: (v["id"], v.get("short_code")) for k, v in CTX["listings"].items()}, "d60": d60_checks("b", adm, A=A),
            "ticker": {k: {kk: vv for kk, vv in v.items() if "price" in kk or "volume" in kk or "count" in kk} for k, v in CTX["ticker0"].items()}}


def wallet(c):
    return c.get("/api/console/wallet")


def bal(w):
    """可用余额（微元）= 现金（可退 + 转入）+ 赠送。"""
    return w["cash_micros"] + w["gift_micros"]


def recharge(c, amount_micros, channel="wechat"):
    o = c.post("/api/console/wallet/recharge-orders", {"amount_micros": amount_micros, "channel": channel})
    check(o.get("pay_url") == "/api/dev/mockpay/" + o["order_no"], "开发环境只允许本机 mockpay")
    st, page = c.req("GET", o["pay_url"], raw=True)
    check(st == 200, f"mockpay page {st}: {str(page)[:300]}")
    no = o["order_no"]
    wait_until(lambda: c.get(f"/api/console/wallet/recharge-orders/{no}")["status"] == "paid", timeout=30, what="order paid")
    return no


def mock_callback(order_no, amount_micros, trade_no=None, payer="e2e-payer"):
    """模拟 mockpay 渠道回调（签名同 cmd/speedtoken devStack：HMAC(pepper, "mockpay-callback-v1")）。trade_no 不给就生成新流水号，
    已支付订单再收到一笔就是「重复支付」（T-F6）。返回 HTTP 状态码。"""
    secret = hmac.new(ENV["ST_HASH_PEPPER"].encode(), b"mockpay-callback-v1", hashlib.sha256).digest()
    body = json.dumps({"order_no": order_no, "trade_no": trade_no or "MOCKE2E" + secrets.token_hex(8).upper(), "amount_micros": amount_micros,
                       "status": "SUCCESS", "paid_at": time.strftime("%Y-%m-%dT%H:%M:%SZ", time.gmtime()), "payer": payer}).encode()
    ts = str(int(time.time()))
    sig = hmac.new(secret, ts.encode() + b"." + body, hashlib.sha256).hexdigest()
    r = urllib.request.Request(API + "/api/callback/pay/mockpay", method="POST", data=body, headers={
        "Content-Type": "application/json", "X-Mockpay-Timestamp": ts, "X-Mockpay-Signature": sig, "X-Real-IP": "127.0.0.1"})
    try:
        return urllib.request.urlopen(r, timeout=30).status
    except urllib.error.HTTPError as e:
        return e.code


def e_recharge(adm):
    """限额接口给快速买入弹窗的上限、取消待支付单释放额度、新单顶替旧单、
    异常订单「原路退回」调退款适配器（开发假实现）、重复支付生成异常记录进财务待办并一键原路退回。用一个新买家，不影响 A、B。"""
    N = register(rand_phone())
    lim = N.get("/api/console/wallet/recharge-limits")
    cap = lim["first_recharge_max_micros"]
    check(lim["first_recharge"] and lim["online_max_micros"] == min(cap, lim["max_online_micros"]) and lim["supersede_pending"],
          f"limits {lim}")
    o1 = N.post("/api/console/wallet/recharge-orders", {"amount_micros": cap - 100_000_000, "channel": "wechat"})
    lim = N.get("/api/console/wallet/recharge-limits")
    check(lim["pending_online_micros"] == cap - 100_000_000 and lim["online_max_micros"] == min(cap, lim["max_online_micros"]),
          f"limits with pending {lim}")
    # 新下在线单：之前未付的在线单先被关掉（系统自动，审计带规则），不占首充额度
    o2 = N.post("/api/console/wallet/recharge-orders", {"amount_micros": 300_000_000, "channel": "wechat"})
    x1 = N.get(f"/api/console/wallet/recharge-orders/{o1['order_no']}")
    check(x1["status"] == "closed" and x1["close_reason"] == "superseded", f"superseded {x1['status']} {x1.get('close_reason')}")
    check(pg1("SELECT count(*) FROM audit_logs WHERE object_id = %s AND auto_rule = 'recharge.supersede_pending' AND actor_type = 3", o1["order_no"])[0] == "1",
          "supersede audit")
    # 买家取消待支付单：先向渠道关单再关订单，额度立即释放
    check(N.get(f"/api/console/wallet/recharge-orders/{o2['order_no']}").get("can_cancel"), "can_cancel")
    x2 = N.post(f"/api/console/wallet/recharge-orders/{o2['order_no']}/cancel", {})
    check(x2["status"] == "closed" and x2["close_reason"] == "user_canceled" and not x2.get("can_cancel"), f"cancel {x2}")
    check(N.get("/api/console/wallet/recharge-limits")["pending_online_micros"] == 0, "pending released")
    st, b = N.req("POST", "/api/console/wallet/recharge-orders", {"amount_micros": cap + 100_000_000, "channel": "wechat"})
    check(st == 400 and "首次充值上限" in json.dumps(b, ensure_ascii=False), f"over first cap: {st} {b}")
    # 重复支付：付完的订单又收到另一笔渠道流水 → 「重复支付待退回」，财务待办可见，一键原路退回只退那一笔
    no = recharge(N, 100_000_000)
    w0 = wallet(N)
    dup_trade = "MOCKDUP" + secrets.token_hex(6).upper()
    check(mock_callback(no, 100_000_000, dup_trade) == 200, "duplicate callback")
    check(mock_callback(no, 100_000_000, dup_trade) == 200, "duplicate callback replay")
    # 第二步：重复支付记录由系统（worker payment.abnormal_auto 每分钟）按多出来那一笔的流水号自动原路退回（开发假实现），财务不用点；
    # 刚记下、系统还没处理时进财务待办「重复支付待退回」
    dups = [x for x in items(adm.get(f"/api/admin/recharge-returns?kind=duplicate&order_no={no}"))]
    check(len(dups) == 1 and dups[0]["channel_trade_no"] == dup_trade and dups[0]["amount_micros"] == 100_000_000 and dups[0]["created_by"] is None,
          f"duplicate record {dups}")
    if dups[0]["status"] == "pending":
        # 排队等系统自动原路退回的重复支付不算财务待办（只剩退不了 / 重试 3 次仍失败的进待办），财务不用点
        n = int(pg1("SELECT count(*) FROM recharge_returns r JOIN recharge_orders o ON o.id = r.order_id WHERE o.order_no = %s AND r.kind = 2 "
                    "AND ((r.status = 4 AND r.next_retry_at IS NULL) OR (r.status = 1 AND r.created_at < now() - interval '10 minutes'))", no)[0])
        check(n == 0, "刚记下的重复支付不应算进财务待办（系统自动原路退回）")
    r = wait_until(lambda: (lambda xs: xs[0] if xs and xs[0]["status"] in ("done", "failed") else None)(
        items(adm.get(f"/api/admin/recharge-returns?kind=duplicate&order_no={no}"))), timeout=150, interval=3, what="duplicate auto return")
    check(r["status"] == "done" and r["channel_refund_no"] and r.get("auto_rule") == "recharge.duplicate_auto_return", f"duplicate auto return {r}")
    check(pg1("SELECT count(*) FROM audit_logs WHERE object_id = %s AND action = 'recharge_return.start' AND actor_type = 3 AND auto_rule = 'recharge.duplicate_auto_return'",
              r["return_no"])[0] == "1", "duplicate auto return audit")
    check(wallet(N)["cash_refundable_micros"] == w0["cash_refundable_micros"] and N.get(f"/api/console/wallet/recharge-orders/{no}")["status"] == "paid",
          "duplicate return must not touch wallet / original order")
    # ②：金额不符的异常单由系统自动调渠道原路全额退回（开发假实现成功）→ 订单已退款，结果回写；财务不用点「原路退回」
    o3 = N.post("/api/console/wallet/recharge-orders", {"amount_micros": 50_000_000, "channel": "wechat"})
    check(mock_callback(o3["order_no"], 30_000_000) == 200, "mismatch callback")
    ab = wait_until(lambda: (lambda x: x if x and x["status"] == "refunded" else None)(
        next((x for x in items(adm.get(f"/api/admin/recharge-orders?q={o3['order_no']}")) if x["order_no"] == o3["order_no"]), None)),
        timeout=150, interval=3, what="abnormal auto return")
    rt = [x for x in ab["returns"] if x["kind"] == "abnormal"]
    check(ab["abnormal_reason"] == "amount_mismatch" and ab["refunded_micros"] == 30_000_000 and rt and rt[0]["status"] == "done" and rt[0]["channel_refund_no"]
          and rt[0].get("auto_rule") == "recharge.abnormal_auto_return" and (ab.get("abnormal_auto_note") or "").startswith("系统自动原路退回"),
          f"abnormal auto return {ab['status']} {rt} {ab.get('abnormal_auto_note')}")
    # ①：订单关闭后才到账、金额一致 → 系统自动补单入账
    o4 = N.post("/api/console/wallet/recharge-orders", {"amount_micros": 20_000_000, "channel": "wechat"})
    N.post(f"/api/console/wallet/recharge-orders/{o4['order_no']}/cancel", {})
    wb = wallet(N)["cash_refundable_micros"]
    check(mock_callback(o4["order_no"], 20_000_000) == 200, "paid after close callback")
    x4 = wait_until(lambda: (lambda x: x if x["status"] == "paid" else None)(N.get(f"/api/console/wallet/recharge-orders/{o4['order_no']}")),
                    timeout=150, interval=3, what="paid-after-close auto credit")
    check(wallet(N)["cash_refundable_micros"] - wb == 20_000_000 and pg1(
        "SELECT count(*) FROM audit_logs WHERE object_id = %s AND auto_rule = 'recharge.abnormal_auto_credit' AND actor_type = 3", o4["order_no"])[0] == "1",
        f"auto credit {x4['status']}")
    # Z16 小额退款由系统直接原路退回已是内置规则，原 auto_refund_approve 开关删除；单笔上限与单日熔断额仍是参数
    check(pg1("SELECT count(*) FROM system_settings WHERE key = 'auto_refund_approve'")[0] == "0", "D84 退款自动通过已是内置规则")
    check({"recharge_refund.auto_approve", "recharge_refund.auto_retry"} <= set(automation_rules(adm)), "退款自动规则没登记")
    return {"superseded": o1["order_no"], "canceled": o2["order_no"], "duplicate": r["return_no"], "abnormal_return": rt[0]["return_no"], "auto_credit": o4["order_no"]}


def bank_receipt_pay(fin, source, item_id, today, payee=None):
    """一笔待付款走「导出网银代发文件（worker 解密账号写文件、带合计）→ 按文件拼一份回单导入 → 按单号 + 金额 + 尾号配上 →
    一次提交登记」。返回 (批次, 导入)。"""
    import csv
    import io
    it = next((x for x in fin.get("/api/admin/bank-files/payables")["items"] if x["id"] == item_id), None)
    check(it and it["exportable"], f"bank payable {item_id}: {it}")
    b = fin.post("/api/admin/bank-files/exports", {"items": [{"source": source, "id": item_id}]})
    check(b["status"] == "generating" and b["item_count"] == 1 and b["total_micros"] == it["amount_micros"], f"bank export {b}")
    fin.post("/api/admin/bank-files/exports", {"items": [{"source": source, "id": item_id}]}, expect=409)  # 同一张单不能进两个有效批次
    ready = wait_until(lambda: (lambda x: x if x["status"] in ("ready", "failed") else None)(fin.get(f"/api/admin/bank-files/exports/{b['id']}/file?meta=1")),
                       timeout=90, interval=2, what="bank export render")
    check(ready["status"] == "ready" and ready["downloadable"], f"bank export ready {ready}")
    _, text = fin.req("GET", f"/api/admin/bank-files/exports/{b['id']}/file", raw=True, expect=200)
    recs = list(csv.reader(io.StringIO(text.lstrip("\ufeff"))))
    line = next((r for r in recs if r and r[-1] == it["ref_no"]), None)
    check(line and recs[-1][0] == "合计" and recs[-1][1] == "1" and (payee is None or line[1] == payee), f"bank export csv {recs}")
    check(pg1("SELECT count(*) FROM audit_logs WHERE action = 'bank_export.download' AND object_id = %s", b["id"])[0] == "1", "bank export download audit")
    out = io.StringIO()
    w = csv.writer(out, lineterminator="\n")
    w.writerow(["交易流水号", "交易日期", "收款户名", "收款账号", "金额", "用途", "处理结果"])
    w.writerow(["E2EBK" + secrets.token_hex(5).upper(), today, line[1], line[2], line[5], line[6], "成功"])
    w.writerow(["合计", "1", line[5]])
    imp = fin.upload("/api/admin/bank-files/imports", {"kind": "receipt"}, "receipt-e2e.csv", out.getvalue().encode(), "text/csv")
    if source == "settlement_request":
        # 结算申请的回单仍由财务核对后提交
        check(imp["counts"].get("matched") == 1 and (imp.get("batches") or [{}])[0].get("complete"), f"bank receipt import {imp.get('counts')} {imp.get('rows')}")
        res = fin.post(f"/api/admin/bank-files/imports/{imp['id']}/submit", {})
        check(res["done"] == 1 and res["failed"] == 0, f"bank receipt submit {res}")
    else:
        # 采购付款回单导入时由系统直接提交（单号 + 金额 + 收款账号都比对上），财务不用再点；提交接口没有「配上待提交」的行
        check(imp["counts"].get("done") == 1 and (imp.get("batches") or [{}])[0].get("complete"), f"PO receipt should be auto submitted {imp.get('counts')} {imp.get('rows')}")
        st, sb = fin.req("POST", f"/api/admin/bank-files/imports/{imp['id']}/submit", {})
        check(st == 409, f"matched PO receipt submitted twice: {st} {sb}")
    return b, imp


def e_bankfile(adm, A, rq, org, today):
    """结算款走导出代发文件 → 导入回单 → 一次提交；A 下一张对公充值单，导入网银流水 → 系统生成经办记录（经办人 = 导入的人）
    → 导入的人批量复核被拒、另一名财务批量复核入账。"""
    pays = adm.get("/api/admin/bank-files/payables")
    it = next((x for x in pays["items"] if x["id"] == rq["id"]), None)
    check(it and it["ref_no"] == rq["request_no"] and it["amount_micros"] == rq["amount_micros"], f"bank payable {it}")
    b, imp = bank_receipt_pay(adm, "settlement_request", rq["id"], today.isoformat(), payee=org)
    # 下载过、但单子都已登记付款的批次一人即可作废；待付款列表带「曾在已下载后作废的批次」字段
    bc = adm.post(f"/api/admin/bank-files/exports/{b['id']}/cancel", {"reason": "e2e 已付完，清理批次"})
    check(bc["status"] == "canceled" and bc["cancel_needs_two_persons"] is False, f"paid batch cancel one person {bc}")
    check(all("prev_downloaded_batch" in x for x in adm.get("/api/admin/bank-files/payables")["items"]), "payables prev_downloaded_batch field")
    # Z20：对公充值流水 → 系统生成经办记录 → 第二人复核
    o = A.post("/api/console/wallet/recharge-orders", {"amount_micros": 100_000_000, "channel": "offline"})
    cr = "E2ECR" + secrets.token_hex(5).upper()
    st = ("交易流水号,交易日期,对方户名,对方账号,借方金额,贷方金额,附言\n"
          f"{cr},{today.isoformat()},{org},6222000000000099,,100.00,ST-{o['order_no']}\n").encode()
    si = adm.upload("/api/admin/bank-files/imports", {"kind": "statement"}, "statement-e2e.csv", st, "text/csv")
    check(si["counts"].get("entry_created") == 1, f"bank statement import {si.get('counts')} {si.get('rows')}")
    check(pg1("SELECT count(*) FROM audit_logs WHERE object_id = %s AND auto_rule = 'recharge.offline_bank_match' AND actor_type = 3", o["order_no"])[0] == "1",
          "offline bank match audit")
    r1 = adm.post("/api/admin/recharge-orders/offline-review-batch", {"order_nos": [o["order_no"]], "decision": "approve"})
    check(r1["ok"] == 0, f"importer must not review {r1}")
    fin = staff_client(adm, "e2e-po-fin", "finance", "e2e 采购财务")
    w0 = wallet(A)["cash_refundable_micros"]
    r2 = fin.post("/api/admin/recharge-orders/offline-review-batch", {"order_nos": [o["order_no"]], "decision": "approve"})
    check(r2["ok"] == 1 and wallet(A)["cash_refundable_micros"] - w0 == 100_000_000, f"second person review {r2}")
    return {"export": b["batch_no"], "receipt_import": imp["import_no"], "statement_import": si["import_no"], "offline_order": o["order_no"]}


def cost_of(usage, price):
    """02 6.5：四项 token × 单价（微元/百万）先求和，再 round_half_up 一次。"""
    num = (usage.get("in", 0) * price["price_in_micros_per_m"] + usage.get("out", 0) * price["price_out_micros_per_m"]
           + usage.get("cr", 0) * price.get("price_cache_read_micros_per_m", price["price_in_micros_per_m"])
           + usage.get("cw", 0) * price.get("price_cache_write_micros_per_m", price["price_in_micros_per_m"]))
    q, r = divmod(num, 1_000_000)
    return q + (1 if r * 2 >= 1_000_000 else 0)


def openai_usage(u):
    cached = ((u.get("prompt_tokens_details") or {}).get("cached_tokens") or 0)
    return {"in": u["prompt_tokens"] - cached, "out": u["completion_tokens"], "cr": cached, "cw": 0}


def anth_usage(u):
    return {"in": u.get("input_tokens", 0), "out": u.get("output_tokens", 0), "cr": u.get("cache_read_input_tokens") or 0,
            "cw": u.get("cache_creation_input_tokens") or 0}


def sse_events(text):
    out = []
    for block in text.split("\n\n"):
        ev, data = None, None
        for ln in block.splitlines():
            if ln.startswith("event:"):
                ev = ln[6:].strip()
            elif ln.startswith("data:"):
                data = ln[5:].strip()
        if data and data != "[DONE]":
            try:
                out.append((ev, json.loads(data)))
            except ValueError:
                pass
    return out


def record_call(name, model_code, status, headers, usage, stream):
    rid = headers.get("X-ST-Request-Id") if headers else None
    CTX.setdefault("calls", []).append({"name": name, "model": model_code, "status": status, "request_id": rid, "usage": usage, "stream": stream})
    return rid


@step("c. B 充值 100 元（mockpay）、创建 Key、调用 chat/messages（流式与非流式）、count_tokens、/v1/models、模型名@短码")
def step_c():
    B = CTX["B"]
    w0 = wallet(B)
    recharge(B, 100_000_000)
    w1 = wait_until(lambda: (lambda w: w if bal(w) - bal(w0) == 100_000_000 else None)(wallet(B)), timeout=30, what="credit 100 yuan")
    CTX["B_after_recharge"] = w1
    out_c = {"alert": c_first_recharge_alert(B, w1), "quick_register": c_login_code_register(), "trial_credit": c_trial_credit()}
    # 银行文件格式没定，三种 CSV 列映射与样例文件可读；样例按内置格式能解析（导入接口要真实单号，这里只核对样例本身）
    fm = CTX["admin"].get("/api/admin/bank-files/formats")
    check({"payout", "receipt", "statement"} <= set(fm) and len(fm["samples"]) == 2 and fm["retention_hours"] >= 1, f"bank formats {fm}")
    _, smp = CTX["admin"].req("GET", fm["samples"][0]["url"], raw=True, expect=200)
    check("交易流水号" in smp and "合计" in smp, f"bank sample {smp[:200]}")
    # 对公订单 offline_order_expire_days（7）天没上传凭证、也没经办记录就自动关闭，已是内置规则
    # （原 auto_offline_order_expire 开关删除）；B 是在线充值，不受影响
    check(pg1("SELECT count(*) FROM system_settings WHERE key = 'auto_offline_order_expire'")[0] == "0", "D84 对公订单到期自动关闭已是内置规则")
    check(pg1("SELECT (value #>> '{}')::int FROM system_settings WHERE key = 'offline_order_expire_days'")[0] == "7", "offline expire days default 7")
    check("recharge.offline_expire" in automation_rules(CTX["admin"]), "对公订单到期关闭规则没登记")
    k = B.post("/api/console/buy/keys", {"name": "e2e key", "disclosure_ack": True})
    key = k.get("secret") or (k.get("key") or {}).get("secret")
    check(key and key.startswith("sk-"), f"no secret: {k}")
    CTX["B_key"], CTX["B_key_id"] = key, k.get("id") or (k.get("key") or {}).get("id")
    L = CTX["listings"]
    msg = [{"role": "user", "content": "你好，请用一句话介绍你自己。"}]

    # 引擎侧用户与预算同步是异步的（user.create、user.budget），先等第一次调用成功
    def first():
        st, body, text, h = gw(key, "POST", "/v1/chat/completions", {"model": "gpt-4o", "messages": msg})
        if st == 200:
            return st, body, text, h
        if st in (402, 503):
            return None
        raise AssertionError(f"chat {st}: {text[:500]}")
    st, body, text, h = wait_until(first, timeout=90, interval=2, what="engine user/budget ready")
    record_call("chat", "gpt-4o", st, h, openai_usage(body["usage"]), False)

    # 流式 chat
    st, body, text, h = gw(key, "POST", "/v1/chat/completions", {"model": "gpt-4o", "messages": msg, "stream": True,
                                                                  "stream_options": {"include_usage": True}})
    check(st == 200, f"chat stream {st}: {text[:300]}")
    evs = sse_events(text)
    u = [d["usage"] for _, d in evs if d.get("usage")]
    check(u, "stream has no usage chunk")
    check("[DONE]" in text, "stream missing [DONE]")
    record_call("chat_stream", "gpt-4o", st, h, openai_usage(u[-1]), True)

    # 非流式 messages
    st, body, text, h = gw(key, "POST", "/v1/messages", {"model": "claude-sonnet-4", "max_tokens": 64, "messages": msg})
    check(st == 200 and body.get("type") == "message", f"messages {st}: {text[:300]}")
    record_call("messages", "claude-sonnet-4", st, h, anth_usage(body["usage"]), False)

    # 流式 messages
    st, body, text, h = gw(key, "POST", "/v1/messages", {"model": "claude-sonnet-4", "max_tokens": 64, "messages": msg, "stream": True})
    check(st == 200, f"messages stream {st}: {text[:300]}")
    evs = sse_events(text)
    ms = next(d for e, d in evs if d.get("type") == "message_start")["message"]["usage"]
    md = [d for e, d in evs if d.get("type") == "message_delta"][-1].get("usage") or {}
    check(any(d.get("type") == "message_stop" for _, d in evs), "no message_stop")
    su = anth_usage(ms)
    su["out"] = md.get("output_tokens", su["out"])
    record_call("messages_stream", "claude-sonnet-4", st, h, su, True)

    # count_tokens（网关本地应答，不计费）
    st, body, text, h = gw(key, "POST", "/v1/messages/count_tokens", {"model": "claude-sonnet-4", "messages": msg})
    check(st == 200 and isinstance(body.get("input_tokens"), int) and body["input_tokens"] > 0, f"count_tokens {st}: {text[:300]}")
    ct = body["input_tokens"]

    # /v1/models
    st, body, text, h = gw(key, "GET", "/v1/models")
    check(st == 200, f"models {st}: {text[:300]}")
    ids_ = {m["id"] for m in body.get("data", [])}
    check({"gpt-4o", "claude-sonnet-4"} <= ids_, f"/v1/models missing listed models: {sorted(ids_)[:20]}")

    # 模型名@短码（指定挂牌）
    sc = L["gpt-4o"]["short_code"]
    st, body, text, h = gw(key, "POST", "/v1/chat/completions", {"model": f"gpt-4o@{sc}", "messages": msg})
    check(st == 200, f"pinned {st}: {text[:300]}")
    mid = h.get("x-litellm-model-id")
    check(mid in (None, L["gpt-4o"]["id"]), f"pinned call routed to {mid}, want {L['gpt-4o']['id']}")
    # 指定挂牌时响应里的 model 改写成统一模型名、不出现挂牌 ID 与上游私有字段
    check(body.get("model") == "gpt-4o" and "lst_" not in text and "provider_specific_fields" not in text,
          f"pinned response leaks listing id / private fields: {text[:400]}")
    record_call("chat_pinned", "gpt-4o", st, h, openai_usage(body["usage"]), False)
    st, body, text, h = gw(key, "POST", "/v1/chat/completions", {"model": f"gpt-4o@{sc}", "messages": msg, "stream": True,
                                                                  "stream_options": {"include_usage": True}})
    check(st == 200, f"pinned stream {st}: {text[:300]}")
    evs = sse_events(text)
    chunk_models = {d.get("model") for _, d in evs if "model" in d}
    check(chunk_models == {"gpt-4o"} and "lst_" not in text and "provider_specific_fields" not in text,
          f"pinned stream chunk model {chunk_models}: {text[:400]}")
    u = [d["usage"] for _, d in evs if d.get("usage")]
    check(u, "pinned stream has no usage chunk")
    record_call("chat_pinned_stream", "gpt-4o", st, h, openai_usage(u[-1]), True)
    calls = CTX["calls"]
    check(all(c["request_id"] for c in calls), f"missing X-ST-Request-Id: {calls}")
    out_c["examples"] = c_key_examples(B, key)
    out_c["d57"] = d57_checks("c", CTX["admin"])
    out_c["buyer_shared"] = c_buyer_shared(B, key)
    out_c["buyer_tags"] = c_buyer_tags(B, key)
    out_c["d60"] = d60_checks("c", CTX["admin"], B=B)
    out_c["refund_route"] = c_refund_route(B)
    out_c["market_a390"] = c_market_a390(B, CTX["admin"])
    out_c["docs_api_base"] = c_docs_api_base(B)  # 开发者文档的接入地址（游客可调）
    out_c["responses"] = c_responses(B, key)
    out_c["promos"] = c_promos(CTX["admin"])  # 兑换码、邀请
    out_c["embeddings"] = c_embeddings(B, key)  # /v1/embeddings、/v1/rerank
    out_c["notify_a390"] = c_notify_a390(B)  # 涨价预告、邮件渠道开关
    out_c["caps_a391"] = c_caps_a391(CTX["A"], B)  # 挂牌能力声明、验真核实、报价与可信报告的「承诺 vs 实测」
    out_c["playground"] = c_playground(B)  # Playground（专用 Key、流式、用量标签、实收费用）
    out_c["key_query_a392"] = c_key_query_a392(key)  # 用 Key 自查余额额度、用量、单次请求明细
    out_c["key_budget_a392"] = c_key_budget_a392(B)  # Key 周期额度 / RPM / TPM / 预警阈值、买家 Webhook 测试投递与验签
    out_c["projects_a393"] = c_projects_a393(B)  # 项目（建项目、Key 移入、预算用满 403、按项目看用量、归档规则）
    return {"key": k.get("key_masked") or k.get("id"), "count_tokens": ct, "models": len(ids_),
            "calls": [(c["name"], c["request_id"], c["usage"]) for c in calls], **out_c}


EMB_PRICE = {"price_in_micros_per_m": 500_000, "price_out_micros_per_m": 0}     # 0.5 元 / 百万，只按输入计费
RR_PRICE = {"price_in_micros_per_m": 1_000_000, "price_out_micros_per_m": 0}     # 1 元 / 百万


def ensure_embed_model(adm, code, kind, name):
    """目录里建（或核对）向量 / 重排模型，登记一份空验真基线并选用（这两类不跑题库、分词指纹）。"""
    row = next((m for m in items(adm.get(f"/api/admin/models?q={code}&page_size=20")) if m["model_code"] == code), None)
    if not row:
        st, row = adm.req("POST", "/api/admin/models", {"model_code": code, "display_name": name, "vendor": "e2e", "origin": "domestic",
                                                         "ref_price_in_micros_per_m": 2_000_000, "ref_price_out_micros_per_m": 0, "ref_currency": "CNY",
                                                         "count_method": "ratio", "kind": kind, "reason": "e2e 00 A390 向量 / 重排"})
        check(st == 201, f"create {code}: {st} {row}")
    check(row.get("kind") == kind, f"{code} kind {row.get('kind')}")
    if not row.get("baseline_version"):
        ver = "e2e-" + kind + "-1"
        st, b = adm.req("POST", "/api/admin/baselines", {"type": "baseline", "model_code": code, "version": ver})
        check(st in (200, 201, 409), f"baseline {code}: {st} {b}")
        st, b = adm.req("PATCH", f"/api/admin/models/{code}", {"baseline_version": ver, "reason": "e2e 选用基线"})
        check(st == 200 and b.get("listable"), f"select baseline {code}: {st} {b}")
    return code


def c_embeddings(B, key):
    """/v1/embeddings、/v1/rerank 端到端。目录建向量 / 重排模型 → A 上架（mockupstream 的 mock-embedding-3、mock-rerank-1；
    验真只跑连通、结构、维度一致、计量）→ 审核 → B 调用：只按输入 token 计费（out_tokens = 0、call_type 3 / 4），
    接口与模型类型不对应时 400、不转发。"""
    A, adm = CTX["A"], CTX["admin"]
    emb, rr = ensure_embed_model(adm, "e2e-emb-3", "embedding", "E2E 向量"), ensure_embed_model(adm, "e2e-rerank-1", "rerank", "E2E 重排")
    out = {}
    aid, sub, task = quick_list(A, "openai", [
        {"model_code": emb, "upstream_model": "mock-embedding-3", **EMB_PRICE},
        {"model_code": rr, "upstream_model": "mock-rerank-1", **RR_PRICE}], "e2e 向量重排中转")

    def mine():
        return [l for l in my_listings(A) if l.get("asset_id") == aid]

    def ready():
        ls = mine()
        if any(l["status"] == "rejected" for l in ls):
            raise AssertionError(f"embed listing rejected: {[(l['model_code'], l['status'], l.get('reject_reason')) for l in ls]}")
        return ls if len(ls) == 2 and all(l["status"] in ("pending_review", "listed") for l in ls) else None
    ls = wait_until(ready, timeout=600, interval=3, what="embed / rerank 验真 → 待审核 / 已上架（D84 系统直接上架）")
    # 验真报告：对话专用的组（流式、功能、长上下文、模型身份）未执行，连通与计量通过
    for l in ls:
        lid = db_id(l["id"])
        groups = pg1("SELECT items -> 'groups' FROM verification_reports WHERE listing_id = %s AND state = 3 ORDER BY created_at DESC LIMIT 1", lid)[0]
        groups = groups if isinstance(groups, dict) else json.loads(groups)
        check(groups["connectivity"]["status"] == "pass" and groups["metering"]["status"] == "pass" and groups["streaming"]["status"] == "skipped"
              and groups["identity"]["status"] == "skipped", f"{l['model_code']} verification groups {json.dumps(groups, ensure_ascii=False)[:600]}")
        codes = [c["code"] for c in groups["connectivity"]["checks"]] + [c["code"] for c in groups["metering"]["checks"]]
        check({"V1-E", "V1-D", "V4-E"} <= set(codes), f"{l['model_code']} checks {codes}")
    ls, _ = wait_listings_listed(A, adm, [l["id"] for l in ls], "embed / rerank", op="e2e 审核通过（向量 / 重排）")
    sc = {l["model_code"]: l["short_code"] for l in ls}

    def billed(rid, n_in, price, ct, what):
        row = wait_until(lambda: pg1("SELECT buyer_cost, call_type, in_tokens, out_tokens FROM usage_records WHERE litellm_call_id = %s", rid),
                         timeout=60, what=f"usage record ({what})")
        check(int(row[1]) == ct and int(row[2]) == n_in and int(row[3]) == 0, f"{what}: usage row {row} want in {n_in} call_type {ct}")
        check(int(row[0]) == cost_of({"in": n_in}, price), f"{what}: cost {row[0]} want {cost_of({'in': n_in}, price)}")
        base = dict(CTX["B_after_recharge"])  # 照常计费：从 d 的余额基准里扣掉
        base["cash_micros"] -= int(row[0])
        CTX["B_after_recharge"] = base
        return int(row[0])

    # 1) 向量：两条输入 → 两条同维度向量；只按输入 token 计费（引擎 deployment 同步是异步的，等第一次成功）
    ebody = {"model": emb, "input": ["你好，世界", "The quick brown fox"]}
    st, body, text, h = wait_until(lambda: (lambda r: r if r[0] == 200 else None)(gw(key, "POST", "/v1/embeddings", ebody)),
                                   timeout=90, interval=2, what="first /v1/embeddings")
    data = body.get("data") or []
    check(len(data) == 2 and len(data[0]["embedding"]) == len(data[1]["embedding"]) > 0 and body.get("model") == emb and "lst_" not in text,
          f"embeddings body {text[:400]}")
    check(h.get("X-ST-Listing") == sc[emb], f"embeddings listing header {dict(h)}")
    n = (body.get("usage") or {}).get("prompt_tokens") or 0
    check(n > 0, f"embeddings usage {body.get('usage')}")
    out["embeddings"] = {"dim": len(data[0]["embedding"]), "prompt_tokens": n, "cost": billed(h.get("X-ST-Request-Id"), n, EMB_PRICE, 3, "embeddings")}
    # 2) 重排：top_n 生效、按相关度降序；计量取引擎转换后的 meta.tokens.input_tokens
    rbody = {"model": rr, "query": "capital of France", "documents": ["The Great Wall is long", "Paris is the capital of France", "capital of France"], "top_n": 2}
    st, body, text, h = wait_until(lambda: (lambda r: r if r[0] == 200 else None)(gw(key, "POST", "/v1/rerank", rbody)),
                                   timeout=90, interval=2, what="first /v1/rerank")
    res = body.get("results") or []
    check(len(res) == 2 and res[0]["index"] == 2 and res[0]["relevance_score"] >= res[1]["relevance_score"], f"rerank body {text[:400]}")
    check(h.get("X-ST-Listing") == sc[rr], f"rerank listing header {dict(h)}")
    meta = body.get("meta") or {}
    n = ((meta.get("tokens") or {}).get("input_tokens")) or ((meta.get("billed_units") or {}).get("total_tokens")) or 0
    check(n > 0, f"rerank usage meta {meta}")
    out["rerank"] = {"results": len(res), "input_tokens": n, "cost": billed(h.get("X-ST-Request-Id"), n, RR_PRICE, 4, "rerank")}
    # 3) 接口与模型类型不对应、流式：400 invalid_request，不计费
    for path, b in (("/v1/chat/completions", {"model": emb, "messages": [{"role": "user", "content": "hi"}]}),
                    ("/v1/embeddings", {"model": "gpt-4o", "input": "hi"}),
                    ("/v1/rerank", {"model": emb, "query": "q", "documents": ["a"]}),
                    ("/v1/embeddings", {"model": emb, "input": "hi", "stream": True})):
        st, body, text, h = gw(key, "POST", path, b)
        check(st == 400 and (body.get("error") or {}).get("code") == "invalid_request", f"{path} {b['model']}: {st} {text[:300]}")
    # 4) 模型详情：类型、接口、示例
    md = Client().get(f"/api/market/models/{emb}")
    check(md.get("kind") == "embedding" and md["interfaces"].get("embeddings") and not md["interfaces"].get("chat_completions"), f"model detail {md.get('kind')} {md.get('interfaces')}")
    qb = B.get(f"/api/console/hall/quick-buy?model={rr}")
    check(qb.get("kind") == "rerank" and "/v1/rerank" in (qb.get("examples") or {}).get("curl_rerank", ""), f"quick-buy rerank examples {list((qb.get('examples') or {}).keys())}")
    # 腾出 A 的在售挂牌名额（上限 5，后面 g 步还要上架），不记违规
    for l in mine():
        if l["status"] in ("listed", "paused", "pending_review"):
            st, b = adm.req("POST", f"/api/admin/listings/{l['id']}/force-delist", {"reason": "e2e 向量重排用例结束，腾出名额", "violation": False})
            check(st == 200, f"force-delist embed {l['id']}: {st} {b}")
    return out


def rsp_usage(u):
    """Responses 的 usage（input_tokens 含缓存）换成 cost_of 的口径。"""
    cached = ((u.get("input_tokens_details") or {}).get("cached_tokens") or 0)
    return {"in": u["input_tokens"] - cached, "out": u["output_tokens"], "cr": cached, "cw": 0}


def c_responses(B, key):
    """/v1/responses。gpt-4o 的 e2e 挂牌上游默认不声明原生支持 → 网关转成 chat/completions（X-ST-Protocol-Converted: 1），
    非流式、流式（事件序列 + usage）、工具调用；卖家打开「原生支持 Responses」后直通 mockupstream 的 /v1/responses；
    转不了的请求（内置工具）在没有原生挂牌时 503 no_native_listing。每笔按 usage 计费、call_type = responses（5）。"""
    A, L = CTX["A"], CTX["listings"]
    price = L["gpt-4o"]["price"]
    out = {}

    def billed(rid, usage, what):
        row = wait_until(lambda: pg1("SELECT buyer_cost, call_type FROM usage_records WHERE litellm_call_id = %s", rid),
                         timeout=60, what=f"responses usage record ({what})")
        check(int(row[1]) == 5, f"{what}: call_type {row}")
        p = price  # 智能路由可能分到别的挂牌：按实际计费挂牌在请求时刻的价格算（同 d）
        pr = pg1("SELECT p.price_in, p.price_out, p.price_cache_read, p.price_cache_write FROM listing_prices p "
                 "JOIN usage_records u ON u.listing_id = p.listing_id AND u.litellm_call_id = %s "
                 "WHERE p.effective_from <= u.created_at AND (p.effective_to IS NULL OR p.effective_to > u.created_at)", rid)
        if pr:
            p = {"price_in_micros_per_m": int(pr[0]), "price_out_micros_per_m": int(pr[1]),
                 "price_cache_read_micros_per_m": int(pr[2]), "price_cache_write_micros_per_m": int(pr[3])}
        check(int(row[0]) == cost_of(usage, p), f"{what}: cost {row[0]} want {cost_of(usage, p)}")
        base = dict(CTX["B_after_recharge"])  # 这几笔照常计费：从 d 的余额基准里扣掉
        base["cash_micros"] -= int(row[0])
        CTX["B_after_recharge"] = base
        return int(row[0])

    # mockupstream 原生支持 /v1/responses，验真与 verification.responses_backfill 会把挂牌实测为支持（cap_responses = 2）后直通。
    # 这里把 gpt-4o 挂牌记成「实测不支持」（3，补测只测 0，不会改回），覆盖转换路径；等网关快照刷新（期间直通的照常计费）。
    pg_exec("UPDATE listings SET cap_responses = 3 WHERE model_code = 'gpt-4o'")

    def converted():
        st, body, text, h = gw(key, "POST", "/v1/responses", {"model": "gpt-4o", "instructions": "简短回答", "input": "你好", "max_output_tokens": 64})
        check(st == 200, f"responses {st}: {text[:400]}")
        if h.get("X-ST-Protocol-Converted") == "1":
            return st, body, text, h
        billed(h.get("X-ST-Request-Id"), rsp_usage(body["usage"]), "native (snapshot switching)")
        return None

    # 1) 转换：非流式
    st, body, text, h = wait_until(converted, timeout=30, interval=1, what="converted responses routing")
    check(st == 200 and body.get("object") == "response" and body.get("status") == "completed", f"responses {st}: {text[:400]}")
    check(h.get("X-ST-Protocol-Converted") == "1" and body.get("model") == "gpt-4o" and "lst_" not in text, f"converted headers/body {dict(h)} {text[:300]}")
    msg = [o for o in body["output"] if o["type"] == "message"]
    check(msg and msg[0]["content"][0]["type"] == "output_text" and msg[0]["content"][0]["text"], f"output {body['output']}")
    out["converted"] = billed(h.get("X-ST-Request-Id"), rsp_usage(body["usage"]), "converted")

    # 2) 转换：流式事件序列
    st, _, text, h = gw(key, "POST", "/v1/responses", {"model": "gpt-4o", "input": "你好", "stream": True})
    check(st == 200 and h.get("X-ST-Protocol-Converted") == "1", f"responses stream {st}: {text[:300]}")
    evs = [d for _, d in sse_events(text)]
    types = [d.get("type") for d in evs]
    check(types[:2] == ["response.created", "response.in_progress"] and types[-1] == "response.completed"
          and "response.output_text.delta" in types and "[DONE]" not in text, f"stream events {types}")
    check([d["sequence_number"] for d in evs] == list(range(len(evs))), "sequence_number not contiguous")
    u = evs[-1]["response"]["usage"]
    check(u and u["output_tokens"] > 0, f"stream usage {u}")
    out["converted_stream"] = billed(h.get("X-ST-Request-Id"), rsp_usage(u), "converted stream")

    # 3) 转换：工具调用（mockupstream 按 schema 填参数）
    tools = [{"type": "function", "name": "get_weather", "parameters": {"type": "object", "properties": {"city": {"type": "string"}}, "required": ["city"]}}]
    st, body, text, h = gw(key, "POST", "/v1/responses", {"model": "gpt-4o", "input": "北京天气？", "tools": tools})
    fc = [o for o in (body.get("output") or []) if o.get("type") == "function_call"] if isinstance(body, dict) else []
    check(st == 200 and fc and fc[0]["name"] == "get_weather" and json.loads(fc[0]["arguments"]).get("city"), f"tool call {st}: {text[:400]}")
    out["tool"] = billed(h.get("X-ST-Request-Id"), rsp_usage(body["usage"]), "tool call")
    st, body, text, h = gw(key, "POST", "/v1/responses", {"model": "gpt-4o", "tools": tools, "input": [
        {"role": "user", "content": "北京天气？"}, {"type": "function_call", "call_id": fc[0]["call_id"], "name": "get_weather", "arguments": fc[0]["arguments"]},
        {"type": "function_call_output", "call_id": fc[0]["call_id"], "output": "晴"}]})
    check(st == 200 and any(o["type"] == "message" for o in body["output"]), f"tool output round {st}: {text[:400]}")
    out["tool_round2"] = billed(h.get("X-ST-Request-Id"), rsp_usage(body["usage"]), "tool round 2")

    # 4) 转不了且没有原生挂牌：503，不计费
    st, body, text, h = gw(key, "POST", "/v1/responses", {"model": "gpt-4o", "input": "hi", "previous_response_id": "resp_e2e"})
    check(st == 503 and body["error"]["code"] == "no_native_listing", f"stateful {st}: {text[:300]}")
    # 上游按次收费的内置工具（web_search 等）一律 400（工具费用无法计入账单）
    st, body, text, h = gw(key, "POST", "/v1/responses", {"model": "gpt-4o", "input": "hi", "tools": [{"type": "web_search"}]})
    check(st == 400 and body["error"]["code"] == "invalid_request", f"priced hosted tool {st}: {text[:300]}")

    # 5) 卖家声明原生支持 → 直通（mockupstream 收到 /v1/responses）
    aid = CTX["assets"][0]
    r = A.patch(f"/api/console/sell/assets/{aid}", {"responses_native": True})
    check(r.get("responses_native") is True, f"patch responses_native {r}")
    try:
        def native():
            st, body, text, h = gw(key, "POST", "/v1/responses", {"model": "gpt-4o", "input": "你好"})
            check(st == 200, f"native {st}: {text[:300]}")
            return (st, body, text, h) if not h.get("X-ST-Protocol-Converted") else (billed(h.get("X-ST-Request-Id"), rsp_usage(body["usage"]), "converted (switching)") and None)
        st, body, text, h = wait_until(native, timeout=30, interval=1, what="native responses routing")
        check(body.get("model") == "gpt-4o" and body.get("object") == "response" and "lst_" not in text, f"native body {text[:300]}")
        out["native"] = billed(h.get("X-ST-Request-Id"), rsp_usage(body["usage"]), "native")
        st, _, text, h = gw(key, "POST", "/v1/responses", {"model": "gpt-4o", "input": "你好", "stream": True})
        evs = [d for _, d in sse_events(text)]
        check(st == 200 and not h.get("X-ST-Protocol-Converted") and evs and evs[-1].get("type") == "response.completed", f"native stream {st}: {text[:300]}")
        out["native_stream"] = billed(h.get("X-ST-Request-Id"), rsp_usage(evs[-1]["response"]["usage"]), "native stream")
        # 原生挂牌在时，转不了的客户端工具（local_shell）也能直通（mockupstream 忽略非 function 工具）
        st, body, text, h = gw(key, "POST", "/v1/responses", {"model": "gpt-4o", "input": "hi", "tools": [{"type": "local_shell"}]})
        check(st == 200, f"native hosted tool {st}: {text[:300]}")
        billed(h.get("X-ST-Request-Id"), rsp_usage(body["usage"]), "native hosted tool")
    finally:
        A.patch(f"/api/console/sell/assets/{aid}", {"responses_native": False})
    return out


def c_docs_api_base(B):
    """站内开发者文档 /docs 用的公开接入地址接口；与登录后 /api/console/me 的 api_base_url 同一个来源（只读，幂等）。"""
    with urlopen_retry(urllib.request.urlopen, urllib.request.Request(API + "/api/market/api-base"), 10) as r:  # 游客：不带会话
        check(r.status == 200, f"api-base {r.status}")
        d = json.loads(r.read())
    check(d["base_url"] == d["anthropic_base_url"] + "/v1" and d["base_url"].startswith("http"), f"api-base {d}")
    me = B.get("/api/console/me")
    check(me.get("api_base_url") == d["base_url"], f"api-base {d['base_url']} != me {me.get('api_base_url')}")
    return d


def c_market_a390(B, adm):
    """全站状态页、事故公告（发布 → 前台可见 → 恢复 → 撤下）、自选存账号（合并）、行情 7 天最低价走势。"""
    st = B.get("/api/market/status")
    m = next((x for x in st["models"] if x["model_code"] == "gpt-4o"), None)
    check(m and len(m["daily"]) == 7 and m["level"] in ("ok", "degraded", "poor", "unknown") and m["listings"], f"status gpt-4o {m}")
    tk = B.get("/api/market/ticker")
    row = next((x for x in tk["items"] if x["model_code"] == "gpt-4o"), None)
    check(row and len(row.get("min_price_7d") or []) == 7, f"ticker min_price_7d {row and row.get('min_price_7d')}")
    inc = adm.post("/api/admin/status-incidents", {"title": "e2e 演练事故", "impact": "minor", "models": ["gpt-4o"], "body": "e2e"})
    iid = inc["id"]
    try:
        act = B.get("/api/market/incidents?active=1")
        check(any(x["id"] == iid for x in act["items"]), f"incident not public {act}")
        adm.post(f"/api/admin/status-incidents/{iid}/updates", {"body": "e2e 进展"})
        r = adm.post(f"/api/admin/status-incidents/{iid}/resolve", {"note": "e2e 已恢复"})
        check(r["active"] is False and r["resolved_at"] and len(r["updates"]) == 2, f"resolve {r}")
        act = B.get("/api/market/incidents?active=1")
        check(not any(x["id"] == iid for x in act["items"]), f"resolved still active {act}")
    finally:
        adm.req("DELETE", f"/api/admin/status-incidents/{iid}", expect=200)
    check(not any(x["id"] == iid for x in B.get("/api/market/incidents")["items"]), "hidden incident still public")
    before = B.get("/api/console/hall/watchlist")["model_codes"]
    w = B.put("/api/console/hall/watchlist", {"model_codes": ["gpt-4o", "e2e-not-a-model"], "merge": True})
    check("gpt-4o" in w["model_codes"] and "e2e-not-a-model" not in w["model_codes"], f"watchlist merge {w}")
    B.put("/api/console/hall/watchlist", {"model_codes": before, "merge": False})
    return {"status_level": st["level"], "incident": iid, "watch": len(w["model_codes"])}


def c_key_query_a392(key):
    """用 API Key 鉴权的只读查询。/v1/credits 有余额与总额度 / 周期额度字段；/v1/usage 默认近 7 天、超过 31 天 400；
    /v1/generation 按本步刚调过的请求 ID 查得到（入账前为 pending），乱写的 ID 404。只读，可重复跑。"""
    st, body, text, _ = gw(key, "GET", "/v1/credits")
    check(st == 200 and isinstance(body, dict) and body.get("object") == "credits", f"credits {st}: {text[:300]}")
    check({"cash_micros", "gift_micros", "available_micros"} <= set(body["balance"]) and "lifetime" in body["quota"] and "period" in body["quota"],
          f"credits shape: {text[:400]}")
    st, body, text, _ = gw(key, "GET", "/v1/usage")
    check(st == 200 and body.get("object") == "usage" and isinstance(body.get("models"), list) and body["totals"]["requests"] >= 1,
          f"usage {st}: {text[:400]}")
    st, _, text, _ = gw(key, "GET", "/v1/usage?start=2026-01-01&end=2026-03-01")
    check(st == 400, f"usage range > 31 days must 400: {st} {text[:200]}")
    rid = CTX["calls"][0]["request_id"]
    gen = wait_until(lambda: (lambda r: r[1] if r[0] == 200 and r[1].get("status") in ("success", "pending") else None)(
        gw(key, "GET", "/v1/generation?id=" + urllib.parse.quote(rid))), timeout=60, interval=2, what="generation by request id")
    check(gen.get("id") == rid and gen.get("model"), f"generation: {json.dumps(gen, ensure_ascii=False)[:400]}")
    st, _, text, _ = gw(key, "GET", "/v1/generation?id=no-such-request-a392")
    check(st == 404, f"unknown generation must 404: {st} {text[:200]}")
    return {"generation_status": gen.get("status"), "usage_requests": body.get("totals", {}).get("requests") if isinstance(body, dict) else None}


def c_key_budget_a392(B):
    """Key 周期额度、RPM / TPM、预警阈值的建 / 改 / 列表（本周期用量与重置时间）；买家 Webhook：本机起一个接收端，
    建地址（密钥只返回一次）→「发送测试」→ worker 投递、X-ST-Signature 可用密钥验过 → 投递记录成功；最后删掉 Key 与 Webhook。
    不用这把 Key 调用（不动 B 的余额）；可重复跑（先删掉 B 遗留的 Webhook）。"""
    import threading
    k = B.post("/api/console/buy/keys", {"name": "e2e budget a392", "quota_period": "day", "period_limit_micros": 5_000_000,
                                         "rpm_limit": 600, "tpm_limit": 200_000, "alert_thresholds_ppm": [1_000_000, 500_000]})
    try:
        check(k["quota_period"] == "day" and k["period_limit_micros"] == 5_000_000 and k["rpm_limit"] == 600 and k["tpm_limit"] == 200_000
              and k["alert_thresholds_ppm"] == [500_000, 1_000_000] and k["period_usage"]["used_micros"] == 0 and k["period_usage"]["reset_at"],
              f"budget key {k}")
        st, bad = B.req("PATCH", f"/api/console/buy/keys/{k['id']}", {"period_limit_micros": None})
        check(st == 400, f"period without limit must 400: {st} {bad}")
        p = B.patch(f"/api/console/buy/keys/{k['id']}", {"quota_period": "week", "rpm_limit": None})
        check(p["quota_period"] == "week" and p["rpm_limit"] is None and p["period_usage"], f"patch budget {p}")
        row = next(x for x in items(B.get("/api/console/buy/keys?page_size=50")) if x["id"] == k["id"])
        check(row["period_usage"]["limit_micros"] == 5_000_000, f"list period usage {row.get('period_usage')}")
    finally:
        B.req("DELETE", f"/api/console/buy/keys/{k['id']}")

    got = []

    class H(http.server.BaseHTTPRequestHandler):
        def do_POST(self):
            body = self.rfile.read(int(self.headers.get("Content-Length") or 0))
            got.append((dict(self.headers), body))
            self.send_response(200)
            self.end_headers()

        def log_message(self, *a):
            pass

    srv = http.server.ThreadingHTTPServer(("127.0.0.1", 0), H)
    threading.Thread(target=srv.serve_forever, daemon=True).start()
    try:
        for w in B.get("/api/console/buy/webhooks")["items"]:
            B.req("DELETE", f"/api/console/buy/webhooks/{w['id']}")
        url = f"http://127.0.0.1:{srv.server_address[1]}/hook"
        c = B.post("/api/console/buy/webhooks", {"url": url, "events": ["key.quota_threshold", "balance.low"], "remark": "e2e"})
        sec = c["secret"]
        check(sec.startswith("whsec_") and c["secret_masked"].endswith(sec[-4:]), f"webhook created {c}")
        lst = B.get("/api/console/buy/webhooks")
        check(sec not in json.dumps(lst) and lst["limit"] == 3 and len(lst["events"]) == 6, f"webhook list leaks secret or shape {lst}")
        B.post(f"/api/console/buy/webhooks/{c['id']}/test")
        wait_until(lambda: got or None, timeout=60, interval=1, what="webhook test delivery")
        h, body = got[0]
        hl = {kk.lower(): v for kk, v in h.items()}
        sig = dict(x.strip().split("=", 1) for x in hl.get("x-st-signature", "").split(","))
        want = hmac.new(sec.encode(), (sig.get("t", "") + ".").encode() + body, hashlib.sha256).hexdigest()
        check(hmac.compare_digest(want, sig.get("v1", "")) and abs(time.time() - int(sig["t"])) < 300, f"webhook signature {hl.get('x-st-signature')}")
        ev = json.loads(body)
        check(ev["event"] == "webhook.test" and ev["test"] is True and ev["id"].startswith("whd_") and hl.get("x-st-event") == "webhook.test",
              f"webhook body {ev}")
        dl = wait_until(lambda: (lambda r: r if r and r[0]["status"] == "sent" else None)(
            items(B.get(f"/api/console/buy/webhooks/{c['id']}/deliveries"))), timeout=30, interval=1, what="delivery log sent")
        check(dl[0]["http_status"] == 200 and dl[0]["attempts"] == 1, f"delivery log {dl[0]}")
        st, _ = B.req("POST", "/api/console/buy/webhooks", {"url": "https://10.0.0.1/hook"})
        check(st == 400, f"private webhook url must 400: {st}")
        B.req("DELETE", f"/api/console/buy/webhooks/{c['id']}")
        return {"delivery": dl[0]["id"], "duration_ms": dl[0]["duration_ms"]}
    finally:
        srv.shutdown()


def c_projects_a393(B):
    """项目（轻量团队管控）。建一把新 Key 和一个项目（按天预算 1 微元），把 Key 移进项目：第一次调用放行并计费、
    入账后 usage_records.project_id = 项目；之后同一项目的请求 403 key_quota_exceeded（文案点名项目）；/v1/credits 带项目预算；
    用量明细按 project_id 筛选、用量按项目分组都能看到这笔；项目限定允许的模型 → 别的模型 403 model_not_allowed；
    有启用中的 Key 时归档 409，移出后归档成功。可重复跑：项目名带随机后缀，最后删 Key、归档项目。"""
    name = "e2e项目-" + secrets.token_hex(3)
    k = B.post("/api/console/buy/keys", {"name": "e2e project a393"})
    key, kid = k["secret"], k["id"]
    pj = None
    try:
        pj = B.post("/api/console/buy/projects", {"name": name, "budget_period": "day", "budget_limit_micros": 1, "note": "e2e"})
        pid = pj["id"]
        check(pid.startswith("prj_") and pj["budget"]["period"] == "day" and pj["budget"]["limit_micros"] == 1, f"project created {pj}")
        st, dup = B.req("POST", "/api/console/buy/projects", {"name": name})
        check(st == 409, f"duplicate project name must 409: {st} {dup}")
        mv = B.put(f"/api/console/buy/keys/{kid}/project", {"project_id": pid})
        check(mv["project_id"] == pid, f"move key {mv}")
        row = next(x for x in items(B.get("/api/console/buy/keys?page_size=50")) if x["id"] == kid)
        check(row.get("project_id") == pid, f"key list project_id {row.get('project_id')}")
        msg = [{"role": "user", "content": "hi"}]
        st, body, text, h = gw(key, "POST", "/v1/chat/completions", {"model": "gpt-4o", "messages": msg})
        check(st == 200, f"first project call {st}: {text[:300]}")
        rid = h.get("X-ST-Request-Id")
        rec = wait_until(lambda: pg1("SELECT buyer_cost, project_id FROM usage_records WHERE litellm_call_id = %s", rid), timeout=60, what="project usage record")
        check(rec[1] == str(db_id(pid)), f"usage_records.project_id {rec} want {pid}")
        base = dict(CTX["B_after_recharge"])  # 这笔照常计费：从 d 的余额基准里扣掉
        base["cash_micros"] -= int(rec[0])
        CTX["B_after_recharge"] = base

        extra = []  # 网关「已用」缓存（5 秒）期内还会放行的请求：同样照常计费

        def blocked():
            st, _, text, hh = gw(key, "POST", "/v1/chat/completions", {"model": "gpt-4o", "messages": msg})
            if st == 200:
                extra.append(hh.get("X-ST-Request-Id"))
                return None
            return (st, text)
        st, text = wait_until(blocked, timeout=40, interval=2, what="project budget exhausted")
        check(st == 403 and '"key_quota_exceeded"' in text and name in text, f"project budget 403: {st} {text[:300]}")
        for x in extra:
            wait_until(lambda: pg1("SELECT 1 FROM usage_records WHERE litellm_call_id = %s", x), timeout=60, what="extra project usage record")
        spent = int(pg1("SELECT COALESCE(sum(buyer_cost), 0) FROM usage_records WHERE api_key_id = %s AND billing_state = 1", db_id(kid))[0])
        base = dict(CTX["B_after_recharge"])
        base["cash_micros"] -= spent - int(rec[0])
        CTX["B_after_recharge"] = base
        st, cr, text, _ = gw(key, "GET", "/v1/credits")
        check(st == 200 and cr["project"]["id"] == pid and cr["project"]["budget"]["used_micros"] >= int(rec[0])
              and cr["project"]["budget"]["limit_micros"] == 1, f"credits project budget {text[:400]}")
        lg = items(B.get("/api/console/buy/logs?project_id=" + pid))
        check(rid in [x["request_id"] for x in lg] and all(x.get("project_id") == pid and x.get("project_name") == name for x in lg),
              f"logs by project {lg[:3]}")
        us = B.get("/api/console/buy/usage?group_by=project")
        mine = [x for x in us["items"] if x.get("project_id") == pid]
        check(mine and mine[0]["cost_micros"] == spent and mine[0]["project_name"] == name, f"usage by project {us['items'][:5]}")
        c_bill_by_project_a393(B, pid, name, spent)  # 账单按项目拆分、明细按项目筛选
        # 允许的模型：去掉预算、只允许 claude-sonnet-4 → gpt-4o 403（不计费）
        B.patch(f"/api/console/buy/projects/{pid}", {"budget_period": "none", "model_scope": ["claude-sonnet-4"]})
        st, _, text, _ = gw(key, "POST", "/v1/chat/completions", {"model": "gpt-4o", "messages": msg})
        check(st == 403 and '"model_not_allowed"' in text and name in text, f"project model scope 403: {st} {text[:300]}")
        lst = B.get("/api/console/buy/projects")
        me = next(x for x in lst["items"] if x["id"] == pid)
        check(me["key_count"] == 1 and me["enabled_key_count"] == 1 and me["model_scope"] == ["claude-sonnet-4"], f"project list row {me}")
        # 归档：还有启用中的 Key → 409；移出后归档
        st, why = B.req("POST", f"/api/console/buy/projects/{pid}/archive")
        check(st == 409, f"archive with enabled key must 409: {st} {why}")
        B.put(f"/api/console/buy/keys/{kid}/project", {"project_id": None})
        ar = B.post(f"/api/console/buy/projects/{pid}/archive")
        check(ar["archived"] is True, f"archived {ar}")
        pj = None
        return {"project": pid, "request_id": rid, "spent_micros": spent}
    finally:
        B.req("DELETE", f"/api/console/buy/keys/{kid}")
        if pj is not None:
            B.req("PUT", f"/api/console/buy/keys/{kid}/project", {"project_id": None})
            B.req("POST", f"/api/console/buy/projects/{pj['id']}/archive")


def c_bill_by_project_a393(B, pid, name, spent):
    """账单「按项目」——本月 project_breakdown 里有这个项目的一行（消费 = 该项目已计费合计），未分组单列；
    整月明细 CSV 多一节「按项目」；project_id 筛选后的明细只统计该项目、不写可开票金额；格式不对 400。只读，可重复跑。"""
    bills = B.get("/api/console/billing/bills")
    pb = bills["project_breakdown"]
    check(pb["month"] == bills["current"]["month"], f"project_breakdown month {pb['month']} vs {bills['current']['month']}")
    row = next((x for x in pb["items"] if x.get("project_id") == pid), None)
    check(row is not None and row["project_name"] == name and row["consumed_micros"] == spent and row["req_n"] >= 1,
          f"bill project row {row} want spent {spent}; items {pb['items'][:5]}")
    check(all((x["project_id"] is None) == (x["project_name"] == "未分组") for x in pb["items"]), f"unassigned row label {pb['items'][:5]}")
    month = pb["month"]
    _, t = B.req("GET", f"/api/console/billing/statement?month={month}", raw=True, expect=200)
    check(t.startswith("\ufeff") and "按项目" in t and name in t and pid in t, f"statement by project section: {t[-600:]!r}")
    _, t = B.req("GET", f"/api/console/billing/statement?month={month}&project_id={pid}", raw=True, expect=200)
    # 筛选后的说明与页脚里会提到「可开票金额」字样，这里只断言不出现那两行金额
    check(f"项目,{name}" in t and "可开票金额（元）" not in t and "其后争议退回" not in t and "按项目" not in t, f"statement filtered by project: {t[:600]!r}")
    B.req("GET", f"/api/console/billing/statement?month={month}&project_id=bogus", expect=400)
    return {"rows": len(pb["items"])}


def c_playground(B):
    """Playground：开通专用 Key（明文不下发）→ 控制台流式发一轮（SSE start / delta / done，进程内走真实网关、按正常计费）
    → 用量记录带标签 playground 与追踪号 → /charges 查到实收与用量一致；向量模型、未知参数在发出前拒绝。可重复跑（专用 Key 已开通则复用）。"""
    st = B.get("/api/console/playground/key")
    if not st.get("key"):
        st = B.post("/api/console/playground/key", {"disclosure_ack": True})
    check(st.get("ready") and st["key"]["key_masked"].startswith("sk-st-") and "secret" not in json.dumps(st), f"playground key {st}")
    ref = "pg-e2e-" + secrets.token_hex(4)
    code, raw = B.req("POST", "/api/console/playground/chat",
                      {"model": "gpt-4o", "system": "你是助手", "messages": [{"role": "user", "content": "你好"}], "max_tokens": 16, "temperature": 0.2, "ref": ref},
                      headers={"Accept": "text/event-stream"}, raw=True, timeout=120)
    check(code == 200, f"playground chat {code}: {str(raw)[:300]}")
    evs = sse_events(raw)
    names = [e for e, _ in evs]
    check(names and names[0] == "start" and names[-1] == "done" and "delta" in names, f"playground events {names}: {raw[:400]}")
    done = evs[-1][1]
    rid = done.get("request_id", "")
    check(rid.startswith("req_") and done.get("usage") and done.get("total_ms") is not None, f"playground done {done}")
    row = wait_until(lambda: pg1("SELECT buyer_cost, usage_tag, client_request_id FROM usage_records WHERE COALESCE(base_request_id, litellm_call_id) = %s", rid),
                     timeout=60, what="playground usage record")
    check(row[1] == "playground" and row[2] == ref, f"playground usage tag {row}")
    # 照常计费：从 d 的余额基准扣掉（d 只核对 c 里 record_call 记下的调用）
    base = dict(CTX["B_after_recharge"])
    base["cash_micros"] -= int(row[0])
    CTX["B_after_recharge"] = base
    ch = items(B.get("/api/console/playground/charges?ids=" + urllib.parse.quote(rid)))
    check(len(ch) == 1 and ch[0]["billed"] and ch[0]["buyer_cost_micros"] == int(row[0]), f"playground charges {ch} vs {row}")
    st2, _ = B.req("POST", "/api/console/playground/chat", {"model": "gpt-4o", "messages": [{"role": "user", "content": "x"}], "temperature": 5})
    check(st2 == 400, f"playground bad temperature {st2}")
    return {"request_id": rid, "cost_micros": int(row[0]), "est_micros": done.get("est_cost_micros"), "ttft_ms": done.get("ttft_ms")}


def c_caps_a391(A, B):
    """卖家挂牌 DTO 带 model_kind、capabilities；上架验真的 V8 已实测三项能力（mock 默认都支持）；
    声明目标首字延迟后报价行带承诺、可信报告带能力与承诺；最后恢复原声明（幂等，重复跑不累积）。"""
    l = next((x for x in my_listings(A) if x["model_code"] == "gpt-4o" and x["status"] == "listed"), None)
    check(l is not None, "gpt-4o listing not listed")
    check(l.get("model_kind") == "chat" and l.get("capabilities"), f"listing caps/kind missing {l.get('model_kind')} {l.get('capabilities')}")
    caps0 = l["capabilities"]
    check(caps0["verified_at"] and caps0["tools"] == "supported", f"V8 should have verified tools on mock-gpt-4o: {caps0}")
    orig = caps0["declared"]
    want = {"tools": True, "vision": False, "json_mode": True, "context_length": None, "max_output": 4096, "ttft_p50_ms": 60000}
    st, b = A.req("PUT", f"/api/console/sell/listings/{l['id']}/capabilities", {**want, "ttft_p50_ms": 0})
    check(st == 400, f"bad ttft accepted {st} {b}")
    try:
        r = A.put(f"/api/console/sell/listings/{l['id']}/capabilities", want)
        check(r["capabilities"]["declared"]["ttft_p50_ms"] == 60000 and r["capabilities"]["tools"] == "supported", f"put caps {r}")
        sc = l["short_code"]
        q = wait_until(lambda: (lambda it: it if it and ((it.get("promise") or {}).get("ttft_p50_ms") or {}).get("declared") == 60000 else None)(
            next((x for x in items(B.get("/api/market/models/gpt-4o/quotes")) if x["short_code"] == sc), None)), timeout=60, what="quote promise")
        check(q["capabilities"]["tools"] == "supported", f"quote caps {q['capabilities']}")
        tr = B.get(f"/api/market/listings/{sc}/trust-report")
        check("caps" in tr, "trust report has no caps")
    finally:
        A.put(f"/api/console/sell/listings/{l['id']}/capabilities", {k: orig.get(k) for k in want})
    return {"caps": {k: caps0[k] for k in ("tools", "vision", "json_mode")}, "quote_ttft": q["promise"]["ttft_p50_ms"]}


def c_notify_a390(B):
    """涨价预告公开接口；通知设置只对有邮件渠道的事件开放邮件开关（余额预警可开，充值到账不发邮件）。"""
    pc = B.get("/api/market/price-changes?page_size=5")
    check(isinstance(pc.get("items"), list) and "total" in pc, f"price-changes {pc}")
    for it in pc["items"]:
        check(it["next"]["price_in_micros_per_m"] >= 0 and it["effective_from"] and it["short_code"], f"price-change item {it}")
    st = B.get("/api/console/account/notify-settings")
    by = {x["event"]: x for x in st["items"]}
    check(by.get("balance_alert", {}).get("email_available") is True, f"balance_alert email_available {by.get('balance_alert')}")
    check(by.get("listing_price_raise", {}).get("email_available") is True, "listing_price_raise missing")
    check(by.get("recharge_paid", {}).get("email_available") is False, f"recharge_paid email_available {by.get('recharge_paid')}")
    old = by["balance_alert"]["email"]
    r = B.put("/api/console/account/notify-settings", {"items": [{"event": "balance_alert", "email": True}, {"event": "recharge_paid", "email": True}]})
    rb = {x["event"]: x for x in r["items"]}
    check(rb["balance_alert"]["email"] is True and rb["recharge_paid"]["email"] is False, f"put email {rb['balance_alert']} {rb['recharge_paid']}")
    B.put("/api/console/account/notify-settings", {"items": [{"event": "balance_alert", "email": old}]})
    return {"upcoming_raises": pc["total"]}


def c_promos(adm):
    """兑换码与邀请：管理端建批次（明文码只返回一次）→ 首次充值后的新账号兑换得赠送余额（不进可退）；同码再兑 409、
    同批第二个码 409（每人一次）；与已兑账号同设备的账号同批 403 并记被拦；邀请链接注册的好友出现在邀请记录（首次实付 10 分钟后
    才由定时任务发奖励，这里只核对待发状态）；最后停用批次。都用新注册的账号，不动 B 的余额。"""
    now = time.time()
    iso = lambda t: time.strftime("%Y-%m-%dT%H:%M:%SZ", time.gmtime(t))
    r = adm.post("/api/admin/coupon-batches", {"name": "e2e 兑换码", "amount_micros": 1_000_000, "total_count": 3,
                                                "valid_from": iso(now - 60), "valid_to": iso(now + 3600)})
    batch, codes = r["batch"], r["codes"]
    check(len(codes) == 3 and batch["state"] == "running" and all(len(c) == 19 for c in codes), f"coupon batch {r}")
    check(not pg("SELECT 1 FROM coupon_codes WHERE code_hash = %s", codes[0]), "plain code stored")
    try:
        dev = "e2e-cpn-" + "".join(random.choice(string.ascii_lowercase + string.digits) for _ in range(12))
        R1 = register(rand_phone(), dev)
        st, body = R1.req("POST", "/api/console/wallet/coupons/redeem", {"code": codes[0]}, expect=403)
        recharge(R1, 10_000_000)
        g0 = wallet(R1)["gift_micros"]
        res = R1.post("/api/console/wallet/coupons/redeem", {"code": codes[0].lower()})
        w = wallet(R1)
        check(res["amount_micros"] == 1_000_000 and w["gift_micros"] == g0 + 1_000_000 and w["cash_refundable_micros"] == 10_000_000,
              f"redeem {res} gift {g0}->{w['gift_micros']} refundable {w['cash_refundable_micros']}")
        R1.req("POST", "/api/console/wallet/coupons/redeem", {"code": codes[0]}, expect=409)
        R1.req("POST", "/api/console/wallet/coupons/redeem", {"code": codes[1]}, expect=409)
        R1.req("POST", "/api/console/wallet/coupons/redeem", {"code": "AAAA-BBBB-CCCC-DDDD"}, expect=404)
        check(any(x["code_tail"] == codes[0][-4:] for x in R1.get("/api/console/wallet/coupons")["items"]), "my coupons")
        R2 = register(rand_phone(), dev)  # 同设备：与 R1 相关
        recharge(R2, 10_000_000)
        R2.req("POST", "/api/console/wallet/coupons/redeem", {"code": codes[1]}, expect=403)
        d = adm.get(f"/api/admin/coupon-batches/{batch['id']}")
        check(d["batch"]["redeemed_count"] == 1 and len(d["redemptions"]) == 1 and any(x["reason"] == "related" for x in d["denials"]),
              f"batch detail {d['batch']} denials {d['denials']}")
        # 邀请：用 R1 的邀请码注册，记录里是「等待首次充值」
        inv = R1.get("/api/console/invite")
        check(inv["invite_code"] == R1.uid and inv["invite_path"].endswith(R1.uid), f"invite {inv}")
        c = Client()
        cur = c.get("/api/agreements/current")
        agr = [a["id"] for a in items(cur) if a.get("kind") in ("user_service", "privacy")]
        phone = rand_phone()
        c.post("/api/auth/code", {"phone": phone, "purpose": "register"})
        c.post("/api/auth/register", {"phone": phone, "code": ENV.get("ST_DEV_SMS_CODE", "000000"), "agreement_ids": agr, "invite_code": R1.uid})
        inv = R1.get("/api/console/invite")
        check(inv["stats"]["invited"] == 1 and inv["records"][0]["status"] == "pending" and "****" in inv["records"][0]["phone_masked"], f"invite records {inv}")
        rw = adm.get("/api/admin/referral-rewards")
        check("today" in rw and "rules" in rw, f"referral rewards {list(rw)}")
    finally:
        adm.post(f"/api/admin/coupon-batches/{batch['id']}/disable", {"reason": "e2e 结束停用"})
    return {"batch": batch["id"], "redeemed": 1}


def c_first_recharge_alert(B, w1):
    """首次充值到账，余额预警从没设过的，系统自动设为 max(充值额 20%, 常用模型低余额阈值)、取整到元，并发站内信、记系统审计。
    这是内置规则（wallet.alert_auto_default），没有开关。"""
    th = w1.get("alert_threshold_micros")
    check("wallet.alert_auto_default" in automation_rules(CTX["admin"]), "余额预警自动默认规则没登记")
    check(th and w1.get("alert_auto") is True and th >= 20_000_000 and th % 1_000_000 == 0 and th <= 100_000_000,
          f"auto alert after first recharge: {th} {w1.get('alert_auto')}")
    n = pg1("SELECT count(*) FROM messages m JOIN users u ON u.id = m.user_id WHERE u.phone = %s AND m.kind = 70", B.phone)[0]
    a = pg1("SELECT count(*) FROM audit_logs WHERE action = 'wallet.alert_auto_set' AND auto_rule = 'wallet.alert_auto_default' AND object_id = %s", B.uid)[0]
    check(n == "1" and a == "1", f"auto alert message {n} / audit {a}")
    return {"threshold_micros": th}


def c_login_code_register():
    """验证码登录遇到未注册手机号 → 404 next=register；同一个验证码 + 勾协议直接注册，不设密码。"""
    phone = rand_phone()
    c = Client()
    cur = c.get("/api/agreements/current")
    agr = [a["id"] for a in items(cur) if a.get("kind") in ("user_service", "privacy")]
    code = ENV.get("ST_DEV_SMS_CODE", "000000")
    c.post("/api/auth/code", {"phone": phone, "purpose": "login"})
    # 审查修正 先核对验证码，错的留在登录页报错，不引去注册
    wrong = "000001" if code != "000001" else "000002"
    st, b = c.req("POST", "/api/auth/login", {"phone": phone, "code": wrong})
    check(st == 400 and ((b or {}).get("error") or {}).get("next") != "register", f"login unregistered wrong code {st} {b}")
    st, b = c.req("POST", "/api/auth/login", {"phone": phone, "code": code})
    check(st == 404 and ((b or {}).get("error") or {}).get("next") == "register", f"login unregistered {st} {b}")
    c.post("/api/auth/register", {"phone": phone, "code": code, "code_purpose": "login", "agreement_ids": agr, "remember": True}, expect=201)
    acc = c.get("/api/console/account")
    check(acc.get("has_password") is False, f"has_password {acc.get('has_password')}")
    via = pg1("SELECT a.after->>'via' FROM audit_logs a JOIN users u ON a.actor_id = u.id WHERE u.phone = %s AND a.action = 'user.register'", phone)
    check(via and via[0] == "login_code", f"register via {via}")
    return {"phone": phone[:3] + "****" + phone[-4:]}


def c_trial_credit():
    """新用户体验额度 + 快速开始建 Key：带设备 ID 注册即发赠送余额（金额按系统设置，不进可退）；同设备再注册照常注册、不发；
    一键建 Key 叫「默认 Key」，official_only 生效；只有体验额度时，没有在售自营挂牌的模型返回 402 gift_not_applicable，
    有自营挂牌的模型能用体验额度调通。trial_credit_amount 为 0（关闭）时只核对不发。"""
    amount = int((pg1("SELECT value::text FROM system_settings WHERE key = 'trial_credit_amount'") or ["0"])[0])
    dev = "e2e-trial-" + "".join(random.choice(string.ascii_lowercase + string.digits) for _ in range(12))
    T = register(rand_phone(), dev)
    info = Client().get("/api/auth/trial-credit")
    check(info.get("amount_micros") == amount, f"trial-credit info {info} vs {amount}")
    me = T.get("/api/console/me")
    w = wallet(T)
    row = pg1("SELECT g.amount, COALESCE(g.skip_reason, '') FROM trial_credit_grants g JOIN users u ON u.id = g.user_id WHERE u.phone = %s", T.phone)
    if amount > 0 and row and row[1] == "daily_total":
        print(f"  trial credit daily cap reached today, skip grant checks: {row}")
        return {"skipped": "daily_total"}
    want = amount if amount > 0 else 0
    check(row and int(row[0]) == want and me.get("trial_credit_micros") == want and w["gift_micros"] == want and w["refundable_micros"] == 0,
          f"trial grant row={row} me={me.get('trial_credit_micros')} gift={w['gift_micros']} refundable={w['refundable_micros']}")
    T2 = register(rand_phone(), dev)
    row2 = pg1("SELECT g.amount, COALESCE(g.skip_reason, '') FROM trial_credit_grants g JOIN users u ON u.id = g.user_id WHERE u.phone = %s", T2.phone)
    check(row2 and row2[0] == "0" and row2[1] in ("device", "disabled"), f"same device no grant {row2}")
    check(wallet(T2)["gift_micros"] == 0, "same device gift 0")
    # 快速开始页一键建 Key：带 disclosure_ack 与 official_only
    k = T.post("/api/console/hall/quick-buy/key", {"disclosure_ack": True, "official_only": True}, headers={"Idempotency-Key": "e2e-" + dev})
    check(k.get("name") == "默认 Key" and k.get("secret"), f"default key {k.get('name')}")
    keys = items(T.get("/api/console/buy/keys"))
    check(any(x["id"] == k["id"] and x["route_source"] == "official_only" for x in keys), "default key official_only")
    T.patch(f"/api/console/buy/keys/{k['id']}", {"route_source": "any"})
    rec = T.get("/api/console/hall/recommended?self_only=1")
    self_models = [r[0] for r in pg("SELECT DISTINCT l.model_code FROM listings l JOIN seller_profiles sp ON sp.user_id = l.seller_id WHERE l.status = 4 AND sp.is_self_operated")]
    check((rec["model_code"] in self_models) if self_models else rec["model_code"] == "", f"recommended self_only {rec} {self_models}")
    out = {"amount": want, "self_models": self_models}
    if want == 0:
        return out
    wait_until(lambda: T.get("/api/console/me").get("engine_ready"), timeout=60, what="trial user engine ready")
    third = [r[0] for r in pg("SELECT DISTINCT l.model_code FROM listings l JOIN seller_profiles sp ON sp.user_id = l.seller_id WHERE l.status = 4 AND NOT sp.is_self_operated")]
    no_self = [m for m in third if m not in self_models]
    msg = [{"role": "user", "content": "hi"}]
    if no_self:
        st, body, text, h = gw(k["secret"], "POST", "/v1/chat/completions", {"model": no_self[0], "messages": msg})
        check(st == 402 and "gift_not_applicable" in text, f"gift only on third-party model {st} {text[:300]}")
        out["gift_not_applicable"] = no_self[0]
    if self_models:
        st, body, text, h = wait_until(lambda: (lambda r: r if r[0] == 200 else None)(gw(k["secret"], "POST", "/v1/chat/completions", {"model": self_models[0], "messages": msg})),
                                       timeout=60, what="trial call on self-operated model")
        out["self_call"] = self_models[0]
    return out


def c_key_examples(B, key):
    """T-B11 示例部分：Key 弹窗的调用示例与快速买入同一生成函数，占位符换成明文后就能直接调。"""
    ex = B.get("/api/console/hall/examples?model=gpt-4o")
    check(ex["model"] == "gpt-4o" and "{{SPEEDTOKEN_API_KEY}}" in ex["examples"]["curl_openai"] and "claude --model gpt-4o" in ex["examples"]["claude_code"],
          f"key examples {ex}")
    d = B.get("/api/console/hall/examples")
    check(d["model_source"] in ("recent", "popular") and d["model"], f"default model {d}")
    # 审查修正 Key 限定的模型下架了不报错——取范围里第一个还在的；都不在了退回默认并标 scope_unavailable
    sk = B.get("/api/console/hall/examples?model=e2e-gone-model,gpt-4o")
    check(sk["model"] == "gpt-4o" and sk["model_source"] == "param" and not sk.get("scope_unavailable"), f"scope skip {sk}")
    gone = B.get("/api/console/hall/examples?model=e2e-gone-model")
    check(gone.get("scope_unavailable") is True and gone["model"] == d["model"], f"scope unavailable {gone}")
    return {"default_model": d["model"], "source": d["model_source"]}


def c_buyer_shared(B, key):
    """自动化第二批 buyer-shared：T-B1 三步上手与推荐模型、T-B11 立即试调、T-B6 错误体 help、T-B5 拒绝日志与按请求 ID 查原因。"""
    rec = B.get("/api/console/hall/recommended")
    check(rec.get("source") in ("volume", "listed", "none"), f"recommended {rec}")
    # 立即试调：按正常计费走一次 /v1/chat/completions
    t = B.post("/api/console/buy/keys/try", {"key": key, "model": "gpt-4o"})
    check(t.get("ok") is True and t.get("request_id", "").startswith("req_"), f"try key {t}")
    # 试调照常计费：等它入账后把 d 的余额基准扣掉这一笔，d 只核对 c 里记下的调用
    tc = wait_until(lambda: (lambda r: r if r else None)(pg1("SELECT buyer_cost FROM usage_records WHERE litellm_call_id = %s", t["request_id"])),
                    timeout=60, what="try call usage record")
    base = dict(CTX["B_after_recharge"])
    base["cash_micros"] -= int(tc[0])
    CTX["B_after_recharge"] = base
    ob = wait_until(lambda: (lambda o: o if o and o.get("called") else None)((B.get("/api/console/hall/overview").get("buy") or {}).get("onboarding")),
                    timeout=60, what="onboarding called")
    check(ob["recharged"] and ob["has_key"] and ob["done"], f"onboarding {ob}")
    # 停用的 Key：401 带 help，鉴权阶段被拒写拒绝日志，按请求 ID 能查到原因
    k2 = B.post("/api/console/buy/keys", {"name": "e2e disabled", "disclosure_ack": True})
    sec2 = k2.get("secret") or (k2.get("key") or {}).get("secret")
    kid2 = k2.get("id") or (k2.get("key") or {}).get("id")
    B.post(f"/api/console/buy/keys/{kid2}/disable", {})
    st, body, text, h = gw(sec2, "POST", "/v1/chat/completions", {"model": "gpt-4o", "messages": [{"role": "user", "content": "hi"}]})
    err = (body or {}).get("error") or {}
    check(st == 401 and err.get("help") == "/buy/keys", f"disabled key help {st} {text[:300]}")
    rid = h.get("X-ST-Request-Id")
    lk = wait_until(lambda: (lambda v: v if v.get("found") else None)(B.get("/api/console/buy/lookup?request_id=" + rid)), timeout=30, what="rejection lookup")
    check(lk["source"] == "rejection" and lk.get("help") == "/buy/keys" and lk.get("fix"), f"lookup {lk}")
    rj = B.get("/api/console/buy/rejections")
    check(any(x["request_id"] == rid for x in items(rj)), f"rejections list {rj}")
    st, _ = B.req("GET", "/api/console/buy/logs?status=blocked")
    check(st == 200, f"logs status=blocked {st}")
    B.req("DELETE", f"/api/console/buy/keys/{kid2}")
    return {"recommended": rec.get("model_code"), "try_ms": t.get("duration_ms"), "lookup": lk["source"]}


def c_buyer_tags(B, key):
    """买家追踪号（X-Request-Id）与用量标签（X-ST-Tag / 请求体 user）写进用量明细，可筛选、按标签汇总、按追踪号查；不转发上游、卖家看不到。"""
    trace = "e2e-trace-" + secrets.token_hex(4)
    tag = "e2e-团队-" + secrets.token_hex(2)
    st, body, text, h = gw(key, "POST", "/v1/chat/completions",
                           {"model": "gpt-4o", "messages": [{"role": "user", "content": "hi"}], "user": "body-user-ignored"},
                           headers={"X-Request-Id": trace, "X-ST-Tag": tag.encode("utf-8").decode("latin-1")})  # 头里按 UTF-8 原始字节发中文（urllib 只认 latin-1）
    check(st == 200, f"tagged chat {st}: {text[:300]}")
    rid = h.get("X-ST-Request-Id")
    check(rid and rid != trace, f"platform request id {rid}")
    row = wait_until(lambda: pg1("SELECT buyer_cost, client_request_id, usage_tag FROM usage_records WHERE litellm_call_id = %s", rid),
                     timeout=60, what="tagged usage record")
    check(row[1] == trace and row[2] == tag, f"usage_records track {row}")
    # 这笔照常计费：从 d 的余额基准里扣掉（d 只核对 c 里 record_call 记下的调用）
    base = dict(CTX["B_after_recharge"])
    base["cash_micros"] -= int(row[0])
    CTX["B_after_recharge"] = base
    # 只带 body user：标签取 user
    st, _, text, h2 = gw(key, "POST", "/v1/chat/completions", {"model": "gpt-4o", "messages": [{"role": "user", "content": "hi"}], "user": tag + "-u"})
    check(st == 200, f"body-user chat {st}: {text[:300]}")
    row2 = wait_until(lambda: pg1("SELECT buyer_cost, usage_tag FROM usage_records WHERE litellm_call_id = %s", h2.get("X-ST-Request-Id")),
                      timeout=60, what="body-user usage record")
    check(row2[1] == tag + "-u", f"body user tag {row2}")
    base = dict(CTX["B_after_recharge"])
    base["cash_micros"] -= int(row2[0])
    CTX["B_after_recharge"] = base
    # 调用日志：按追踪号、按标签筛选
    lg = items(B.get("/api/console/buy/logs?client_request_id=" + urllib.parse.quote(trace)))
    check(len(lg) == 1 and lg[0]["request_id"] == rid and lg[0].get("tag") == tag, f"logs by client id {lg}")
    lg = items(B.get("/api/console/buy/logs?tag=" + urllib.parse.quote(tag)))
    check([x["request_id"] for x in lg] == [rid], f"logs by tag {lg}")
    # 按追踪号查原因
    lk = B.get("/api/console/buy/lookup?request_id=" + urllib.parse.quote(trace))
    check(lk.get("found") and lk.get("matched_by") == "client_request_id" and lk.get("platform_request_id") == rid, f"lookup by trace {lk}")
    # 按标签汇总（读明细，不等汇总表）
    us = B.get("/api/console/buy/usage?group_by=tag")
    mine = [x for x in us["items"] if x.get("tag") == tag]
    check(mine and mine[0]["req_n"] == 1 and mine[0]["cost_micros"] == int(row[0]), f"usage by tag {us['items'][:5]}")
    # 卖家视角看不到标签与追踪号
    A = CTX.get("A")
    if A is not None:
        _, raw = A.req("GET", "/api/console/sell/logs?page_size=100", raw=True, expect=200)
        check(trace not in raw and tag not in raw, "sell logs leak buyer tag / trace id")
    return {"trace": trace, "tag": tag, "request_id": rid}


def c_refund_route(B):
    """自动化第三批 buyer：T-B7 退回全部可退余额（预览、提交、整批取消，钱包复原）、T-B8 争议中金额字段、T-B12 Key 列表生效路由摘要。"""
    w0 = wallet(B)
    pv = B.get("/api/console/wallet/refund-all")
    check(isinstance(pv.get("disputed_micros"), int) and pv["available_micros"] == max(pv["cash_refundable_micros"] - pv["disputed_micros"] - pv["pending_micros"], 0),
          f"refund-all preview {pv}")
    paid = [o.get("paid_at") for o in pv["orders"]]
    check(paid == sorted(paid, reverse=True) and sum(o["amount_micros"] for o in pv["orders"]) == pv["total_micros"], f"refund-all orders newest first {pv}")
    # 预计扣回的赠送不算进退后余额；已有暂停 Key 的单子在等结算时不会判成不停 Key
    check(isinstance(pv.get("gift_clawback_micros"), int) and pv["gift_clawback_micros"] >= 0
          and (not pv["keep_keys"] or (pv["pending_micros"] == 0 and pv["balance_micros"] - pv["total_micros"] - pv["gift_clawback_micros"] > pv["low_balance_threshold_micros"])),
          f"refund-all keep_keys basis {pv}")
    out = {"total": pv["total_micros"], "keep_keys": pv["keep_keys"]}
    if not pv.get("blocked") and pv["total_micros"] > 0:
        r = B.post("/api/console/wallet/refund-all", {})
        nos = {x["refund_no"] for x in r["refunds"]}
        check(r["batch_no"] and len(nos) == len(pv["orders"]) and all(x["batch_no"] == r["batch_no"] for x in r["refunds"])
              and r["keys_paused"] == (not pv["keep_keys"]) and len({x["settle_wait_until"] for x in r["refunds"]}) == 1, f"refund-all apply {r}")
        check(wallet(B)["refund_settling"] == r["keys_paused"], "refund-all keys paused flag")
        if not r["keys_paused"]:
            # 不停 Key 的系统决定每张退款单各记一条，按 RF 单号查得到
            n = pg("SELECT count(*) FROM audit_logs WHERE action = 'recharge_refund.keep_keys' AND object_id IN (" + ",".join("'" + x + "'" for x in sorted(nos)) + ")")
            check(int(n[0][0]) == len(nos), f"keep_keys audit per refund {n}")
        cr = B.post(f"/api/console/wallet/recharge-refunds/{r['refunds'][-1]['refund_no']}/cancel", {})
        check(cr.get("canceled_count") == len(nos), f"refund-all cancel count {cr}")
        st = pg("SELECT DISTINCT status FROM recharge_refunds WHERE batch_no = %s", r["batch_no"])
        w1 = wallet(B)
        check([x[0] for x in st] == ["6"] and w1["cash_refundable_micros"] == w0["cash_refundable_micros"] and w1["frozen_micros"] == w0["frozen_micros"]
              and not w1["refund_settling"], f"refund-all batch cancel {st} {w1}")
        out["batch"] = r["batch_no"]
    ks = items(B.get("/api/console/buy/keys"))
    check(ks and all((k.get("route_summary") or {}).get("text") and k["route_summary"]["source"] == k["effective_route_source"] for k in ks),
          f"keys route_summary {ks[:1]}")
    out["route"] = ks[0]["route_summary"]["text"]
    return out


def half_up_div(num, den):
    q, r = divmod(num, den)
    return q + (1 if r * 2 >= den else 0)


def fen_round(micros):
    """非负微元四舍五入到分（与 money.DivRoundHalfUp 同口径：满 0.5 分进位）。"""
    return half_up_div(micros, 10_000) * 10_000


def usage_rows(call_ids):
    if not call_ids:
        return {}
    rows = pg("SELECT litellm_call_id, model_code, buyer_cost, platform_fee, seller_income, fee_rate_ppm, billing_state, "
              "in_tokens, out_tokens, cache_read_tokens, cache_write_tokens, id, seller_id, user_id, listing_id FROM usage_records WHERE litellm_call_id IN ("
              + ",".join("'" + c + "'" for c in call_ids) + ")")
    keys = ["call", "model", "cost", "fee", "income", "ppm", "state", "in", "out", "cr", "cw", "id", "seller", "user", "listing"]
    return {r[0]: dict(zip(keys, r)) for r in rows}


def engine_deployment(listing_id):
    st, body = engine_call("GET", "/model/info?litellm_model_id=" + urllib.parse.quote(listing_id))
    data = body.get("data", []) if isinstance(body, dict) else []
    return next((d for d in data if (d.get("model_info") or {}).get("id") == listing_id), None)


def d_exports_and_audit_chain(B, adm, expect):
    """用量明细 / 资金流水 / 充值订单 CSV 导出（UTF-8 BOM、与列表同筛选）；管理端导出先写审计；审计哈希链上链并能校验。"""
    def csv_get(c, path):
        st, text = c.req("GET", path, raw=True, expect=200)
        check(isinstance(text, str) and text.startswith("\ufeff"), f"{path}: no BOM {str(text)[:80]!r}")
        return text
    t = csv_get(B, "/api/console/buy/logs/export")
    check(t.lstrip("\ufeff").startswith("请求 ID,") and all(rid in t for rid in expect), f"buy logs export missing ids: {t[:300]!r}")
    t = csv_get(B, "/api/console/wallet/transactions/export?account=wallet")
    check(t.lstrip("\ufeff").startswith("流水号,") and "充值" in t and "消费" in t, f"wallet tx export: {t[:300]!r}")
    t = csv_get(B, "/api/console/wallet/recharge-orders/export?status=paid")
    check(t.lstrip("\ufeff").startswith("订单号,") and "已支付" in t, f"recharge export: {t[:300]!r}")
    B.req("GET", "/api/console/wallet/recharge-orders/export?status=bogus", expect=400)
    before = int(pg1("SELECT count(*) FROM audit_logs WHERE action = 'recharge_order.export'")[0])
    t = csv_get(adm, "/api/admin/recharge-orders/export?status=paid")
    check(t.lstrip("\ufeff").startswith("订单号,用户 ID,手机号,"), f"admin recharge export: {t[:300]!r}")
    check(int(pg1("SELECT count(*) FROM audit_logs WHERE action = 'recharge_order.export'")[0]) == before + 1, "admin export not audited")
    # 审计哈希链：worker 每 10 秒上链，导出那条审计应很快上链；当天区间校验通过
    wait_until(lambda: int(pg1("SELECT count(*) FROM audit_logs WHERE hash IS NULL AND created_at < now() - interval '30 seconds'")[0]) == 0,
               timeout=60, interval=2, what="audit rows sealed")
    st = adm.get("/api/admin/audit/chain")["status"]
    check(st["last_seq"] > 0 and st["sealed_rows"] > 0, f"audit chain status {st}")
    today = time.strftime("%Y-%m-%d", time.gmtime(time.time() + 8 * 3600))
    v = adm.get(f"/api/admin/audit/chain/verify?from={today}&to={today}")
    check(v["ok"] and v["rows_checked"] > 0 and not v["breaks"], f"audit chain verify {json.dumps(v, ensure_ascii=False)[:600]}")


def d_admin_exports_a393(B, adm, expect):
    """管理端全局调用日志导出（与 /api/admin/logs 同筛选）、按用户导出资金流水；两者都先写审计（usage_log.export /
    wallet_transaction.export，各 +1），写完记 *_done；参数错误 400 不写审计。只读，可重复跑（按计数差比较）。"""
    def n(action):
        return int(pg1("SELECT count(*) FROM audit_logs WHERE action = %s", action)[0])
    before_logs, before_tx = n("usage_log.export"), n("wallet_transaction.export")
    before_done = n("usage_log.export_done")  # *_done 单独记基线（历史上可能有导出没写 done）
    st, t = adm.req("GET", f"/api/admin/logs/export?user_id={B.uid}", raw=True, expect=200)
    check(t.startswith("\ufeff") and t.lstrip("\ufeff").startswith("请求 ID,用量记录 ID,") and all(rid in t for rid in expect),
          f"admin logs export: {t[:300]!r}")
    check(n("usage_log.export") == before_logs + 1, "admin logs export not audited")
    wait_until(lambda: n("usage_log.export_done") >= before_done + 1 or None, timeout=10, interval=0.5, what="usage_log.export_done")
    adm.req("GET", "/api/admin/logs/export?status=bogus", expect=400)
    check(n("usage_log.export") == before_logs + 1, "bad filter must not write export audit")
    st, t = adm.req("GET", f"/api/admin/users/{B.uid}/wallet-transactions/export?account=wallet", raw=True, expect=200)
    check(t.startswith("\ufeff") and t.lstrip("\ufeff").startswith("流水号,") and "充值" in t, f"admin wallet tx export: {t[:300]!r}")
    check(n("wallet_transaction.export") == before_tx + 1, "admin wallet tx export not audited")
    obj = pg1("SELECT object_id FROM audit_logs WHERE action = 'wallet_transaction.export' ORDER BY created_at DESC, id DESC LIMIT 1")[0]
    check(obj == B.uid, f"wallet tx export audit object {obj} want {B.uid}")
    adm.req("GET", f"/api/admin/users/{B.uid}/wallet-transactions/export?account=bogus", expect=400)
    check(n("wallet_transaction.export") == before_tx + 1, "bad account must not write export audit")
    return {"logs_audit": n("usage_log.export"), "tx_audit": n("wallet_transaction.export")}


def d_seller_analytics(A, B, L):
    """卖家经营分析。A 的 gpt-4o 挂牌在本次 e2e 有成交（固定挂牌调用），7 天收入 > 0、趋势 7 天、有价格位置与经营提示；
    单挂牌详情 200；没有挂牌的买家返回空列表；别人的挂牌 404。只读，可重复跑。"""
    r = A.get("/api/console/sell/analytics?days=7")
    check(len(r["trend"]) == 7 and r["notice"], f"analytics trend/notice: {json.dumps(r, ensure_ascii=False)[:400]}")
    me = next((x for x in r["listings"] if x["short_code"] == L["gpt-4o"]["short_code"]), None)
    check(me is not None, f"analytics missing A gpt-4o listing: {[x['short_code'] for x in r['listings']]}")
    check(me["income_micros"] > 0 and me["charged_n"] >= 1 and me["hints"], f"analytics listing: {json.dumps(me, ensure_ascii=False)[:600]}")
    check(me["price"] is not None and me["price"]["total"] >= 1 and me["price"]["band"], f"analytics price pos: {me['price']}")
    check(any(m["model_code"] == "gpt-4o" for m in r["models"]), "analytics models missing gpt-4o")
    d = A.get(f"/api/console/sell/analytics/listings/{me['listing_id']}?days=30")
    check(d["listing"]["listing_id"] == me["listing_id"] and len(d["trend"]) == 30, f"analytics detail: {str(d)[:300]}")
    A.get("/api/console/sell/analytics?days=99", expect=400)
    check(B.get("/api/console/sell/analytics")["listings"] == [], "buyer without listings should see none")
    B.get(f"/api/console/sell/analytics/listings/{me['listing_id']}", expect=404)


@step("d. 余额按公式扣减、usage_records 与 settlement_entries 一致、卖出/用量明细、成交量、错误改写、402、自买排除")
def step_d():
    A, B, adm = CTX["A"], CTX["B"], CTX["admin"]
    L = CTX["listings"]
    calls = [c for c in CTX["calls"] if c["status"] == 200]
    price = {code: L[code]["price"] for code in L}
    expect = {c["request_id"]: cost_of(c["usage"], price[c["model"]]) for c in calls}
    # 1) 入账：每个请求一条 usage_records，金额 = 公式
    ur = wait_until(lambda: (lambda r: r if len(r) == len(expect) else None)(usage_rows(list(expect))), timeout=60, interval=1,
                    what="usage_records for all calls")
    # 智能路由可能分到别人（非 e2e）的更便宜挂牌：按实际计费的挂牌在请求时刻生效的价格重算期望值
    for c in calls:
        r = ur[c["request_id"]]
        row = pg1("SELECT p.price_in, p.price_out, p.price_cache_read, p.price_cache_write FROM listing_prices p "
                  "JOIN usage_records u ON u.listing_id = p.listing_id AND u.litellm_call_id = %s "
                  "WHERE p.effective_from <= u.created_at AND (p.effective_to IS NULL OR p.effective_to > u.created_at)",
                  c["request_id"])
        if row:
            actual = {"price_in_micros_per_m": int(row[0]), "price_out_micros_per_m": int(row[1]),
                      "price_cache_read_micros_per_m": int(row[2]), "price_cache_write_micros_per_m": int(row[3])}
            expect[c["request_id"]] = cost_of(c["usage"], actual)
    bad = []
    for rid, cost in expect.items():
        r = ur[rid]
        fee = half_up_div(cost * int(r["ppm"]), 1_000_000)
        if int(r["cost"]) != cost or int(r["fee"]) != fee or int(r["income"]) != cost - fee:
            bad.append((rid, r, cost, fee))
    check(not bad, f"usage_records mismatch: {bad}")
    pin = next(c for c in calls if c["name"] == "chat_pinned")
    lid_db = pg1("SELECT id FROM listings WHERE short_code = %s", L["gpt-4o"]["short_code"])[0]
    check(ur[pin["request_id"]]["listing"] == lid_db, f"pinned call billed to listing {ur[pin['request_id']]['listing']}, want {lid_db}")
    total = sum(expect.values())
    w = wait_until(lambda: (lambda w: w if bal(CTX["B_after_recharge"]) - bal(w) == total else None)(wallet(B)), timeout=30,
                   what=f"wallet decreased by {total}")
    # 2) 结算明细：每条成交一条 deal 明细，买家支付 = 服务费 + 卖家应结
    se = pg("SELECT u.litellm_call_id, e.gross_amount, e.platform_fee, e.seller_income, e.type, e.seller_id, u.seller_id "
            "FROM settlement_entries e JOIN usage_records u ON u.id = e.usage_record_id WHERE e.reverses_entry_id IS NULL AND u.litellm_call_id IN ("
            + ",".join("'" + c + "'" for c in expect) + ")")
    check(len(se) == len(expect), f"settlement_entries {len(se)} != {len(expect)}")
    for cid, gross, fee, inc, typ, s1, s2 in se:
        r = ur[cid]
        check(int(gross) == int(r["cost"]) and int(fee) == int(r["fee"]) and int(inc) == int(r["income"]) and int(gross) == int(fee) + int(inc)
              and s1 == s2, f"entry mismatch {cid}: {gross} {fee} {inc} vs {r}")
    # 3) 买家用量明细、卖家卖出明细
    logs = items(B.get("/api/console/buy/logs?page_size=100"))
    log_ids = {x.get("request_id") or x.get("base_request_id") for x in logs}
    check(set(expect) <= log_ids, f"buy logs missing: {set(expect) - log_ids}")
    # T-B9：列表行带 seller_id（勾选多个卖家的请求发起争议时前端按它分组），与「卖家」筛选同一个值
    mine = [x for x in logs if (x.get("request_id") in expect) and x.get("listing_id")]
    check(mine and all((x.get("seller_id") or "").startswith("usr_") for x in mine), f"buy logs seller_id: {[x.get('seller_id') for x in mine][:5]}")
    one = B.get(f"/api/console/buy/logs/{calls[0]['request_id']}")
    sl = items(A.get("/api/console/sell/logs?page_size=100"))
    check(len([x for x in sl if (x.get("gross_micros") or 0) > 0]) >= len(expect),
          f"sell logs: {json.dumps(sl[:3], ensure_ascii=False)[:800]}")
    check(not any("request_id" in x and x["request_id"] in expect for x in sl), "sell logs leak buyer request ids")
    usage = B.get("/api/console/buy/usage")
    rev = A.get("/api/console/sell/revenue")
    d_exports_and_audit_chain(B, adm, expect)  # CSV 导出与审计哈希链
    d_admin_exports_a393(B, adm, expect)  # 管理端调用日志、资金流水导出（先写审计）
    d_seller_analytics(A, B, L)  # 卖家经营分析
    # 4) 交易大厅成交量
    t0 = CTX["ticker0"]
    tick = wait_until(lambda: (lambda t: t if all(t.get(m, {}).get("volume_24h_tokens", 0) > t0[m].get("volume_24h_tokens", 0)
                                                for m in ("gpt-4o", "claude-sonnet-4")) else None)(
        {x["model_code"]: x for x in items(Client().get("/api/market/ticker"))}), timeout=120, interval=3, what="ticker volume")
    # 5) 错误改写：把 gpt-4.1 挂牌的引擎 deployment 临时改到 mock-gpt-4o+e500（模拟上游故障）
    lid = L["gpt-4.1"]["id"]
    dep = engine_deployment(lid)
    check(dep, f"engine deployment {lid} not found")
    orig_model = dep["litellm_params"]["model"]
    st, b = engine_call("PATCH", f"/model/{lid}/update", {"litellm_params": {"model": "openai/mock-gpt-4o+e500"}})
    check(st == 200, f"engine update {st} {str(b)[:300]}")
    try:
        time.sleep(1.5)
        before = bal(wallet(B))
        err = None
        ok_rids = []  # 改到 +e500 生效前成功的调用照常计费，核对「失败不计费」时扣掉（以前直接比 before，生效慢一拍时误报）
        pinned = "gpt-4.1@" + L["gpt-4.1"]["short_code"]
        for _ in range(30):
            # worker 的 deployment.upsert（如权重任务）会按挂牌当前配置覆盖回去，被覆盖就重新改
            cur = engine_deployment(lid)
            if cur and cur["litellm_params"]["model"] != "openai/mock-gpt-4o+e500":
                engine_call("PATCH", f"/model/{lid}/update", {"litellm_params": {"model": "openai/mock-gpt-4o+e500"}})
                time.sleep(1)
            st, body, text, h = gw(CTX["B_key"], "POST", "/v1/chat/completions", {"model": pinned, "messages": [{"role": "user", "content": "hi"}]})
            if st != 200:
                err = (st, body, text, h)
                break
            ok_rids.append(h.get("X-ST-Request-Id"))
            time.sleep(1)
        check(err, "gpt-4.1 still succeeds after switching upstream to +e500")
        st, body, text, h = err
        check(st >= 500 and "SECRET-INTERNAL-DETAIL" not in text and "mockupstream" not in text and "mock upstream" not in text,
              f"error not rewritten: {st} {text[:500]}")
        code = (body.get("error") or {}).get("code") if isinstance(body, dict) else None
        check(code in ("upstream_error", "no_available_channel", "service_unavailable"), f"error code {code}: {text[:300]}")
        e500 = {"status": st, "code": code, "message": (body.get("error") or {}).get("message")}
        st2, body2, text2, h2 = gw(CTX["B_key"], "POST", "/v1/chat/completions", {"model": pinned, "stream": True,
                                                                                 "messages": [{"role": "user", "content": "hi"}]})
        check("SECRET-INTERNAL-DETAIL" not in text2, f"stream error leaks upstream detail: {text2[:300]}")
        time.sleep(3)
        ok_cost = 0
        if ok_rids:
            rows = wait_until(lambda: (lambda r: r if len(r) == len(ok_rids) else None)(usage_rows(ok_rids)), timeout=60, what="pre-switch calls billed")
            ok_cost = sum(int(r["cost"]) for r in rows.values())
        check(bal(wallet(B)) == before - ok_cost, f"failed upstream call was charged (pre-switch successes {len(ok_rids)}, cost {ok_cost})")
        # 放在「失败不计费」核对之后：worker 的 deployment.upsert 可能把某个 deployment 改回去，那一次组名调用会成功并正常计费。
        # 智能路由整组失败的归因。把 gpt-4.1 组里引擎的全部 deployment 临时都改到 +e500，按统一模型名调用走引擎组内选路，
        # 引擎错误响应不带 x-litellm-model-id；入账应按引擎失败回调（拿不到时首选挂牌兜底）把失败记到组里的挂牌上，不再当「拦截」
        st_i, info = engine_call("GET", "/model/info")
        deps41 = {(d.get("model_info") or {}).get("id"): d["litellm_params"]["model"] for d in (info.get("data", []) if isinstance(info, dict) else [])
                  if d.get("model_name") == "gpt-4.1" and str((d.get("model_info") or {}).get("id", "")).startswith("lst_")}
        group_attr = None
        try:
            resg = None
            for _ in range(10):
                for dep_id in deps41:
                    cur = engine_deployment(dep_id)
                    if cur and cur["litellm_params"]["model"] != "openai/mock-gpt-4o+e500":
                        engine_call("PATCH", f"/model/{dep_id}/update", {"litellm_params": {"model": "openai/mock-gpt-4o+e500"}})
                time.sleep(1)
                resg = gw(CTX["B_key"], "POST", "/v1/chat/completions", {"model": "gpt-4.1", "messages": [{"role": "user", "content": "hi"}]})
                if resg[0] >= 500:
                    break
            stg, bodyg, textg, hg = resg
            check(stg >= 500, f"group call should fail while every gpt-4.1 deployment is +e500: {stg} {textg[:300]}")
            ridg = hg.get("X-ST-Request-Id")
            meter = wait_until(lambda: pg1("SELECT group_failed, COALESCE(listing_id::text, '') FROM request_meters WHERE request_id = %s", ridg),
                               timeout=30, interval=1, what="group failure meter")
            if meter[0] != "t":
                group_attr = {"skipped": "网关没有走组内选路（候选集受限，逐个定向，已直接归因）", "meter": meter}
            else:
                rowg = wait_until(lambda: pg1("SELECT listing_attribution, attributed_listing_ids::text, listing_id, billing_state FROM usage_records "
                                              "WHERE litellm_call_id = %s", ridg), timeout=90, interval=2, what="group failure usage_record")
                attr = int(rowg[0] or 0)
                same_model = pg1("SELECT bool_and(model_code = 'gpt-4.1')::text FROM listings WHERE id = ANY(%s::bigint[])", rowg[1] or "{}")
                check(attr in (1, 2) and rowg[1] and same_model and same_model[0] == "true" and rowg[3] != "4",
                      f"group failure not attributed: {rowg}")
                group_attr = {"request_id": ridg, "status": stg, "deployments": len(deps41),
                              "attribution": {1: "engine_callback", 2: "preferred_fallback"}.get(attr),
                              "attributed_listing_ids": rowg[1], "listing_id": rowg[2], "billing_state": rowg[3]}
        finally:
            for dep_id, model in deps41.items():
                engine_call("PATCH", f"/model/{dep_id}/update", {"litellm_params": {"model": model}})
        CTX["group_attr"] = group_attr
    finally:
        engine_call("PATCH", f"/model/{lid}/update", {"litellm_params": {"model": orig_model}})
    # 6) 余额不足 402：新买家 C 不充值
    C = register(rand_phone())
    kc = C.post("/api/console/buy/keys", {"name": "c", "disclosure_ack": True})
    st, body, text, h = gw(kc["secret"], "POST", "/v1/chat/completions", {"model": "gpt-4o", "messages": [{"role": "user", "content": "hi"}]})
    check(st == 402 and (body.get("error") or {}).get("code") == "insufficient_balance", f"want 402 insufficient_balance: {st} {text[:300]}")
    # T-B6：错误体带 help（控制台去哪改）；T-B5：转发前被拦的在用量明细「被拦截」里能按请求 ID 查到原因
    check((body.get("error") or {}).get("help") == "/wallet?action=recharge", f"402 help: {text[:300]}")
    rid402 = h.get("X-ST-Request-Id")
    lk = wait_until(lambda: (lambda v: v if v.get("found") else None)(C.get("/api/console/buy/lookup?request_id=" + rid402)), timeout=60, what="402 lookup")
    check(lk["source"] == "usage" and lk.get("billing_state") == "blocked" and lk.get("help") == "/wallet?action=recharge", f"402 lookup {lk}")
    # 7) 自买排除：A 充值后用自己的 Key 调「只有 A 在卖」的模型（库里可能有别人的测试挂牌，先挑出只有 A 卖的模型）
    recharge(A, 10_000_000)
    ka = A.post("/api/console/buy/keys", {"name": "a-self", "disclosure_ack": True})
    a_before = bal(wallet(A))
    a_db = pg1("SELECT seller_id FROM listings WHERE short_code = %s", L["gpt-4o"]["short_code"])[0]
    only_a = [code for code in L if not pg("SELECT 1 FROM listings WHERE model_code = %s AND status = 4 AND seller_id <> %s LIMIT 1", code, a_db)]
    check(only_a, f"no model sold only by A among {list(L)}; cannot test self-purchase exclusion")
    self_model = only_a[0]
    self_path, self_body = ("/v1/messages", {"model": self_model, "max_tokens": 32, "messages": [{"role": "user", "content": "hi"}]}) \
        if L[self_model].get("protocol") == "anthropic" else ("/v1/chat/completions", {"model": self_model, "messages": [{"role": "user", "content": "hi"}]})
    st, body, text, h = wait_until(lambda: (lambda r: r if r[0] not in (402,) or "余额" not in r[2] else None)(
        gw(ka["secret"], "POST", self_path, self_body)),
        timeout=30, what="A key usable")
    check(st == 503 and (body.get("error") or {}).get("code") == "no_available_channel", f"self purchase not excluded ({self_model}): {st} {text[:300]}")
    sc = L[self_model]["short_code"]
    st2, body2, text2, _ = gw(ka["secret"], "POST", self_path, dict(self_body, model=f"{self_model}@{sc}"))
    check(st2 >= 400, f"pinned self purchase allowed: {st2} {text2[:300]}")
    stm, bm, tm, _ = gw(ka["secret"], "GET", "/v1/models")
    own = {m["id"] for m in bm.get("data", [])} & set(only_a)
    check(not own, f"/v1/models lists own-only models for A: {own}")
    time.sleep(2)
    check(bal(wallet(A)) == a_before, "self purchase charged")
    CTX["B_total_cost"] = total
    d60 = d60_checks("d", adm, B=B)
    return {"d60": d60, "charged_micros": total, "per_call": expect, "balance_micros": bal(w),
            "ticker_volume": {m: tick[m]["volume_24h_tokens"] for m in ("gpt-4o", "claude-sonnet-4")},
            "e500": e500, "group_failure_attribution": CTX.get("group_attr"), "self_purchase": {"status": st, "pinned_status": st2, "pinned_code": (body2.get("error") or {}).get("code") if isinstance(body2, dict) else None},
            "buy_log_detail_keys": sorted(one.keys())[:20], "usage_keys": sorted(usage.keys())[:10] if isinstance(usage, dict) else None,
            "revenue_keys": sorted(rev.keys())[:10] if isinstance(rev, dict) else None}


SETTINGS_TTL = 32  # settings 包 30 秒缓存


def put_settings(adm, changes, reason):
    cur = {s["key"]: s["value"] for s in items(adm.get("/api/admin/settings"))}
    old = {k: cur.get(k) for k in changes}
    adm.put("/api/admin/settings", {"changes": [{"key": k, "value": v} for k, v in changes.items()], "reason": reason})
    return old


def bulk_prompt(tokens):
    # mockupstream 计数 = JSON 字符数 / 4 + 1；网关平台计数对 ASCII 也按约 4 字符 / token
    return ("The quick brown fox jumps over the lazy dog. " * (tokens * 4 // 45 + 1))[: tokens * 4]


def a_entries():
    return pg("SELECT e.id, e.type, e.status, e.posted_batch_id IS NOT NULL, e.seller_income, COALESCE(u.litellm_call_id, '') "
              "FROM settlement_entries e LEFT JOIN usage_records u ON u.id = e.usage_record_id "
              "WHERE e.seller_id = (SELECT id FROM users WHERE phone = %s) AND e.type IN (1, 2) AND e.reverses_entry_id IS NULL", CTX["A"].phone)


@step("e. 结算：观察期到期（回拨明细时间）→ 出对账单 → A 确认 → 系统自动锁定（D51 Z10）→ 结算申请（企业）→ 审核 → 登记付款；收入转余额")
def step_e():
    A, B, adm = CTX["A"], CTX["B"], CTX["admin"]
    L = CTX["listings"]
    # 参数调短（开发库共享，结束后恢复）：结算申请下限、随时转下限 0.1 元，收款账户冷却期 0 天
    old = put_settings(adm, {"settle_min": 100_000, "income_transfer_min": 100_000, "payout_account_cooldown_days": 0}, "e2e 联调临时调低")
    CTX["settings_old"] = old
    try:
        return _step_e(A, B, adm, L)
    finally:
        put_settings(adm, old, "e2e 联调恢复")


def _step_e(A, B, adm, L):
    sc = L["gpt-4o"]["short_code"]
    bulk = {}
    for tag in ("s1", "s2", "t1", "t2", "d1"):
        st, body, text, h = gw(CTX["B_key"], "POST", "/v1/chat/completions",
                               {"model": f"gpt-4o@{sc}", "messages": [{"role": "user", "content": bulk_prompt(20_000)}]}, timeout=180)
        check(st == 200, f"bulk call {tag}: {st} {text[:300]}")
        rid = record_call("bulk_" + tag, "gpt-4o", st, h, openai_usage(body["usage"]), False)
        bulk[tag] = rid
    CTX["bulk"] = bulk
    # 入账、过账（settlement.post 每分钟）
    wait_until(lambda: (lambda r: r if len(r) == len(bulk) else None)(usage_rows(list(bulk.values()))), timeout=60, what="bulk billed")
    wait_until(lambda: (lambda es: es if es and all(e[3] == "t" for e in es) else None)(a_entries()), timeout=150, interval=5,
               what="A's entries posted")
    time.sleep(SETTINGS_TTL - 0)  # 让 api / worker 的设置缓存过期（与上面的等待重叠后至少 30 秒）
    # 「把时钟调短」：把 A 的明细回拨到上个自然月并置为已对平（模拟观察期届满 + 日对账完成）。
    #  对账单组：除 t1/t2/d1 外全部，settle_at 回拨到上月；随时转组 t1/t2：只回拨 release_at（settle_at 仍在本月，不进上月对账单）；
    #  争议组 d1：不动（仍在观察期，争议冲正从 pending 扣回）。
    import datetime as dt
    today = dt.datetime.now(dt.timezone(dt.timedelta(hours=8))).date()
    first = today.replace(day=1)
    prev_mid = (first - dt.timedelta(days=10)).isoformat()
    period = (first - dt.timedelta(days=1)).strftime("%Y-%m")
    ex = "','".join([bulk["t1"], bulk["t2"], bulk["d1"]])
    seller = pg1("SELECT id FROM users WHERE phone = %s", A.phone)[0]
    subprocess.run(["psql", ENV["ST_DB_URL"], "-qAtc", f"""
        UPDATE settlement_entries e SET settle_at = '{prev_mid}T04:00:00Z', release_at = '{prev_mid}T05:00:00Z', status = 2
         WHERE e.seller_id = {seller} AND e.type IN (1, 2) AND e.reverses_entry_id IS NULL AND e.released_at IS NULL AND e.statement_id IS NULL
           AND e.posted_batch_id IS NOT NULL
           AND NOT EXISTS (SELECT 1 FROM usage_records u WHERE u.id = e.usage_record_id AND u.litellm_call_id IN ('{ex}'));
        UPDATE settlement_entries e SET release_at = now() - interval '2 days', status = 2
         FROM usage_records u WHERE u.id = e.usage_record_id AND e.seller_id = {seller} AND u.litellm_call_id IN ('{bulk["t1"]}', '{bulk["t2"]}');
    """], check=True)
    # 出对账单（接口先跑一轮届满再出单）
    g = adm.post("/api/admin/statements/generate", {"period": period, "seller_id": A.uid})
    check(g.get("created_count") == 1, f"generate: {g}")
    sid = g["created"][0]
    stm = A.get(f"/api/console/sell/statements/{sid}?include=entries")
    payable = stm.get("payable_micros") or stm.get("payable_amount_micros")
    check(stm["status"] == "pending_confirm" and payable and payable > 0 and payable % 10_000 == 0, f"statement: {json.dumps(stm, ensure_ascii=False)[:800]}")
    # 对账单金额 = Σ 收录明细的卖家应结，向下取到分
    inc = int(pg1("SELECT COALESCE(sum(seller_income), 0) FROM settlement_entries WHERE statement_id = (SELECT id FROM statements WHERE statement_no = %s)",
                  stm.get("statement_no") or stm.get("no"))[0]) if (stm.get("statement_no") or stm.get("no")) else None
    if inc is not None:
        check(payable == inc - inc % 10_000, f"statement payable {payable} != floor_fen(Σincome {inc})")
    # Z11：确认时可选锁定后动作；e2e 走「我自己来」，后面手动申请结算（不记住，不影响下次）
    cf = A.post(f"/api/console/sell/statements/{sid}/confirm", {"after_lock": "none", "remember": False})
    check(cf.get("after_lock") == "none" and [p["key"] for p in cf.get("progress") or []] == ["confirm", "lock", "invoice", "review", "pay"]
          and cf["progress"][0]["state"] == "done" and cf["progress"][1]["state"] == "current", f"confirm progress {cf.get('progress')}")
    # 卖家确认后 worker（settlement.auto_lock 每分钟）跑锁定前检查，全部通过由系统锁定（locked_by 为空、审计 actor=系统）
    ast = wait_until(lambda: (lambda x: x if x["status"] == "locked" or (x.get("lock_check") or {}).get("blocked") else None)(adm.get(f"/api/admin/statements/{sid}")),
                     timeout=150, interval=3, what="statement auto lock checked")
    auto_lock = "system"
    audits_made = False
    while ast["status"] != "locked":
        lc = ast["lock_check"]
        reason = lc.get("blocked_reason") or ""
        if (lc.get("new_seller_audits") or 0) >= 1:
            # 新卖家上架后 100% 抽查，抽查出结论前钱不出平台、对账单不自动锁定（系统每天重试）；
            # 欠款、未结争议、认定程序、采购逾期在自动锁定时只记录、不拦（与人工锁定同口径）
            check(not audits_made and lc.get("blocked") and "新卖家" in reason, f"auto lock blocked unexpectedly {lc}")
            # 新卖家待抽查、旧的欠款 / 争议等软拦截由系统重试，不进财务待办；待办只计硬原因（关联命中、暂挂明细、集中度未复核）拦下的
            todo = {t["type"]: t for t in adm.get("/api/admin/overview")["todos"]}
            hard = int(pg1("SELECT count(*) FROM statements WHERE status = 2 AND (lock_check->>'blocked')::boolean IS TRUE "
                           "AND lock_check->'new_seller_audits' IS NULL AND (lock_check->>'auto_soft_block')::boolean IS NOT TRUE")[0])
            check(todo.get("statements_to_lock", {}).get("count", 0) == hard,
                  f"新卖家待抽查的对账单不应算进财务待办 statements_to_lock {todo.get('statements_to_lock')} vs 硬拦截 {hard}")
            # 模拟抽查通过（每个在售挂牌 3 次身份抽检通过），把抽查期限推到现在 → review.listing_followups 按抽检结果出「无问题」结论
            # （listing.audit_autoclose）→ 系统再自动锁定
            pg_exec("""INSERT INTO verification_reports (id, listing_id, trigger, scope, items, verdict, state, gray_flag, started_at, finished_at, note)
                SELECT (SELECT COALESCE(max(id), 0) FROM verification_reports) + 1000000 + row_number() OVER () + 1000 * i.n, l.id, 2, 4,
                       '{"groups":{}}', 1, 3, false, now() - interval '2 minutes', now() - interval '1 minute', 'e2e：模拟身份抽检通过'
                  FROM (SELECT id FROM listings WHERE seller_id = %s AND status = 4) l, (VALUES (1),(2),(3)) AS i(n)""" % db_id(A.uid))
            pg_exec("UPDATE listing_audits SET due_at = now() - interval '1 minute' WHERE seller_id = %s AND result IS NULL" % db_id(A.uid))
            wait_until(lambda: pg1("SELECT count(*) FROM listing_audits WHERE seller_id = %s AND reason = 1 AND result IS NULL", db_id(A.uid))[0] == "0",
                       timeout=180, interval=3, what="新卖家免审抽查出结论")
            check(pg1("SELECT count(*) FROM auto_actions WHERE rule = 'listing.audit_autoclose' AND outcome = 1 AND user_id = %s", db_id(A.uid))[0] != "0",
                  "免审抽查出结论缺系统动作（listing.audit_autoclose）")
            auto_lock = "blocked: " + reason
            audits_made = True
            # 造出来的抽检报告只用来让免审抽查出结论，删掉，免得影响后面 k/l 的信誉报告与抽检统计
            pg_exec("DELETE FROM verification_reports WHERE note = 'e2e：模拟身份抽检通过'")
        elif (lc.get("held_entries") or 0) >= 1:
            # 引擎回调晚到、token 数与已入账的网关记录不一致时，明细打 mismatch 暂挂并进「对账差异」等人工处理；
            # 对账单已出、明细事后被暂挂时，锁定前检查拦下（与人工锁定同口径）。按运营的处理方式解除暂挂，系统再重试。
            check(lc.get("blocked") and "暂挂" in reason, f"auto lock blocked unexpectedly {lc}")
            held = set(r[0] for r in pg("SELECT litellm_call_id FROM settlement_entries WHERE statement_id = %s AND hold_flags <> 0 "
                                        "AND status <> 4 AND type <> 3", db_id(sid)))
            diffs = [d for d in items(adm.get("/api/admin/reconcile?status=open&kind=token_mismatch&page_size=100")) if d.get("request_id") in held]
            check(diffs, f"暂挂明细没有对应的对账差异 {sorted(held)}")
            for d in diffs:
                adm.post(f"/api/admin/reconcile/{d['id']}/resolve",
                         {"action": "release_hold", "resolution": "e2e：引擎回调晚到、token 数与网关记录不一致，核对后按已入账记录为准，解除暂挂"})
            check(pg1("SELECT count(*) FROM settlement_entries WHERE statement_id = %s AND hold_flags <> 0 AND status <> 4 AND type <> 3",
                      db_id(sid))[0] == "0", "暂挂明细解除后仍有暂挂")
            auto_lock = "blocked: " + reason
        else:
            check(False, f"auto lock blocked unexpectedly {lc}")
        # 被拦下的对账单系统每小时重试一次；把上次检查时刻推到 2 小时前，下一轮 settlement.auto_lock 即重试
        pg_exec("UPDATE statements SET lock_check = jsonb_set(lock_check, '{checked_at}', to_jsonb(now() - interval '2 hours')) "
                "WHERE id = %s" % db_id(sid))
        t_wait = time.time()

        def rechecked(x):
            c = x.get("lock_check") or {}
            fresh = bool(c.get("checked_at")) and parse_ts(c["checked_at"]).timestamp() >= t_wait
            return x if x["status"] == "locked" or (c.get("blocked") and fresh) else None
        ast = wait_until(lambda: rechecked(adm.get(f"/api/admin/statements/{sid}")), timeout=180, interval=3,
                         what="statement auto lock retry")
    check(ast.get("auto_locked") and ast.get("locked_by") is None, f"auto locked {ast.get('auto_locked')} {ast.get('locked_by')}")
    check(pg1("SELECT count(*) FROM audit_logs WHERE action = 'statement.lock' AND object_id = %s AND actor_type = 3 AND auto_rule = 'statement.auto_lock'", sid)[0] == "1",
          "auto lock audit")
    check(any(m.get("kind") == "statement_locked" for m in items(A.get("/api/console/messages?page_size=50"))), "statement locked message")
    check(A.get(f"/api/console/sell/statements/{sid}")["status"] == "locked", "statement not locked")
    # T-F3：批量检查并锁定逐张返回结果（已锁定的给原因）
    bl = adm.post("/api/admin/statements/batch-lock", {"ids": [sid]})
    check(bl["locked"] == 0 and bl["items"][0]["reason"], f"batch lock {bl}")
    # 收款账户（企业对公，户名 = 实名主体）→ 财务核验
    org = A.get("/api/console/account/kyc")["latest"]["real_name"]
    # T-S10：户名预检给出实名主体；户名不一致 400；保存即提交核验（同一事务记审计，不用再点「提交核验」）
    eh = A.get("/api/console/sell/payout-accounts/expected-holder")
    check(eh["holder_name"] == org and eh["account_kind"] == "corporate", f"expected holder {eh}")
    A.sensitive_consent("payout")  # 提交前先记单独同意（服务端校验）
    A.post("/api/console/sell/payout-accounts", {"holder_name": org + "分公司", "account_no": "62220000000000001", "bank_name": "招商银行北京分行",
                                                 "account_kind": "corporate"}, expect=400)
    pa = A.post("/api/console/sell/payout-accounts", {"holder_name": org, "account_no": "6222" + "".join(random.choice(string.digits) for _ in range(15)),
                                                      "bank_name": "招商银行北京分行", "account_kind": "corporate", "is_default": True})
    check(pg1("SELECT count(*) FROM audit_logs WHERE action = 'payout_account.verify_submit' AND object_id = %s", pa["id"])[0] == "1", "payout auto submit audit")
    # 保存后调账户核验渠道（开发假实现按账号尾号）：一致 → 系统已验证（审计带规则），冷却期照旧；其余留给财务人工核验
    if pa["status"] == "verified":
        check(pa.get("verify_method") == "channel" and pa.get("channel_outcome") == "matched" and pg1(
            "SELECT count(*) FROM audit_logs WHERE object_id = %s AND auto_rule = 'payout_account.auto_verify' AND actor_type = 3", pa["id"])[0] == "1",
            f"payout auto verify {pa}")
    else:
        check(pa.get("channel_outcome") in ("mismatched", "bounced", "unavailable"), f"payout channel outcome {pa}")
        adm.post(f"/api/admin/payout-accounts/{pa['id']}/verify", {"result": "verified", "method": "voucher", "note": "e2e 核验"})
    pg_exec(f"UPDATE payout_accounts SET changed_at = changed_at - interval '4 days' WHERE id = {db_id(pa['id'])}")  # 跳过 3 天冷却期
    pa = next(p for p in items(A.get("/api/console/sell/payout-accounts")) if p["id"] == pa["id"])
    check(pa["usable"], f"payout account not usable: {pa}")
    # 结算申请 → 上传发票 → 财务审核 → 登记付款
    rq = A.post("/api/console/sell/settlement-requests", {"statement_ids": [sid], "payout_account_id": pa["id"]})
    check(rq["status"] == "invoice_pending" and rq["amount_micros"] == payable, f"request: {rq}")
    # T-S4：待开票进卖家待办，写剩余天数，只有一张时直达上传发票弹窗
    hall = A.get("/api/console/hall/overview")
    stodos = {t["type"]: t for t in hall["todos"]}
    ip = stodos.get("settlement_invoice_pending") or {}
    check(ip.get("days_left") is not None and (ip.get("count") != 1 or ip["target"] == f"/sell/statements?tab=requests&invoice={rq['id']}"),
          f"invoice pending todo {ip}")
    check_todo_targets(hall["todos"], "seller")
    # 卖家统一待办里同一条待开票（同一地址、同一剩余天数），各条地址都落在真有的页签上
    st = {t["type"]: t for t in A.get("/api/console/sell/todos")["todos"]}
    check((st.get("settlement_invoice_pending") or {}).get("target") == ip.get("target") and st["settlement_invoice_pending"].get("days_left") == ip.get("days_left"),
          f"sell todos invoice pending {st.get('settlement_invoice_pending')} vs {ip}")
    check_todo_targets(list(st.values()), "seller 统一待办")
    # T-S16：申请结算的前置检查接口
    pc = A.get("/api/console/sell/settle-precheck")
    check("can_request" in pc and isinstance(pc.get("po_overdue"), list), f"settle precheck {pc}")
    inv = A.upload("/api/console/files", {"purpose": "invoice"}, "invoice.png", PNG_1PX, "image/png")
    inv_no = "E2E" + secrets.token_hex(4).upper()
    # T-S15：税额、日期必填，价税合计必须等于申请金额
    A.post(f"/api/console/sell/settlement-requests/{rq['id']}/invoice", {"invoice_no": inv_no, "file_key": inv["key"], "invoice_date": today.isoformat(),
                                                                         "amount_micros": payable}, expect=400)
    A.post(f"/api/console/sell/settlement-requests/{rq['id']}/invoice", {"invoice_no": inv_no, "file_key": inv["key"], "invoice_date": today.isoformat(),
                                                                         "amount_micros": payable + 10_000, "tax_micros": 0}, expect=400)
    rq = A.post(f"/api/console/sell/settlement-requests/{rq['id']}/invoice", {"invoice_no": inv_no, "file_key": inv["key"],
                                                                              "invoice_date": today.isoformat(), "amount_micros": payable,
                                                                              "tax_micros": payable * 6 // 106 // 10_000 * 10_000})
    # 上传后系统查验（开发假实现）：一致自动过发票关；平台开票信息没配全时缺购买方比对依据 → 需人工核对，财务通过时勾「已人工查验」
    check(rq["status"] == "reviewing" and (rq.get("invoice") or {}).get("verify_outcome") in ("matched", "unchecked", "unavailable"), f"after invoice: {rq['status']} {rq.get('invoice')}")
    manual = rq["invoice"]["verify_outcome"] != "matched"
    if manual:
        adm.post(f"/api/admin/settlement-requests/{rq['id']}/approve", {"note": "e2e 审核通过"}, expect=400)
    else:
        check(rq["invoice"]["state"] == "verified" and pg1("SELECT count(*) FROM audit_logs WHERE object_id = %s AND auto_rule = 'seller_invoice.auto_pass'", rq["id"])[0] == "1",
              "invoice auto pass audit")
    sd = A.get(f"/api/console/sell/statements/{sid}")
    check(next(p for p in sd["progress"] if p["key"] == "review")["state"] == "current", f"progress at review {sd['progress']}")
    adm.post(f"/api/admin/settlement-requests/{rq['id']}/approve", {"note": "e2e 审核通过（国税平台人工查验一致）", "manual_checked": manual})
    if os.environ.get("E2E_HOLD_PAYOUT") == "1":
        # 手工走查用：停在「待付款」，留一张结算申请给管理端走导出代发文件 → 导入回单 → 提交（本步后面的转入、自动转入不跑）
        print(f"E2E_HOLD_PAYOUT：结算申请 {rq['id']} 已审核通过，停在待付款")
        return {"period": period, "statement": sid, "payable_micros": payable, "request": rq["id"], "held": True}
    # 不再手填流水号，走「导出代发文件 → 导入回单 → 一次提交」
    bank = e_bankfile(adm, A, rq, org, today)
    rq = next(x for x in items(A.get("/api/console/sell/settlement-requests")) if x["id"] == rq["id"])
    check(rq["status"] == "done", f"request status {rq['status']}")
    check(A.get(f"/api/console/sell/statements/{sid}")["status"] == "paid", "statement not paid")
    led = A.get("/api/console/sell/ledger")
    # 收入转入余额（随时转）
    w0 = wallet(A)
    tr = (w0.get("income") or {})
    avail = tr.get("transferable_micros") or (tr.get("transfer") or {}).get("transferable_micros")
    check(avail and avail >= 100_000, f"transferable: {json.dumps(w0, ensure_ascii=False)[:800]}")
    # 留 0.2 元可用收入给后面的真实自动转入（每次 0.1 元、到每天上限后仍剩 0.1 元，证明是上限拦住）
    reserve = AUTO_TR_RESERVE if avail - AUTO_TR_RESERVE >= 100_000 else 0
    amt = (avail - reserve) - (avail - reserve) % 10_000
    t = A.req("POST", "/api/console/wallet/income-transfers", {"mode": "anytime", "amount_micros": amt},
              headers={"Idempotency-Key": "e2e-" + secrets.token_hex(8)}, expect=(200, 201))[1]
    check(t["status"] == "done", f"transfer: {t}")
    w1 = wallet(A)
    check(w1["cash_transferred_micros"] - w0["cash_transferred_micros"] == amt, f"cash_transferred {w0['cash_transferred_micros']} -> {w1['cash_transferred_micros']}")
    auto_tr = e_auto_transfer(A, adm, reserve)
    rc = e_recharge(adm)
    return {"period": period, "statement": sid, "payable_micros": payable, "request": rq["id"], "transfer_micros": amt, "recharge": rc, "auto_lock": auto_lock, "bank": bank,
            "b3s": b3s_income(), "auto_transfer": auto_tr,
            "ledger": {k: v for k, v in led.items() if k.endswith("_micros")} if isinstance(led, dict) else None}


AUTO_TR_RESERVE = 200_000   # 随时转留给自动转入用例的可用收入（0.2 元；step e 里随时转下限临时调为 0.1 元）
AUTO_TR_TASK = "wallet.income_auto_transfer"


def job_last_success(task):
    """worker /metrics 里某任务最近一次成功完成的 Unix 时间（秒）；没有返回 0。"""
    st, m = http_text(f"http://{HEALTH_ADDRS['worker']}/metrics")
    mt = re.search(r'^st_job_last_success_timestamp_seconds\{task="' + re.escape(task) + r'"\} (\S+)$', m, re.M)
    return float(mt.group(1)) if mt else 0.0


def e_auto_transfer(A, adm, reserve):
    """余额不足时自动转入卖出收入。平台总开关 income_auto_transfer_enabled 默认打开（迁移 20261124000301），
    关掉时开启返回 409（运营紧急关停）。真实跑一次：A 留有可用收入时开启规则（阈值高于当前充值余额、每次 0.1 元、每天上限 = 今天已自动转入 + 0.1 元，
    可重复跑），等 worker 每分钟任务转入，核对转入记录、钱包流水、充值余额、可转收入；再等任务完整跑过一轮，确认到每天上限后不再转。最后关闭规则。"""
    dv = pg1("SELECT value::text, default_value::text FROM system_settings WHERE key = 'income_auto_transfer_enabled'")
    check(dv and dv[1] == "true", f"auto transfer platform switch default should be on: {dv}")
    r = A.get("/api/console/wallet/income-auto-transfer")
    check(isinstance(r.get("platform_enabled"), bool) and r["min_micros"] > 0 and r["threshold_micros"] > 0, f"auto rule view {r}")
    body = {"enabled": False, "threshold_micros": 10_000_000, "amount_micros": 50_000_000, "daily_max_micros": 500_000_000}
    restore = None
    if not r["platform_enabled"]:
        # 共用开发库里运营关了总开关：关着时不能开启（409），临时打开跑完再恢复
        A.req("PUT", "/api/console/wallet/income-auto-transfer", {**body, "enabled": True}, expect=409)
        restore = put_settings(adm, {"income_auto_transfer_enabled": True}, "e2e 自动转入用例临时打开")
        time.sleep(SETTINGS_TTL)
    try:
        A.req("PUT", "/api/console/wallet/income-auto-transfer", {**body, "daily_max_micros": 10_000_000}, expect=400)
        saved = A.put("/api/console/wallet/income-auto-transfer", body)
        check(saved["configured"] and not saved["enabled"] and saved["amount_micros"] == 50_000_000, f"auto rule saved {saved}")
        lst = items(A.get("/api/console/wallet/income-transfers?page_size=5"))
        check(all(isinstance(x.get("auto"), bool) for x in lst), f"transfers auto field {lst[:1]}")
        out = {"platform_was_enabled": r["platform_enabled"]}
        if not reserve:
            out["run"] = "skipped: 可用收入不足 0.3 元"
            return out
        out["run"] = e_auto_transfer_run(A, reserve)
        return out
    finally:
        # 关闭规则，免得后面的场景（或下一轮 e2e 的随时转核对）被自动转入打扰
        A.put("/api/console/wallet/income-auto-transfer", body)
        if restore is not None:
            put_settings(adm, restore, "e2e 自动转入用例恢复")


def income_transferable(w):
    """钱包里的可转入卖出收入（income.transferable_micros 或 income.transfer.transferable_micros 两种形状都认）。"""
    inc = w.get("income") or {}
    v = inc.get("transferable_micros")
    return v if v is not None else (inc.get("transfer") or {}).get("transferable_micros")


def e_auto_transfer_run(A, reserve):
    step = 100_000
    uid = pg1("SELECT id FROM users WHERE phone = %s", A.phone)[0]
    w0 = wallet(A)
    tr0 = income_transferable(w0)
    check(tr0 is not None and tr0 >= reserve, f"reserved income for auto transfer {tr0} < {reserve}")
    v0 = A.get("/api/console/wallet/income-auto-transfer")
    cash0 = v0["cash_micros"]
    threshold = (cash0 // 10_000 + 100) * 10_000   # 比当前充值余额高 1 元，转入 0.1 元后仍低于阈值（只有每天上限能拦住第二笔）
    check(threshold <= 1_000_000_000_000, f"A's cash too large for auto transfer threshold {cash0}")
    daily = v0["today_used_micros"] + step          # 今天已自动转入 + 0.1 元：同一天重复跑也只能再转一笔
    n0 = int(pg1("SELECT count(*) FROM income_transfers WHERE user_id = %s AND auto", uid)[0])
    rule = A.put("/api/console/wallet/income-auto-transfer",
                 {"enabled": True, "threshold_micros": threshold, "amount_micros": step, "daily_max_micros": daily})
    check(rule["enabled"] and rule["threshold_micros"] == threshold and rule["daily_max_micros"] == daily, f"auto rule enabled {rule}")
    # 等 worker 任务（每分钟）转入；任务记了「不能转 / 跳过」就直接报出原因
    def done():
        if int(pg1("SELECT count(*) FROM income_transfers WHERE user_id = %s AND auto", uid)[0]) > n0:
            return pg1("SELECT id, transfer_no, amount, status, wallet_transaction_id, seller_ledger_id FROM income_transfers "
                       "WHERE user_id = %s AND auto ORDER BY id DESC LIMIT 1", uid)
        v = A.get("/api/console/wallet/income-auto-transfer")
        check(v.get("last_result") not in ("blocked", "skipped"), f"auto transfer not done: {v.get('last_result')} {v.get('last_message')}")
        return None
    t = wait_until(done, timeout=150, interval=3, what="income auto transfer done")
    check(int(t[2]) == step and t[3] == "1" and t[4] and t[5], f"auto transfer row {t}")
    # 钱包流水：一条「卖出收入转入」记 cash_transferred，金额 0.1 元；审计记系统发起、带触发依据
    wt = pg1("SELECT amount, balance_after FROM wallet_transactions WHERE id = %s", t[4])
    check(wt and int(wt[0]) == step, f"auto transfer wallet tx {wt}")
    w1 = wallet(A)
    check(w1["cash_transferred_micros"] - w0["cash_transferred_micros"] == step and w1["cash_micros"] - w0["cash_micros"] == step,
          f"auto transfer cash {w0['cash_micros']}/{w0['cash_transferred_micros']} -> {w1['cash_micros']}/{w1['cash_transferred_micros']}")
    tr1 = income_transferable(w1)
    check(tr0 - tr1 == step, f"auto transfer income {tr0} -> {tr1}")
    lst = items(A.get("/api/console/wallet/income-transfers?page_size=5"))
    it = next((x for x in lst if x.get("transfer_no") == t[1]), None)
    check(it and it.get("auto") and it.get("amount_micros") == step and it.get("status") == "done", f"auto transfer listed {lst[:2]}")
    au = pg1("SELECT count(*) FROM audit_logs WHERE action = 'income_transfer.done' AND object_type = 'income_transfer' AND actor_type = 3 "
             "AND after ? 'auto_basis' AND object_id = %s", it["id"])
    check(au and au[0] == "1", f"auto transfer audit (system actor + auto_basis) {au}")
    v1 = A.get("/api/console/wallet/income-auto-transfer")
    check(v1["last_result"] == "done" and v1["today_used_micros"] == daily, f"auto rule after done {v1}")
    check(any(m.get("kind") == "income_transferred" and "自动转入" in (m.get("title") or "") for m in items(A.get("/api/console/messages?page_size=20"))),
          "auto transfer message")
    # 每天上限：转入改了余额状态（wallets.version），若不看上限下一轮会再转；等任务在转入之后完整再跑一轮
    seen = job_last_success(AUTO_TR_TASK)
    first = wait_until(lambda: (lambda x: x if x > seen else None)(job_last_success(AUTO_TR_TASK)), timeout=90, interval=3, what="auto transfer job tick 1")
    wait_until(lambda: (lambda x: x if x > first else None)(job_last_success(AUTO_TR_TASK)), timeout=90, interval=3, what="auto transfer job tick 2")
    n2 = int(pg1("SELECT count(*) FROM income_transfers WHERE user_id = %s AND auto", uid)[0])
    w2 = wallet(A)
    tr2 = income_transferable(w2)
    check(n2 == n0 + 1 and w2["cash_transferred_micros"] == w1["cash_transferred_micros"] and tr2 >= step,
          f"daily cap not respected: auto transfers {n0} -> {n2}, income left {tr2}")
    return {"transfer": t[1], "amount_micros": step, "threshold_micros": threshold, "daily_max_micros": daily,
            "income_left_micros": tr2}


# ---------------------------------------------------------------- 第二批（listing-dispute）的断言，集中在这几个函数里

def check_auto_listing(adm, todo):
    """上架路由是内置规则（listing.auto_approve 等），没有开关——验真通过、没有例外情形的系统直接上架，
    名称不合规系统退回补充、身份灰区系统驳回，只有例外留在人工队列并带系统判断与原因；统计接口给出今天各类件数；
    免审抽查与暂停待复核接口可用。"""
    s = adm.get("/api/admin/reviews/auto-summary")
    check(all(isinstance(s.get(k), int) for k in ("auto_approved", "auto_returned", "to_manual", "open_audits", "paused_reviews"))
          and isinstance(s.get("reasons"), dict), f"auto-summary {s}")
    check({"listing.auto_approve", "listing.change_auto_approve", "listing.name_need_more", "listing.gray_auto_reject"} <= set(automation_rules(adm)),
          "上架路由规则没登记")
    for r in todo:
        check(r.get("auto_route") is not None, f"转到人工的审核单没有系统判断 {r.get('id')}")
    check(isinstance(adm.get("/api/admin/listing-audits?status=open").get("total"), int), "listing audits list")
    check("items" in adm.get("/api/admin/paused-reviews"), "paused reviews list")
    return s


def forward_if_open(adm, did, basis):
    """自动转卖家（auto_dispute_forward 默认开）时争议提交即「待卖家回应」，关掉时才由运营初筛转卖家。"""
    d = adm.get(f"/api/admin/disputes/{did}")
    if d["status"] == "open":
        adm.post(f"/api/admin/disputes/{did}/decide", {"decision": "forward", "basis": basis})


def check_dispute_triage(adm, did, status):
    """提交后有系统初筛判断（建议、依据），自动转卖家的有系统自动审计（规则名 + 依据）；详情带证据卡。"""
    d = adm.get(f"/api/admin/disputes/{did}")
    tr = d.get("auto_triage") or {}
    check(tr.get("suggest") and tr.get("suggest_basis") and isinstance(tr.get("items"), list), f"auto_triage {tr}")
    check((d.get("evidence_card") or {}).get("suggest"), f"evidence_card {d.get('evidence_card')}")
    if status == "seller_reply":
        check(tr.get("action") == "forward", f"auto forward action {tr}")
        n = int(pg1("SELECT count(*) FROM audit_logs WHERE action = 'dispute.forward' AND object_id = %s AND auto_rule = 'dispute.auto_forward' "
                    "AND auto_basis IS NOT NULL", did)[0])
        check(n == 1, f"auto forward audit {n}")


@step("f. 争议：B 对一次调用发起争议 → 运营初筛转卖家 → A 回复 → 运营裁决部分退款；余额与卖家应结冲正")
def step_f():
    A, B, adm = CTX["A"], CTX["B"], CTX["admin"]
    rid = CTX["bulk"]["d1"]
    u = usage_rows([rid])[rid]
    cost, fee, inc, ppm = int(u["cost"]), int(u["fee"]), int(u["income"]), int(u["ppm"])
    w0 = wallet(B)
    d = B.post("/api/console/buy/disputes", {"request_ids": [rid], "reason": "overcharge", "statement": "e2e：输出明显少于计费 token 数，申请核查"})
    did = d["id"]
    check(d["status"] in ("open", "seller_reply"), f"dispute: {d}")
    # 争议暂挂：原明细打 dispute 标记
    hf = int(pg1("SELECT hold_flags FROM settlement_entries WHERE usage_record_id = %s AND reverses_entry_id IS NULL", u["id"])[0])
    check(hf != 0, "dispute did not hold the entry")
    check_dispute_triage(adm, did, d["status"])
    forward_if_open(adm, did, "e2e 初筛：材料齐全，转卖家回应")
    sd = items(A.get("/api/console/sell/disputes"))
    mine = next(x for x in sd if x["id"] == did)
    check(mine["status"] == "seller_reply" and not mine.get("buyer_id"), f"seller view: {mine}")
    A.post(f"/api/console/sell/disputes/{did}/reply", {"reply": "e2e：上游计数正常，附调用记录"})
    refund = cost // 2
    r = adm.post(f"/api/admin/disputes/{did}/decide", {"decision": "partial_refund", "basis": "e2e 裁决：计量差异部分成立",
                                                       "evidence_refs": ["metering_diff"], "refund_amount_micros": refund})
    check(r["status"] == "partial_refund" and r["refund_amount_micros"] == refund, f"decide: {r}")
    # 买家原路退回（这笔由可退现金支付）
    w1 = wait_until(lambda: (lambda w: w if bal(w) - bal(w0) == refund else None)(wallet(B)), timeout=30, what="buyer refund")
    check(w1["cash_refundable_micros"] - w0["cash_refundable_micros"] == refund, "refund not back to cash_refundable")
    # 冲正明细：gross = -refund = fee + income，服务费同比例
    rv = pg1("SELECT r.id, r.gross_amount, r.platform_fee, r.seller_income, r.type, r.reversal_reason FROM settlement_entries r "
             "JOIN settlement_entries o ON o.id = r.reverses_entry_id WHERE o.usage_record_id = %s", u["id"])
    check(rv, "no reversal entry")
    rgross, rfee, rinc = int(rv[1]), int(rv[2]), int(rv[3])
    want_fee = half_up_div(refund * fee, cost)
    check(rgross == -refund and rgross == rfee + rinc and abs(-rfee - want_fee) <= 1, f"reversal {rv} want fee≈-{want_fee}")
    # 卖家侧：冲正过账后从 pending 扣回（原明细仍在观察期）
    sp = wait_until(lambda: pg1("SELECT from_pending, from_payable, from_deposit, to_debt FROM settlement_reversal_splits WHERE entry_id = %s", rv[0]),
                    timeout=150, interval=5, what="reversal posted")
    check(int(sp[0]) == -rinc and sum(int(x) for x in sp[1:]) == 0, f"reversal split {sp}, want from_pending={-rinc}")
    # 卖家可见：争议明细与收入台账
    sv = next(x for x in items(A.get("/api/console/sell/disputes")) if x["id"] == did)
    check(sv["status"] == "partial_refund", f"seller sees {sv['status']}")
    return {"dispute": did, "refund_micros": refund, "reversal": {"gross": rgross, "fee": rfee, "income": rinc},
            "buyer_balance": [bal(w0), bal(w1)], "split": sp}


OH = 22_000  # 假上游 +overhead22000：每次固定多报的输入 token（模拟中转站注入的附加提示词）
GLM_PRICE = {"price_in_micros_per_m": 5_000_000, "price_out_micros_per_m": 5_000_000}  # glm-4-plus 目录参考价


def oh_row(call_id):
    r = pg1("SELECT in_tokens, out_tokens, cache_read_tokens, cache_write_tokens, overhead_tokens, COALESCE(overhead_bearer, 0), buyer_cost, "
            "listing_id, COALESCE(meter_state, 0), upstream_in_tokens, in_uncalibrated::int, out_uncalibrated::int "
            "FROM usage_records WHERE litellm_call_id = %s", call_id)
    if not r:
        return None
    k = ["in", "out", "cr", "cw", "overhead", "bearer", "cost", "listing", "meter_state", "up_in", "in_uncal", "out_uncal"]
    return {kk: (int(v) if kk != "listing" else v) for kk, v in zip(k, r)}


def price_at(call_id):
    row = pg1("SELECT p.price_in, p.price_out, p.price_cache_read, p.price_cache_write FROM listing_prices p "
              "JOIN usage_records u ON u.listing_id = p.listing_id AND u.litellm_call_id = %s "
              "WHERE p.effective_from <= u.created_at AND (p.effective_to IS NULL OR p.effective_to > u.created_at)", call_id)
    return {"price_in_micros_per_m": int(row[0]), "price_out_micros_per_m": int(row[1]),
            "price_cache_read_micros_per_m": int(row[2]), "price_cache_write_micros_per_m": int(row[3])}


@step("g. 附加提示词：假上游 +overhead22000 的 seller / buyer 挂牌，验真实测≈22000；seller 按扣减后计费，buyer 默认不进智能路由（503），指定或打开偏好后按含附加计费")
def step_g():
    A, B, adm = CTX["A"], CTX["B"], CTX["admin"]
    ensure_baseline(adm, "glm-4-plus", "chatcmpl-", 0)
    ensure_baseline(adm, "gpt-4o", "chatcmpl-", 0)  # 第 b 步已登记；这里只为拿到拟合结论（单独跑第 g 步时）
    up_model = "mock-gpt-4o+overhead%d" % OH
    # gpt-4o 纯净计费（seller，默认）、glm-4-plus 附加提示词由买家承担（buyer；该模型没有其他在售挂牌，便于断言 503）
    aid, sub, task = quick_list(A, "openai", [
        {"model_code": "gpt-4o", "upstream_model": up_model, **GPT_PRICE},
        {"model_code": "glm-4-plus", "upstream_model": up_model, "overhead_bearer": "buyer", **GLM_PRICE}], "e2e 附加提示词中转")

    def mine():
        return [l for l in my_listings(A) if l.get("asset_id") == aid]

    def ready():
        ls = mine()
        if any(l["status"] == "rejected" for l in ls):
            raise AssertionError(f"listing rejected: {[(l['model_code'], l['status'], l.get('reject_reason')) for l in ls]}")
        return ls if len(ls) == 2 and all(l["status"] in ("pending_review", "listed") for l in ls) else None
    ls = wait_until(ready, timeout=600, interval=3, what="overhead 验真 → 待审核 / 已上架（D84 系统直接上架）")
    by = {l["model_code"]: l for l in ls}
    # 验真 V17 实测≈22000（平台计数与假上游计数有个位数差）；buyer 实测 > 0，承担方式保持 buyer
    for code in ("gpt-4o", "glm-4-plus"):
        x = by[code]
        check(x.get("overhead_tokens") is not None and abs(x["overhead_tokens"] - OH) <= 100 and x.get("overhead_baseline_tokens") == x["overhead_tokens"],
              f"{code} V17 measured {x.get('overhead_tokens')} baseline {x.get('overhead_baseline_tokens')}")
    check(by["gpt-4o"]["overhead_bearer"] == "seller" and by["glm-4-plus"]["overhead_bearer"] == "buyer",
          f"bearer {by['gpt-4o']['overhead_bearer']} / {by['glm-4-plus']['overhead_bearer']}")
    # V17 多提示词测分布；假上游固定 +22000，分布应当很窄（min ≤ 中位数 ≤ max，判稳定）
    for code, x in by.items():
        lo, med, hi = x.get("overhead_min_tokens"), x.get("overhead_median_tokens"), x.get("overhead_tokens")
        check(lo is not None and med is not None and lo <= med <= hi and hi - lo <= 100 and x.get("overhead_unstable") is False,
              f"{code} overhead dist {lo}/{med}/{hi} unstable {x.get('overhead_unstable')}")
    # 每次约 = 中位数 × 折算输入价（命中比例 × 缓存读价 + (1 − 命中比例) × 输入价），最高 = max × 输入价
    g = by["glm-4-plus"]
    h = g.get("overhead_cache_hit_ppm")
    h = 0 if h is None else h
    cr = GLM_PRICE.get("price_cache_read_micros_per_m", GLM_PRICE["price_in_micros_per_m"])
    blended = (h * cr + (1_000_000 - h) * GLM_PRICE["price_in_micros_per_m"] + 500_000) // 1_000_000
    check(g.get("overhead_cost_max_micros") == (g["overhead_tokens"] * GLM_PRICE["price_in_micros_per_m"] + 999_999) // 1_000_000,
          f"overhead_cost_max_micros {g.get('overhead_cost_max_micros')}")
    check(g.get("overhead_cost_micros") == (g["overhead_median_tokens"] * blended + 999_999) // 1_000_000,
          f"overhead_cost_micros {g.get('overhead_cost_micros')} (median {g['overhead_median_tokens']}, cache {h})")
    # 买家承担附加量、附加量不能自动认可的留在人工队列（带系统判断与原因），其余系统直接上架
    revs = items(adm.get("/api/admin/reviews?page_size=100"))
    todo = [r for r in revs if r["listing"]["id"] in {l["id"] for l in ls} and r["status"] == "pending"]
    for r in todo:
        check(r.get("auto_route") is not None and r.get("can_approve"), f"overhead review {json.dumps(r, ensure_ascii=False)[:800]}")
        check(r["listing"].get("overhead_bearer") in ("seller", "buyer"), "admin review listing lacks overhead_bearer")
    ls, _ = wait_listings_listed(A, adm, [l["id"] for l in ls], "overhead", op="e2e 审核通过（附加提示词）")
    by = {l["model_code"]: l for l in ls}
    sel, buy = by["gpt-4o"], by["glm-4-plus"]
    sel_db = pg1("SELECT id FROM listings WHERE short_code = %s", sel["short_code"])[0]
    buy_db = pg1("SELECT id FROM listings WHERE short_code = %s", buy["short_code"])[0]
    others = pg("SELECT id FROM listings WHERE model_code = 'glm-4-plus' AND status = 4 AND id <> %s", buy_db)
    check(not others, f"glm-4-plus 还有别的在售挂牌，无法断言 503: {others}")

    # 报价表公示：buyer 挂牌每次附加约 22000、每次固定成本；只看纯净计费时没有它
    def quotes(q=""):
        return items(Client().get("/api/market/models/glm-4-plus/quotes" + q))
    qrow = wait_until(lambda: next((x for x in quotes() if x.get("short_code") == buy["short_code"]), None), timeout=90, interval=3,
                      what="glm-4-plus quote")
    check(qrow.get("overhead_bearer") == "buyer" and qrow.get("overhead_in_tokens") == buy["overhead_tokens"]
          and qrow.get("per_request_overhead_micros") == buy["overhead_cost_micros"]
          and qrow.get("per_request_overhead_max_micros") == buy["overhead_cost_max_micros"]
          and qrow.get("overhead_min_tokens") == buy["overhead_min_tokens"] and qrow.get("overhead_unstable") is False, f"quote overhead: {qrow}")
    check(not any(x.get("short_code") == buy["short_code"] for x in quotes("?overhead=clean")), "overhead=clean still lists buyer listing")

    key = CTX["B_key"]
    msg = [{"role": "user", "content": "附加提示词 e2e：请用一句话回答。"}]
    rt0 = B.get("/api/console/buy/routing")
    check(rt0.get("allow_overhead") is False, f"routing allow_overhead default {rt0.get('allow_overhead')}")
    check(any(m.get("model_code") == "glm-4-plus" for m in rt0.get("models_without_clean") or []), f"models_without_clean {rt0.get('models_without_clean')}")
    qb = B.get("/api/console/hall/quick-buy?model=glm-4-plus")
    check(qb.get("no_clean_warning") is True, f"quick-buy no_clean_warning {qb.get('no_clean_warning')}")
    w0 = wallet(B)
    calls = []
    # 1) seller 挂牌（指定，避免分到别的 gpt-4o 挂牌）：上游多报 22000，计费扣除
    st, body, text, h = wait_until(lambda: (lambda r: r if r[0] == 200 else None)(
        gw(key, "POST", "/v1/chat/completions", {"model": f"gpt-4o@{sel['short_code']}", "messages": msg})), timeout=60, interval=2,
        what="seller overhead listing callable")
    # 卖家承担：计费已扣掉附加量，响应里的 usage 也扣掉（买家对账看到的是实际计费的数，2026-11-24），上游原值见用量记录
    pt = body["usage"]["prompt_tokens"]
    check(pt < 200, f"seller call prompt_tokens {pt}（卖家承担的附加量不应出现在买家看到的 usage 里）")
    calls.append(("seller", h.get("X-ST-Request-Id"), pt, sel_db))
    # 2) buyer 挂牌：默认智能路由不选 → 503 no_clean_listing（不计费）
    st, body, text, h = gw(key, "POST", "/v1/chat/completions", {"model": "glm-4-plus", "messages": msg})
    check(st == 503 and isinstance(body, dict) and (body.get("error") or {}).get("code") == "no_clean_listing", f"smart → buyer listing: {st} {text[:300]}")
    # 3) 指定 buyer 挂牌：放行，按含附加计费
    st, body, text, h = gw(key, "POST", "/v1/chat/completions", {"model": f"glm-4-plus@{buy['short_code']}", "messages": msg})
    check(st == 200, f"pinned buyer listing {st}: {text[:300]}")
    calls.append(("buyer_pinned", h.get("X-ST-Request-Id"), body["usage"]["prompt_tokens"], buy_db))
    # 4) 打开「允许附加提示词的挂牌」：智能路由选中 buyer 挂牌（鉴权缓存约 1 分钟）
    rt = B.put("/api/console/buy/routing", {"allow_overhead": True})
    check(rt.get("allow_overhead") is True and rt.get("route_source") == rt0.get("route_source"), f"routing put: {rt}")
    def smart_ok():
        r = gw(key, "POST", "/v1/chat/completions", {"model": "glm-4-plus", "messages": msg})
        if r[0] == 503:
            return None  # 鉴权缓存里还是旧偏好
        check(r[0] == 200, f"smart with allow_overhead {r[0]}: {r[2][:300]}")
        return r
    try:
        st, body, text, h = wait_until(smart_ok, timeout=90, interval=3, what="allow_overhead in effect")
        calls.append(("buyer_smart", h.get("X-ST-Request-Id"), body["usage"]["prompt_tokens"], buy_db))
    finally:
        B.put("/api/console/buy/routing", {"allow_overhead": False})
    check(all(c[1] for c in calls), f"missing request ids: {calls}")

    rows = wait_until(lambda: (lambda rs: rs if all(rs) else None)([oh_row(c[1]) for c in calls]), timeout=60, interval=1,
                      what="overhead usage_records")
    total, detail = 0, {}
    for (name, rid, prompt, lid), r in zip(calls, rows):
        check(r["listing"] == lid, f"{name} billed to listing {r['listing']}, want {lid}")
        billed_in = r["in"] + r["cr"] + r["cw"]
        check(abs(r["overhead"] - OH) <= 100, f"{name} overhead_tokens {r['overhead']}")
        # 假上游的输出计数本来就比平台少（各步骤都是 under_report）；这里只要求没有改判：输入侧扣减后与平台计数一致。
        # 假上游按「JSON 字符数 / 4」计数，不是 BPE，拟合只能校准部分内容；网关逐请求标记哪一侧计数没校准。
        # 两侧都没校准 → 只记录（4 无法校验）；否则按校准的一侧判（1 一致 / 3 少报）。附加量扣减不受影响（下面照常断言）
        mdl = "gpt-4o" if name == "seller" else "glm-4-plus"
        if CTX.get("fit", {}).get(mdl) in ("degraded", "insufficient"):
            check(r["in_uncal"] == 1 and r["out_uncal"] == 1, f"{name}: degraded fit must flag both sides {r}")
        want_states = (4,) if r["in_uncal"] and r["out_uncal"] else (1, 3)
        check(r["meter_state"] in want_states, f"{name} meter_state {r['meter_state']} (fit {CTX.get('fit', {}).get(mdl)}, uncal {r['in_uncal']}/{r['out_uncal']})")
        detail_uncal = detail.setdefault("_calibration", {})
        detail_uncal[name] = {"fit": CTX.get("fit", {}).get(mdl), "in_uncalibrated": r["in_uncal"], "out_uncalibrated": r["out_uncal"], "meter_state": r["meter_state"]}
        if name == "seller":
            # 纯净计费：响应 usage 与计费输入都是「上游输入 − 附加」，记录的上游非缓存输入保持原值（up_in ≈ 计费输入 + 附加）
            check(r["bearer"] == 1 and billed_in < 200 and prompt < 200 and r["up_in"] >= OH - 100,
                  f"seller record {r} prompt {prompt}")
        else:
            check(r["bearer"] == 2 and billed_in == prompt, f"buyer record {r} prompt {prompt}")
        want = cost_of({"in": r["in"], "out": r["out"], "cr": r["cr"], "cw": r["cw"]}, price_at(rid))
        check(r["cost"] == want, f"{name} buyer_cost {r['cost']} want {want}")
        total += r["cost"]
        detail[name] = {"request_id": rid, "prompt_tokens": prompt, "billed_in": billed_in, "overhead": r["overhead"], "cost": r["cost"]}
    wait_until(lambda: (lambda w: w if bal(w0) - bal(w) == total else None)(wallet(B)), timeout=30, what=f"wallet decreased by {total}")
    # 用量明细：seller「已扣除附加」、buyer「含附加」
    ls_ = B.get(f"/api/console/buy/logs/{calls[0][1]}")
    _up = (ls_.get("meter") or {}).get("upstream_input_tokens")
    check(ls_.get("overhead_bearer") == "seller" and (ls_.get("meter") or {}).get("overhead_deducted") == rows[0]["overhead"]
          and _up and _up >= OH - 100 and _up > calls[0][2], f"buyer log seller: {json.dumps(ls_, ensure_ascii=False)[:600]}")
    lb = B.get(f"/api/console/buy/logs/{calls[1][1]}")
    check(lb.get("overhead_bearer") == "buyer" and (lb.get("meter") or {}).get("overhead_included") == rows[1]["overhead"], f"buyer log buyer: {lb.get('meter')}")
    # 卖家改承担方式：seller→buyer 进公示期，改回撤销
    p1 = A.patch(f"/api/console/sell/listings/{sel['id']}", {"overhead_bearer": "buyer"})
    check(p1.get("mode") == "scheduled" and p1.get("overhead_bearer_effective_at"), f"patch scheduled: {p1}")
    p2 = A.patch(f"/api/console/sell/listings/{sel['id']}", {"overhead_bearer": "seller"})
    check(p2.get("mode") == "cancelled", f"patch cancel: {p2}")
    return {"listings": {"seller": sel["short_code"], "buyer": buy["short_code"]},
            "measured": {"seller": sel["overhead_tokens"], "buyer": buy["overhead_tokens"]}, "calls": detail, "charged_micros": total}


# ---------------------------------------------------------------- h. 卖家出站代理
MOCK_TLS_IN_DOCKER = "https://mockupstream:9443/v1"   # 假上游的 TLS 监听（证书由开发 CA 签发；反代模式只连 https 上游）
DEVPROXY_LOG = "http://127.0.0.1:13130/_log"          # tools/devproxy 记录每次连接的协议、目标、账号是否正确与结果
DEV_PROXY_USER, DEV_PROXY_PASS = "dev", "devpass"     # 开发假代理的测试账号（deploy/docker-compose.yml）
EGRESS_CONTAINER = f"{COMPOSE_PROJECT}-egress-1"


def devproxy_log():
    with urllib.request.urlopen(DEVPROXY_LOG, timeout=5) as r:
        return json.load(r) or []


def egress_reverse_lines(asset, since):
    """egress 反代访问日志里属于该资产的行（docker logs --since <RFC3339>）：[(slot, proxy, status)]。"""
    p = subprocess.run(["docker", "logs", "--since", since, EGRESS_CONTAINER], stdout=subprocess.PIPE, stderr=subprocess.STDOUT, text=True)
    out = []
    for ln in p.stdout.splitlines():
        if 'msg="egress reverse"' not in ln or "asset=" + asset + " " not in ln:
            continue
        slot = ln.split(" slot=", 1)[1].split()[0]
        proxy = ln.split(' proxy="', 1)[1].split('"', 1)[0] if ' proxy="' in ln else ""
        status = ln.split(" status=", 1)[1].split()[0]
        out.append((slot, proxy, status))
    return out


def utc_now():
    return time.strftime("%Y-%m-%dT%H:%M:%SZ", time.gmtime())


def proxy_probe(A, name, proxy):
    """上架第一步带出站代理；返回 (asset_id, 发现任务)。"""
    st, r = A.req("POST", "/api/console/sell/quick/probe", {"base_url": MOCK_TLS_IN_DOCKER, "api_key": "sk-mock-" + secrets.token_hex(12),
                                                            "protocol": "openai", "name": name, "proxy": proxy})
    check(st == 200, f"probe with proxy {name}: {st} {r}")
    check(DEV_PROXY_PASS not in json.dumps(r), f"probe response echoes proxy password: {r}")
    tid = r["task_id"]
    task = wait_until(lambda: (lambda t: t if t["status"] not in ("pending", "running") else None)(
        A.get(f"/api/console/sell/quick/probe/{tid}")), timeout=90, what=f"discovery via proxy ({name})")
    return r, task


@step("h. 卖家出站代理：http / socks5 代理（带账号）上架 → 验真 → 审核 → 买家调用经 devproxy；在售换成 https 代理（快速验真期间正式流量照常、通过后生效）；去掉代理")
def step_h():
    B, adm = CTX["B"], CTX["admin"]
    # 卖家 A 前几步已占满在售挂牌上限（5），另开一个卖家 P
    A = register(rand_phone())
    open_seller(A, adm)
    key = CTX["B_key"]
    log0 = len(devproxy_log())
    t_start = utc_now()
    out = {}

    # 0) 错误密码：发现任务报代理鉴权失败（错误类别 proxy_failed），凭证不回显。
    # egress 路由表刚更新时首次探测可能报「出站代理暂不可用」（见 egress/routes.go 注释），这种情况下稍等再探一次
    res = {}
    for _ in range(3):
        r, task = proxy_probe(A, "e2e 代理中转 错误密码", {"url": f"http://{DEV_PROXY_USER}:wrong-pass@devproxy:3128"})
        res = task.get("result") or {}
        if "暂不可用" not in (res.get("error_message") or ""):
            break
        time.sleep(3)
    check(res.get("connectivity") != "pass" and res.get("error_category") == "proxy_failed" and "账号或密码" in (res.get("error_message") or ""),
          f"wrong proxy password: {res}")
    check("wrong-pass" not in json.dumps(task), "discovery result echoes proxy password")
    out["wrong_password"] = {k: res.get(k) for k in ("connectivity", "error_category", "error_message")}
    # 地址准入：代理指向内网 400（固定文案，不回显输入）
    st, body = A.req("POST", "/api/console/sell/quick/probe", {"base_url": MOCK_TLS_IN_DOCKER, "api_key": "sk-mock-" + secrets.token_hex(12),
                                                               "protocol": "openai", "proxy": {"url": "socks5://u:secret-x@10.1.2.3:1080"}})
    check(st == 400 and "secret-x" not in json.dumps(body, ensure_ascii=False), f"private proxy address: {st} {body}")

    # 1) http 代理（分栏填写）与 socks5 代理（url 形式），各带账号密码
    specs = {
        "http": ("gpt-4o", {"scheme": "http", "host": "devproxy", "port": 3128, "username": DEV_PROXY_USER, "password": DEV_PROXY_PASS}),
        "socks5": ("gpt-4.1", {"url": f"socks5://{DEV_PROXY_USER}:{DEV_PROXY_PASS}@devproxy:1080"}),
    }
    assets = {}
    for proto, (model, proxy) in specs.items():
        r, task = proxy_probe(A, f"e2e 代理中转 {proto}", proxy)
        pv = r.get("proxy") or {}
        check(pv.get("scheme") == proto and pv.get("host") == "devproxy" and pv.get("auth_configured") is True, f"probe proxy view {proto}: {pv}")
        check((task.get("result") or {}).get("connectivity") == "pass", f"discovery via {proto} proxy: {task.get('result')}")
        aid = r["asset_id"]
        A.put(f"/api/console/sell/assets/{aid}/listings", {"listings": [{"model_code": model, "upstream_model": "mock-gpt-4o", **GPT_PRICE}]})
        sub = A.post(f"/api/console/sell/assets/{aid}/submit", {"accept_terms": True, "terms_version": "e2e-1"})
        assets[proto] = {"asset": aid, "model": model, "listing": sub["listings"][0]["listing_id"]}

    def lst(lid):
        return next(l for l in my_listings(A) if l["id"] == lid)

    def all_status(want):
        ls = [lst(a["listing"]) for a in assets.values()]
        bad = [(l["model_code"], l.get("reject_reason")) for l in ls if l["status"] == "rejected"]
        check(not bad, f"proxy listing rejected: {bad}")
        return ls if all(l["status"] == want for l in ls) else None
    wait_until(lambda: all_status("pending_review") or all_status("listed"), timeout=600, interval=3,
               what="proxy 验真 → 待审核 / 已上架（D84 系统直接上架）")
    revs = items(adm.get("/api/admin/reviews?page_size=100"))
    lids = {a["listing"] for a in assets.values()}
    todo = [r for r in revs if r["listing"]["id"] in lids and r["status"] == "pending"]
    for r in todo:
        check(r.get("auto_route") is not None, f"proxy review 缺系统判断 {r.get('id')}")
        check(r.get("can_approve"), f"review cannot approve: {json.dumps(r, ensure_ascii=False)[:1500]}")
        ap = (r.get("asset") or {}).get("proxy") or {}
        check(ap.get("host") == "devproxy" and ap.get("auth_configured") is True and DEV_PROXY_PASS not in json.dumps(r),
              f"admin review asset proxy: {ap}")
    ls, _ = wait_listings_listed(A, adm, lids, "proxy", op="e2e 审核通过（出站代理）")
    for l in ls:
        a = next(x for x in assets.values() if x["listing"] == l["id"])
        a["short_code"] = l["short_code"]
        # 反代地址的槽位段带路由版本号（f<proxy_rev>），egress 按它精确命中路由
        want = re.compile(r"^http://egress:4751/x/" + re.escape(a["asset"]) + r"/f\d+/v1$")
        dep = wait_until(lambda: (lambda d: d if d and want.match(d["litellm_params"].get("api_base") or "") else None)(engine_deployment(l["id"])),
                         timeout=60, what=f"deployment api_base {want.pattern}")
        a["api_base"] = dep["litellm_params"]["api_base"]

    # 2) 买家调用（指定挂牌，非流式 + 流式）：经 egress 反代与 devproxy。
    #    发现任务与新挂牌验真也走 f 槽位、经同一个代理，所以 egress 日志只看买家调用开始之后的（docker logs --since 精确到秒，先等过这一秒）
    msg = [{"role": "user", "content": "出站代理 e2e：请用一句话回答。"}]
    calls = {}
    time.sleep(1.1)
    t_calls = utc_now()
    for proto, a in assets.items():
        pinned = f"{a['model']}@{a['short_code']}"
        st, body, text, h = wait_until(lambda: (lambda r: r if r[0] == 200 else None)(
            gw(key, "POST", "/v1/chat/completions", {"model": pinned, "messages": msg})), timeout=60, interval=2, what=f"call via {proto} proxy")
        st2, _, text2, _ = gw(key, "POST", "/v1/chat/completions", {"model": pinned, "messages": msg, "stream": True})
        check(st2 == 200 and "[DONE]" in text2, f"stream via {proto} proxy: {st2} {text2[:300]}")
        calls[proto] = h.get("X-ST-Request-Id")
    time.sleep(1)
    plog = devproxy_log()[log0:]
    for proto in ("http", "socks5"):
        # devproxy 只在新建隧道时记一行；egress 的连接池会复用验真时建好的隧道，所以买家调用期间未必有新记录。
        # devproxy 这里只证明本步骤里这个代理被带账号用过；买家调用经过它由下面 egress 的访问日志（每个请求一行，记脱敏的代理）证明。
        hits = [x for x in plog if x.get("proto") == proto and x.get("target") == "mockupstream:9443" and x.get("auth_ok") and x.get("result") == "ok"]
        check(hits, f"devproxy saw no {proto} connection to mockupstream:9443: {plog[-10:]}")
        lines = egress_reverse_lines(assets[proto]["asset"], t_calls)
        want_proxy = {"http": "http://devproxy:3128 (auth)", "socks5": "socks5://devproxy:1080 (auth)"}[proto]
        ok200 = [1 for sl, px, stt in lines if sl == "f" and px == want_proxy and stt == "200"]
        # 每个挂牌至少两次买家调用（非流式 + 流式），都应在 egress 留下 f 槽位 200
        check(len(ok200) >= 2, f"egress f-slot 200 via {want_proxy} during buyer calls: {len(ok200)} {lines[-6:]}")
    check(any(x.get("auth_ok") is False for x in plog), "devproxy did not record the wrong-password attempt")
    out["devproxy"] = sorted({(x.get("proto"), x.get("target"), x.get("result")) for x in plog})
    # 资产详情：代理信息、近 24 小时失败统计（错误密码那个资产单独计，这两个资产为 0）；不回显凭证
    ad = A.get(f"/api/console/sell/assets/{assets['http']['asset']}")
    check((ad.get("proxy") or {}).get("scheme") == "http" and DEV_PROXY_PASS not in json.dumps(ad), f"asset detail proxy: {ad.get('proxy')}")

    # 3) 在售换代理：http → https（待生效 + 快速验真）；验真期间正式流量照常走原代理
    ha = assets["http"]
    t_change = utc_now()
    ch = A.put(f"/api/console/sell/assets/{ha['asset']}/proxy",
               {"proxy": {"scheme": "https", "host": "devproxy", "port": 3129, "username": DEV_PROXY_USER, "password": DEV_PROXY_PASS}})
    check(ch.get("mode") == "pending" and (ch.get("proxy") or {}).get("scheme") == "https" and ch.get("review_ids"), f"change proxy: {ch}")
    pend = A.get(f"/api/console/sell/assets/{ha['asset']}").get("pending_change") or {}
    check(pend.get("kind") == "proxy_change" and (pend.get("proxy") or {}).get("scheme") == "https", f"pending_change {pend}")
    during, applied = [], None
    t0 = time.time()
    while time.time() - t0 < 600:
        a = A.get(f"/api/console/sell/assets/{ha['asset']}")
        if a.get("pending_change") is None:
            applied = a
            break
        st, body, text, h = gw(key, "POST", "/v1/chat/completions", {"model": f"{ha['model']}@{ha['short_code']}", "messages": msg})
        during.append(st)
        time.sleep(2)
    check(applied is not None, "proxy change still pending after 600s")
    check(during and all(x == 200 for x in during), f"formal traffic during verification: {during}")
    check((applied.get("proxy") or {}).get("scheme") == "https", f"proxy change not applied (verification failed?): {applied.get('proxy')}")
    lines = egress_reverse_lines(ha["asset"], t_change)
    check(any(sl == "p" and px == "https://devproxy:3129 (auth)" and stt == "200" for sl, px, stt in lines),
          f"verification did not go through the new proxy (p slot): {sorted(set(lines))}")
    check(any(sl == "f" and px == "http://devproxy:3128 (auth)" and stt == "200" for sl, px, stt in lines),
          f"formal traffic did not stay on the old proxy during verification: {sorted(set(lines))}")
    # 通过后正式流量切到新代理（egress 路由缓存最多旧 15 秒）
    t_after = utc_now()

    def via_new():
        st, body, text, h = gw(key, "POST", "/v1/chat/completions", {"model": f"{ha['model']}@{ha['short_code']}", "messages": msg})
        check(st == 200, f"call after proxy change {st}: {text[:300]}")
        return any(sl == "f" and px == "https://devproxy:3129 (auth)" and stt == "200" for sl, px, stt in egress_reverse_lines(ha["asset"], t_after))
    wait_until(via_new, timeout=60, interval=3, what="formal traffic via the new https proxy")
    check(any(x.get("proto") == "https" and x.get("result") == "ok" for x in devproxy_log()[log0:]), "devproxy saw no https proxy connection")
    out["change"] = {"during_calls": len(during), "lines": sorted(set(lines))}

    # 4) 去掉代理：草稿资产直接生效并重新检测（不经代理、走 CONNECT 隧道）；在售资产写待生效（proxy_cleared）走快速验真
    r, task = proxy_probe(A, "e2e 代理中转 草稿去掉代理", {"scheme": "socks5", "host": "devproxy", "port": 1080,
                                                     "username": DEV_PROXY_USER, "password": DEV_PROXY_PASS})
    did = r["asset_id"]
    clr = A.put(f"/api/console/sell/assets/{did}/proxy", {"proxy": None})
    check(clr.get("mode") == "direct" and clr.get("proxy") is None and clr.get("proxy_cleared") is True and clr.get("task_id"), f"clear draft proxy: {clr}")
    check(A.get(f"/api/console/sell/assets/{did}").get("proxy") is None, "draft proxy not cleared")
    sa = assets["socks5"]
    st, clr2 = A.req("PUT", f"/api/console/sell/assets/{sa['asset']}/proxy", {"proxy": None})
    check(st == 200 and clr2.get("mode") == "pending" and clr2.get("proxy_cleared") is True, f"clear live proxy: {st} {clr2}")
    pend = A.get(f"/api/console/sell/assets/{sa['asset']}").get("pending_change") or {}
    check(pend.get("kind") == "proxy_change" and pend.get("proxy_cleared") is True, f"pending clear: {pend}")
    during2, done = [], None
    t0 = time.time()
    while time.time() - t0 < 600:
        a = A.get(f"/api/console/sell/assets/{sa['asset']}")
        if a.get("pending_change") is None:
            done = a
            break
        st, body, text, h = gw(key, "POST", "/v1/chat/completions", {"model": f"{sa['model']}@{sa['short_code']}", "messages": msg})
        during2.append(st)
        time.sleep(2)
    check(done is not None, "proxy clear still pending after 600s")
    check(all(x == 200 for x in during2), f"formal traffic during clear verification: {during2}")
    # 开发 compose 的 LiteLLM 信任开发 CA（SSL_CERT_FILE），去掉代理后直连 https://mockupstream:9443 的快速验真应通过：只接受「去掉成功」
    check(done.get("proxy") is None, f"live proxy clear was not applied (verification failed?): proxy={done.get('proxy')} "
                                     f"pending={done.get('pending_change')}")
    dep = wait_until(lambda: (lambda d: d if d and d["litellm_params"].get("api_base") == MOCK_TLS_IN_DOCKER else None)(
        engine_deployment(sa["listing"])), timeout=60, what="deployment api_base back to upstream")
    # 去掉之后买家调用照常（LiteLLM 多进程切换期间旧地址仍有过渡期路由，不会 404）
    after2 = []
    for _ in range(5):
        st, body, text, h = gw(key, "POST", "/v1/chat/completions", {"model": f"{sa['model']}@{sa['short_code']}", "messages": msg})
        after2.append(st)
        time.sleep(1)
    check(all(x == 200 for x in after2), f"formal traffic after proxy cleared: {after2}")
    out["clear_live"] = {"result": "cleared", "api_base": dep["litellm_params"]["api_base"], "during_calls": len(during2), "after_calls": after2}
    out["assets"] = {k: (v["asset"], v["short_code"]) for k, v in assets.items()}
    return out


# ---------------------------------------------------------------- i. 自营集中采购
PO_STAFF_FILE = os.path.join(RUN_DIR, "po_staff.json")        # 本场景建的后台测试账号（运营、财务）与改过的密码，0600；浏览器抽查用
PO_BROWSE_FILE = os.path.join(RUN_DIR, "po_browse.json")      # 浏览器抽查要看的采购单、供应商手机号（测试数据）
PO_COST = {"price_in_micros_per_m": 5_000_000, "price_out_micros_per_m": 20_000_000}   # 采购价 5 / 20 元每百万（缓存价缺省 = 输入价）
PO_SALE = {"price_in_micros_per_m": 10_000_000, "price_out_micros_per_m": 40_000_000}  # 上线售价 = 供应商 gpt-4o 开放挂牌价（非独家下限）


def pg_exec(sql):
    subprocess.run(["psql", ENV["ST_DB_URL"], "-qAtc", sql], check=True, stdout=subprocess.DEVNULL)


def staff_client(adm, username, role, display):
    """后台测试账号（运营、财务）：没有就建，有就重置密码；登录后改成本轮随机密码（首次登录须改密），记到 PO_STAFF_FILE。"""
    row = next((s for s in items(adm.get(f"/api/admin/staff?keyword={username}&page_size=50")) if s.get("username") == username), None)
    if row:
        if row.get("status") != "active":
            adm.patch(f"/api/admin/staff/{row['id']}", {"status": "active", "reason": "e2e 联调测试账号恢复启用"})
        r = adm.patch(f"/api/admin/staff/{row['id']}", {"reset_password": True, "reason": "e2e 联调测试账号重置密码"})
    else:
        r = adm.post("/api/admin/staff", {"username": username, "display_name": display, "role": role})
    pw0 = r["initial_password"]
    c = Client(admin=True)
    c.post("/api/admin/auth/login", {"username": username, "password": pw0}, expect=200)
    pw = "E2ePo" + secrets.token_hex(6) + "9a"
    c.post("/api/admin/auth/password", {"current_password": pw0, "new_password": pw}, expect=200)
    me = c.get("/api/admin/auth/me")
    c.staff_id = me.get("id") or (me.get("staff") or {}).get("id")
    check(not me.get("must_change_password") and not (me.get("staff") or {}).get("must_change_password"), f"{username} still must change password: {me}")
    creds = {}
    try:
        creds = json.load(open(PO_STAFF_FILE))
    except Exception:
        pass
    creds[username] = {"role": role, "password": pw}
    with open(PO_STAFF_FILE, "w") as f:
        json.dump(creds, f)
    os.chmod(PO_STAFF_FILE, 0o600)
    return c


ID_ALPH = "0123456789abcdefghjkmnpqrstvwxyz"   # platform/ids：Crockford base32，13 位定长


def ext_id(kind, n):
    u, out = int(n), []
    for _ in range(13):
        out.append(ID_ALPH[u & 31])
        u >>= 5
    return kind + "_" + "".join(reversed(out))


def db_id(ext):
    u = 0
    for ch in ext.split("_", 1)[1].lower():
        u = u * 32 + ID_ALPH.index(ch)
    return u


def ensure_platform_seller(adm):
    """平台内部卖家（seller_profiles.is_self_operated）。系统设置 po_platform_seller 指定的优先；为空时取唯一的自营卖家。
    开发库没有（或不唯一）就建一个：注册 → 企业实名 → 签卖家协议，再把 is_self_operated 置 true（生产由运维建平台账号时设置，
    没有业务接口；这里直接写库，等同种子数据），不唯一时写进系统设置。返回库里的用户 ID（字符串）。"""
    cur = {s["key"]: s["value"] for s in items(adm.get("/api/admin/settings"))}.get("po_platform_seller") or ""
    if cur:
        row = pg1("SELECT user_id FROM seller_profiles WHERE is_self_operated AND user_id = %s", db_id(cur))
        if row:
            return row[0]
    rows = pg("SELECT user_id FROM seller_profiles WHERE is_self_operated ORDER BY user_id")
    if not cur and len(rows) == 1:
        return rows[0][0]
    P = register(rand_phone())
    open_seller(P, adm)
    pg_exec(f"UPDATE seller_profiles SET is_self_operated = true WHERE user_id = (SELECT id FROM users WHERE phone = '{P.phone}')")
    if rows or cur:
        put_settings(adm, {"po_platform_seller": P.uid}, "e2e：平台采购挂牌的主体（平台内部卖家）")
        time.sleep(SETTINGS_TTL)
    return pg1("SELECT id FROM users WHERE phone = %s", P.phone)[0]


def ensure_corporate_payout(A, adm):
    """供应商须有已验证的对公收款账户（第 e 步已建；单独跑时补建）。"""
    for p in items(A.get("/api/console/sell/payout-accounts")):
        if p.get("usable") and p.get("account_kind") == "corporate":
            return p["id"]
    org = A.get("/api/console/account/kyc")["latest"]["real_name"]
    # T-S10：户名预检给出实名主体；户名不一致 400；保存即提交核验（同一事务记审计，不用再点「提交核验」）
    eh = A.get("/api/console/sell/payout-accounts/expected-holder")
    check(eh["holder_name"] == org and eh["account_kind"] == "corporate", f"expected holder {eh}")
    A.sensitive_consent("payout")  # 提交前先记单独同意（服务端校验）
    A.post("/api/console/sell/payout-accounts", {"holder_name": org + "分公司", "account_no": "62220000000000001", "bank_name": "招商银行北京分行",
                                                 "account_kind": "corporate"}, expect=400)
    pa = A.post("/api/console/sell/payout-accounts", {"holder_name": org, "account_no": "6222" + "".join(random.choice(string.digits) for _ in range(15)),
                                                      "bank_name": "招商银行北京分行", "account_kind": "corporate", "is_default": True})
    check(pg1("SELECT count(*) FROM audit_logs WHERE action = 'payout_account.verify_submit' AND object_id = %s", pa["id"])[0] == "1", "payout auto submit audit")
    adm.post(f"/api/admin/payout-accounts/{pa['id']}/verify", {"result": "verified", "method": "voucher", "note": "e2e 核验"})
    return pa["id"]


def cleanup_previous_pos(adm):
    """以前几轮 e2e 没走完的采购单（备注以「e2e 自营集中采购」开头）：能终止的终止、能取消的取消，结清状态的登记退款，免得挂牌与预留留在库里。"""
    n = 0
    for page in range(1, 20):
        ls = items(adm.get(f"/api/admin/purchase-orders?page_size=100&page={page}"))
        for x in ls:
            if x["status"] in ("closed", "terminated", "canceled") and x["prepay_balance_micros"] == 0:
                continue
            d = adm.get(f"/api/admin/purchase-orders/{x['id']}")
            if not (d.get("remark") or "").startswith("e2e 自营集中采购"):
                continue
            # 后付月结（第 j 步）没有预付，执行中也要终止
            if d["status"] in ("paying", "going_live", "active", "exhausted") and (d["prepay_paid_micros"] > 0 or d.get("payment_terms") == "postpay_monthly"):
                adm.req("POST", f"/api/admin/purchase-orders/{x['id']}/terminate", {"reason": "e2e 清理上一轮未走完的采购单"})
            elif d["status"] in ("draft", "approving", "supplier_confirming", "paying"):
                adm.req("POST", f"/api/admin/purchase-orders/{x['id']}/cancel", {"reason": "e2e 清理上一轮未走完的采购单"})
            n += 1
        if len(ls) < 100:
            break
    return n


def pay_deposits(fin, pid, register_pay):
    """第二步：签署后有「收取履约保证金」批次（中转类挂牌、全额预付超阈值）时先登记到账，否则预付登记 409。"""
    for p in fin.get(f"/api/admin/purchase-orders/{pid}").get("payments", []):
        if p["kind"] == "deposit_in" and p["status"] == "due":
            register_pay(p["id"], "e2e 收取履约保证金")


def iso(t):
    return t.strftime("%Y-%m-%dT%H:%M:%SZ")


def parse_ts(s):
    import datetime as dt
    m = re.match(r"^(\d{4}-\d\d-\d\dT\d\d:\d\d:\d\d)(\.\d+)?(Z|[+-]\d\d:\d\d)$", s)
    frac = (m.group(2) or ".0")[:7]
    return dt.datetime.fromisoformat(m.group(1) + frac + ("+00:00" if m.group(3) == "Z" else m.group(3)))


def stmt_pay(fin, s):
    """登记或确认专票的同一事务已由系统生成付款批次（审计 actor=系统）；没生成的（开关关、超应付余额）再手点「生成付款」。"""
    if s.get("payment_id"):
        check(pg1("SELECT count(*) FROM audit_logs WHERE action = 'po_statement.pay' AND object_id = %s AND auto_rule = 'po_statement.auto_payment' AND actor_type = 3",
                  s["id"])[0] == "1", f"auto payment audit {s['id']}")
        return s
    return fin.post(f"/api/admin/po-statements/{s['id']}/pay", {})


def po_db_id(po_no):
    return pg1("SELECT id FROM purchase_orders WHERE po_no = %s", po_no)[0]


def po_check_invariants(po_no):
    """方案 7.3 不变式（与 procurement.invariants 同口径）：余额公式两套、台账两套、用量记录采购成本 = 台账抵扣 + 应付、服务费为 0、逐条按采购价重算。"""
    pid = po_db_id(po_no)
    r = pg1("""SELECT p.prepay_paid - p.consumed - p.payable_offset - p.refunded - p.forfeited + p.recovered + p.prepay_round_off - p.refund_overdue = p.prepay_balance,
                      p.payable_total - p.payable_offset - p.payable_settled - p.payable_deducted + p.payable_round_off + p.payable_stmt_recovery = p.payable_balance,
                      COALESCE((SELECT sum(amount) FROM po_ledger WHERE po_id = p.id), 0) = p.prepay_balance,
                      COALESCE((SELECT sum(payable_delta) FROM po_ledger WHERE po_id = p.id), 0) = p.payable_balance,
                      COALESCE((SELECT sum(-amount) FROM po_ledger WHERE po_id = p.id AND kind = 2), 0)
                        + COALESCE((SELECT sum(payable_delta) FROM po_ledger WHERE po_id = p.id AND kind IN (3, 4)), 0)
                        = COALESCE((SELECT sum(u.po_cost) FROM usage_records u JOIN purchase_order_items i ON i.id = u.po_item_id WHERE i.po_id = p.id), 0),
                      (SELECT count(*) FROM usage_records u JOIN purchase_order_items i ON i.id = u.po_item_id WHERE i.po_id = p.id AND u.platform_fee <> 0),
                      (SELECT count(*) FROM usage_records u JOIN listings l ON l.id = u.listing_id JOIN purchase_order_items i ON i.id = l.po_item_id
                        WHERE i.po_id = p.id AND u.billing_state IN (1, 4) AND (u.po_item_id IS NULL OR u.po_cost IS NULL))
               FROM purchase_orders p WHERE p.id = %s""", pid)
    names = ["prepay_balance_formula", "payable_balance_formula", "prepay_balance_ledger", "payable_balance_ledger", "cost_records_vs_ledger"]
    bad = [n for n, v in zip(names, r[:5]) if v != "t"]
    if int(r[5]):
        bad.append(f"service_fee_nonzero:{r[5]}")
    if int(r[6]):
        bad.append(f"records_without_cost:{r[6]}")
    for row in pg("""SELECT u.litellm_call_id, u.in_tokens, u.out_tokens, u.cache_read_tokens, u.cache_write_tokens, u.po_cost,
                            i.cost_in, i.cost_out, i.cost_cache_read, i.cost_cache_write
                       FROM usage_records u JOIN purchase_order_items i ON i.id = u.po_item_id WHERE i.po_id = %s""", pid):
        want = cost_of({"in": int(row[1]), "out": int(row[2]), "cr": int(row[3]), "cw": int(row[4])},
                       {"price_in_micros_per_m": int(row[6]), "price_out_micros_per_m": int(row[7]),
                        "price_cache_read_micros_per_m": int(row[8]), "price_cache_write_micros_per_m": int(row[9])})
        if want != int(row[5]):
            bad.append(f"recalc:{row[0]}:{row[5]}!={want}")
    # 第 12 条（A120，与 procurement.supplierInvoiceInvariants 同口径）：
    # 已确认上传恰好对应一张已开票/已付款的单且号码、金额一致；单子指向的上传是已确认的；待核对上传只挂在已确认的单上；号码不能用两次
    r = pg1("""SELECT
        (SELECT count(*) FROM po_supplier_invoices i WHERE i.po_id = %(p)s AND i.status = 2 AND 1 <> (SELECT count(*) FROM po_statements st
           WHERE st.supplier_invoice_id = i.id AND st.status IN (4, 5) AND st.invoice_no = i.invoice_number
             AND st.invoice_amount = i.total AND st.net_payable = i.total)),
        (SELECT count(*) FROM po_statements st WHERE st.po_id = %(p)s AND st.supplier_invoice_id IS NOT NULL
           AND NOT EXISTS (SELECT 1 FROM po_supplier_invoices i WHERE i.id = st.supplier_invoice_id AND i.status = 2 AND i.statement_id = st.id)),
        (SELECT count(*) FROM po_supplier_invoices i JOIN po_statements st ON st.id = i.statement_id WHERE i.po_id = %(p)s AND i.status = 1 AND st.status <> 3),
        (SELECT count(*) FROM po_statements a WHERE a.po_id = %(p)s AND a.status IN (4, 5) AND a.invoice_no IS NOT NULL AND EXISTS (
           SELECT 1 FROM po_statements b WHERE b.id <> a.id AND b.status IN (4, 5) AND b.invoice_no = a.invoice_no
             AND NOT (a.supplier_invoice_id IS NOT NULL AND b.supplier_invoice_id IS NOT NULL
                      AND (SELECT invoice_code FROM po_supplier_invoices WHERE id = a.supplier_invoice_id)
                          IS DISTINCT FROM (SELECT invoice_code FROM po_supplier_invoices WHERE id = b.supplier_invoice_id))))""".replace("%(p)s", "%s"), pid, pid, pid, pid)
    for n, v in zip(["supplier_invoice_vs_statement", "statement_invoice_ref_bad", "pending_invoice_on_closed_statement", "invoice_no_reused"], r):
        if int(v):
            bad.append(f"{n}:{v}")
    check(not bad, f"PO {po_no} invariants failed: {bad}")
    return True


@step("i. 自营集中采购：运营发起（分批预付）→ 财务复核 → 供应商签署 → 登记首批付款 → 平台采购挂牌上线 → 买家调用（含流式、只用自营）→ "
      "按平台计量 × 采购价抵扣、不变式 → 触发下一批 → 用完暂停与穿透 → 续付恢复 → 到期顺延 → 结清退还；独家暂停开放挂牌、售价下限校验")
def step_i():
    A, B, adm = CTX["A"], CTX["B"], CTX["admin"]
    tag = secrets.token_hex(2).upper()
    ops = staff_client(adm, "e2e-po-ops", "ops", "e2e 采购运营")
    fin = staff_client(adm, "e2e-po-fin", "finance", "e2e 采购财务")
    plat = ensure_platform_seller(adm)
    cleanup_previous_pos(adm)
    ensure_corporate_payout(A, adm)
    L = CTX["listings"]
    out = {"platform_seller_db_id": plat, "b3s": b3s_procurement(ops)}

    # 0) 采购工作台：A 的 gpt-4o（资产 1）与 claude-sonnet-4（资产 2）开放挂牌都是候选
    def cand(sc):
        rows = items(ops.get(f"/api/admin/procurement/candidates?q={sc}&page_size=20"))
        return next((x for x in rows if x["short_code"] == sc), None)
    c41 = wait_until(lambda: cand(L["gpt-4o"]["short_code"]), timeout=30, what="gpt-4o candidate")
    ccl = wait_until(lambda: cand(L["claude-sonnet-4"]["short_code"]), timeout=30, what="claude candidate")
    check(c41["seller"]["id"] == A.uid and c41["has_payout_account"] and not c41["live_po_id"], f"candidate: {c41}")
    check(c41["price"]["in_micros_per_m"] == PO_SALE["price_in_micros_per_m"], f"open price changed? {c41['price']}")
    # 未消耗预付上限：近 30 天这些挂牌有成交时 = 日均 × 30，太小就临时调大天数（结束恢复）
    daily = c41["gross_30d_micros"] // 30
    old_settings = None
    if daily > 0 and daily * 30 < 300_000:
        old_settings = put_settings(adm, {"po_prepay_days": 36500}, "e2e：放宽未消耗预付上限天数")
        time.sleep(SETTINGS_TTL)
    try:
        r = _step_i(A, B, adm, ops, fin, L, c41, ccl, tag, out)
    finally:
        if old_settings:
            put_settings(adm, old_settings, "e2e 恢复")
        try:
            B.put("/api/console/buy/routing", {"self_only": False})
        except Exception:
            pass
    return r


def _step_i(A, B, adm, ops, fin, L, c41, ccl, tag, out):
    import datetime as dt
    now = dt.datetime.now(dt.timezone.utc)
    today = now.astimezone(dt.timezone(dt.timedelta(hours=8))).date().isoformat()
    rpm, tpm = c41["rpm_limit"], c41["tpm_limit"]
    res_rpm, res_tpm = max(1, rpm // 3), max(1, tpm * 3 // 5)
    item = {"source_listing_id": c41["listing_id"], "cost_in_micros_per_m": PO_COST["price_in_micros_per_m"],
            "cost_out_micros_per_m": PO_COST["price_out_micros_per_m"], "reserved_rpm": res_rpm, "reserved_tpm": res_tpm, "exclusive": False}
    base = {"supplier_id": A.uid, "supplier_type": "service_provider", "payment_terms": "prepay_tranche", "prepay_total_micros": 300_000,
            "tranche_amount_micros": 150_000, "valid_from": iso(now), "valid_to": iso(now + dt.timedelta(days=30)),
            "unused_policy": "extend_then_refund", "quality_terms": "e2e：成功率不低于 95%", "data_terms": {"retention": "none", "training": False},
            "remark": "e2e 自营集中采购 " + tag}

    # 1) 售价校验（方案 6.2）：低于供应商开放挂牌价（非独家默认下限）、低于采购价、高于限价上限 → 400
    def bad_sale(sale_in, sale_out, why):
        st, b = ops.req("POST", "/api/admin/purchase-orders", {**base, "items": [{**item, "sale_in_micros_per_m": sale_in, "sale_out_micros_per_m": sale_out}]})
        check(st == 400, f"sale {why} accepted: {st} {str(b)[:300]}")
        return (b.get("error") or {}).get("message") if isinstance(b, dict) else str(b)
    floor = {"below_open_price": bad_sale(8_000_000, 32_000_000, "below open price"),
             "below_cost": bad_sale(4_000_000, 40_000_000, "below cost"),
             "above_cap": bad_sale(30_000_000, 120_000_000, "above cap")}
    check("开放挂牌价" in floor["below_open_price"] and "采购价" in floor["below_cost"] and "限价" in floor["above_cap"], f"sale floor messages: {floor}")
    out["sale_floor"] = floor

    # 2) 运营发起草稿 → 提交 → 财务复核（复核人 ≠ 发起人）→ 待供应商确认
    po = ops.post("/api/admin/purchase-orders", {**base, "items": [{**item, "sale_in_micros_per_m": PO_SALE["price_in_micros_per_m"],
                                                                    "sale_out_micros_per_m": PO_SALE["price_out_micros_per_m"]}]})
    pid, po_no = po["id"], po["po_no"]
    check(po["status"] == "draft" and po["payment_terms"] == "prepay_tranche" and len(po["items"]) == 1, f"draft: {json.dumps(po, ensure_ascii=False)[:600]}")
    po = ops.post(f"/api/admin/purchase-orders/{pid}/submit")
    check(po["status"] == "approving" and po["needs_super"] is False, f"submit: {po['status']} needs_super={po.get('needs_super')}")
    st, b = ops.req("POST", f"/api/admin/purchase-orders/{pid}/review", {"approve": True, "note": "self"})
    check(st == 403, f"operator reviewing own PO: {st} {str(b)[:200]}")
    todo = items(fin.get("/api/admin/purchase-orders?todo=review&page_size=100"))
    check(any(x["id"] == pid for x in todo), "PO not in finance review todo")
    po = fin.post(f"/api/admin/purchase-orders/{pid}/review", {"approve": True, "note": "e2e 财务复核通过"})
    check(po["status"] == "supplier_confirming" and po["payout_account"] and po["confirm_deadline"], f"review: {po['status']} {po.get('payout_account')}")

    # 3) 供应商在卖家中心核对并签署当前《平台采购协议》（版本入库），同意展示「供货：XX · 类型」
    sl = items(A.get("/api/console/sell/purchase-orders?tab=pending"))
    check(any(x["id"] == pid for x in sl), f"seller pending list: {sl}")
    sd = A.get(f"/api/console/sell/purchase-orders/{pid}")
    check(sd["current_agreement"] and "sale" not in sd["items"][0] and "sale_gross_micros" not in sd and "remark" not in sd,
          f"seller view leaks sale price / internal fields or lacks agreement: {json.dumps(sd, ensure_ascii=False)[:800]}")
    check(sd["items"][0]["cost"]["in_micros_per_m"] == PO_COST["price_in_micros_per_m"], f"seller sees cost {sd['items'][0]['cost']}")
    disp = "e2e 供货方" + tag
    sd = A.post(f"/api/console/sell/purchase-orders/{pid}/confirm", {"agreement_id": sd["current_agreement"]["id"], "display_consent": True,
                                                                     "display_name": disp})
    check(sd["status"] == "paying" and sd["agreement"]["version"] == sd["current_agreement"]["version"], f"confirm: {sd['status']} {sd.get('agreement')}")
    sig = pg1("SELECT count(*) FROM agreement_signatures s JOIN agreements a ON a.id = s.agreement_id WHERE a.kind = 4 AND s.user_id = "
              "(SELECT id FROM users WHERE phone = %s)", A.phone)
    check(int(sig[0]) >= 1, "agreement signature not recorded")
    po = ops.get(f"/api/admin/purchase-orders/{pid}")
    pays = [p for p in po["payments"] if p["kind"] == "prepay"]
    check([(p["batch_no"], p["amount_micros"], p["status"]) for p in pays] == [(1, 150_000, "due"), (2, 150_000, "planned")], f"tranches: {pays}")

    # 4) 财务登记首批付款（流水号、凭证）→ 上线验真（复用来源挂牌验真结果）→ 平台采购挂牌上架 → 执行中
    def register_pay(pay_id, note):
        return fin.post(f"/api/admin/po-payments/{pay_id}/register", {"bank_ref": "E2EPO" + secrets.token_hex(5).upper(),
                                                                       "voucher_key": "po_voucher/e2e/" + secrets.token_hex(6) + ".png",
                                                                       "paid_on": today, "note": note})
    pay_deposits(fin, pid, register_pay)   # 第二步：中转类挂牌要先收履约保证金
    # 保证金到账后首批预付进「银行文件 › 待付款」，用途单号 = 采购单号-1，可以导出代发文件（这里仍手工登记，导出到登记的全流程在 e、q）
    bp = next((x for x in fin.get("/api/admin/bank-files/payables")["items"] if x["id"] == pays[0]["id"]), None)
    check(bp and bp["exportable"] and bp["ref_no"].endswith("-1") and bp["label"] == "采购预付", f"bank payable for prepay {bp}")
    pr = register_pay(pays[0]["id"], "e2e 第 1 批预付")
    check(pr["status"] == "done" and pr["bank_ref"], f"register: {pr}")
    po = wait_until(lambda: (lambda d: d if d["status"] == "active" else None)(ops.get(f"/api/admin/purchase-orders/{pid}")),
                    timeout=300, interval=3, what="PO active (platform listing listed)")
    it = po["items"][0]
    check(it["platform_listing_status"] == "listed" and it["platform_short_code"], f"platform listing: {it}")
    psc = it["platform_short_code"]
    plid = int(pg1("SELECT id FROM listings WHERE short_code = %s", psc)[0])
    prow = pg1("SELECT seller_id, asset_id, po_item_id, rpm_limit, tpm_limit FROM listings WHERE id = %s", plid)
    src = pg1("SELECT asset_id, id FROM listings WHERE short_code = %s", L["gpt-4o"]["short_code"])
    check(prow[0] == str(out["platform_seller_db_id"]) and prow[1] == src[0] and prow[2] and int(prow[3]) == res_rpm and int(prow[4]) == res_tpm,
          f"platform listing row {prow} (want seller {out['platform_seller_db_id']}, asset {src[0]}, rpm {res_rpm}, tpm {res_tpm})")
    item_db = int(prow[2])
    # 限速按预留拆分：供应商开放挂牌写进引擎的 rpm / tpm = 声明值 − 预留量，平台采购挂牌 = 预留量
    dep_open = wait_until(lambda: (lambda d: d if d and d["litellm_params"].get("rpm") == rpm - res_rpm else None)(engine_deployment(L["gpt-4o"]["id"])),
                          timeout=120, interval=2, what="open listing rpm minus reserve")
    check(dep_open["litellm_params"].get("tpm") == tpm - res_tpm, f"open listing tpm {dep_open['litellm_params'].get('tpm')}")
    dep_po = engine_deployment(it["platform_listing_id"])
    check(dep_po and dep_po["litellm_params"].get("rpm") == res_rpm and dep_po["litellm_params"].get("tpm") == res_tpm, f"platform deployment {dep_po and dep_po['litellm_params']}")
    out["po1"] = {"id": pid, "po_no": po_no, "platform_listing": psc, "engine": {"open_rpm": dep_open["litellm_params"].get("rpm"), "po_rpm": res_rpm}}

    # 5) 买家端：自营、供货方展示、不展示供应商资产名
    def qrow():
        return next((x for x in items(Client().get("/api/market/models/gpt-4o/quotes")) if x.get("short_code") == psc), None)
    q = wait_until(qrow, timeout=90, interval=3, what="platform listing quote")
    check(q.get("self_operated") is True and q.get("supplier") == {"name": disp, "type": "service_provider"} and "e2e" not in (q.get("asset_name") or ""),
          f"quote: {json.dumps(q, ensure_ascii=False)[:600]}")
    out["quote_supplier"] = q["supplier"]

    # 6) 买家调用：指定平台采购挂牌（非流式、流式）；「只用自营挂牌」后按模型名调用只走自营；没有自营挂牌的模型直接失败
    key = CTX["B_key"]
    msg = [{"role": "user", "content": "自营集中采购 e2e：请用一句话回答。"}]
    w0 = wallet(B)
    rids, po_rids = [], []

    def call(model, stream=False, content=None):
        body = {"model": model, "messages": [{"role": "user", "content": content}] if content else msg}
        if stream:
            body.update({"stream": True, "stream_options": {"include_usage": True}})
        st, b, text, h = gw(key, "POST", "/v1/chat/completions", body, timeout=180)
        if st == 200:
            rids.append(h.get("X-ST-Request-Id"))
        return st, b, text, h
    st, b, text, h = wait_until(lambda: (lambda r: r if r[0] == 200 else None)(call(f"gpt-4o@{psc}")), timeout=60, interval=2, what="pinned platform call")
    check(b.get("model") == "gpt-4o" and "lst_" not in text, f"pinned platform response: {text[:300]}")
    po_rids.append(rids[-1])
    st, b, text, h = call(f"gpt-4o@{psc}", stream=True)
    check(st == 200 and "[DONE]" in text and any(d.get("usage") for _, d in sse_events(text)), f"pinned platform stream: {st} {text[:300]}")
    po_rids.append(rids[-1])
    rt = B.put("/api/console/buy/routing", {"self_only": True})
    check(rt.get("self_only") is True, f"routing self_only: {rt}")

    def smart_self():
        st, b, text, h = call("gpt-4o")
        check(st == 200, f"smart call with self_only: {st} {text[:300]}")
        rid = rids[-1]
        row = wait_until(lambda: usage_rows([rid]).get(rid), timeout=60, what="smart call billed")
        return rid if int(row["listing"]) == plid else None
    po_rids.append(wait_until(smart_self, timeout=120, interval=3, what="self_only routes to platform listing"))
    st, b, text, h = call("glm-4-plus")
    check(st == 503 and isinstance(b, dict), f"self_only on a model without self listings: {st} {text[:300]}")
    B.put("/api/console/buy/routing", {"self_only": False})
    out["self_only_error"] = (b.get("error") or {}).get("code")

    def po_usage(rid_list):
        rows = pg("SELECT litellm_call_id, listing_id, po_item_id, po_cost, buyer_cost, platform_fee, in_tokens, out_tokens, cache_read_tokens, "
                  "cache_write_tokens FROM usage_records WHERE litellm_call_id IN (" + ",".join("'" + r + "'" for r in rid_list) + ")")
        return {r[0]: r for r in rows}

    def check_po_rows(rid_list):
        rows = wait_until(lambda: (lambda r: r if len(r) == len(rid_list) else None)(po_usage(rid_list)), timeout=60, what="platform usage billed")
        tot_cost = 0
        for rid in rid_list:
            r = rows[rid]
            tk = {"in": int(r[6]), "out": int(r[7]), "cr": int(r[8]), "cw": int(r[9])}
            check(int(r[1]) == plid and r[2] and int(r[2]) == item_db, f"{rid} billed to {r[1]} item {r[2]}")
            check(int(r[3]) == cost_of(tk, PO_COST), f"{rid} po_cost {r[3]} want {cost_of(tk, PO_COST)} (platform tokens {tk})")
            check(int(r[4]) == cost_of(tk, price_at(rid)) and int(r[5]) == 0, f"{rid} buyer_cost {r[4]} fee {r[5]}")
            tot_cost += int(r[3])
        return tot_cost
    cost_small = check_po_rows(po_rids)
    # 买家余额 = 全部成功调用（含「只用自营」生效前分到别家的）的扣费之和
    all_rows = wait_until(lambda: (lambda r: r if len(r) == len(rids) else None)(usage_rows(rids)), timeout=60, what="all calls billed")
    spent = sum(int(r["cost"]) for r in all_rows.values())
    wait_until(lambda: (lambda w: w if bal(w0) - bal(w) == spent else None)(wallet(B)), timeout=30, what=f"buyer charged {spent}")
    d = wait_until(lambda: (lambda x: x if x["consumed_micros"] >= cost_small else None)(ops.get(f"/api/admin/purchase-orders/{pid}")),
                   timeout=60, what="prepay consumed ≥ Σ po_cost of buyer calls")
    probe_cost = d["consumed_micros"] - cost_small     # 探针抽检平台采购挂牌的调用也按采购价抵扣
    check(d["prepay_balance_micros"] == 150_000 - d["consumed_micros"] and d["sale_gross_micros"] >= sum(int(all_rows[r]["cost"]) for r in po_rids),
          f"after small calls: balance {d['prepay_balance_micros']} gross {d['sale_gross_micros']}")
    po_check_invariants(po_no)
    out["small"] = {"calls": len(po_rids), "po_cost": cost_small, "buyer_spent": spent}

    # 7) 消耗到 80% 触发线 → 下一批转「待付款」（procurement.monitor 每分钟）
    need = 135_000 - cost_small - probe_cost          # 目标消耗到 90% 左右（平台计数与 4 字符 / token 有出入时仍落在 80%～100%）
    st, b, text, h = call(f"gpt-4o@{psc}", content=bulk_prompt(need * 1_000_000 // PO_COST["price_in_micros_per_m"]))
    check(st == 200, f"bulk1 {st} {text[:300]}")
    po_rids.append(rids[-1])
    c1 = check_po_rows(po_rids) - cost_small
    d = wait_until(lambda: (lambda x: x if x["consumed_micros"] >= cost_small + probe_cost + c1 else None)(ops.get(f"/api/admin/purchase-orders/{pid}")),
                   timeout=60, what="bulk1 consumed")
    check(120_000 <= d["consumed_micros"] < 150_000 and d["status"] == "active", f"bulk1 consumed {d['consumed_micros']} status {d['status']}")
    d = wait_until(lambda: (lambda x: x if [p["status"] for p in x["payments"] if p["kind"] == "prepay"] == ["done", "due"] else None)(
        ops.get(f"/api/admin/purchase-orders/{pid}")), timeout=150, interval=5, what="tranche 2 due")
    check(any(e["action"] == "tranche_due" for e in d["events"]), "no tranche_due event")
    out["tranche_trigger"] = {"consumed": d["consumed_micros"], "paid": d["prepay_paid_micros"]}

    # 8) 用完：一次大调用超过余额 → 预付扣到 0，余量记穿透应付（不允许超额）；同一事务里采购单「已用完」、平台采购挂牌暂停
    bal1 = d["prepay_balance_micros"]
    st, b, text, h = call(f"gpt-4o@{psc}", content=bulk_prompt((bal1 + 100_000) * 1_000_000 // PO_COST["price_in_micros_per_m"]))
    check(st == 200, f"bulk2 {st} {text[:300]}")
    po_rids.append(rids[-1])
    check_po_rows(po_rids)
    d = wait_until(lambda: (lambda x: x if x["status"] == "exhausted" else None)(ops.get(f"/api/admin/purchase-orders/{pid}")),
                   timeout=60, what="PO exhausted")
    # 采购成本合计按库里该采购行的全部用量记录（含探针抽检的调用，探针也按采购价抵扣）
    total_cost = int(pg1("SELECT COALESCE(sum(po_cost), 0) FROM usage_records WHERE po_item_id = %s", item_db)[0])
    over = total_cost - d["consumed_micros"]
    check(d["prepay_balance_micros"] == 0 and d["consumed_micros"] == 150_000 and over > 0 and d["overshoot_total_micros"] == over
          and d["payable_balance_micros"] == over and d["items"][0]["platform_listing_status"] == "paused", f"exhausted: {json.dumps({k: d[k] for k in ('consumed_micros', 'overshoot_total_micros', 'payable_balance_micros')})} {d['items'][0].get('platform_listing_status')}")
    check(pg1("SELECT pause_reason FROM listings WHERE id = %s", plid)[0] == "po_exhausted", "pause_reason not po_exhausted")
    blocked = wait_until(lambda: (lambda r: r if r[0] != 200 else (po_rids.append(rids[-1]) and None))(call(f"gpt-4o@{psc}")),
                         timeout=60, interval=2, what="paused platform listing rejects calls")
    po_check_invariants(po_no)
    out["exhausted"] = {"overshoot": over, "blocked_status": blocked[0]}

    # 9) 下一批到账：先抵扣穿透应付，再恢复执行、挂牌恢复
    total_cost = check_po_rows(po_rids)
    d = ops.get(f"/api/admin/purchase-orders/{pid}")
    over = d["payable_balance_micros"]
    p2 = next(p for p in d["payments"] if p["kind"] == "prepay" and p["status"] == "due")
    register_pay(p2["id"], "e2e 第 2 批预付")
    d = ops.get(f"/api/admin/purchase-orders/{pid}")
    check(d["status"] == "active" and d["prepay_paid_micros"] == 300_000 and d["payable_balance_micros"] == 0 and d["payable_offset_micros"] == over
          and d["prepay_balance_micros"] == 150_000 - over, f"after tranche 2: {d['status']} bal {d['prepay_balance_micros']} offset {d['payable_offset_micros']}")
    st, b, text, h = wait_until(lambda: (lambda r: r if r[0] == 200 else None)(call(f"gpt-4o@{psc}")), timeout=90, interval=3, what="resumed listing callable")
    po_rids.append(rids[-1])
    check_po_rows(po_rids)
    led = items(ops.get(f"/api/admin/purchase-orders/{pid}/ledger?page_size=100"))
    kinds = {x.get("kind") for x in led}
    check({"prepay", "consume", "overshoot", "offset"} <= kinds, f"ledger kinds {kinds}")
    po_check_invariants(po_no)
    out["resumed"] = {"offset": over, "ledger_kinds": sorted(kinds)}

    # 10) 售价调整：运营发起 → 财务复核；非独家低于开放挂牌价被拒，涨价进公示期
    st, b = ops.req("POST", f"/api/admin/purchase-orders/{pid}/items/{it['id']}/sale-price",
                    {"price_in_micros_per_m": 9_000_000, "price_out_micros_per_m": 36_000_000, "reason": "e2e 低于开放挂牌价"})
    check(st == 400, f"sale price below open price accepted: {st} {b}")
    sp = ops.post(f"/api/admin/purchase-orders/{pid}/items/{it['id']}/sale-price",
                  {"price_in_micros_per_m": 12_000_000, "price_out_micros_per_m": 48_000_000, "reason": "e2e 调价"})
    if sp.get("auto_rule"):
        # Z35（开关默认开）：符合规则的系统直接通过，不再等财务复核；人工复核与四眼由 procurement 包单测覆盖
        check(sp["auto_rule"] == "po_sale_price.auto_approve" and sp["status"] == "approved" and sp["price_version_id"], f"sale price auto: {sp}")
    else:
        st, b = ops.req("POST", f"/api/admin/procurement/sale-prices/{sp['id']}/review", {"approve": True, "note": "self"})
        check(st == 403, f"operator reviewing own sale price: {st}")
        sp = fin.post(f"/api/admin/procurement/sale-prices/{sp['id']}/review", {"approve": True, "note": "e2e 复核通过"})
        check(sp["status"] == "approved" and sp["price_version_id"], f"sale price review: {sp}")
    d = ops.get(f"/api/admin/purchase-orders/{pid}")
    check(d["items"][0].get("scheduled_sale") and d["items"][0]["scheduled_sale"]["in_micros_per_m"] == 12_000_000
          and d["items"][0]["sale"]["in_micros_per_m"] == PO_SALE["price_in_micros_per_m"], f"scheduled sale: {d['items'][0]}")
    out["sale_price_change"] = {"scheduled_from": d["items"][0].get("scheduled_sale_effective_from")}

    # 11) 到期：有剩余且「顺延再退」→ 顺延 30 天（回拨有效期模拟到期）
    pdb = po_db_id(po_no)
    vt0 = float(pg1(f"UPDATE purchase_orders SET valid_from = now() - interval '3 days', valid_to = now() - interval '1 minute' WHERE id = {pdb} "
                    "RETURNING extract(epoch FROM valid_to)::text")[0])
    d = wait_until(lambda: (lambda x: x if x["extended_at"] else None)(ops.get(f"/api/admin/purchase-orders/{pid}")), timeout=150, interval=5,
                   what="PO extended")
    check(d["status"] == "active" and abs(parse_ts(d["valid_to"]).timestamp() - vt0 - 30 * 86400) < 2, f"extend: {d['status']} {d['valid_to']} from {vt0}")
    check(any(x.get("kind") == "extend" for x in items(ops.get(f"/api/admin/purchase-orders/{pid}/ledger?page_size=100"))), "no extend ledger row")
    # 顺延后再到期 → 结清：挂牌下架、预留解除、生成「退还未用预付」批次 → 财务登记到账 → 关闭
    pg_exec(f"UPDATE purchase_orders SET valid_to = now() - interval '1 minute' WHERE id = {pdb}")
    d = wait_until(lambda: (lambda x: x if x["status"] == "settling" else None)(ops.get(f"/api/admin/purchase-orders/{pid}")), timeout=150, interval=5,
                   what="PO settling")
    remain = d["prepay_balance_micros"]
    tail = remain % 10_000  # 退还批次按分向下取整，剩下不足一分的在关单时抹零（台账「尾差抹零」）
    ref = [p for p in d["payments"] if p["kind"] == "refund" and p["status"] == "due"]
    check(remain >= 10_000 and len(ref) == 1 and ref[0]["amount_micros"] == remain - tail and d["items"][0]["platform_listing_status"] == "delisted",
          f"settling: remain {remain} refund {ref} listing {d['items'][0].get('platform_listing_status')}")
    register_pay(ref[0]["id"], "e2e 供应商退还未用预付")
    d = ops.get(f"/api/admin/purchase-orders/{pid}")
    check(d["status"] == "closed" and d["prepay_balance_micros"] == 0 and d["refunded_micros"] == remain - tail and d["payable_balance_micros"] == 0,
          f"closed: {d['status']} bal {d['prepay_balance_micros']} refunded {d['refunded_micros']}")
    if tail:
        check(pg1("SELECT count(*) FROM po_ledger WHERE po_id = %s AND kind = 13 AND ref_type = 'po' AND amount = %s", pdb, -tail)[0] == "1",
              f"refund tail {tail} not rounded off at close")
    remain -= tail
    wait_until(lambda: (lambda x: x if x and x["litellm_params"].get("rpm") == rpm else None)(engine_deployment(L["gpt-4o"]["id"])),
               timeout=120, interval=2, what="open listing rpm restored after reserve released")
    po_check_invariants(po_no)
    sv = A.get(f"/api/console/sell/purchase-orders/{pid}")
    check(sv["status"] == "closed" and sv["refunded_micros"] == remain and "sale_gross_micros" not in sv, f"seller closed view: {sv['status']}")
    out["po1"].update({"refunded": remain, "consumed": d["consumed_micros"], "payable_total": d["payable_total_micros"],
                       "gross_margin": d["gross_margin_micros"], "status": d["status"]})

    # 12) 独家（全额预付）：上线后供应商同资产 claude-sonnet-4 开放挂牌暂停（po_exclusive，卖家不能自己恢复）；超管终止后自动恢复，退还预付后关闭
    cl_lid = L["claude-sonnet-4"]["id"]
    po2 = ops.post("/api/admin/purchase-orders", {**base, "payment_terms": "prepay_full", "prepay_total_micros": 100_000, "tranche_amount_micros": None,
                                                  "items": [{"source_listing_id": ccl["listing_id"], "cost_in_micros_per_m": 5_000_000,
                                                             "cost_out_micros_per_m": 25_000_000, "sale_in_micros_per_m": 12_000_000,
                                                             "sale_out_micros_per_m": 60_000_000, "reserved_rpm": ccl["rpm_limit"],
                                                             "reserved_tpm": ccl["tpm_limit"], "exclusive": True}]})
    pid2 = po2["id"]
    ops.post(f"/api/admin/purchase-orders/{pid2}/submit")
    fin.post(f"/api/admin/purchase-orders/{pid2}/review", {"approve": True, "note": "e2e 独家采购复核"})
    sd = A.get(f"/api/console/sell/purchase-orders/{pid2}")
    A.post(f"/api/console/sell/purchase-orders/{pid2}/confirm", {"agreement_id": sd["current_agreement"]["id"], "display_consent": False})
    po2 = ops.get(f"/api/admin/purchase-orders/{pid2}")
    p1 = next(p for p in po2["payments"] if p["kind"] == "prepay")
    check(p1["amount_micros"] == 100_000 and p1["status"] == "due", f"prepay_full batch {p1}")
    pay_deposits(fin, pid2, register_pay)
    register_pay(p1["id"], "e2e 全额预付")
    po2 = wait_until(lambda: (lambda x: x if x["status"] == "active" else None)(ops.get(f"/api/admin/purchase-orders/{pid2}")),
                     timeout=300, interval=3, what="exclusive PO active")
    psc2 = po2["items"][0]["platform_short_code"]
    wait_until(lambda: (lambda l: l if l["status"] == "paused" else None)(next(l for l in my_listings(A) if l["id"] == cl_lid)),
               timeout=60, what="supplier open listing paused by exclusive PO")
    pr_ = pg1("SELECT pause_reason FROM listings WHERE short_code = %s", L["claude-sonnet-4"]["short_code"])[0]
    check(pr_ == "po_exclusive", f"supplier listing pause_reason {pr_}")
    st, b = A.req("POST", f"/api/console/sell/listings/{cl_lid}/resume", {})
    check(st in (400, 403, 409), f"seller resumed exclusive-paused listing: {st} {b}")
    q2 = wait_until(lambda: next((x for x in items(Client().get("/api/market/models/claude-sonnet-4/quotes")) if x.get("short_code") == psc2), None),
                    timeout=90, interval=3, what="exclusive platform quote")
    check(q2.get("supplier") is None and q2.get("self_operated") is True, f"no-consent quote shows supplier: {q2.get('supplier')}")
    wait_until(lambda: not any(x.get("short_code") == L["claude-sonnet-4"]["short_code"]
                               for x in items(Client().get("/api/market/models/claude-sonnet-4/quotes"))), timeout=90, interval=3,
               what="paused supplier listing leaves the quotes")
    st, b = ops.req("POST", f"/api/admin/purchase-orders/{pid2}/terminate", {"reason": "e2e"})
    check(st == 403, f"operator terminate: {st}")
    po2 = adm.post(f"/api/admin/purchase-orders/{pid2}/terminate", {"reason": "e2e 联调结束，终止独家采购"})
    check(po2["status"] == "terminated", f"terminate: {po2['status']}")
    wait_until(lambda: (lambda l: l if l["status"] == "listed" else None)(next(l for l in my_listings(A) if l["id"] == cl_lid)),
               timeout=60, what="supplier open listing resumed after termination")
    ref2 = next(p for p in po2["payments"] if p["kind"] == "refund" and p["status"] == "due")
    bal2 = po2["prepay_balance_micros"]
    check(bal2 == 100_000 - po2["consumed_micros"] and ref2["amount_micros"] == bal2 - bal2 % 10_000, f"terminate refund {ref2} (按分向下取整，D43)")
    register_pay(ref2["id"], "e2e 独家采购终止退款")
    po2 = ops.get(f"/api/admin/purchase-orders/{pid2}")
    check(po2["status"] == "closed", f"po2 status {po2['status']}")
    po_check_invariants(po2["po_no"])
    out["po2"] = {"id": pid2, "po_no": po2["po_no"], "platform_listing": psc2, "status": po2["status"], "refunded": po2["refunded_micros"]}

    # 13) 每日不变式核对任务（procurement.invariants，每 24 小时；worker 启动时先跑一轮）：重启 worker 触发，本轮两张单不在不平名单里
    logf = os.path.join(LOG_DIR, "worker.log")
    off = os.path.getsize(logf)
    stop_proc("worker")
    start_proc("worker")

    def healthy():
        try:
            return http_text(f"http://{HEALTH_ADDRS['worker']}/healthz")[0] == 200
        except OSError:
            return False
    wait_until(healthy, timeout=60, what="worker healthy")

    def inv_line():
        with open(logf, "rb") as f:
            f.seek(off)
            text = f.read().decode("utf-8", "replace")
        lines = [ln for ln in text.splitlines() if "procurement.invariants" in ln and "checked" in ln]
        return (lines[-1], text) if lines else None
    line, text = wait_until(inv_line, timeout=90, interval=2, what="procurement.invariants ran")
    bad = [ln for ln in text.splitlines() if "不变式不平" in ln and (pid in ln or pid2 in ln)]
    check(not bad, f"invariant job flagged e2e POs: {bad[:2]}")
    check(pg1("SELECT count(*) FROM purchase_orders WHERE po_no IN (%s, %s) AND invariant_failed_at IS NOT NULL", po_no, po2["po_no"])[0] == "0",
          "invariant_failed_at set on e2e POs")
    out["invariant_job"] = line[-200:]
    with open(PO_BROWSE_FILE, "w") as f:
        json.dump({"supplier_phone": A.phone, "po1": pid, "po1_no": po_no, "po2": pid2, "po2_no": po2["po_no"], "ops": "e2e-po-ops", "fin": "e2e-po-fin"}, f)
    os.chmod(PO_BROWSE_FILE, 0o600)
    out["d57"] = d57_checks("i", adm, ops, fin, pid=pid)
    return out


# ---------------------------------------------------------------- j. 买家信息展示（较官方价省（起页面写「X 折」，接口同时给 discount_tenths）、数据政策、吞吐 / 可用性 / 趋势、帮助页）
WEB = os.path.join(ROOT, "web")
HELP_ADDR = ("127.0.0.1", 14173)   # 帮助页抽查用的静态服务（web/dist，/api 转发到 api）；不用 3000 / 5000 / 7000
CHROME = "/Applications/Google Chrome.app/Contents/MacOS/Google Chrome"
J_PO_TERMS = {"retention": "temporary", "retention_days": 30, "training": False, "region": "domestic"}
J_POLICY = {"retention": "temporary", "retention_days": 7, "training": False, "region": "domestic", "policy_url": "https://example.com/privacy"}
DP_KEYS = ("retention", "retention_days", "training", "region", "policy_url", "note")


def j_composite(w, a, b):
    """market.Weights.Composite：加权综合单价，四舍五入。"""
    den = w["in"] + w["out"]
    return (w["in"] * a + w["out"] * b + den // 2) // den


def j_save(w, ref_in, ref_out, cmp):
    """market.SaveVsRef 的独立实现：(官方综合 − 比价单价) ÷ 官方综合，向下取整到 ppm；没有参考价、不便宜、不到 1% 为 None。"""
    if ref_in <= 0 or ref_out <= 0 or cmp < 0:
        return None
    ref = j_composite(w, ref_in, ref_out)
    if ref <= 0 or cmp >= ref:
        return None
    v = (ref - cmp) * 1_000_000 // ref
    return v if v >= 10_000 else None


def j_discount(w, ref_in, ref_out, cmp):
    """market.DiscountTenths 的独立实现：比价单价 ÷ 官方综合 × 100 向上取整（0.1 折）；没有参考价、≥ 10 折为 None，最低 1。"""
    if ref_in <= 0 or ref_out <= 0 or cmp < 0:
        return None
    ref = j_composite(w, ref_in, ref_out)
    if ref <= 0:
        return None
    v = (cmp * 100 + ref - 1) // ref
    if v >= 100:
        return None
    return max(v, 1)


def j_settings(adm):
    out = {}
    for s in items(adm.get("/api/admin/settings")):
        v = s["value"]
        if isinstance(v, str):
            try:
                v = json.loads(v)
            except ValueError:
                pass
        out[s["key"]] = v
    return out


def j_policy(p):
    """把政策补齐成 6 个键（未声明的为 None），便于比较。"""
    return None if p is None else {k: p.get(k) for k in DP_KEYS}


def j_stats(lid):
    r = pg1("SELECT COALESCE(sum(req_n), 0), COALESCE(sum(success_n), 0), COALESCE(sum(tput_n), 0), COALESCE(sum(tput_out_tokens), 0), "
            "COALESCE(sum(tput_gen_ms), 0), COALESCE(sum(tput_burst_n), 0) FROM listing_stats_5m WHERE listing_id = %s", lid)
    return dict(zip(("req", "succ", "n", "tok", "ms", "burst"), map(int, r)))


def j_expected_tput(rids):
    """按 billing.tputSample 的口径从库里的原始记录（request_meters + usage_records）逐条判样本并求和：
    分子用平台计数的可见输出 request_meters.out_count（不用上游 usage），本条计量超容差（meter_state 2 / 5）不计，
    速度超过 5000 token/s 的伪流式不计（记 burst）。"""
    rows = pg("SELECT m.request_id, m.is_stream::int, m.client_disconnected::int, COALESCE(m.ttft_ms, -1), "
              "((extract(epoch FROM (m.ended_at - m.started_at)) * 1000000)::bigint / 1000) - COALESCE(m.ttft_ms, 0), "
              "COALESCE(m.out_count, -1), (COALESCE(u.meter_state, 0) IN (2, 5))::int "
              "FROM request_meters m JOIN usage_records u ON u.litellm_call_id = m.request_id WHERE m.request_id IN ("
              + ",".join("'" + r + "'" for r in rids) + ")")
    check(len(rows) == len(rids), f"meters for {len(rids)} calls, got {len(rows)}")
    n = tok = ms = burst = 0
    for rid, stream, disc, ttft, gen, out, dev in rows:
        stream, disc, ttft, gen, out, dev = int(stream), int(disc), int(ttft), int(gen), int(out), int(dev)
        if not stream or disc or ttft < 0 or out < 20 or dev:
            continue
        if gen <= 0 or gen * 5000 < out * 1000:
            burst += 1
            continue
        n, tok, ms = n + 1, tok + out, ms + gen
    return {"n": n, "tok": tok, "ms": ms, "burst": burst}


def j_tps(tok, ms):
    """market.OutTPSMilli：token/s × 1000，四舍五入。"""
    return None if ms <= 0 or tok <= 0 else (tok * 1_000_000 + ms // 2) // ms


def j_point(er, es, e429, tw, tn, tt, tm, tc):
    """market.loadSeriesBy 每个桶的指标（成功率、429 比例、首字延迟、吞吐）的独立实现。"""
    p = {"sample_n": er, "success_rate_ppm": None, "rate_429_ppm": None, "ttft_p50_ms": None, "tput_n": tc, "out_tps_milli": j_tps(tt, tm),
         "_e429": e429}   # 下划线开头的键只给色条比对用，曲线点里没有
    if er - e429 > 0:
        p["success_rate_ppm"] = min(es * 1_000_000 // (er - e429), 1_000_000)
    if er > 0:
        p["rate_429_ppm"] = min(e429 * 1_000_000 // er, 1_000_000)
    if tw is not None and tn:
        p["ttft_p50_ms"] = (tw + tn // 2) // tn
    return p


def j_db_series(lids, from_ts, step_s):
    """listing_stats_5m 按 step 分桶（与 market 同一原点 2000-01-01 UTC）的合计：{桶起点 epoch: 指标}。"""
    rows = pg("SELECT extract(epoch FROM date_bin(%s::interval, bucket_start, timestamptz '2000-01-01 00:00:00+00'))::bigint, "
              "greatest(sum(req_n) - sum(reversed_related_n), 0), greatest(sum(success_n) - sum(reversed_related_n), 0), sum(err_429_n), "
              "COALESCE(sum(ttft_p50_ms::bigint * req_n) FILTER (WHERE ttft_p50_ms IS NOT NULL AND req_n > 0), -1), "
              "COALESCE(sum(req_n) FILTER (WHERE ttft_p50_ms IS NOT NULL AND req_n > 0), 0), "
              "sum(tput_out_tokens), sum(tput_gen_ms), sum(tput_n) FROM listing_stats_5m "
              "WHERE listing_id IN (" + ",".join(str(int(x)) for x in lids) + ") AND bucket_start >= to_timestamp(" + str(int(from_ts)) + ") GROUP BY 1",
              f"{step_s} seconds")
    out = {}
    for r in rows:
        t, er, es, e429, tw, tn, tt, tm, tc = map(int, r)
        out[t] = j_point(er, es, e429, None if tw < 0 else tw, tn, tt, tm, tc)
    return out


def j_cmp_series(api_points, db, from_ts, step_s, what):
    """逐桶对比接口的点与库里重算的点；返回差异（空 = 一致）。"""
    diffs = []
    for i, p in enumerate(api_points):
        t = int(parse_ts(p["t"]).timestamp())
        if t != from_ts + i * step_s:
            diffs.append(f"{what}[{i}] t {p['t']} want {from_ts + i * step_s}")
            continue
        want = db.get(t) or {"sample_n": 0, "success_rate_ppm": None, "rate_429_ppm": None, "ttft_p50_ms": None, "tput_n": 0, "out_tps_milli": None}
        for k, v in want.items():
            if not k.startswith("_") and p.get(k) != v:
                diffs.append(f"{what}[{p['t']}].{k} api {p.get(k)} db {v}")
    missing = set(db) - {int(parse_ts(p["t"]).timestamp()) for p in api_points}
    if missing:
        diffs.append(f"{what}: db buckets not in api {sorted(missing)}")
    return diffs


def j_uptime_level(p):
    if p["sample_n"] <= 0:
        return "none"
    if p["success_rate_ppm"] is None:   # 有请求但全是 429
        return "limited"
    return "ok" if p["success_rate_ppm"] >= 950_000 else "degraded" if p["success_rate_ppm"] >= 800_000 else "down"


def j_window_metrics(lid, window, dur_h):
    """listing_metrics 的一个窗口，与按它自己的 computed_at 从 listing_stats_5m 重算的结果。"""
    m = pg1("SELECT COALESCE(out_tps_milli, -1), tput_n, extract(epoch FROM computed_at)::bigint FROM listing_metrics WHERE listing_id = %s AND time_window = %s",
            lid, window)
    if not m:
        return None
    tps, n, at = int(m[0]), int(m[1]), int(m[2])
    r = pg1("SELECT COALESCE(sum(tput_out_tokens), 0), COALESCE(sum(tput_gen_ms), 0), COALESCE(sum(tput_n), 0) FROM listing_stats_5m "
            "WHERE listing_id = %s AND bucket_start >= date_bin('5 minutes', to_timestamp(" + str(at) + "), timestamptz '2000-01-01 00:00:00+00') - "
            "interval '" + str(dur_h) + " hours' + interval '5 minutes' AND bucket_start <= (SELECT computed_at FROM listing_metrics WHERE listing_id = %s AND time_window = %s)",
            lid, lid, window)
    tt, tm, tc = map(int, r)
    return {"metric": {"tps": None if tps < 0 else tps, "n": n}, "db": {"tps": j_tps(tt, tm), "n": tc}, "computed_at": at}


def j_stream(key, model, msg):
    st, body, text, h = gw(key, "POST", "/v1/chat/completions", {"model": model, "messages": msg, "stream": True, "stream_options": {"include_usage": True}})
    check(st == 200 and "[DONE]" in text, f"stream {model}: {st} {text[:300]}")
    return h.get("X-ST-Request-Id")


def j_plain(key, model, msg):
    st, body, text, h = gw(key, "POST", "/v1/chat/completions", {"model": model, "messages": msg})
    check(st == 200, f"chat {model}: {st} {text[:300]}")
    return h.get("X-ST-Request-Id")


def j_wait_billed(rids):
    def done():
        n = int(pg1("SELECT count(*) FROM usage_records WHERE litellm_call_id IN (" + ",".join("'" + r + "'" for r in rids) + ")")[0])
        return n if n == len(rids) else None
    wait_until(done, timeout=120, interval=1, what=f"{len(rids)} usage_records")


def j_quotes(code):
    return items(Client().get(f"/api/market/models/{code}/quotes"))


def j_platform_po(A, adm, ops, fin, src_sc, tag):
    """后付月结、非独家的平台采购单：签署后直接上线（不用登记付款），平台采购挂牌引用供应商 A 的 gpt-4o 资产。"""
    import datetime as dt
    ensure_corporate_payout(A, adm)
    c = wait_until(lambda: next((x for x in items(ops.get(f"/api/admin/procurement/candidates?q={src_sc}&page_size=20")) if x["short_code"] == src_sc), None),
                   timeout=30, what="j candidate")
    check(not c["live_po_id"], f"source listing already has a live PO: {c}")
    now = dt.datetime.now(dt.timezone.utc)
    po = ops.post("/api/admin/purchase-orders", {
        "supplier_id": A.uid, "supplier_type": "service_provider", "payment_terms": "postpay_monthly", "prepay_total_micros": 0,
        "valid_from": iso(now), "valid_to": iso(now + dt.timedelta(days=30)), "unused_policy": "extend_then_refund",
        "quality_terms": "e2e：成功率不低于 95%", "data_terms": J_PO_TERMS, "remark": "e2e 自营集中采购 j " + tag,
        "items": [{"source_listing_id": c["listing_id"], "cost_in_micros_per_m": PO_COST["price_in_micros_per_m"],
                   "cost_out_micros_per_m": PO_COST["price_out_micros_per_m"], "sale_in_micros_per_m": PO_SALE["price_in_micros_per_m"],
                   "sale_out_micros_per_m": PO_SALE["price_out_micros_per_m"], "reserved_rpm": max(1, c["rpm_limit"] // 3),
                   "reserved_tpm": max(1, c["tpm_limit"] * 3 // 5), "exclusive": False}]})
    pid = po["id"]
    ops.post(f"/api/admin/purchase-orders/{pid}/submit")
    fin.post(f"/api/admin/purchase-orders/{pid}/review", {"approve": True, "note": "e2e j 财务复核"})
    sd = A.get(f"/api/console/sell/purchase-orders/{pid}")
    disp = "e2e 供货方J" + tag
    A.post(f"/api/console/sell/purchase-orders/{pid}/confirm", {"agreement_id": sd["current_agreement"]["id"], "display_consent": True, "display_name": disp})
    po = wait_until(lambda: (lambda d: d if d["status"] == "active" and d["items"][0].get("platform_listing_status") == "listed" else None)(
        ops.get(f"/api/admin/purchase-orders/{pid}")), timeout=300, interval=3, what="j postpay PO active")
    return pid, po["po_no"], po["items"][0]["platform_short_code"], disp


class _HelpHandler(http.server.SimpleHTTPRequestHandler):
    """web/dist 静态文件（找不到的路径回 index.html，前端路由）；/api 只转发 GET 到 api。"""

    def __init__(self, *a, **kw):
        super().__init__(*a, directory=os.path.join(WEB, "dist"), **kw)

    def log_message(self, *a):
        pass

    def do_GET(self):
        if self.path.startswith("/api/"):
            try:
                r = urllib.request.urlopen(urllib.request.Request(API + self.path, headers={"Accept": "application/json"}), timeout=10)
                st, body, ct = r.status, r.read(), r.headers.get("Content-Type", "application/json")
            except urllib.error.HTTPError as e:
                st, body, ct = e.code, e.read(), e.headers.get("Content-Type", "application/json")
            self.send_response(st)
            self.send_header("Content-Type", ct)
            self.send_header("Content-Length", str(len(body)))
            self.end_headers()
            self.wfile.write(body)
            return
        local = os.path.join(WEB, "dist", self.path.split("?", 1)[0].lstrip("/"))
        if not os.path.isfile(local):
            self.path = "/index.html"
        return super().do_GET()


def help_page_check(adm):
    """帮助中心《计费细则》：游客能打开、逐行表的行数与 billing-rules.ts 一致、页面写的容差与当前系统设置一致。
    用本机 Chrome 无头模式渲染 web/dist（源码比 dist 新时先 pnpm build）。"""
    import tempfile
    import threading
    rules_ts = os.path.join(WEB, "src", "views", "public", "Help", "billing-rules.ts")
    srcs = [rules_ts, os.path.join(WEB, "src", "views", "public", "HelpBilling.vue"), os.path.join(WEB, "src", "router", "routes.ts")]
    dist = os.path.join(WEB, "dist", "index.html")
    rebuilt = False
    if not os.path.exists(dist) or os.path.getmtime(dist) < max(os.path.getmtime(p) for p in srcs):
        sh(["pnpm", "build"], cwd=WEB, timeout=600)
        rebuilt = True
    ts = open(rules_ts, encoding="utf-8").read()
    body = ts.split("export const BILLING_CASES", 1)[1].split("\nexport const", 1)[0]
    n_cases = len(re.findall(r"^\s+case: ", body, re.M))
    check(n_cases >= 10, f"billing-rules.ts BILLING_CASES parsed {n_cases}")
    cc = {k: int(v) for k, v in re.findall(r"(tolInPct|tolOutPct|absFloor): (\d+)", ts)}
    st = j_settings(adm)
    want = {"tolInPct": int(st["usage_tolerance_in_ppm"]) // 10_000, "tolOutPct": int(st["usage_tolerance_out_ppm"]) // 10_000,
            "absFloor": int(st["usage_abs_floor"])}
    check(cc == want, f"帮助页 CROSS_CHECK {cc} 与系统设置 {want} 不一致（改设置时要同步 billing-rules.ts）")
    if not os.path.exists(CHROME):
        return {"rendered": False, "reason": "no Chrome", "cases": n_cases, "tolerance": cc}
    srv = http.server.ThreadingHTTPServer(HELP_ADDR, _HelpHandler)
    th = threading.Thread(target=srv.serve_forever, daemon=True)
    th.start()
    try:
        with tempfile.TemporaryDirectory(prefix="e2e-chrome-") as prof:
            p = subprocess.run([CHROME, "--headless=new", "--disable-gpu", "--no-first-run", "--no-default-browser-check", "--disable-extensions",
                                "--user-data-dir=" + prof, "--virtual-time-budget=15000", "--window-size=1280,2000", "--dump-dom",
                                "http://%s:%d/help/billing?rules=1" % HELP_ADDR], stdout=subprocess.PIPE, stderr=subprocess.DEVNULL, text=True, timeout=120)
    finally:
        srv.shutdown()
        srv.server_close()
    dom = p.stdout
    check(p.returncode == 0 and "<table" in dom, f"chrome dump-dom rc {p.returncode}: {dom[:300]}")
    tbody = dom.split('class="hb__table"', 1)[1].split("<tbody", 1)[1].split("</tbody>", 1)[0] if 'class="hb__table"' in dom else ""
    rows = len(re.findall(r"<tr[\s>]", tbody))
    text = re.sub(r"\s+", " ", re.sub(r"<[^>]+>", "", re.sub(r"<(script|style)[^>]*>.*?</\1>", "", dom, flags=re.S)))
    check("计费细则" in text and "返回内容" in text and "平台独立计数" in text, f"help page text: {text[:400]}")
    check("登录" not in text.split("计费细则", 1)[0][-40:] or "你收到什么" in text, "help page redirected to login")
    check(rows == n_cases, f"help table rows {rows}, BILLING_CASES {n_cases}")
    for frag in (f"输入比平台计数多出 {want['tolInPct']}% 以上", f"输出多出 {want['tolOutPct']}% 以上", f"{want['absFloor']} token"):
        check(frag in text, f"help page missing「{frag}」")
    check("偏差超 5% 以平台计数为准" not in text, "help page still has the inaccurate 5% wording")
    return {"rendered": True, "rebuilt": rebuilt, "rows": rows, "tolerance": cc}


@step("j. 买家信息展示：较官方价省（含 buyer 挂牌）、数据政策（自报 / 采购单 / 公示）、吞吐 / 24h 可用性 / 7 天趋势与库里原始数据一致、平台采购挂牌不露资产名、帮助页计费细则")
def step_j():
    A, B, adm = CTX["A"], CTX["B"], CTX["admin"]
    tag = secrets.token_hex(2).upper()
    ops = staff_client(adm, "e2e-po-ops", "ops", "e2e 采购运营")
    fin = staff_client(adm, "e2e-po-fin", "finance", "e2e 采购财务")
    ensure_platform_seller(adm)
    cleanup_previous_pos(adm)
    refs, refs_sql = {}, {}
    j_ok = False
    try:
        r = _step_j(A, B, adm, ops, fin, tag, refs, refs_sql, lambda v: CTX.__setitem__("j_pid", v))
        j_ok = True
        return r
    finally:
        for code, (rin, rout) in refs_sql.items():
            pg_exec(f"UPDATE models_catalog SET ref_price_in = {int(rin)}, ref_price_out = {int(rout)} WHERE model_code = '{code}'")
        for code, (rin, rout) in refs.items():
            try:
                adm.patch(f"/api/admin/models/{code}", {"ref_price_in_micros_per_m": rin, "ref_price_out_micros_per_m": rout, "reason": "e2e j 恢复参考价"})
            except Exception as e:
                print(f"restore ref {code} failed: {e}")
        if CTX.get("j_pid") and j_ok and CTX.get("j_po"):
            # 后付采购单终止后要等应付结清才释放「资产 + 模型」的采购占用（po.go moveStatus），同一轮里 k、l 再对 A 的 gpt-4o 发起采购单会被拦；
            # 所以 j 成功时把这张单子交给 k、l 复用（kl_platform），整轮结束时再终止
            pid = CTX["j_pid"]

            def term_j():
                st, b = adm.req("POST", f"/api/admin/purchase-orders/{pid}/terminate", {"reason": "e2e j/k/l 结束，终止后付采购单"})
                print(f"terminate j PO: {st}")
            CTX.setdefault("cleanups", []).append(term_j)
        elif CTX.get("j_pid"):
            st, b = adm.req("POST", f"/api/admin/purchase-orders/{CTX['j_pid']}/terminate", {"reason": "e2e j 结束，终止后付采购单"})
            print(f"terminate j PO: {st}")
            CTX.pop("j_po", None)


def j_invoice_default(A):
    """企业实名通过后开票信息带出抬头、税号；填得和实名不一致只提示（kyc_mismatch），不拦。最后恢复原来的开票信息。"""
    org, uscc = CTX["A_org"]
    d = A.get("/api/console/account/invoice-profile/kyc-default")
    check(d and d["kind"] == "enterprise" and d["title"] == org and d["tax_no"] == uscc, f"invoice kyc default {d}")
    old = A.get("/api/console/account/invoice-profile")
    try:
        p = A.put("/api/console/account/invoice-profile", {"title": org + "分公司", "tax_no": uscc, "address": "", "phone": "", "bank_name": "",
                                                           "bank_account": "", "email": ""})
        check(p.get("kyc_mismatch") == ["title"], f"mismatch {p.get('kyc_mismatch')}")
    finally:
        keep = old or {"title": org, "tax_no": uscc}   # 原来没填过：留按实名的默认值（没有删除接口）
        A.put("/api/console/account/invoice-profile", {k: keep.get(k) or "" for k in ("title", "tax_no", "address", "phone", "bank_name", "bank_account", "email")})
    return {"title": d["title"]}


BUY_TODO_TYPES = {"arrears", "refund_settling", "low_balance", "keys_expiring", "used_listing_unavailable", "kyc_expiring", "dispute_decided",
                  "dispute_seller_replied", "kyc_cap_near", "offline_voucher_missing"}


def j_buyer_todos(B):
    """买家待办类型都认得、标红的（调用被拦）排在最前、落点是买家页面且页签 / 筛选真实存在；
    审查修正 争议类待办点进去真能做事——「有结果」的详情 can_appeal 为真，「卖家已回应」的还在仲裁中、补充没满 5 次。"""
    todos = B.get("/api/console/hall/overview").get("todos") or []
    buy = [t for t in todos if t["type"] in BUY_TODO_TYPES]
    lv = [t.get("level") == "danger" for t in buy]
    check(lv == sorted(lv, reverse=True), f"danger todos not first: {buy}")
    for t in buy:
        check(t["target"].startswith(("/wallet", "/buy/", "/account")), f"buyer todo target {t}")
    checked = check_todo_targets(buy, "buyer")
    opened = 0
    for t in buy:
        q = urllib.parse.parse_qs(urllib.parse.urlparse(t["target"]).query)
        if t["type"] not in ("dispute_decided", "dispute_seller_replied") or "id" not in q:
            continue
        d = B.get(f"/api/console/buy/disputes/{q['id'][0]}")
        if t["type"] == "dispute_decided":
            check(d.get("can_appeal") is True, f"dispute_decided 待办但详情不能申请复核: {json.dumps(d, ensure_ascii=False)[:400]}")
        else:
            check(d["status"] == "arbitrating" and len(d.get("buyer_supplements") or []) < 5, f"dispute_seller_replied 待办但不能补充: {d.get('status')}")
        opened += 1
    return {"types": [t["type"] for t in buy], "targets_checked": checked, "disputes_opened": opened}


def j_multi_seller_disputes(B, A=None, adm=None):
    """T-B9（审查修正 补端到端）：勾了多个卖家的请求，按卖家各建一笔争议；混在一笔里提交被拒；
    某组提交后重试同一组不重复建单（同一请求只能在一笔进行中的争议里）。检查完全部撤回，不影响后面的场景。"""
    used = set((CTX.get("bulk") or {}).values())
    rows = pg("SELECT u.litellm_call_id, u.seller_id FROM usage_records u JOIN settlement_entries e ON e.usage_record_id = u.id AND e.type = 1 AND e.status <> 4 "
              "WHERE u.user_id = (SELECT id FROM users WHERE phone = %s) AND u.seller_id IS NOT NULL AND u.seller_id <> u.user_id AND u.buyer_cost > 0 "
              "AND u.created_at > now() - interval '3 days' AND NOT EXISTS (SELECT 1 FROM dispute_items di WHERE di.usage_record_id = u.id) "
              "ORDER BY u.created_at DESC LIMIT 200", B.phone)
    groups = {}
    for rid, sid in rows:
        if rid and rid not in used and sid not in groups:
            groups[sid] = rid
    picks = list(groups.values())[:2]
    if not picks:
        return {"skipped": "没有可发起争议的已入账请求"}
    body = lambda ids: {"request_ids": ids, "reason": "overcharge", "statement": "e2e T-B9：按卖家分组提交检查"}
    if len(picks) == 2:
        st, r = B.req("POST", "/api/console/buy/disputes", body(picks))
        check(st == 400 and "同一卖家" in json.dumps(r, ensure_ascii=False), f"mixed sellers in one dispute: {st} {r}")
    made, mine = [], []
    try:
        for rid in picks:
            d = B.post("/api/console/buy/disputes", body([rid]))
            # 自动初筛（起内置）：材料齐全的直接转卖家（seller_reply），平台自营商品不进卖家回应、直接待裁决（arbitrating），
            # 其余留在待初筛（open）
            check(d["status"] in ("open", "seller_reply", "arbitrating"), f"group dispute: {d}")
            made.append(d["id"])
        # 第一组「失败后重试」：再提交同一组不会多建一笔
        st, r = B.req("POST", "/api/console/buy/disputes", body([picks[0]]))
        check(st == 409, f"retry same group should be 409: {st} {r}")
        n = int(pg1("SELECT count(DISTINCT di.dispute_id) FROM dispute_items di JOIN usage_records u ON u.id = di.usage_record_id WHERE u.litellm_call_id = %s",
                    picks[0])[0])
        check(n == 1, f"retry created duplicate disputes: {n}")
        # 审查修正 卖家 A 回应后买家出现「卖家已回应」待办，落点是这笔争议、点进去能补充；补过一次材料后待办消失
        mine = [(i, rid) for i, rid in zip(made, picks)
                if A is not None and adm is not None and pg1("SELECT 1 FROM usage_records u JOIN users s ON s.id = u.seller_id WHERE u.litellm_call_id = %s AND s.phone = %s", rid, A.phone)]
        if mine:
            did = mine[0][0]
            forward_if_open(adm, did, "e2e A154：转卖家回应")
            A.post(f"/api/console/sell/disputes/{did}/reply", {"reply": "e2e A154：已核对"})
            todo = lambda: next((t for t in (B.get("/api/console/hall/overview").get("todos") or []) if t["type"] == "dispute_seller_replied"), None)
            t = todo()
            check(t and t["target"] == f"/buy/disputes?id={did}", f"seller_replied todo {t}")
            check_todo_targets([t], "buyer")
            B.post(f"/api/console/buy/disputes/{did}/evidence", {"note": "e2e A154：补充说明"})
            t2 = todo()
            check(t2 is None or did not in t2["target"], f"seller_replied todo stays after supplement {t2}")
    finally:
        for i in made:
            B.post(f"/api/console/buy/disputes/{i}/withdraw", {})
    return {"groups": len(picks), "disputes": len(made), "replied_todo_checked": bool(mine)}


def _step_j(A, B, adm, ops, fin, tag, refs, refs_sql, set_pid):
    L = CTX["listings"]
    key = CTX["B_key"]
    out = {"invoice_default": j_invoice_default(A), "buyer_todos": j_buyer_todos(B), "multi_seller_disputes": j_multi_seller_disputes(B, A, adm)}
    st0 = j_settings(adm)
    w = st0["composite_price_weights"]
    w = {"in": int(w["in"]), "out": int(w["out"])}
    min_n = int(st0["market_min_samples"])
    ref_tokens = int(st0["overhead_ref_request_tokens"])
    open_sc, cl_sc = L["gpt-4o"]["short_code"], L["claude-sonnet-4"]["short_code"]
    open_db = int(pg1("SELECT id FROM listings WHERE short_code = %s", open_sc)[0])
    asset_name, asset_db = pg1("SELECT a.name, a.id FROM assets a JOIN listings l ON l.asset_id = a.id WHERE l.short_code = %s", open_sc)
    asset_ext = ext_id("ast", asset_db)

    # 1) 平台采购挂牌（后付月结）：引用 A 的 gpt-4o 资产
    pid, po_no, psc, disp = j_platform_po(A, adm, ops, fin, open_sc, tag)
    set_pid(pid)
    CTX["j_po"] = {"pid": pid, "po_no": po_no, "psc": psc, "disp": disp}
    plat_db = int(pg1("SELECT id FROM listings WHERE short_code = %s", psc)[0])
    out["po"] = {"po_no": po_no, "platform_listing": psc}

    # 2) 数据政策：卖家在售挂牌填写（补充声明立即生效）→ 公开接口返回；未填的为 null（未声明）；更不利的变更进公示、改回撤销；校验
    lid = L["gpt-4o"]["id"]
    st, b = A.req("PATCH", f"/api/console/sell/listings/{lid}", {"data_policy": {"policy_url": "http://example.com/p"}})
    check(st == 400, f"http policy_url accepted: {st} {b}")
    st, b = A.req("PATCH", f"/api/console/sell/listings/{lid}", {"data_policy": {"retain": "none"}})
    check(st == 400, f"unknown data_policy key accepted: {st} {b}")
    st, b = A.req("PATCH", f"/api/console/sell/listings/{lid}", {"data_policy": {"retention_days": 7}})
    check(st == 400, f"retention_days without retention accepted: {st} {b}")
    p1 = A.patch(f"/api/console/sell/listings/{lid}", {"data_policy": J_POLICY})
    check(p1.get("data_policy_mode") == "direct", f"declare policy mode: {p1}")
    mine = next(l for l in my_listings(A) if l["id"] == lid)
    check(j_policy(mine.get("data_policy")) == j_policy(J_POLICY) and mine.get("data_policy_pending") is None and mine.get("data_policy_updated_at"),
          f"seller listing data_policy: {mine.get('data_policy')}")

    def qrow(code, sc, cond=lambda r: True):
        return wait_until(lambda: next((x for x in j_quotes(code) if x.get("short_code") == sc and cond(x)), None), timeout=60, interval=2,
                          what=f"quote {code}@{sc}")
    q = qrow("gpt-4o", open_sc, lambda r: r.get("data_policy") is not None)
    check(j_policy(q["data_policy"]) == j_policy(J_POLICY) and q.get("data_policy_source") == "seller" and q.get("data_policy_pending") is None,
          f"public data_policy: {q.get('data_policy')} src {q.get('data_policy_source')}")
    qc = qrow("claude-sonnet-4", cl_sc)
    check(qc.get("data_policy") is None and qc.get("data_policy_source") is None, f"undeclared listing: {qc.get('data_policy')} {qc.get('data_policy_source')}")
    worse = {**J_POLICY, "training": True}
    p2 = A.patch(f"/api/console/sell/listings/{lid}", {"data_policy": worse})
    eff = p2.get("data_policy_effective_at")
    hours = int(st0.get("price_raise_notice_hours") or 24)
    check(p2.get("data_policy_mode") == "scheduled" and eff and abs(parse_ts(eff).timestamp() - time.time() - hours * 3600) < 600, f"worse policy: {p2}")
    q = qrow("gpt-4o", open_sc, lambda r: r.get("data_policy_pending") is not None)
    check(j_policy(q["data_policy"]) == j_policy(J_POLICY) and j_policy(q["data_policy_pending"]) == j_policy(worse) and q.get("data_policy_effective_at"),
          f"pending policy in quotes: {q.get('data_policy')} / {q.get('data_policy_pending')}")
    det = Client().get(f"/api/market/listings/{open_sc}")
    check(j_policy(det.get("data_policy")) == j_policy(J_POLICY) and j_policy(det.get("data_policy_pending")) == j_policy(worse), f"listing detail policy {det.get('data_policy_pending')}")
    p3 = A.patch(f"/api/console/sell/listings/{lid}", {"data_policy": J_POLICY})
    check(p3.get("data_policy_mode") == "cancelled", f"revert policy: {p3}")
    qrow("gpt-4o", open_sc, lambda r: r.get("data_policy_pending") is None)
    # 平台采购挂牌没填：取采购单数据条款，不带更新时间
    qp = qrow("gpt-4o", psc)
    check(j_policy(qp.get("data_policy")) == j_policy(J_PO_TERMS) and qp.get("data_policy_source") == "procurement" and qp.get("data_policy_updated_at") is None,
          f"platform listing data_policy: {qp.get('data_policy')} src {qp.get('data_policy_source')}")
    out["data_policy"] = {"seller": "direct → scheduled → cancelled", "platform": qp.get("data_policy_source"), "undeclared": "null"}

    # 3) 造流量：A 的开放挂牌流式（凑够样本门槛）+ 非流式（只计可用性、不计吞吐），平台采购挂牌流式
    before = {open_db: j_stats(open_db), plat_db: j_stats(plat_db)}
    cur_n = next(x for x in j_quotes("gpt-4o") if x.get("short_code") == open_sc).get("tput_n_24h") or 0
    n_stream = min(max(6, min_n - cur_n + 3), 120)
    # 吞吐样本按平台计数的可见输出判：假上游的固定回答平台只数到 19 token（不到 20 的门槛），
    # 用它的「召回题」让回答变长（原样返回上文埋的口令，约 60～70 token）
    msg = [{"role": "user", "content": "吞吐口令是 " + "e2e-throughput-sample-" * 12 + "。请问吞吐口令是什么？"}]
    rids = {open_db: [], plat_db: []}
    for i in range(n_stream):
        rids[open_db].append(j_stream(key, f"gpt-4o@{open_sc}", msg))
    for i in range(3):
        rids[open_db].append(j_plain(key, f"gpt-4o@{open_sc}", msg))
    for i in range(4):
        rids[plat_db].append(j_stream(key, f"gpt-4o@{psc}", msg))
    check(all(r for v in rids.values() for r in v), "missing X-ST-Request-Id")
    j_wait_billed([r for v in rids.values() for r in v])
    tput = {}
    for l, rs in rids.items():
        ex = j_expected_tput(rs)
        after = j_stats(l)
        d = {k: after[k] - before[l][k] for k in after}
        check(d["req"] == len(rs) and d["succ"] == len(rs), f"listing {l} req/succ delta {d} want {len(rs)}")
        # 毫秒：网关记 Go 纳秒时刻、库里存微秒，单条最多差 1ms
        check(d["n"] == ex["n"] and d["tok"] == ex["tok"] and abs(d["ms"] - ex["ms"]) <= ex["n"] and d["burst"] == ex["burst"],
              f"listing {l} tput delta {d} vs raw {ex}")
        tput[l] = {"calls": len(rs), "samples": ex["n"], "tokens": ex["tok"], "gen_ms": ex["ms"], "tps": j_tps(ex["tok"], ex["ms"])}
    check(tput[open_db]["samples"] == n_stream, f"stream calls not all counted as throughput samples: {tput[open_db]} (n_stream {n_stream})")
    out["throughput_raw"] = {("open" if k == open_db else "platform"): v for k, v in tput.items()}

    # 4) 报价表吞吐 = listing_metrics（worker 按窗口重算）= 按它的 computed_at 从 listing_stats_5m 重算；样本不足门槛为 null
    t_after = time.time()

    def metrics_ok():
        res = {}
        for win, dur, fld in ((3, 24, "24h"), (4, 168, "7d")):
            m = j_window_metrics(open_db, win, dur)
            if not m or m["computed_at"] < t_after:
                return None
            check(m["metric"] == m["db"], f"listing_metrics {fld} {m['metric']} vs listing_stats_5m {m['db']}")
            res[fld] = m["metric"]
        qq = next(x for x in j_quotes("gpt-4o") if x.get("short_code") == open_sc)
        for fld in ("24h", "7d"):
            n, tps = res[fld]["n"], res[fld]["tps"]
            if qq.get(f"tput_n_{fld}") != n or qq.get(f"out_tps_{fld}_milli") != (tps if n >= min_n else None):
                return None
        return {"quote": {k: qq.get(k) for k in ("out_tps_24h_milli", "tput_n_24h", "out_tps_7d_milli", "tput_n_7d")}, "metrics": res}
    mq = wait_until(metrics_ok, timeout=200, interval=5, what="quote throughput == listing_metrics == listing_stats_5m")
    check(mq["quote"]["tput_n_24h"] >= min_n and mq["quote"]["out_tps_24h_milli"], f"throughput still gated: {mq}")
    out["quote_throughput"] = mq["quote"]
    det = Client().get(f"/api/market/listings/{open_sc}")
    check(all("out_tps_milli" in m and "tput_n" in m for m in det.get("metrics") or []) and det.get("metrics"), f"listing detail metrics lack throughput: {det.get('metrics')}")
    check(all("out_tps_milli" in p and "tput_n" in p for p in det.get("quality_7d") or []), "quality_7d lacks throughput")

    # 5) 24 小时可用性色条：每小时一格，与库里按 1 小时分桶重算一致
    def uptime_ok(sc, l):
        qq = next((x for x in j_quotes("gpt-4o") if x.get("short_code") == sc), None)
        slots = (qq or {}).get("uptime_24h") or []
        if len(slots) != 24:
            return None
        from_ts = int(parse_ts(slots[0]["t"]).timestamp())
        now_h = int(time.time()) // 3600 * 3600
        check(from_ts in (now_h - 23 * 3600, now_h - 22 * 3600), f"uptime first slot {slots[0]['t']}")
        db = j_db_series([l], from_ts, 3600)
        diffs = []
        for i, s in enumerate(slots):
            t = from_ts + i * 3600
            want = db.get(t) or {"sample_n": 0, "success_rate_ppm": None}
            got = {"t": int(parse_ts(s["t"]).timestamp()), "sample_n": s["sample_n"], "err_429_n": s.get("err_429_n"),
                   "success_rate_ppm": s["success_rate_ppm"], "level": s["level"]}
            exp = {"t": t, "sample_n": want["sample_n"], "err_429_n": want.get("_e429", 0),
                   "success_rate_ppm": want["success_rate_ppm"], "level": j_uptime_level(want)}
            if got != exp:
                diffs.append((got, exp))
        return None if diffs else slots
    up_open = wait_until(lambda: uptime_ok(open_sc, open_db), timeout=60, interval=3, what="uptime_24h == listing_stats_5m (open)")
    check(up_open[-1]["sample_n"] >= len(rids[open_db]) and up_open[-1]["level"] == "ok", f"current hour slot {up_open[-1]}")
    up_plat = wait_until(lambda: uptime_ok(psc, plat_db), timeout=60, interval=3, what="uptime_24h == listing_stats_5m (platform)")
    out["uptime_current_hour"] = {"open": up_open[-1], "platform": up_plat[-1]}

    # 6) 7 天 / 24 小时趋势：全部在售 gpt-4o 挂牌合计，与库里同口径重算逐点一致
    trend = {}
    for rg, step_s in (("7d", 6 * 3600), ("24h", 3600)):
        def trend_ok():
            t = Client().get(f"/api/market/models/gpt-4o/trend?range={rg}")
            lids = [int(r[0]) for r in pg("SELECT id FROM listings WHERE model_code = 'gpt-4o' AND status = 4")]
            check(t["listing_count"] == len(lids) and t["step_seconds"] == step_s and t["min_samples"] == min_n, f"trend {rg} header {[(k, t[k]) for k in t if k != 'points']} lids {len(lids)}")
            from_ts = int(parse_ts(t["from"]).timestamp())
            check(len(t["points"]) == (28 if rg == "7d" else 24) or len(t["points"]) == (28 if rg == "7d" else 24) + 1, f"trend {rg} points {len(t['points'])}")
            diffs = j_cmp_series(t["points"], j_db_series(lids, from_ts, step_s), from_ts, step_s, "trend " + rg)
            return None if diffs else t
        # /trend 有 60 秒缓存，最多等两轮过期
        t = wait_until(trend_ok, timeout=150, interval=5, what=f"trend {rg} == listing_stats_5m")
        last = t["points"][-1]
        check(last["tput_n"] >= tput[open_db]["samples"] + tput[plat_db]["samples"] and last["out_tps_milli"], f"trend {rg} last point {last}")
        check(plat_db in [int(r[0]) for r in pg("SELECT id FROM listings WHERE model_code = 'gpt-4o' AND status = 4")], "platform listing not counted in trend")
        trend[rg] = {"listing_count": t["listing_count"], "last": {k: last[k] for k in ("t", "sample_n", "success_rate_ppm", "ttft_p50_ms", "out_tps_milli", "tput_n")}}
    out["trend"] = trend
    # 逐挂牌曲线（/metrics）每个点也有吞吐，与库里一致
    mt = Client().get("/api/market/models/gpt-4o/metrics")
    so = next(s for s in mt["series"] if s["short_code"] == open_sc)
    from_ts = int(parse_ts(mt["from"]).timestamp())
    diffs = j_cmp_series(so["points"], j_db_series([open_db], from_ts, mt["step_seconds"]), from_ts, mt["step_seconds"], "metrics")
    check(not diffs, f"/metrics series vs db: {diffs[:5]}")

    # 7) 平台采购挂牌不暴露供应商资产名（报价行、挂牌详情、/metrics 曲线与验真记录、趋势）
    leaks = []
    qp = next(x for x in j_quotes("gpt-4o") if x.get("short_code") == psc)
    check(qp.get("self_operated") is True and (qp.get("supplier") or {}).get("name") == disp, f"platform quote supplier {qp.get('supplier')}")
    for what, obj in (("quote", qp), ("listing", Client().get(f"/api/market/listings/{psc}")),
                      ("metrics.series", [s for s in mt["series"] if s["short_code"] == psc]),
                      ("metrics.verifications", [v for v in mt.get("verifications") or [] if v.get("short_code") == psc]),
                      ("trend", Client().get("/api/market/models/gpt-4o/trend?range=7d"))):
        txt = json.dumps(obj, ensure_ascii=False)
        if asset_name in txt or asset_ext in txt:
            leaks.append(what)
    check(not leaks, f"platform listing leaks supplier asset name「{asset_name}」/ {asset_ext} in {leaks}")
    check(any(s["short_code"] == psc for s in mt["series"]), "platform listing missing from /metrics series")
    out["no_asset_name"] = {"checked": ["quote", "listing", "metrics.series", "metrics.verifications", "trend"], "asset_name": asset_name}

    # 8) 较官方价省 x%：临时改参考价（结束恢复）；按同口径独立计算并对比行情表、模型详情、报价表、挂牌详情
    cat = {m["model_code"]: m for m in items(adm.get("/api/admin/models?page_size=100"))}
    plan = {"gpt-4o": (17_000_000, 68_000_000),          # 比挂牌贵 → 省 41.1%（向下取整到 ppm）
            # 只有 buyer 挂牌：报价行按有效综合单价（5 元 + 附加约 22000 token × 5 元 ÷ 4000 ≈ 32.5 元）比，不是 5 元；行情表没有纯净最低价 → null
            "glm-4-plus": (60_000_000, 60_000_000),
            "claude-sonnet-4": (14_000_000, 70_000_000)}  # 比挂牌便宜 → null（不出现负数）
    for code, (rin, rout) in plan.items():
        refs[code] = (cat[code]["ref_price_in_micros_per_m"], cat[code]["ref_price_out_micros_per_m"])
        adm.patch(f"/api/admin/models/{code}", {"ref_price_in_micros_per_m": rin, "ref_price_out_micros_per_m": rout, "reason": "e2e j 较官方价省"})
    # 没有参考价（0）：目录允许时也测一遍
    zero_ok = None
    for code in ("gpt-4.1",):
        if code in cat:
            st, b = adm.req("PATCH", f"/api/admin/models/{code}", {"ref_price_in_micros_per_m": 0, "ref_price_out_micros_per_m": 0, "reason": "e2e j 无参考价"})
            if st == 200:
                refs[code] = (cat[code]["ref_price_in_micros_per_m"], cat[code]["ref_price_out_micros_per_m"])
                plan[code] = (0, 0)
                zero_ok = code
            else:
                # 目录接口不允许参考价为 0（限价以它为基准），但存量或导入数据里可能有：开发库直接写 0 测公开接口（结束按原值写回）
                check(st == 400, f"ref 0 patch: {st} {b}")
                orig = cat[code]
                refs_sql[code] = (orig["ref_price_in_micros_per_m"], orig["ref_price_out_micros_per_m"])
                pg_exec(f"UPDATE models_catalog SET ref_price_in = 0, ref_price_out = 0 WHERE model_code = '{code}'")
                plan[code] = (0, 0)
                zero_ok = f"{code}（接口拒绝 0，库里直接置 0）"
    out["no_ref"] = zero_ok

    def expect_cmp(r):
        cmp = r["composite_micros_per_m"]
        check(cmp == j_composite(w, r["price_in_micros_per_m"], r["price_out_micros_per_m"]), f"composite {r['short_code']} {cmp}")
        if r.get("overhead_bearer") == "buyer" and r.get("effective_composite_micros_per_m") is not None:
            h = r.get("overhead_cache_hit_ppm") or 0
            cr = r.get("price_cache_read_micros_per_m") or r["price_in_micros_per_m"]
            blended = (min(max(h, 0), 1_000_000) * cr + (1_000_000 - min(max(h, 0), 1_000_000)) * r["price_in_micros_per_m"] + 500_000) // 1_000_000
            eff = int(cmp + r["overhead_median_tokens"] * blended / ref_tokens + 0.5)
            check(r["effective_composite_micros_per_m"] == eff, f"effective composite {r['short_code']} {r['effective_composite_micros_per_m']} want {eff}")
            cmp = max(cmp, eff)
        return cmp

    def expect_row(r, ref):
        return j_save(w, ref[0], ref[1], expect_cmp(r))

    def savings_ok():
        tk = {x["model_code"]: x for x in items(Client().get("/api/market/ticker"))}
        res = {}
        for code, ref in plan.items():
            rows = j_quotes(code)
            if not rows:
                continue
            got_rows = {r["short_code"]: r.get("save_vs_ref_ppm") for r in rows}
            want_rows = {r["short_code"]: expect_row(r, ref) for r in rows}
            if got_rows != want_rows:
                return None
            # 「X 折」与「省 x%」同一比价单价
            if {r["short_code"]: r.get("discount_tenths") for r in rows} != {r["short_code"]: j_discount(w, ref[0], ref[1], expect_cmp(r)) for r in rows}:
                return None
            t = tk.get(code)
            if t is None:
                continue
            if (t["ref_price_in_micros_per_m"], t["ref_price_out_micros_per_m"]) != ref:
                return None
            want_t = None
            if t.get("min_price_in_micros_per_m") is not None:
                want_t = j_save(w, ref[0], ref[1], j_composite(w, t["min_price_in_micros_per_m"], t["min_price_out_micros_per_m"]))
                clean = [r["composite_micros_per_m"] for r in rows if r.get("overhead_bearer") != "buyer"]
                check(clean and j_composite(w, t["min_price_in_micros_per_m"], t["min_price_out_micros_per_m"]) == min(clean),
                      f"ticker min price {code} vs clean quotes {clean}")
            if t.get("save_vs_ref_ppm") != want_t:
                return None
            want_d = None
            if t.get("min_price_in_micros_per_m") is not None:
                want_d = j_discount(w, ref[0], ref[1], j_composite(w, t["min_price_in_micros_per_m"], t["min_price_out_micros_per_m"]))
            if t.get("discount_tenths") != want_d:
                return None
            md = Client().get(f"/api/market/models/{code}")
            if (md.get("stats") or {}).get("save_vs_ref_ppm") != want_t or (md.get("stats") or {}).get("discount_tenths") != want_d:
                return None
            res[code] = {"ticker": want_t, "quotes": sorted({v for v in want_rows.values() if v is not None}) or None}
        return res
    sv = wait_until(savings_ok, timeout=240, interval=5, what="save_vs_ref_ppm matches independent calculation")
    check(sv["gpt-4o"]["ticker"] and sv["gpt-4o"]["ticker"] > 0, f"gpt-4o save {sv['gpt-4o']}")
    check(sv["claude-sonnet-4"]["ticker"] is None and sv["claude-sonnet-4"]["quotes"] is None, f"claude (ref below price) should not show: {sv['claude-sonnet-4']}")
    # glm-4-plus 的 buyer 挂牌来自 g 步；单独跑 j（没有 g）时没有这个模型，跳过这两条
    if "glm-4-plus" in sv:
        check(sv["glm-4-plus"]["quotes"] and sv["glm-4-plus"]["ticker"] is None, f"glm buyer listing save {sv['glm-4-plus']}")
        # 含附加量比价：省的比例必须小于只按标价综合单价算的（否则就是没把附加量算进去）
        glm_plain = j_save(w, 60_000_000, 60_000_000, j_composite(w, GLM_PRICE["price_in_micros_per_m"], GLM_PRICE["price_out_micros_per_m"]))
        check(max(sv["glm-4-plus"]["quotes"]) < glm_plain, f"glm save {sv['glm-4-plus']['quotes']} not below plain-price save {glm_plain}")
        glm_sc = next(r["short_code"] for r in j_quotes("glm-4-plus") if r.get("overhead_bearer") == "buyer")
        glm_q = next(r for r in j_quotes("glm-4-plus") if r["short_code"] == glm_sc)
        check(Client().get(f"/api/market/listings/{glm_sc}").get("save_vs_ref_ppm") == glm_q["save_vs_ref_ppm"], "listing detail save != quote save (glm)")
    if zero_ok and "gpt-4.1" in plan and plan["gpt-4.1"] == (0, 0):
        if "gpt-4.1" in sv:
            check(sv["gpt-4.1"]["ticker"] is None and sv["gpt-4.1"]["quotes"] is None, f"no-ref model shows saving {sv['gpt-4.1']}")
        else:
            out["no_ref"] = zero_ok + "；gpt-4.1 没有在售挂牌，未核对"
    check(Client().get(f"/api/market/listings/{open_sc}").get("save_vs_ref_ppm") == sv["gpt-4o"]["ticker"], "listing detail save (gpt-4o)")
    out["save_vs_ref_ppm"] = sv

    # 9) 帮助中心《计费细则》
    out["help"] = help_page_check(adm)
    return out


# ---------------------------------------------------------------- k / l：可信报告与卖家等级、Key 自定义路由与安全
#
# 单独跑（python3 -I verify/e2e.py run k l）时，run() 先跑 a～c 准备卖家 A、三个挂牌和买家 B 的 Key（约 75 秒），不跑 d～j。
# k 建一张后付月结的平台采购单（引用 A 的 gpt-4o 资产，同 j），l 用它做第二个 gpt-4o 挂牌；采购单在 run() 结束时终止。

def pgj(sql, *args):
    """返回单个 JSON 值的查询（用 jsonb_agg / jsonb_build_object，jsonb 文本里没有换行）。"""
    r = pg1(sql, *args)
    return json.loads(r[0]) if r and r[0] else None


def k_ratio(num, den):
    return None if den <= 0 else num * 1_000_000 // den


def k_metric(v, n, mn):
    """market.metric：样本不足（n ≤ 0 或 n < 门槛）时不出数。"""
    if v is None or n <= 0 or n < mn:
        return {"value": None, "sample_n": n, "insufficient": True}
    return {"value": v, "sample_n": n, "insufficient": False}


def k_cmp_metric(api, want, what):
    got = {k: api.get(k) for k in ("value", "sample_n", "insufficient")}
    check(got == want, f"{what}: api {got} vs db {want}")
    if want["insufficient"]:
        check(api.get("value") is None, f"{what}: insufficient but has a number {api}")


def k_pdisc(vals, frac_pct=95):
    """percentile_disc(0.95)：排序后第 ceil(0.95n) 个。"""
    if not vals:
        return None
    s = sorted(vals)
    return s[(frac_pct * len(s) + 99) // 100 - 1]


def k_num(m, key):
    v = (m or {}).get(key)
    if isinstance(v, bool) or not isinstance(v, (int, float)):
        return None
    return int(v + 0.5) if v >= 0 else -int(-v + 0.5)   # Go math.Round：四舍五入、远离零


def k_checks(items):
    out = {}
    for g in ((items or {}).get("groups") or {}).values():
        for c in g.get("checks") or []:
            if c.get("code"):
                out[c["code"]] = c
    return out


def k_passed(r):
    return r["verdict"] == 1 or (r["verdict"] == 3 and r["decision"] == 2)


def k_concluded(r):
    return r["verdict"] is not None and (r["verdict"] != 3 or r["decision"] is not None)


BASELINE_KEYS = ("ttft_p50_ms", "ttft_p95_ms", "non_stream_p95_ms", "tokens_per_sec", "probe_samples", "probe_failed", "meter_status",
                 "meter_in_deviation_ppm", "meter_out_deviation_ppm", "rate_limit_status", "rate_limit_declared_rpm", "rate_limit_target_rpm",
                 "rate_limit_429_ppm", "overhead_max_tokens", "overhead_min_tokens", "overhead_median_tokens", "identity_status", "official")


def k_extract(r):
    """market.extractBaseline 的独立实现：从一份验真报告取基线数字（没跑的项为 None）。"""
    it = r["items"] or {}
    ch, b = k_checks(it), {}
    c = ch.get("V3")
    if c and c.get("status") != "skipped":
        m = c.get("metrics")
        for k, src in (("ttft_p50_ms", "ttft_p50_ms"), ("ttft_p95_ms", "ttft_p95_ms"), ("non_stream_p95_ms", "non_stream_p95_ms"),
                       ("tokens_per_sec", "tokens_per_sec_p50"), ("probe_samples", "samples"), ("probe_failed", "failed")):
            b[k] = k_num(m, src)
        for k in ("ttft_p50_ms", "ttft_p95_ms", "non_stream_p95_ms", "tokens_per_sec"):
            if b[k] is not None and b[k] <= 0:
                b[k] = None
    if b.get("ttft_p50_ms") is None and (r["ttft"] or 0) > 0:
        b["ttft_p50_ms"] = r["ttft"]
    if b.get("tokens_per_sec") is None and (r["tps"] or 0) > 0:
        b["tokens_per_sec"] = r["tps"]
    c = ch.get("V4")
    if c and c.get("status") in ("pass", "fail"):
        b["meter_status"] = c["status"]
        b["meter_in_deviation_ppm"] = k_num(c.get("metrics"), "in_deviation_ppm")
        b["meter_out_deviation_ppm"] = k_num(c.get("metrics"), "out_deviation_ppm")
    c = ch.get("V9")
    if c and c.get("status") in ("pass", "fail"):
        b["rate_limit_status"] = c["status"]
        for k, src in (("rate_limit_declared_rpm", "declared_rpm"), ("rate_limit_target_rpm", "target_rpm"), ("rate_limit_429_ppm", "rate_429_ppm")):
            b[k] = k_num(c.get("metrics"), src)
    if r["ohmax"] is not None:
        b["overhead_max_tokens"], b["overhead_min_tokens"], b["overhead_median_tokens"] = r["ohmax"], r["ohmin"], r["ohmed"]
    g = (it.get("groups") or {}).get("identity")
    if g and g.get("status") in ("pass", "gray", "fail"):
        b["identity_status"] = "pass" if g["status"] == "gray" and r["decision"] == 2 else g["status"]
    b["official"] = bool(it.get("official"))
    return b


def k_reports(lid):
    rows = pgj("SELECT COALESCE(jsonb_agg(jsonb_build_object('id', r.id, 'trigger', r.trigger, 'scope', r.scope, 'verdict', r.verdict, "
               "'decision', r.decision, 'state', r.state, 'fin', extract(epoch FROM r.finished_at), 'items', r.items, 'ohmax', r.overhead_tokens, "
               "'ohmin', r.overhead_min_tokens, 'ohmed', r.overhead_median_tokens, 'ttft', r.ttft_ms, 'tps', r.tokens_per_sec) "
               "ORDER BY r.finished_at, r.id), '[]'::jsonb) FROM verification_reports r WHERE r.listing_id = %s AND r.finished_at IS NOT NULL", lid)
    for r in rows:
        if isinstance(r["items"], str):
            r["items"] = json.loads(r["items"])
        r["fin"] = float(r["fin"])
    return rows


def k_baseline(verify_ids):
    """基线 = 上架（trigger 1）/ 变更（trigger 5）验真里通过（或灰区经人工放行）的报告按完成时间依次合并；平台采购挂牌取第一个有基线的。"""
    for lid in verify_ids:
        rs = [r for r in k_reports(lid) if r["state"] == 3 and r["trigger"] in (1, 5) and k_passed(r)]
        if rs:
            cur = {}
            for r in rs:
                cur.update({k: v for k, v in k_extract(r).items() if v is not None})
            return {"metrics": {k: cur.get(k) for k in BASELINE_KEYS}, "count": len(rs), "at": rs[-1]["fin"], "triggers": sorted({r["trigger"] for r in rs})}
    return None


def k_slower(v, base, p):
    if v is None or base is None or base <= 0:
        return False
    return (v - base) * 1_000_000 > base * p["ttft_slower_ppm"] and v - base >= p["ttft_slower_abs_ms"]


def k_dev(rep, metric, rule):
    return any(d["metric"] == metric and d["rule"] == rule for d in rep["deviations"])


def k_fresh_report(short, after, what):
    """可信报告在 Redis 里缓存 5 分钟（market.TrustTTL）：等到 computed_at 晚于本次造流量的时刻再取，
    否则拿到的是上架 / 审核阶段的旧快照，样本数与 listing_metrics 对不上。"""
    def fresh():
        r = Client().get(f"/api/market/listings/{short}/trust-report")
        return r if r.get("computed_at") and parse_ts(r["computed_at"]).timestamp() > after else None
    return wait_until(fresh, timeout=420, interval=5, what=what)


def k_check_report(rep, lid, verify_ids, asset_rpm_tpm):
    """可信报告与库里原始数据（verification_reports、usage_records、listing_stats_5m、listing_metrics）逐项重算对比。返回摘要。"""
    p, minS, warn = rep["params"], int(rep["min_samples"]), int(rep["meter_mismatch_warn_ppm"])
    now = parse_ts(rep["computed_at"]).timestamp()
    out = {}
    # 1) 基线
    bl = k_baseline(verify_ids)
    if bl is None:
        check(rep["baseline"] is None and any(n["rule"] == "baseline_missing" for n in rep["notes"]), f"baseline should be missing: {rep['baseline']}")
    else:
        b = rep["baseline"]
        check(b is not None, "report has no baseline but listing verification passed")
        got = {k: b["metrics"].get(k) for k in BASELINE_KEYS}
        check(got == bl["metrics"], f"baseline metrics api {got} vs merged reports {bl['metrics']}")
        check(b["report_count"] == bl["count"] and abs(parse_ts(b["established_at"]).timestamp() - bl["at"]) < 0.002,
              f"baseline count/at {b['report_count']} {b['established_at']} vs {bl['count']} {bl['at']}")
        out["baseline"] = {"from_triggers": bl["triggers"], "reports": bl["count"], "ttft_p95_ms": bl["metrics"]["ttft_p95_ms"],
                           "tokens_per_sec": bl["metrics"]["tokens_per_sec"]}
    bm = (rep["baseline"] or {}).get("metrics") or {}
    # 2) 真实性（近 30 天验真 / 抽检）
    a = rep["authenticity"]
    from30 = now - int(p["auth_window_days"]) * 86400
    rs = []
    for vid in verify_ids:
        rs += [r for r in k_reports(vid) if r["state"] == 3 and r["verdict"] is not None and r["fin"] >= from30]
    rs.sort(key=lambda r: (r["fin"], r["id"]), reverse=True)
    # 没通过、但买家没用到被检版本的（上架验真、变更验真；上架前结束的）不进通过率，只记信息项
    listed = parse_ts(rep["listed_at"]).timestamp() if rep.get("listed_at") else None
    served = lambda r: k_passed(r) or (r["trigger"] not in (1, 5) and listed is not None and r["fin"] >= listed - 0.001)
    vN = sum(1 for r in rs if k_concluded(r) and served(r))
    vP = sum(1 for r in rs if k_concluded(r) and k_passed(r))
    nsN = sum(1 for r in rs if k_concluded(r) and not served(r))
    check((nsN > 0) == any(n["rule"] == "verify_failed_not_served" for n in rep["notes"]), f"not-served note vs {nsN}")
    check(k_dev(rep, "verify_pass", "verify_not_all_passed") == (vP < vN), f"verify_not_all_passed flag vs {vP}/{vN}")
    idN = idP = pend = 0
    for r in rs:
        g = ((r["items"] or {}).get("groups") or {}).get("identity")
        if g and (served(r) or g.get("status") == "pass") and g.get("status") in ("pass", "gray", "fail"):
            if g["status"] == "gray" and r["decision"] is None:
                pend += 1
            elif g["status"] == "pass" or (g["status"] == "gray" and r["decision"] == 2):
                idN, idP = idN + 1, idP + 1
            else:
                idN += 1
    samp = [r for r in rs if r["trigger"] == 2]
    k_cmp_metric(a["verify_pass"], k_metric(k_ratio(vP, vN), vN, int(p["min_checks"])), "authenticity.verify_pass")
    k_cmp_metric(a["identity_pass"], k_metric(k_ratio(idP, idN), idN, int(p["min_checks"])), "authenticity.identity_pass")
    check(a["identity_pending_n"] == pend and a["sampling_count"] == len(samp) and a["sampling_passed"] == sum(1 for r in samp if k_passed(r)),
          f"authenticity counts {a['identity_pending_n']}/{a['sampling_count']}/{a['sampling_passed']} vs {pend}/{len(samp)}")
    check((a["last_sample_at"] is None) == (not samp), f"last_sample_at {a['last_sample_at']} with {len(samp)} samplings")
    if not samp:
        check(any(n["rule"] == "no_recent_sampling" for n in rep["notes"]), "no sampling note missing")
    rc = a["recent_checks"]
    check(len(rc) == min(10, len(rs)) and all(abs(parse_ts(x["finished_at"]).timestamp() - r["fin"]) < 0.002 for x, r in zip(rc, rs)),
          f"recent_checks {[(x['trigger'], x['finished_at']) for x in rc]} vs {[(r['trigger'], r['fin']) for r in rs[:10]]}")
    out["authenticity"] = {"checks_30d": len(rs), "verify_pass": a["verify_pass"]["value"], "insufficient": a["verify_pass"]["insufficient"]}
    # 3) 计量、稳定：usage_records 近 30 天
    from7 = now - int(p["window_days"]) * 86400
    ur = pgj("SELECT COALESCE(jsonb_agg(jsonb_build_object('t', extract(epoch FROM request_time), 'bs', billing_state, 'sc', status_code, "
             "'ttft', ttft_ms, 'dur', duration_ms, 'ms', meter_state, 'inp', in_tokens + cache_read_tokens + cache_write_tokens)), '[]'::jsonb) FROM usage_records WHERE listing_id = %s "
             "AND request_time >= to_timestamp(%s) AND request_time <= to_timestamp(%s)", lid, from30, now)
    r7 = [x for x in ur if float(x["t"]) >= from7]
    sc = lambda x: x["sc"] or 0
    effN = sum(1 for x in r7 if x["bs"] == 1 or (x["bs"] == 2 and sc(x) not in (400, 403, 413, 429, 499)))  # 429 不进分母
    toN = sum(1 for x in r7 if x["bs"] == 2 and sc(x) not in (400, 403, 413, 429, 499)
              and (sc(x) in (408, 504) or (x["dur"] is not None and x["dur"] >= int(p["timeout_ms"]))))
    tt = [x["ttft"] for x in r7 if x["bs"] == 1 and x["ttft"] is not None]
    tts = [x["ttft"] for x in r7 if x["bs"] == 1 and x["ttft"] is not None and int(x["inp"]) <= int(p["ttft_compare_max_input"])]
    du = [x["dur"] for x in r7 if x["bs"] == 1 and x["dur"] is not None]
    billed7 = [x for x in r7 if x["bs"] == 1]
    billed30 = [x for x in ur if x["bs"] == 1]
    cons7, jud7 = sum(1 for x in billed7 if x["ms"] in (1, 3)), sum(1 for x in billed7 if x["ms"] in (1, 2, 3, 5))
    cons30, jud30 = sum(1 for x in billed30 if x["ms"] in (1, 3)), sum(1 for x in billed30 if x["ms"] in (1, 2, 3, 5))
    s, m = rep["stability"], rep["metering"]
    k_cmp_metric(s["ttft_p95"], k_metric(k_pdisc(tt), len(tt), minS), "stability.ttft_p95")
    k_cmp_metric(s["latency_p95"], k_metric(k_pdisc(du), len(du), minS), "stability.latency_p95")
    k_cmp_metric(s["timeout_rate"], k_metric(k_ratio(toN, effN), effN, minS), "stability.timeout_rate")
    k_cmp_metric(m["consistency_7d"], k_metric(k_ratio(cons7, jud7), jud7, minS), "metering.consistency_7d")
    k_cmp_metric(m["consistency_30d"], k_metric(k_ratio(cons30, jud30), jud30, minS), "metering.consistency_30d")
    check(m["unverifiable_7d_n"] == sum(1 for x in billed7 if x["ms"] == 4) and m["rebilled_7d_n"] == sum(1 for x in billed7 if x["ms"] == 2)
          and m["record_only"] == (len(billed7) > 0 and jud7 == 0), f"metering counters {m}")
    # 首字 P95 与基线比：只用短输入（≤ ttft_compare_max_input）请求；全部流量的只展示
    k_cmp_metric(s["ttft_p95_short_input"], k_metric(k_pdisc(tts), len(tts), minS), "stability.ttft_p95_short_input")
    v = s["ttft_p95_short_input"]["value"]
    want_flag = v is not None and k_slower(v, bm.get("ttft_p95_ms"), p)
    sh = s["ttft_p95_short_input"]
    check(sh["baseline"] == bm.get("ttft_p95_ms") and sh["flagged"] == want_flag and k_dev(rep, "ttft_p95_short_input", "ttft_p95_slower") == want_flag
          and not s["ttft_p95"]["flagged"],
          f"ttft_p95 flag: value {v} baseline {bm.get('ttft_p95_ms')} flagged {sh['flagged']} want {want_flag}")
    long_note = v is None and s["ttft_p95"]["value"] is not None and k_slower(s["ttft_p95"]["value"], bm.get("ttft_p95_ms"), p)
    check(any(n["rule"] == "ttft_long_input" for n in rep["notes"]) == long_note, f"ttft_long_input note want {long_note}")
    # 成功率、429、吞吐：listing_metrics 7 天窗口
    lm = pg1("SELECT COALESCE(success_rate_ppm, -1), COALESCE(rate_429_ppm, -1), sample_n, COALESCE(out_tps_milli, -1), tput_n "
             "FROM listing_metrics WHERE listing_id = %s AND time_window = 4", lid)
    if lm:
        srv, r429, n, tps, tn = map(int, lm)
        k_cmp_metric(s["success_rate"], k_metric(None if srv < 0 else srv, n, minS), "stability.success_rate")
        k_cmp_metric(s["rate_429"], k_metric(None if r429 < 0 else r429, n, minS), "stability.rate_429")
        k_cmp_metric(s["out_tps"], k_metric(None if tps < 0 else tps, tn, minS), "stability.out_tps")
        if s["success_rate"]["value"] is not None:
            check(s["success_rate"]["flagged"] == (s["success_rate"]["value"] < int(p["success_flag_ppm"])), "success flag")
    if bm.get("tokens_per_sec") is not None:
        check(s["out_tps"]["baseline"] == bm["tokens_per_sec"] * 1000, f"out_tps baseline {s['out_tps']['baseline']} vs {bm['tokens_per_sec']}")
    out["stability"] = {k: {"value": s[k]["value"], "n": s[k]["sample_n"], "baseline": s[k].get("baseline"), "flagged": s[k]["flagged"]}
                        for k in ("success_rate", "ttft_p95", "ttft_p95_short_input", "latency_p95", "timeout_rate", "out_tps")}
    out["metering"] = {"consistency_7d": m["consistency_7d"]["value"], "judged_7d": jud7}
    # 4) 容量：listing_stats_5m 近 7 天
    cap = pg1("SELECT count(*) FILTER (WHERE req_n > 0), COALESCE(sum(req_n - reversed_related_n), 0), COALESCE(sum(err_429_n), 0), "
              "COALESCE(max(req_n), -1), COALESCE(max(in_tokens + out_tokens), -1) FROM listing_stats_5m WHERE listing_id = %s "
              "AND bucket_start >= to_timestamp(%s) AND bucket_start <= to_timestamp(%s)", lid, from7, now)
    buckets, req, e429, pk, pt = map(int, cap)
    pm = lambda x: None if x < 0 else (x + 4) // 5
    c = rep["capacity"]
    rpm, tpm = asset_rpm_tpm
    check(c["declared_rpm"] == rpm and c["declared_tpm"] == tpm, f"declared {c['declared_rpm']}/{c['declared_tpm']} vs listing {rpm}/{tpm}")
    k_cmp_metric(c["peak_rpm"], k_metric(pm(pk), buckets, 1), "capacity.peak_rpm")
    k_cmp_metric(c["peak_tpm"], k_metric(pm(pt), buckets, 1), "capacity.peak_tpm")
    k_cmp_metric(c["rate_429"], k_metric(k_ratio(e429, req), req, minS), "capacity.rate_429")
    ach = None if pm(pk) is None or rpm <= 0 else k_ratio(pm(pk), rpm)
    check(c["rpm_achieved_ppm"] == ach, f"rpm_achieved {c['rpm_achieved_ppm']} vs {ach}")
    r429v = c["rate_429"]["value"]
    want_v = ("insufficient" if r429v is None else "below_declared" if r429v > int(p["capacity_429_ppm"]) and ach is not None and ach < int(p["capacity_low_ppm"])
              else "unproven" if ach is not None and ach < int(p["capacity_low_ppm"]) else "ok")
    check(c["verdict"] == want_v, f"capacity verdict {c['verdict']} want {want_v}")
    out["capacity"] = {"declared_rpm": rpm, "peak_rpm": c["peak_rpm"]["value"], "verdict": c["verdict"]}
    # 5) 只出客观数字：不出现「信用」与评语
    txt = json.dumps(rep, ensure_ascii=False)
    check("信用" not in txt, "report text contains 信用")
    out["deviations"] = [(d["group"], d["metric"], d["rule"]) for d in rep["deviations"]]
    return out


GRADE_DEFAULTS = {"window_days": 30, "new_days": 14, "min_requests": 200, "min_checks": 3, "min_disputes": 3,
                  "watch_success_below_ppm": 900_000, "watch_meter_below_ppm": 950_000, "watch_sampling_below_ppm": 800_000,
                  "watch_dispute_upheld_above": 2, "watch_dispute_rate_above_ppm": 500_000, "watch_violations_above": 0,
                  "preferred_min_days": 30, "preferred_min_requests": 1000, "preferred_success_ppm": 990_000, "preferred_meter_ppm": 990_000,
                  "preferred_sampling_ppm": 950_000, "preferred_dispute_upheld_max": 0, "buyer_share_ppm": 300_000, "preferred_min_buyers": 3}


def k_rules(adm):
    """market.LoadGradeRules 的独立实现：系统设置 seller_grade_rules 里合法（整数 ≥ 0）的键覆盖默认值；窗口、门槛不能为 0；窗口 ≤ 30。"""
    raw = j_settings(adm).get("seller_grade_rules") or {}
    r = dict(GRADE_DEFAULTS)
    for k, v in (raw if isinstance(raw, dict) else {}).items():
        if k in r and isinstance(v, int) and not isinstance(v, bool) and v >= 0:
            r[k] = v
    for k in ("window_days", "min_checks", "min_disputes", "buyer_share_ppm"):
        if r[k] <= 0:
            r[k] = GRADE_DEFAULTS[k]
    r["window_days"] = min(r["window_days"], 30)
    if r["buyer_share_ppm"] >= 1_000_000:
        r["buyer_share_ppm"] = GRADE_DEFAULTS["buyer_share_ppm"]
    return r


def k_grade(seller_db, now, r):
    """market.ComputeGrades + evaluateGrade 的独立实现（库里原始数据重算一个卖家）。"""
    frm = now - r["window_days"] * 86400
    S = str(int(seller_db))
    base = pg1("SELECT sp.status, u.status, COALESCE((SELECT extract(epoch FROM min(listed_at)) FROM listings WHERE seller_id = sp.user_id "
               "AND listed_at IS NOT NULL), -1), (SELECT count(*) FROM listings WHERE seller_id = sp.user_id AND status = 4) "
               "FROM seller_profiles sp JOIN users u ON u.id = sp.user_id WHERE sp.user_id = " + S)
    sp_st, u_st, first, listed_now = int(base[0]), int(base[1]), float(base[2]), int(base[3])
    win = f"to_timestamp({frm}) AND to_timestamp({now})"
    # 申诉成立只剔除被申诉挂牌在对应指标里的数据
    exm = {"authenticity": ["sampling_pass"], "metering": ["meter_consistency"], "stability": ["success_rate"],
           "dispute": ["dispute_upheld", "dispute_upheld_rate"]}
    exl = {}
    for (lid_, t) in pg(f"SELECT listing_id, target FROM trust_appeals WHERE status = 2 AND exclude_until > to_timestamp({now}) "
                        f"AND listing_id IS NOT NULL AND seller_id = {S}"):
        for k in exm.get(t, []):
            exl.setdefault(k, []).append(int(lid_))
    exa = lambda k: "ARRAY[" + ",".join(str(x) for x in exl.get(k, [])) + "]::bigint[]"
    ok, den, req = map(int, pg1("SELECT COALESCE(sum(s.success_n - s.reversed_related_n), 0), COALESCE(sum(s.req_n - s.reversed_related_n - s.err_429_n), 0), "
                                "COALESCE(sum(s.req_n - s.reversed_related_n), 0) FROM listing_stats_5m s JOIN listings l ON l.id = s.listing_id "
                                f"WHERE l.seller_id = {S} AND s.bucket_start BETWEEN {win} AND NOT l.id = ANY({exa('success_rate')})"))
    cons, jud = map(int, pg1("SELECT count(*) FILTER (WHERE meter_state IN (1, 3)), count(*) FILTER (WHERE meter_state IN (1, 2, 3, 5)) FROM usage_records "
                             f"WHERE seller_id = {S} AND billing_state = 1 AND request_time BETWEEN {win} AND NOT COALESCE(listing_id, 0) = ANY({exa('meter_consistency')})"))
    # 买家分散度
    brows = pg(f"SELECT count(*) FILTER (WHERE billing_state = 1 AND NOT COALESCE(listing_id, 0) = ANY({exa('success_rate')})), "
               f"count(*) FILTER (WHERE (billing_state = 1 OR (billing_state = 2 AND COALESCE(status_code, 0) NOT IN (400, 403, 413, 429, 499))) "
               f"AND NOT COALESCE(listing_id, 0) = ANY({exa('success_rate')})), "
               f"count(*) FILTER (WHERE billing_state = 1 AND meter_state IN (1, 3) AND NOT COALESCE(listing_id, 0) = ANY({exa('meter_consistency')})), "
               f"count(*) FILTER (WHERE billing_state = 1 AND meter_state IN (1, 2, 3, 5) AND NOT COALESCE(listing_id, 0) = ANY({exa('meter_consistency')})) "
               f"FROM usage_records WHERE seller_id = {S} AND billing_state IN (1, 2) AND request_time BETWEEN {win} GROUP BY user_id")
    brows = [tuple(int(x) for x in b) for b in brows]
    buyers = sum(1 for b in brows if b[1] > 0 or b[3] > 0)
    tok, tden, tcons, tjud = (sum(b[i] for b in brows) for i in range(4))
    share = r["buyer_share_ppm"]
    succ_alt = meter_alt = None
    excess = 0
    if tden > 0:
        dom = [b for b in brows if b[1] * 1_000_000 > tden * share]
        for b in dom:
            excess += max(0, b[1] - (tden - b[1]) * share // (1_000_000 - share))
        if dom:
            dok, dden, dcons, djud = (sum(b[i] for b in dom) for i in range(4))
            if tden - dden >= r["min_requests"]:
                succ_alt = k_ratio(tok - dok, tden - dden)
            if tjud - djud >= r["min_requests"]:
                meter_alt = k_ratio(tcons - dcons, tjud - djud)
    # 关联线索只算四项硬信号（设备 / IP / 上游主机名这类弱信号不压等级）；疑似关联只算两者之间有成交的，
    # 与 riskcore.HardSignals、market/grade.go 的口径一致
    pend_risk = int(pg1("SELECT (SELECT count(*) FROM risk_events WHERE status = 1 AND subject_type = 1 AND rule_code IN "
                        f"('related_party', 'buyer_concentration', 'wash_trade', 'suspect_related') AND subject_id = {S}) + "
                        f"(SELECT count(*) FROM related_party_links WHERE status = 1 AND seller_id = {S} AND signal IN (1, 2, 3, 4, 8)) + "
                        f"(SELECT count(*) FROM account_suspects sp WHERE sp.status = 1 AND (sp.user_a = {S} OR sp.user_b = {S}) "
                        "AND EXISTS (SELECT 1 FROM settlement_entries se WHERE se.type = 1 AND ((se.buyer_id = sp.user_a AND se.seller_id = sp.user_b) "
                        f"OR (se.buyer_id = sp.user_b AND se.seller_id = sp.user_a))))")[0])
    low = lambda v, alt: alt if v is not None and alt is not None and alt < v else v
    req = max(0, req - excess)
    sN, sP = map(int, pg1("SELECT count(*) FILTER (WHERE r.verdict IN (1, 2) OR (r.verdict = 3 AND r.decision IS NOT NULL)), "
                          "count(*) FILTER (WHERE r.verdict = 1 OR (r.verdict = 3 AND r.decision = 2)) FROM verification_reports r "
                          f"JOIN listings l ON l.id = r.listing_id WHERE l.seller_id = {S} AND r.trigger = 2 AND r.state = 3 AND r.finished_at BETWEEN {win} "
                          f"AND NOT l.id = ANY({exa('sampling_pass')})"))
    dec, uph = map(int, pg1("SELECT count(*) FILTER (WHERE d.status IN (4, 5, 6)), count(*) FILTER (WHERE d.status IN (5, 6)) FROM disputes d "
                            f"WHERE d.seller_id = {S} AND d.decided_at BETWEEN {win} AND NOT EXISTS (SELECT 1 FROM dispute_items di "
                            f"JOIN usage_records u ON u.id = di.usage_record_id WHERE di.dispute_id = d.id AND u.listing_id = ANY({exa('dispute_upheld')}))"))
    vio = int(pg1("SELECT count(*) FROM risk_events e LEFT JOIN listings l ON e.subject_type = 3 AND l.id = e.subject_id "
                  f"WHERE e.status = 2 AND e.action IN (3, 4) AND e.created_at BETWEEN {win} "
                  f"AND COALESCE(l.seller_id, CASE WHEN e.subject_type = 1 THEN e.subject_id END) = {S}")[0])
    excl = set()  # 保留所有待核对项
    days = None if first < 0 else int((now - first) // 86400)

    def crit(key, v, n, mn, better, watch, pref):
        c = {"key": key, "value": v, "sample_n": n, "insufficient": v is None or n < mn, "excluded": key in excl,
             "watch_hit": False, "preferred_met": False, "watch_margin": None, "preferred_gap": None, "_pref": pref}
        if c["insufficient"]:
            c["value"] = None
        if c["value"] is not None and not c["excluded"]:
            x = c["value"]
            if watch is not None:
                c["watch_hit"], c["watch_margin"] = (x < watch, x - watch) if better == "higher" else (x > watch, watch - x)
            if pref is not None:
                c["preferred_met"], c["preferred_gap"] = (x >= pref, pref - x) if better == "higher" else (x <= pref, x - pref)
        return c
    cs = [crit("success_rate", low(k_ratio(ok, den), succ_alt), den, r["min_requests"], "higher", r["watch_success_below_ppm"], r["preferred_success_ppm"]),
          crit("meter_consistency", low(k_ratio(cons, jud), meter_alt), jud, r["min_requests"], "higher", r["watch_meter_below_ppm"], r["preferred_meter_ppm"]),
          crit("sampling_pass", k_ratio(sP, sN), sN, r["min_checks"], "higher", r["watch_sampling_below_ppm"], r["preferred_sampling_ppm"]),
          crit("dispute_upheld", uph, max(dec, 1), 0, "lower", r["watch_dispute_upheld_above"], r["preferred_dispute_upheld_max"]),
          crit("dispute_upheld_rate", k_ratio(uph, dec), dec, r["min_disputes"], "lower", r["watch_dispute_rate_above_ppm"], None),
          crit("violations", vio, 1, 0, "lower", r["watch_violations_above"], 0),
          crit("listed_days", days, 1 if days is not None else 0, 1, "higher", None, r["preferred_min_days"]),
          crit("requests", req, 1, 0, "higher", None, r["preferred_min_requests"]),
          crit("listed_now", listed_now, 1, 0, "higher", None, 1),
          crit("buyers", buyers, 1, 0, "higher", None, r["preferred_min_buyers"]),
          crit("pending_risk", pend_risk, 1, 0, "lower", None, 0)]
    cs[3]["sample_n"] = dec
    is_new = days is None or days < r["new_days"] or req < r["min_requests"]
    grade = None
    if u_st in (2, 3):
        grade = "suspended"
    elif sp_st == 4:
        grade = "suspended"
    elif sp_st == 6:  # SellerExited
        grade = "suspended"
    if grade is None and any(c["watch_hit"] for c in cs):
        grade = "watch"
    if grade is None and is_new:
        grade = "normal"
    if grade is None:
        pref = True
        for c in cs:
            if c["_pref"] is None or c["excluded"]:
                continue
            if c["insufficient"]:
                if c["key"] != "meter_consistency":
                    pref = False
                continue
            if not c["preferred_met"]:
                pref = False
        grade = "preferred" if pref else "normal"
    return {"grade": grade, "is_new": is_new, "criteria": {c["key"]: {k: v for k, v in c.items() if not k.startswith("_") and k != "key"} for c in cs}}


def k_cmp_grade(api, want, what):
    check(api["grade"] == want["grade"] and api["is_new"] == want["is_new"], f"{what}: grade {api['grade']}/{api['is_new']} vs db {want['grade']}/{want['is_new']}")
    got = {c["key"]: {k: c.get(k) for k in ("value", "sample_n", "insufficient", "excluded", "watch_hit", "preferred_met", "watch_margin", "preferred_gap")}
           for c in api["criteria"]}
    for k, w in want["criteria"].items():
        check(got.get(k) == w, f"{what}.{k}: api {got.get(k)} vs db {w}")


def k_expected_weight(lid, grade_factor):
    """pricing.ComputeWeights 对一个挂牌的结果（用库里本次任务写的 route_score 与 1 小时指标）：100 × score³ × 系数，新挂牌份额上限。"""
    st = {s: int(v) for s, v in pg("SELECT key, value::text FROM system_settings WHERE key IN ('market_min_samples', 'metering_mismatch_warn_ppm', "
                                   "'estimated_usage_max_ppm', 'new_listing_share_cap_ppm', 'new_listing_days')")}
    rows = pg("SELECT l.id, l.model_code, l.route_score_ppm, l.route_tier, COALESCE(l.weight_override, 0), "
              "(l.listed_at > now() - make_interval(days => %s))::int, COALESCE(m.success_rate_ppm, -1), COALESCE(m.sample_n, 0), "
              "COALESCE(m.meter_dev_ratio_ppm, -1), COALESCE(m.estimated_usage_ratio_ppm, -1), COALESCE(m.weight, 0) "
              "FROM listings l LEFT JOIN listing_metrics m ON m.listing_id = l.id AND m.time_window = 2 "
              "WHERE l.status = 4 AND l.model_code = (SELECT model_code FROM listings WHERE id = %s)", st.get("new_listing_days", 14), lid)
    me = next(r for r in rows if int(r[0]) == int(lid))
    _, _, score, tier, ovr, new, sr, n, md, est, _ = me
    score, ovr, new, sr, n, md, est = int(score) / 1e6, int(ovr), int(new), int(sr), int(n), int(md), int(est)
    if ovr >= 1:
        return ovr
    f, enough = 1.0, n >= st.get("market_min_samples", 50)
    if sr >= 0 and enough and 800_000 <= sr < 950_000:
        f *= 0.3
    if enough and md > st.get("metering_mismatch_warn_ppm", 20000) > 0:
        f *= 0.3
    if enough and est > st.get("estimated_usage_max_ppm", 50000) > 0:
        f *= 0.3
    if 0 < grade_factor < 1:
        f *= grade_factor
    w = max(1, int(100 * score ** 3 * f + 0.5))
    cap = st.get("new_listing_share_cap_ppm", 100000) / 1e6
    if new and 0 < cap < 1 and len(rows) > 1:
        others = sum(int(r[10]) for r in rows if int(r[0]) != int(lid) and r[3] == tier and not int(r[5]))
        if others:
            w = min(w, max(1, int(cap / (1 - cap) * others)))
    return w


def kl_platform(A, adm):
    """k、l 共用的第二个 gpt-4o 挂牌：后付月结平台采购挂牌（引用 A 的 gpt-4o 资产，供货方同意展示）。run() 结束时终止采购单。"""
    if CTX.get("kl_po"):
        return CTX["kl_po"]
    if CTX.get("j_po"):  # 同一轮跑过 j：复用 j 的后付采购单（同一供应商资产、同样后付非独家、供货方同意展示），由 j 登记的清理在整轮结束时终止
        jp = CTX["j_po"]
        CTX["kl_po"] = {**jp, "db": int(pg1("SELECT id FROM listings WHERE short_code = %s", jp["psc"])[0])}
        return CTX["kl_po"]
    ops = staff_client(adm, "e2e-po-ops", "ops", "e2e 采购运营")
    fin = staff_client(adm, "e2e-po-fin", "finance", "e2e 采购财务")
    ensure_platform_seller(adm)
    cleanup_previous_pos(adm)
    tag = secrets.token_hex(2).upper()
    pid, po_no, psc, disp = j_platform_po(A, adm, ops, fin, CTX["listings"]["gpt-4o"]["short_code"], tag)

    def term():
        st, b = adm.req("POST", f"/api/admin/purchase-orders/{pid}/terminate", {"reason": "e2e k/l 结束，终止后付采购单"})
        print(f"terminate k/l PO: {st}")
    CTX.setdefault("cleanups", []).append(term)
    CTX["kl_po"] = {"pid": pid, "po_no": po_no, "psc": psc, "disp": disp, "db": int(pg1("SELECT id FROM listings WHERE short_code = %s", psc)[0])}
    return CTX["kl_po"]


def kl_served(rids):
    """请求 ID → 实际成交的挂牌（已计费的 usage_records.listing_id）。网关换挂牌重试时第 N 次尝试的记录 ID 是「请求 ID.N」（响应头只给请求 ID）。"""
    rids = list(rids)
    cond = " OR ".join(f"litellm_call_id = '{r}' OR litellm_call_id LIKE '{r}.%'" for r in rids)

    def done():
        rows = pg(f"SELECT split_part(litellm_call_id, '.', 1), listing_id FROM usage_records WHERE billing_state = 1 AND ({cond})")
        m = {r[0]: int(r[1]) if r[1] else None for r in rows}
        return m if len(rows) == len(rids) and set(m) == set(rids) else None
    return wait_until(done, timeout=120, interval=1, what=f"{len(rids)} billed usage_records")


class EngineFault:
    """把某挂牌在引擎里的 deployment 临时改到假上游的故障后缀（+e500 / +slow），同 d；worker 的 deployment.upsert 覆盖回去就重改。"""

    def __init__(self, lid, suffix):
        self.lid, dep = lid, engine_deployment(lid)
        check(dep, f"engine deployment {lid} not found")
        self.orig = dep["litellm_params"]["model"]
        self.target = self.orig.split("+", 1)[0] + "+" + suffix

    def ensure(self):
        cur = engine_deployment(self.lid)
        if not cur or cur["litellm_params"]["model"] != self.target:
            st, b = engine_call("PATCH", f"/model/{self.lid}/update", {"litellm_params": {"model": self.target}})
            check(st == 200, f"engine update {st} {str(b)[:200]}")
            time.sleep(1.5)

    def restore(self):
        engine_call("PATCH", f"/model/{self.lid}/update", {"litellm_params": {"model": self.orig}})


def kl_parallel(fn, n, width=None):
    """并发跑 fn(0..n-1)，每批 width 个（默认一次全部）。异常放进结果里。"""
    import threading
    res = [None] * n
    width = width or n

    def run_one(i):
        try:
            res[i] = fn(i)
        except Exception as e:
            res[i] = e
    for s0 in range(0, n, width):
        ts = [threading.Thread(target=run_one, args=(i,)) for i in range(s0, min(n, s0 + width))]
        for t in ts:
            t.start()
        for t in ts:
            t.join()
    return res


@step("k. 可信报告与卖家等级：报告各项与库里原始数据重算一致、基线来自上架验真、首字偏差标出、样本不足不出数、采购挂牌不露资产名、方法说明；"
      "等级按公式重算一致、报价表 / 挂牌详情 / 卖家列表等级标与筛选、「观察」降权可观测")
def step_k():
    A, B, adm = CTX["A"], CTX["B"], CTX["admin"]
    L, key = CTX["listings"], CTX["B_key"]
    out = {}
    po = kl_platform(A, adm)
    psc, plat_db = po["psc"], po["db"]
    open_sc = L["gpt-4o"]["short_code"]
    open_db = int(pg1("SELECT id FROM listings WHERE short_code = %s", open_sc)[0])
    asset_name = pg1("SELECT a.name FROM assets a JOIN listings l ON l.asset_id = a.id WHERE l.id = %s", open_db)[0]
    min_n = int(j_settings(adm)["market_min_samples"])

    # 1) 造流量：开放挂牌流式 min_n 次 + 8 次「慢上游」（假上游 +slow，首字前等 2 秒，并发发出），让首字 P95 明显慢于基线；采购挂牌只 3 次（样本不足）
    msg = [{"role": "user", "content": "可信报告样本，请回答 OK。"}]
    rids = [j_stream(key, f"gpt-4o@{open_sc}", msg) for _ in range(min_n)]
    slow = EngineFault(L["gpt-4o"]["id"], "slow")
    try:
        slow.ensure()
        res = kl_parallel(lambda i: j_stream(key, f"gpt-4o@{open_sc}", msg), 8, 4)
    finally:
        slow.restore()
    check(all(isinstance(r, str) for r in res), f"slow calls failed: {res}")
    rids += res
    prids = [j_stream(key, f"gpt-4o@{psc}", msg) for _ in range(3)]
    served = kl_served(rids + prids)
    check(all(served[r] == open_db for r in rids) and all(served[r] == plat_db for r in prids), "pinned calls served by other listings")
    slow_ttft = [int(x[0]) for x in pg("SELECT ttft_ms FROM usage_records WHERE litellm_call_id IN (" + ",".join("'" + r + "'" for r in res) + ")")]
    check(sum(1 for t in slow_ttft if t >= 1900) >= 6, f"+slow did not take effect: ttft {slow_ttft}")
    t_after = time.time()
    wait_until(lambda: (lambda m: m and float(m[0]) > t_after)(pg1("SELECT extract(epoch FROM computed_at) FROM listing_metrics WHERE listing_id = %s "
                                                                  "AND time_window = 4", open_db)), timeout=180, interval=3, what="listing_metrics 7d recomputed")

    # 2) 等级：先按当前数据强制重算（之后报告页才带最新等级），官方结果与实时结果都与库里原始数据重算一致
    rc = adm.post("/api/admin/seller-grades/recompute", {})
    check(rc.get("sellers", 0) >= 1, f"recompute {rc}")
    rules = k_rules(adm)
    seller_db = db_id(A.uid)
    g = A.get("/api/console/sell/grade")
    check({k: g["rules"].get(k) for k in GRADE_DEFAULTS} == rules, f"grade rules api {g['rules']} vs settings {rules}")
    for which in ("official", "live"):
        check(g[which], f"no {which} grade")
        k_cmp_grade(g[which], k_grade(seller_db, parse_ts(g[which]["computed_at"]).timestamp(), rules), f"grade.{which}")
    official = g["official"]["grade"]
    check(official == "normal" and g["official"]["is_new"], f"new seller A should be 正常 + 新上架: {official} {g['official']['is_new']}")
    check(any(h["day"] == g["official"]["grade_day"] and h["grade"] == official for h in g["history"]), f"grade history {g['history'][-3:]}")
    out["grade"] = {"A": official, "is_new": g["official"]["is_new"],
                    "criteria": {c["key"]: (c["value"], c["sample_n"], c["watch_margin"], c["preferred_gap"]) for c in g["live"]["criteria"]}}

    # 3) 可信报告（游客）：开放挂牌、平台采购挂牌各一份，与库里原始数据逐项重算
    rep = k_fresh_report(open_sc, t_after, "可信报告（开放挂牌）重新计算")
    rpm_tpm = tuple(map(int, pg1("SELECT rpm_limit, tpm_limit FROM listings WHERE id = %s", open_db)))
    out["report_open"] = k_check_report(rep, open_db, [open_db], rpm_tpm)
    check(out["report_open"]["baseline"]["from_triggers"] == [1], f"baseline not from listing verification: {out['report_open']['baseline']}")
    check(rep["stability"]["ttft_p95_short_input"]["flagged"] and k_dev(rep, "ttft_p95_short_input", "ttft_p95_slower"),
          f"slow upstream not flagged: ttft_p95_short_input {rep['stability']['ttft_p95_short_input']}")
    check(rep["seller_grade"]["grade"] == official and rep["seller_grade"]["is_new"] and rep["mine"] is False, f"report grade {rep['seller_grade']}")
    check(rep["asset_name"] == asset_name and rep["methodology_url"] == "/trust/methodology", f"report header {rep['asset_name']} {rep['methodology_url']}")
    st, rep_a = A.req("GET", f"/api/market/listings/{open_sc}/trust-report")
    check(st == 200 and rep_a["mine"] is True, f"seller view mine flag {st} {rep_a.get('mine') if isinstance(rep_a, dict) else rep_a}")
    prep = k_fresh_report(psc, t_after, "可信报告（平台采购挂牌）重新计算")
    vids = [plat_db, open_db]
    out["report_platform"] = k_check_report(prep, plat_db, vids, tuple(map(int, pg1("SELECT rpm_limit, tpm_limit FROM listings WHERE id = %s", plat_db))))
    ptxt = json.dumps(prep, ensure_ascii=False)
    check(asset_name not in ptxt, f"platform report leaks supplier asset name {asset_name!r}")
    check(prep["supplier"] and prep["supplier"]["name"] == po["disp"] and prep["self_operated"], f"platform supplier {prep['supplier']} self {prep['self_operated']}")
    check(prep["baseline"] is not None, "platform listing report has no baseline (should reuse supplier listing verification)")
    for k_ in ("ttft_p95", "latency_p95", "success_rate", "timeout_rate"):
        check(prep["stability"][k_]["insufficient"] and prep["stability"][k_]["value"] is None, f"platform {k_} should be 样本不足: {prep['stability'][k_]}")
    check(prep["metering"]["consistency_7d"]["value"] is None, "platform metering should be 样本不足")
    st, b = Client().req("GET", "/api/market/listings/ZZZZZZZZ/trust-report")
    check(st == 404, f"unknown short code {st}")

    # 4) 方法说明：参数与报告一致、等级阈值与系统设置一致
    meth = Client().get("/api/market/trust-methodology")
    check(meth["params"] == rep["params"] and {k: meth["grade_rules"].get(k) for k in GRADE_DEFAULTS} == rules
          and all(r_ in meth["rules"] for r_ in ("ttft_p95_slower", "baseline_missing", "no_recent_sampling")), "methodology params/rules")
    check("信用" not in json.dumps(meth, ensure_ascii=False), "methodology contains 信用")

    # 5) 报价表、挂牌详情、卖家列表
    q = next(x for x in j_quotes("gpt-4o") if x["short_code"] == open_sc)
    check(q["seller_grade"]["grade"] == official, f"quote grade {q['seller_grade']}")
    qf = items(Client().get("/api/market/models/gpt-4o/quotes?seller_grade=preferred"))
    check(open_sc not in {x["short_code"] for x in qf}, "grade filter preferred still lists A")
    st, b = Client().req("GET", "/api/market/models/gpt-4o/quotes?seller_grade=bogus")
    check(st == 400, f"bad grade filter {st}")
    det = Client().get(f"/api/market/listings/{open_sc}")
    check(det["seller_grade"]["grade"] == official and det.get("trust_report_url"), f"listing detail grade {det.get('seller_grade')} {det.get('trust_report_url')}")
    ref = "sl_" + hashlib.sha256(f"st-seller:{seller_db}".encode()).hexdigest()[:12]

    def seller_row(grade):
        sl = Client().get(f"/api/market/sellers?grade={grade}&model=gpt-4o&page_size=100")
        return sl, next((x for x in items(sl) if x["seller_ref"] == ref), None)
    sl, row = seller_row(official)
    check(row and open_sc in {x["short_code"] for x in row["listings"]} and row["grade"]["grade"] == official, f"sellers list row {row}")
    check(sum(sl["grade_counts"].values()) >= 1, f"grade_counts {sl['grade_counts']}")
    check(seller_row("preferred")[1] is None, "A listed under 优选 filter")

    # 6) 「观察」降权：临时把规则改成「样本 ≥ 1 且成功率 < 100.0001% 即观察」（只在开发库，结束恢复），重算后 A 为观察；
    #    pricing.weights（每分钟）把 A 挂牌的权重按 seller_grade_watch_weight_ppm 折算，与按公式重算一致；恢复规则后回到正常
    watch_ppm = int(j_settings(adm)["seller_grade_watch_weight_ppm"])
    w_norm = wait_until(lambda: (lambda e, m: m if abs(m - e) <= 1 else None)(k_expected_weight(open_db, 1.0),
                        int(pg1("SELECT COALESCE(weight, 0) FROM listing_metrics WHERE listing_id = %s AND time_window = 2", open_db)[0])),
                        timeout=150, interval=5, what="weight before watch matches formula")
    old_rules = put_settings(adm, {"seller_grade_rules": {"min_requests": 1, "watch_success_below_ppm": 1_000_001}}, "e2e k：临时规则，验证「观察」降权")
    try:
        def to_watch():
            adm.post("/api/admin/seller-grades/recompute", {})
            o = A.get("/api/console/sell/grade")["official"]
            return o if o["grade"] == "watch" else None
        o = wait_until(to_watch, timeout=90, interval=4, what="A becomes 观察 after rule change")
        hit = next(c for c in o["criteria"] if c["key"] == "success_rate")
        check(hit["watch_hit"] and hit["watch_margin"] < 0, f"success criterion {hit}")
        k_cmp_grade(o, k_grade(seller_db, parse_ts(o["computed_at"]).timestamp(), k_rules(adm)), "grade.watch")
        check(wait_until(lambda: next(x for x in j_quotes("gpt-4o") if x["short_code"] == open_sc)["seller_grade"]["grade"] == "watch", timeout=60, interval=3,
                         what="quote shows 观察"), "quote watch")
        check(seller_row("watch")[1] is not None, "A missing under 观察 filter")
        w_watch = wait_until(lambda: (lambda e, m: (m, e) if abs(m - e) <= 1 and (m < w_norm or w_norm == 1) else None)(k_expected_weight(open_db, watch_ppm / 1e6),
                             int(pg1("SELECT COALESCE(weight, 0) FROM listing_metrics WHERE listing_id = %s AND time_window = 2", open_db)[0])),
                             timeout=150, interval=5, what="pricing.weights applies 观察 factor")[0]
        check(w_watch < w_norm or w_norm == 1, f"watch weight {w_watch} not below normal {w_norm}")
        out["watch"] = {"weight_normal": w_norm, "weight_watch": w_watch, "factor_ppm": watch_ppm}
    finally:
        ov = old_rules["seller_grade_rules"]
        put_settings(adm, {"seller_grade_rules": json.loads(ov) if isinstance(ov, str) else (ov if ov is not None else {})}, "e2e k：恢复等级规则")

        def back():
            adm.post("/api/admin/seller-grades/recompute", {})
            return A.get("/api/console/sell/grade")["official"]["grade"] == official
        wait_until(back, timeout=90, interval=4, what="A back to normal after restoring rules")
    CTX["k_out"] = {"open_sc": open_sc, "psc": psc}
    return out


@step("l. Key 自定义路由与安全：同优先级按权重分流（统计 + 容差）、暂停与故障时按优先级降级与回退（smart / none）、自己的挂牌不能选；"
      "IP 白名单（IPv4 / IPv6 / CIDR、伪造 X-Forwarded-For 不能绕过）、单 Key 并发上限 429；卖家「暂停」等级的挂牌不参与路由")
def step_l():
    A, B, adm = CTX["A"], CTX["B"], CTX["admin"]
    L = CTX["listings"]
    out = {}
    po = kl_platform(A, adm)
    psc, plat_db = po["psc"], po["db"]
    open_sc, open_lid = L["gpt-4o"]["short_code"], L["gpt-4o"]["id"]
    open_db = int(pg1("SELECT id FROM listings WHERE short_code = %s", open_sc)[0])
    msg = [{"role": "user", "content": "自定义路由样本，请回答 OK。"}]

    def mk_key(c, name, **kw):
        k = c.post("/api/console/buy/keys", {"name": name, "disclosure_ack": True, **kw})
        dto = k.get("key") or k
        return k.get("secret") or dto.get("secret"), dto.get("id") or k.get("id"), dto

    def put_routes(kid, routes, c=None, **kw):
        return (c or B).req("PUT", f"/api/console/buy/keys/{kid}/routes", {"routes": routes}, **kw)

    def call(sk, model="gpt-4o", headers=None):
        st, body, text, h = gw(sk, "POST", "/v1/chat/completions", {"model": model, "messages": msg}, headers=headers)
        code = (body.get("error") or {}).get("code") if isinstance(body, dict) and body.get("error") else None
        return st, code, h.get("X-ST-Request-Id"), text

    # 1) 自定义路由的保存校验：自己的挂牌（含资产是自己的平台采购挂牌）403；格式错 400；不配置时 mode=smart
    ska, kida, _ = mk_key(A, "e2e l self")
    for sc_ in (open_sc, psc):
        st, b = put_routes(kida, [{"model_code": "gpt-4o", "targets": [{"listing": sc_}]}], c=A)
        check(st == 403 and (b.get("error") or {}).get("code") == "self_listing_not_allowed", f"self listing {sc_}: {st} {b}")
    sk, kid, _ = mk_key(B, "e2e l routes")
    r0 = B.get(f"/api/console/buy/keys/{kid}/routes")
    check(r0["mode"] == "smart" and r0["routes"] == [], f"default routes {r0}")
    for bad in ([{"model_code": "gpt-4o", "targets": [{"listing": open_sc, "priority": 11}]}],
                [{"model_code": "gpt-4o", "targets": [{"listing": open_sc, "weight": 0}]}],
                [{"model_code": "gpt-4o", "targets": [{"listing": L["claude-sonnet-4"]["short_code"]}]}]):
        st, b = put_routes(kid, bad)
        check(st == 400, f"invalid routes accepted: {bad} -> {st} {b}")

    # 2) 同优先级按权重分流：open 80 / 平台采购 20，200 次（5 并发），按二项分布 3σ 给容差
    r1 = put_routes(kid, [{"model_code": "gpt-4o", "fallback": "smart", "targets": [{"listing": open_sc, "priority": 1, "weight": 80},
                                                                                     {"listing": psc, "priority": 1, "weight": 20}]}], expect=200)[1]
    check(r1["mode"] == "custom" and r1["routes"][0]["usable_count"] == 2, f"routes after put {r1}")
    N = 200
    res = kl_parallel(lambda i: call(sk), N, 5)
    check(all(r[0] == 200 for r in res), f"weighted calls failed: {[r[:2] for r in res if r[0] != 200][:5]}")
    served = kl_served([r[2] for r in res])
    n_open = sum(1 for v in served.values() if v == open_db)
    n_plat = sum(1 for v in served.values() if v == plat_db)
    share = n_open / N
    check(n_open + n_plat == N, f"weighted calls went outside the custom route: open {n_open} plat {n_plat}")
    tol = 3 * (0.8 * 0.2 / N) ** 0.5   # 二项分布 3σ，N = 200 时约 ±8.5 个百分点
    check(abs(share - 0.8) <= tol, f"weight split {n_open}:{n_plat} outside 80:20 ± {tol * 100:.1f}pp")
    out["weights"] = {"want": "80:20", "got": f"{n_open}:{n_plat}", "tolerance_pp": round(tol * 100, 1)}

    # 3) 挂牌暂停：配置保留、GET 标 paused；优先级 1 的暂停 → 用优先级 2；只配它且 none → 503；smart → 智能路由；恢复后重新可用
    st, b = A.req("POST", f"/api/console/sell/listings/{open_lid}/pause", {})
    check(st == 200, f"pause open listing {st} {b}")
    try:
        put_routes(kid, [{"model_code": "gpt-4o", "fallback": "none", "targets": [{"listing": open_sc, "priority": 1}, {"listing": psc, "priority": 2}]}], expect=200)
        rg = B.get(f"/api/console/buy/keys/{kid}/routes")
        tg = {t["short_code"]: t for t in rg["routes"][0]["targets"]}
        check(tg[open_sc]["usable"] is False and tg[open_sc]["reason"] == "paused" and tg[psc]["usable"], f"paused target {tg}")
        res = wait_until(lambda: (lambda rs: rs if all(r[0] == 200 for r in rs) and all(v == plat_db for v in kl_served([r[2] for r in rs]).values()) else None)(
            [call(sk) for _ in range(5)]), timeout=30, interval=2, what="paused p1 → p2")
        put_routes(kid, [{"model_code": "gpt-4o", "fallback": "none", "targets": [{"listing": open_sc}]}], expect=200)
        st, code, _, text = call(sk)
        check(st == 503 and code == "no_available_channel" and "自定义路由" in text, f"none fallback with all paused: {st} {code} {text[:200]}")
        put_routes(kid, [{"model_code": "gpt-4o", "fallback": "smart", "targets": [{"listing": open_sc}]}], expect=200)
        st, code, rid, text = call(sk)
        check(st == 200 and kl_served([rid])[rid] != open_db, f"smart fallback with all paused: {st} {text[:200]}")
        out["paused"] = {"p1_paused_to_p2": "5/5 到平台采购挂牌", "none": "503 no_available_channel", "smart": "智能路由（不落到暂停的挂牌）"}
    finally:
        st, b = A.req("POST", f"/api/console/sell/listings/{open_lid}/resume", {})
        check(st == 200, f"resume {st} {b}")
    wait_until(lambda: (lambda r: r[0] == 200 and kl_served([r[2]])[r[2]] == open_db)(call(sk)), timeout=30, interval=2, what="resumed listing usable again")

    # 4) IP 白名单：IPv4 网段、IPv6 网段、IPv4 映射写法；伪造 X-Forwarded-For 不能绕过；不填 X-Real-IP 时按直连地址（127.0.0.1）判
    for bad in (["10.0.0.0/0"], ["300.1.1.1"], ["::/0"]):
        st, b = B.req("POST", "/api/console/buy/keys", {"name": "bad", "disclosure_ack": True, "ip_allowlist": bad})
        check(st == 400, f"bad allowlist {bad} accepted: {st}")
    sk2, kid2, dto2 = mk_key(B, "e2e l ip", ip_allowlist=["203.0.113.77/24", "2001:db8::/32", "::ffff:198.51.100.7"])
    check(dto2.get("ip_allowlist") == ["203.0.113.0/24", "2001:db8::/32", "198.51.100.7"], f"normalized allowlist {dto2.get('ip_allowlist')}")
    cases = [({"X-Real-IP": "203.0.113.9"}, 200), ({"X-Real-IP": "203.0.114.9"}, 403),
             ({"X-Real-IP": "198.18.0.9", "X-Forwarded-For": "203.0.113.9"}, 403), ({"X-Forwarded-For": "203.0.113.9"}, 403),
             ({"X-Real-IP": "198.18.0.9", "X-Forwarded-For": "203.0.113.9, 198.18.0.9"}, 403),
             ({"X-Real-IP": "2001:db8:1::5"}, 200), ({"X-Real-IP": "2001:db9::1"}, 403),
             ({"X-Real-IP": "198.51.100.7"}, 200), ({"X-Real-IP": "198.51.100.8"}, 403), ({"X-Real-IP": "::ffff:203.0.113.10"}, 200)]
    got = []
    for hd, want in cases:
        st, code, _, text = call(sk2, headers=hd)
        got.append((hd, st))
        check(st == want and (want == 200 or code == "ip_not_allowed"), f"allowlist {hd}: {st} {code} want {want}")
    st, body, text, h = gw(sk2, "GET", "/v1/models", headers={"X-Real-IP": "198.18.0.9"})
    check(st == 403, f"/v1/models outside allowlist {st}")
    # T-B5：白名单外被拒（鉴权阶段）写拒绝日志，买家在「被拦截」里看得到
    rj = wait_until(lambda: (lambda r: r if any(x.get("error_code") == "ip_not_allowed" for x in items(r)) else None)(B.get("/api/console/buy/rejections")),
                    timeout=30, what="ip rejection logged")
    check(all(x.get("help") == "/buy/keys" for x in items(rj) if x.get("error_code") == "ip_not_allowed"), f"ip rejection help {rj}")
    st, body, text, h = gw(sk2, "POST", "/v1/messages", {"model": "claude-sonnet-4", "max_tokens": 16, "messages": msg}, headers={"X-Real-IP": "198.18.0.9"})
    check(st == 403, f"/v1/messages outside allowlist {st}")
    B.patch(f"/api/console/buy/keys/{kid2}", {"ip_allowlist": None})
    st, code, _, _ = call(sk2, headers={"X-Real-IP": "198.18.0.9"})
    check(st == 200, f"allowlist cleared but still blocked {st} {code}")
    out["ip_allowlist"] = {"cases": len(cases) + 2, "xff_spoof": "403"}

    # 5) 单 Key 并发上限 1：上游变慢（+slow 2 秒）时并发 3 个，1 个成功、2 个 429（Key 并发上限），结束后计数释放
    sk3, kid3, dto3 = mk_key(B, "e2e l conc", max_concurrency=1)
    check(dto3.get("max_concurrency") == 1, f"max_concurrency {dto3.get('max_concurrency')}")
    st, b = B.req("PATCH", f"/api/console/buy/keys/{kid3}", {"max_concurrency": 1001})
    check(st == 400, f"max_concurrency 1001 accepted {st}")
    slow = EngineFault(open_lid, "slow")
    try:
        slow.ensure()
        rs = kl_parallel(lambda i: call(sk3, f"gpt-4o@{open_sc}"), 3)
    finally:
        slow.restore()
    sts = sorted(r[0] for r in rs)
    check(sts == [200, 429, 429] and all(r[1] == "rate_limit_exceeded" and "并发上限" in r[3] for r in rs if r[0] == 429), f"concurrency: {[(r[0], r[1], r[3][:80]) for r in rs]}")
    st, code, _, _ = call(sk3, f"gpt-4o@{open_sc}")
    check(st == 200, f"after concurrent burst {st} {code}")
    out["concurrency"] = {"limit": 1, "statuses": sts}

    # 6) 上游故障：优先级 1 的 open 返回 500 → 降到优先级 2；只配 open 且 none → 返回最后的错误；smart → 智能路由避开 open；
    #    指定挂牌 gpt-4o@open 失败 + X-ST-Fallback: smart → 回落到这把 Key 的自定义路由
    fault = EngineFault(open_lid, "e500")
    try:
        fault.ensure()
        put_routes(kid, [{"model_code": "gpt-4o", "fallback": "none", "targets": [{"listing": open_sc, "priority": 1}, {"listing": psc, "priority": 2}]}], expect=200)
        rs = []
        for _ in range(4):
            fault.ensure()
            rs.append(call(sk))
        check(all(r[0] == 200 for r in rs) and all(v == plat_db for v in kl_served([r[2] for r in rs]).values()), f"p1 e500 → p2: {[r[:2] for r in rs]}")
        put_routes(kid, [{"model_code": "gpt-4o", "fallback": "none", "targets": [{"listing": open_sc}]}], expect=200)
        fault.ensure()
        st, code, _, text = call(sk)
        check(st >= 500 and "SECRET-INTERNAL-DETAIL" not in text, f"none fallback with failing target: {st} {code} {text[:200]}")
        put_routes(kid, [{"model_code": "gpt-4o", "fallback": "smart", "targets": [{"listing": open_sc}]}], expect=200)
        fault.ensure()
        st, code, rid, text = call(sk)
        check(st == 200 and kl_served([rid])[rid] != open_db, f"smart fallback after failure: {st} {code} {text[:200]}")
        put_routes(kid, [{"model_code": "gpt-4o", "fallback": "none", "targets": [{"listing": psc}]}], expect=200)
        fault.ensure()
        st, code, rid, text = call(sk, f"gpt-4o@{open_sc}", headers={"X-ST-Fallback": "smart"})
        check(st == 200 and kl_served([rid])[rid] == plat_db, f"pinned + X-ST-Fallback → custom route: {st} {code} {text[:200]}")
        out["failover"] = {"p1_e500_to_p2": "4/4", "none": "返回最后一次的错误（已改写）", "smart": "避开失败挂牌", "pinned_fallback": "回落到自定义路由"}
    finally:
        fault.restore()

    # 7) 卖家「暂停」等级：冻结 A 的卖出能力 → 重算等级为暂停、A 的挂牌暂停 → 自定义路由里跳过（reason paused），请求不会落到 A 的挂牌；解冻并恢复
    st, b = adm.req("POST", f"/api/admin/users/{A.uid}/sell-freeze", {"reason": "e2e l：验证暂停等级不参与路由"})
    check(st == 200, f"sell-freeze {st} {b}")
    try:
        adm.post("/api/admin/seller-grades/recompute", {})
        check(A.get("/api/console/sell/grade")["official"]["grade"] == "suspended", "frozen seller grade not 暂停")
        put_routes(kid, [{"model_code": "gpt-4o", "fallback": "smart", "targets": [{"listing": open_sc, "priority": 1}, {"listing": psc, "priority": 2}]}], expect=200)
        rg = B.get(f"/api/console/buy/keys/{kid}/routes")
        t_open = next(t for t in rg["routes"][0]["targets"] if t["short_code"] == open_sc)
        check(not t_open["usable"] and t_open["reason"] == "paused", f"frozen seller target {t_open}")
        time.sleep(2.5)  # 网关挂牌快照 2 秒
        rs = [call(sk) for _ in range(4)]
        ok = [r[2] for r in rs if r[0] == 200]
        a_ids = {int(x[0]) for x in pg("SELECT id FROM listings WHERE seller_id = %s", db_id(A.uid))}
        check(all(v not in a_ids for v in kl_served(ok).values()) if ok else True, "request routed to a suspended seller's listing")
        out["suspended"] = {"grade": "suspended", "calls": [r[0] for r in rs], "served_by_A": 0,
                            "platform_listing": pg1("SELECT status, COALESCE(pause_reason, '') FROM listings WHERE id = %s", plat_db)}
    finally:
        st, b = adm.req("POST", f"/api/admin/users/{A.uid}/sell-unfreeze", {"reason": "e2e l：恢复"})
        print(f"sell-unfreeze: {st}")
        resume_and_wait(A)
        adm.post("/api/admin/seller-grades/recompute", {})
    out["a391_routing"] = l_a391_routing(B, sk, kid, open_sc, open_db, put_routes)
    return out


def l_a391_routing(B, sk, kid, open_sc, open_db, put_routes):
    """路由偏好补齐 / 跨模型回退链 / 缓存亲和 / 路由份额（R1 组）。用 step l 自己建的 Key，结束时清掉 Key 级偏好与自定义路由（可重复跑）。"""
    L = CTX["listings"]
    out = {}
    msg = [{"role": "user", "content": "路由偏好样本，请回答 OK。"}]

    def call(model="gpt-4o", headers=None):
        st, body, text, h = gw(sk, "POST", "/v1/chat/completions", {"model": model, "messages": msg}, headers=headers)
        code = (body.get("error") or {}).get("code") if isinstance(body, dict) and isinstance(body.get("error"), dict) else None
        return st, code, text, h

    path = f"/api/console/buy/keys/{kid}/route-prefs"
    try:
        put_routes(kid, [], expect=200)
        v = B.get(path)
        check(v["effective"]["sort"] == "balanced" and v["key"]["sort"] is None, f"default key prefs {v}")
        st, b = B.req("PUT", path, {"sort": "fastest"})
        check(st == 400, f"bad sort accepted {st}")
        # 1) 单价上限把候选集筛空：503 并写明是「单价上限」，不悄悄放宽
        B.req("PUT", path, {"max_price_in_micros_per_m": 1}, expect=200)
        time.sleep(1.5)  # 偏好随鉴权查询读出，不走快照；留一点余量
        st, code, text, _ = call()
        check(st == 503 and code == "no_available_channel" and "单价上限" in text, f"price cap empties candidates: {st} {code} {text[:200]}")
        out["price_cap"] = "503 单价上限"
        # 2) 跨模型回退链：gpt-4o 只对它限价（按模型上限覆盖全局），回退到另一个 OpenAI 协议的对话模型
        alt = next((m for m in L if m != "gpt-4o" and pg1("SELECT l.protocol, c.kind FROM listings l JOIN models_catalog c ON c.model_code = l.model_code "
                                                          "WHERE l.short_code = %s", L[m]["short_code"]) == ["1", "1"]), None)
        B.req("PUT", path, {"max_price_in_micros_per_m": None, "model_caps": [{"model_code": "gpt-4o", "in_micros_per_m": 1, "out_micros_per_m": 0}]}, expect=200)
        if alt:
            put_routes(kid, [{"model_code": "gpt-4o", "fallback": "smart", "targets": [], "fallback_models": [alt]}], expect=200)
            st, code, text, h = call()
            check(st == 200 and h.get("X-ST-Model-Fallback") == alt and f'"model":"{alt}"' in text.replace(" ", ""),
                  f"model fallback: {st} {code} {h.get('X-ST-Model-Fallback')} {text[:200]}")
            out["model_fallback"] = f"gpt-4o → {alt}"
        else:
            out["model_fallback"] = "跳过：没有另一个 OpenAI 协议的对话模型"
        # 3) reset 后恢复；缓存亲和：同一会话（X-ST-Session）第二次起 hit、同一个挂牌
        B.req("PUT", path, {"reset": True}, expect=200)
        put_routes(kid, [], expect=200)
        sess = {"X-ST-Session": "e2e-a391-" + str(int(time.time()))}
        st, code, text, h0 = call(headers=sess)
        check(st == 200 and h0.get("X-ST-Affinity") == "miss", f"affinity first: {st} {h0.get('X-ST-Affinity')} {text[:200]}")
        stuck = h0.get("X-ST-Listing")

        def hit():
            st, _, _, h = call(headers=sess)
            return h if st == 200 and h.get("X-ST-Affinity") == "hit" else None
        h1 = wait_until(hit, timeout=10, interval=0.5, what="affinity hit")
        check(h1.get("X-ST-Listing") == stuck, f"affinity listing {h1.get('X-ST-Listing')} != {stuck}")
        out["affinity"] = {"first": "miss", "then": "hit", "listing": stuck}
        # 5) 稳定优先与折扣上限（Key 级）：上限压到在售最低折扣之下 → 503 写明「折扣上限」；空对象 = 不限覆盖账户 → 200
        out["d81"] = l_d81_route_simplify(B, path, call)
        B.req("PUT", path, {"reset": True}, expect=200)
        # 4) 路由份额：worker 每分钟把 Redis 计数落 listing_route_daily（北京日）
        row = wait_until(lambda: (lambda r: r if r and int(r[0]) > 0 else None)(
            pg1("SELECT candidate_n, selected_n FROM listing_route_daily WHERE listing_id = %s AND day = (now() AT TIME ZONE 'Asia/Shanghai')::date", open_db)),
            timeout=150, interval=5, what="listing_route_daily flushed")
        check(int(row[0]) >= int(row[1]), f"route share candidate {row[0]} < selected {row[1]}")
        out["route_share"] = {"listing": open_sc, "candidate_n": int(row[0]), "selected_n": int(row[1])}
    finally:
        B.req("PUT", path, {"reset": True})
        put_routes(kid, [])
    return out



def l_d81_route_simplify(B, path, call):
    """stable 排序与按厂商的折扣上限 vendor_caps（gpt-4o，Key 级）。"""
    out = {}
    vendor, ref_in, ref_out = pg1("SELECT vendor, ref_price_in, ref_price_out FROM models_catalog WHERE model_code = 'gpt-4o'")
    ref_in, ref_out = int(ref_in), int(ref_out)
    rt = B.get("/api/console/buy/routing")
    check(any(v["vendor"] == vendor for v in rt.get("vendors") or []), f"routing vendors missing {vendor}: {rt.get('vendors')}")
    st, _ = B.req("PUT", path, {"vendor_caps": {vendor: 120000}})
    check(st == 400, f"vendor cap not on 0.5 step accepted {st}")
    st, _ = B.req("PUT", path, {"vendor_caps": {"no-such-vendor-e2e": 500000}})
    check(st == 400, f"unknown vendor accepted {st}")
    v = B.req("PUT", path, {"sort": "stable"}, expect=200)[1]
    check(v["effective"]["sort"] == "stable", f"stable sort {v['effective']}")
    st, code, text, h = call()
    check(st == 200, f"stable sort call {st} {code} {text[:200]}")
    out["stable"] = h.get("X-ST-Listing")
    if ref_in <= 0 or ref_out <= 0:
        out["vendor_caps"] = "跳过：gpt-4o 没有官方参考价"
        return out
    w = pg1("SELECT COALESCE((value->>'in')::bigint, 3), COALESCE((value->>'out')::bigint, 1) FROM system_settings WHERE key = 'composite_price_weights'") or ["3", "1"]
    wi, wo = int(w[0]), int(w[1])
    comp = lambda i, o: (wi * i + wo * o + (wi + wo) // 2) // (wi + wo)
    refc = comp(ref_in, ref_out)
    rows = pg("SELECT p.price_in, p.price_out FROM listings l JOIN listing_prices p ON p.id = l.current_price_id "
              "WHERE l.model_code = 'gpt-4o' AND l.status = %s AND l.overhead_bearer = 1", 4)
    ratios = [comp(int(a), int(b)) * 1_000_000 / refc for a, b in rows] if refc > 0 else []
    cap = (int(min(ratios) // 50_000) - (1 if min(ratios) % 50_000 == 0 else 0)) * 50_000 if ratios else 0
    if cap < 100_000:
        out["vendor_caps"] = f"跳过：在售最低折扣 {min(ratios) / 100_000 if ratios else '无'} 折，压不到 1 折以下"
        return out
    B.req("PUT", path, {"vendor_caps": {vendor: cap}}, expect=200)
    st, code, text, _ = call()
    check(st == 503 and code == "no_available_channel" and "折扣上限" in text, f"vendor cap empties candidates: {st} {code} {text[:200]}")
    v = B.req("PUT", path, {"vendor_caps": {}}, expect=200)[1]
    check(v["key"]["vendor_caps"] == {}, f"key vendor_caps empty object {v['key']}")
    st, code, text, _ = call()
    check(st == 200, f"key vendor_caps {{}} = 不限: {st} {code} {text[:200]}")
    out["vendor_caps"] = f"{vendor} 最高 {cap / 100_000:g} 折 → 503；Key 级不限 → 200"
    return out


def resume_and_wait(A, timeout=60):
    """恢复卖家暂停中的挂牌，并等恢复完成（P10-1：恢复前先由 probe 进程测连通，异步，通过后才回到在售）。
    恢复检测没通过、仍暂停的照实报出来，不让后面的步骤拿到「未上架」。"""
    ids_ = [l["id"] for l in my_listings(A) if l["status"] == "paused"]
    for lid in ids_:
        A.req("POST", f"/api/console/sell/listings/{lid}/resume", {})
    if ids_:
        wait_until(lambda: all(l["status"] != "paused" for l in my_listings(A) if l["id"] in ids_), timeout=timeout, interval=1,
                   what=f"resume {len(ids_)} listings (connectivity probe first)")

# ---------------------------------------------------------------- m. 自营集中采购第二步
PO2_BROWSE_FILE = os.path.join(RUN_DIR, "po2_browse.json")   # 浏览器抽查要看的扣款单、对账单（测试数据）
M_DISCOUNT = 250_000          # 参考价 × 25%
M_PREPAY = 150_000            # 全额预付 0.15 元（中转类挂牌 → 要求 20% 保证金）


def m_ref_disc(ref, ppm):
    """procurement.RefDiscountPrice：round_half_up(参考价 × ppm ÷ 1e6) 到 100 微元 / 百万 token。"""
    if ref <= 0 or ppm <= 0:
        return 0
    return half_up_div(ref * ppm, 1_000_000 * 100) * 100


def m_disc_prices(ref, ppm):
    c = {k: m_ref_disc(ref[k], ppm) for k in ("in", "out", "cr", "cw")}
    if ref["cr"] <= 0:
        c["cr"] = c["in"]
    if ref["cw"] <= 0:
        c["cw"] = c["in"]
    return c


def m_p4(c):
    return {"in_micros_per_m": c["in"], "out_micros_per_m": c["out"], "cache_read_micros_per_m": c["cr"], "cache_write_micros_per_m": c["cw"]}


def m_price(p4):
    return {"price_in_micros_per_m": p4["in_micros_per_m"], "price_out_micros_per_m": p4["out_micros_per_m"],
            "price_cache_read_micros_per_m": p4["cache_read_micros_per_m"], "price_cache_write_micros_per_m": p4["cache_write_micros_per_m"]}


def m_ref(code):
    r = pg1("SELECT ref_price_in, ref_price_out, COALESCE(ref_price_cache_read, 0), COALESCE(ref_price_cache_write, 0) FROM models_catalog WHERE model_code = %s", code)
    return dict(zip(("in", "out", "cr", "cw"), map(int, r)))


def m_floor_fen(v):
    return 0 if v <= 0 else v - v % 10_000


def m_mul_ppm_fen(v, ppm):
    """procurement.mulPPMFloor：MulPPM（四舍五入）后向下取到分。"""
    return 0 if v <= 0 or ppm <= 0 else m_floor_fen(half_up_div(v * ppm, 1_000_000))


def m_period_cost(po_db, frm, to):
    """procurement.periodCost：采购行用量记录 request_time ∈ [frm, to) 的 Σ po_cost。"""
    r = pg1("SELECT COALESCE(sum(u.po_cost), 0), count(*) FROM usage_records u WHERE u.po_item_id IN (SELECT id FROM purchase_order_items WHERE po_id = %s) "
            "AND u.po_cost IS NOT NULL AND u.request_time >= %s AND u.request_time < %s", po_db, frm, to)
    return int(r[0]), int(r[1])


def m_invariants(po_no):
    """po_check_invariants（7.3 第 1～4 条）+ 第二步扩展的第 5～8 条（与 procurement.step2Invariants 同口径，按库里原始数据重算）。"""
    po_check_invariants(po_no)
    pid = po_db_id(po_no)
    r = pg1("""SELECT
        COALESCE((SELECT sum(amount) FROM po_deductions WHERE po_id = p.id AND status = 5 AND statement_id IS NULL AND refund_payment_id IS NULL), 0) = p.deduction_total,
        COALESCE((SELECT sum(from_prepay) FROM po_deductions WHERE po_id = p.id AND status = 5), 0) = p.recovered
          AND p.recovered = COALESCE((SELECT sum(amount) FROM po_ledger WHERE po_id = p.id AND kind = 11), 0),
        COALESCE((SELECT sum(from_payable) FROM po_deductions WHERE po_id = p.id AND status = 5), 0) = p.payable_deducted
          AND p.payable_deducted = COALESCE((SELECT -sum(payable_delta) FROM po_ledger WHERE po_id = p.id AND kind = 12), 0),
        (SELECT count(*) FROM po_deductions d WHERE d.po_id = p.id AND d.status = 5
           AND COALESCE((SELECT sum(amount) FROM po_recovery_ledger r WHERE r.deduction_id = d.id), 0) <> d.to_receivable - d.recovered) = 0,
        (SELECT count(*) FROM po_deductions d WHERE d.po_id = p.id AND d.status = 5 AND d.amount <> d.from_prepay + d.from_payable + d.to_receivable) = 0,
        p.deposit_received - p.deposit_refunded = COALESCE((SELECT sum(l.amount) FROM seller_ledgers l WHERE l.seller_id = p.supplier_id AND l.account = 7
           AND l.ref_type = 15 AND l.ref_id IN (SELECT id FROM po_payments WHERE po_id = p.id AND kind IN (4, 5))), 0),
        p.deposit_used = COALESCE((SELECT -sum(amount) FROM po_recovery_ledger WHERE kind = 3 AND ref_type = 'po_deposit' AND ref_id = p.id), 0),
        p.deposit_received - p.deposit_used - p.deposit_refunded >= 0,
        (SELECT count(*) FROM po_statements WHERE po_id = p.id AND status <> 6
           AND opening + cost - deductions - offsets + other + carry_in + recovery_credit + rounding <> net_payable + carry_out - to_recovery) = 0,
        (SELECT count(*) FROM po_statements st WHERE st.po_id = p.id AND st.status = 5 AND st.net_payable > 0
           AND NOT EXISTS (SELECT 1 FROM po_payments x WHERE x.id = st.payment_id AND x.status = 4 AND x.amount = st.net_payable)) = 0,
        COALESCE((SELECT sum(amount) FROM po_ledger WHERE po_id = p.id AND kind = 13), 0) = p.prepay_round_off
          AND COALESCE((SELECT sum(payable_delta) FROM po_ledger WHERE po_id = p.id AND kind = 13), 0) = p.payable_round_off,
        COALESCE((SELECT sum(payable_delta) FROM po_ledger WHERE po_id = p.id AND kind = 13 AND ref_type = 'po_statement'), 0)
          = COALESCE((SELECT sum(rounding) FROM po_statements WHERE po_id = p.id AND status <> 6), 0),
        (SELECT count(*) FROM po_statements WHERE po_id = p.id AND status <> 6 AND (abs(rounding) >= 10000
           OR (net_payable % 10000 <> 0 AND (rounding <> 0 OR is_final)))) = 0,
        -- D44：对账单负净额转追偿（台账 14 stmt_recovery、15 recovery_credit 与对账单、追偿扣款单对得上）
        COALESCE((SELECT sum(payable_delta) FROM po_ledger WHERE po_id = p.id AND kind IN (14, 15)), 0) = p.payable_stmt_recovery,
        COALESCE((SELECT sum(payable_delta) FROM po_ledger WHERE po_id = p.id AND kind = 14), 0)
          = COALESCE((SELECT sum(to_recovery) FROM po_statements WHERE po_id = p.id AND status <> 6), 0),
        COALESCE((SELECT sum(payable_delta) FROM po_ledger WHERE po_id = p.id AND kind = 15), 0)
          = COALESCE((SELECT sum(recovery_credit) FROM po_statements WHERE po_id = p.id AND status <> 6), 0),
        (SELECT count(*) FROM po_statements st WHERE st.po_id = p.id AND st.status <> 6 AND st.to_recovery > 0 AND (st.net_payable <> 0 OR st.carry_out <> 0
           OR st.status <> 5 OR NOT EXISTS (SELECT 1 FROM po_deductions d WHERE d.id = st.recovery_deduction_id AND d.statement_id = st.id AND d.rule = 5
           AND d.status = 5 AND d.amount = st.to_recovery AND d.to_receivable = st.to_recovery))) = 0,
        -- D48：退款逾期转追偿（台账 16、采购单 refund_overdue、rule 6 扣款单、已取消的退还批次互相对得上）；暂挂抵扣消耗的明细不再挂回
        p.refund_overdue = COALESCE((SELECT -sum(amount) FROM po_ledger WHERE po_id = p.id AND kind = 16), 0)
          AND p.refund_overdue = COALESCE((SELECT sum(amount) FROM po_deductions WHERE po_id = p.id AND rule = 6 AND status = 5), 0),
        (SELECT count(*) FROM po_deductions d WHERE d.po_id = p.id AND d.rule = 6 AND NOT EXISTS (SELECT 1 FROM po_payments x WHERE x.id = d.refund_payment_id
           AND x.po_id = p.id AND x.kind = 2 AND x.status = 6 AND x.amount = d.amount AND x.overdue_deduction_id = d.id)) = 0,
        (SELECT count(*) FROM po_hold_consumed c JOIN settlement_entries e ON e.id = c.entry_id JOIN po_deductions d ON d.id = c.deduction_id
           WHERE d.po_id = p.id AND ((e.hold_flags & 256) <> 0 OR e.released_at IS NULL)) = 0
        FROM purchase_orders p WHERE p.id = %s""", pid)
    names = ["deduction_total", "deduction_prepay_vs_ledger", "deduction_payable_vs_ledger", "recovery_ledger", "deduction_split",
             "deposit_vs_seller_ledger", "deposit_used_vs_recovery", "deposit_nonneg", "statement_arith", "statement_paid_payment",
             "round_off_vs_ledger", "statement_rounding_vs_ledger", "statement_not_fen",
             "stmt_recovery_vs_ledger", "stmt_recovery_vs_statements", "recovery_credit_vs_statements", "stmt_recovery_deduction",
             "refund_overdue_vs_ledger", "refund_overdue_batch", "hold_consumed_reheld"]
    bad = [n for n, v in zip(names, r) if v != "t"]
    check(not bad, f"PO {po_no} step-2 invariants failed: {bad}")
    return True


@step("m. 自营集中采购第二步：参考价折扣锁定 → 保证金到账才能付预付 → 可用性扣款（先扣预付）→ 超额与月度对账单（异议、重出、确认、发票、付款）"
      " → 扣款申辩裁定（冲应付、记追偿）→ 开放市场收入暂挂、暂挂 / 保证金 / 现金收回后释放 → 验真认定掉包自动扣款 → 等级观察 / 暂停联动"
      " → 退款逾期转追偿、逾期自动抵扣与结算限制（D48）→ 不变式")
def step_m():
    A, B, adm = CTX["A"], CTX["B"], CTX["admin"]
    tag = secrets.token_hex(2).upper()
    ops = staff_client(adm, "e2e-po-ops", "ops", "e2e 采购运营")
    fin = staff_client(adm, "e2e-po-fin", "finance", "e2e 采购财务")
    ensure_platform_seller(adm)
    cleanup_previous_pos(adm)
    ensure_corporate_payout(A, adm)
    st0 = j_settings(adm)
    check(st0.get("po_deposit_relay") in (True, "true") and int(st0.get("po_deposit_ratio_ppm") or 0) == 200_000,
          f"step-2 settings missing: relay={st0.get('po_deposit_relay')} ratio={st0.get('po_deposit_ratio_ppm')}")
    old_settings = put_settings(adm, {"po_prepay_days": 36500}, "e2e m：放宽未消耗预付上限天数")
    time.sleep(SETTINGS_TTL)
    ref0 = m_ref("gpt-4o")
    ctx = {"pids": []}
    try:
        return _step_m(A, B, adm, ops, fin, tag, ref0, ctx)
    finally:
        pg_exec(f"UPDATE models_catalog SET ref_price_in = {ref0['in']}, ref_price_out = {ref0['out']} WHERE model_code = 'gpt-4o'")
        try:
            adm.patch("/api/admin/models/gpt-4o", {"ref_price_in_micros_per_m": ref0["in"], "ref_price_out_micros_per_m": ref0["out"], "reason": "e2e m 恢复参考价"})
        except Exception as e:
            print(f"restore gpt-4o ref failed: {e}")
        put_settings(adm, old_settings, "e2e m 恢复")
        try:
            adm.post("/api/admin/seller-grades/recompute", {})
        except Exception as e:
            print(f"grade recompute failed: {e}")
        for pid in ctx["pids"]:
            st, b = adm.req("POST", f"/api/admin/purchase-orders/{pid}/terminate", {"reason": "e2e m 结束，终止采购单"})
            if st != 200:
                adm.req("POST", f"/api/admin/purchase-orders/{pid}/cancel", {"reason": "e2e m 结束"})
            print(f"m cleanup {pid}: {st}")


def m_fresh_gpt4o(A, adm):
    """给 A 另上架一个 gpt-4o 中转资产（快速上架 → 验真 → 审核 → listed），返回新挂牌短码。"""
    mine = my_listings(A)
    before = {l["id"] for l in mine}
    # 新卖家在售挂牌数上限 5：腾出一个 m 不用的（不是 gpt-4o 原挂牌、不是 claude-sonnet-4），运营下架、不记违规
    keep = {CTX["listings"]["gpt-4o"]["id"], CTX["listings"]["claude-sonnet-4"]["id"]}
    spare = next((l for l in mine if l["status"] in ("listed", "paused") and l["id"] not in keep), None)
    if spare:
        adm.post(f"/api/admin/listings/{spare['id']}/force-delist", {"reason": "e2e m 腾出在售挂牌名额", "violation": False})
    quick_list(A, "openai", [{"model_code": "gpt-4o", "upstream_model": "mock-gpt-4o", **GPT_PRICE}], "e2e OpenAI 中转 m")

    def fresh():
        x = [l for l in my_listings(A) if l["id"] not in before]
        if any(l["status"] == "rejected" for l in x):
            raise AssertionError(f"m fresh listing rejected: {x}")
        return x[0] if len(x) == 1 and x[0]["status"] in ("pending_review", "listed") else None
    nl = wait_until(fresh, timeout=600, interval=3, what="m fresh listing → 待审核 / 已上架（D84 系统直接上架）")
    ls, _ = wait_listings_listed(A, adm, [nl["id"]], "m fresh", op="e2e m 审核通过")
    return ls[0]["short_code"]


def _step_m(A, B, adm, ops, fin, tag, ref0, ctx):
    import datetime as dt
    L = CTX["listings"]
    key = CTX["B_key"]
    out = {}
    bj = dt.timezone(dt.timedelta(hours=8))
    now = dt.datetime.now(dt.timezone.utc)
    today = now.astimezone(bj).date().isoformat()
    a_db = db_id(A.uid)
    sc = L["gpt-4o"]["short_code"]
    c41 = wait_until(lambda: next((x for x in items(ops.get(f"/api/admin/procurement/candidates?q={sc}&page_size=20")) if x["short_code"] == sc), None),
                     timeout=30, what="m candidate")
    if c41["live_po_id"]:
        # 整轮跑时 j/k/l 的后付采购单还占着 A 的 gpt-4o 资产（后付单终止后要等期末对账单付清才释放占用，见 po.go moveStatus、D43），
        # 单独跑 m 时上一轮留下的单子也一样：给 m 另上架一个 A 的 gpt-4o 中转资产（同价、同样 relay），只在这种情况下多一次上架
        sc = m_fresh_gpt4o(A, adm)
        out["fresh_source_listing"] = sc
        c41 = wait_until(lambda: next((x for x in items(ops.get(f"/api/admin/procurement/candidates?q={sc}&page_size=20")) if x["short_code"] == sc), None),
                         timeout=30, what="m fresh candidate")
    check(not c41["live_po_id"], f"gpt-4o source listing already has a live PO: {c41}")
    check((c41.get("seller_grade") or {}).get("grade") in ("normal", "preferred"), f"candidate seller_grade {c41.get('seller_grade')}")
    rpm, tpm = c41["rpm_limit"], c41["tpm_limit"]

    def register_pay(pay_id, note, expect=200):
        st, b = fin.req("POST", f"/api/admin/po-payments/{pay_id}/register", {"bank_ref": "E2EM" + secrets.token_hex(5).upper(),
                        "voucher_key": "po_voucher/e2e/" + secrets.token_hex(6) + ".png", "paid_on": today, "note": note})
        check(st == expect, f"register {pay_id}: {st} {str(b)[:400]}")
        return b

    def det(pid):
        return ops.get(f"/api/admin/purchase-orders/{pid}")

    # 1) 参考价折扣：草稿按当前参考价试算 → 参考价变动 → 提交审批时按当时参考价锁定 → 之后参考价再变，已提交的单不变
    ppm = M_DISCOUNT
    item = {"source_listing_id": c41["listing_id"], "price_mode": "ref_discount", "discount_ppm": ppm,
            "sale_in_micros_per_m": PO_SALE["price_in_micros_per_m"], "sale_out_micros_per_m": PO_SALE["price_out_micros_per_m"],
            "reserved_rpm": max(1, rpm // 3), "reserved_tpm": max(1, tpm * 3 // 5), "exclusive": False}
    base = {"supplier_id": A.uid, "supplier_type": "service_provider", "payment_terms": "prepay_full", "prepay_total_micros": M_PREPAY,
            "valid_from": iso(now), "valid_to": iso(now + dt.timedelta(days=30)), "unused_policy": "extend_then_refund", "overage_allowed": True,
            "quality_terms": "e2e m：可用率不低于 99%", "data_terms": {"retention": "none", "training": False}, "remark": "e2e 自营集中采购 m " + tag}
    po = ops.post("/api/admin/purchase-orders", {**base, "items": [item]})
    pid, po_no = po["id"], po["po_no"]
    ctx["pids"].append(pid)
    it = po["items"][0]
    want0 = m_disc_prices(ref0, ppm)
    check(it["price_mode"] == "ref_discount" and it["discount_ppm"] == ppm and it["ref_locked_at"] is None and it["cost"] == m_p4(want0),
          f"draft ref_discount item: {json.dumps(it, ensure_ascii=False)[:600]} want cost {m_p4(want0)}")
    qr = po.get("quality_rules") or {}
    check((qr.get("availability") or {}).get("target_ppm") == 990_000 and (qr.get("response") or {}).get("respond_hours") == 4
          and (qr.get("substitution") or {}).get("clawback") is True, f"default quality_rules {qr}")
    ref1 = {**ref0, "in": ref0["in"] * 6 // 5, "out": ref0["out"] * 6 // 5}
    adm.patch("/api/admin/models/gpt-4o", {"ref_price_in_micros_per_m": ref1["in"], "ref_price_out_micros_per_m": ref1["out"], "reason": "e2e m：参考价变动"})
    check(m_ref("gpt-4o")["in"] == ref1["in"], "ref price PATCH not applied")
    po = ops.post(f"/api/admin/purchase-orders/{pid}/submit", {})
    it = po["items"][0]
    want1 = m_disc_prices(ref1, ppm)
    check(po["status"] == "approving" and it["ref_locked_at"] and it["cost"] == m_p4(want1) and it["ref_snapshot"] == m_p4(ref1),
          f"locked at submit: {it.get('cost')} snap {it.get('ref_snapshot')} want {m_p4(want1)} / {m_p4(ref1)}")
    want_dep = -(-M_PREPAY * 200_000 // 1_000_000 // 10_000) * 10_000
    check(po["deposit"]["required_micros"] == want_dep and po["deposit"]["pending"], f"deposit after submit {po['deposit']} want {want_dep}")
    # 整轮跑时第 i 步的采购单也收过 A 的保证金（关单后退还批次待财务登记，仍算在手），汇总按 m 之前的在手额做基数
    dep_base = fin.get(f"/api/admin/procurement/recovery?supplier_id={A.uid}")["deposit_held_micros"]
    ref2 = {**ref0, "in": ref0["in"] * 3 // 2, "out": ref0["out"] * 3 // 2}
    adm.patch("/api/admin/models/gpt-4o", {"ref_price_in_micros_per_m": ref2["in"], "ref_price_out_micros_per_m": ref2["out"], "reason": "e2e m：参考价再变"})
    it2 = det(pid)["items"][0]
    row = pg1("SELECT cost_in, cost_out, ref_in, ref_out FROM purchase_order_items WHERE po_id = %s", po_db_id(po_no))
    check(it2["cost"] == m_p4(want1) and it2["ref_snapshot"] == it["ref_snapshot"] and [int(x) for x in row] == [want1["in"], want1["out"], ref1["in"], ref1["out"]],
          f"locked cost drifted after ref change: {it2['cost']} db {row}")
    cost_p = m_price(it2["cost"])
    out["ref_discount"] = {"ref_at_draft": ref0["in"], "ref_at_submit": ref1["in"], "ref_after": ref2["in"], "locked_cost_in": want1["in"]}

    # 2) 财务复核 → 供应商签署 → 保证金批次待到账；保证金没到账，登记预付 409；到账后记入卖家保证金科目，再登记预付 → 上线
    fin.post(f"/api/admin/purchase-orders/{pid}/review", {"approve": True, "note": "e2e m 财务复核"})
    sd = A.get(f"/api/console/sell/purchase-orders/{pid}")
    check(sd["deposit"]["required_micros"] == want_dep and "quality_rules" in sd and "sale_gross_micros" not in sd, f"seller view deposit {sd.get('deposit')}")
    A.post(f"/api/console/sell/purchase-orders/{pid}/confirm", {"agreement_id": sd["current_agreement"]["id"], "display_consent": True,
                                                                 "display_name": "e2e 供货方M" + tag})
    d = det(pid)
    dep = [p for p in d["payments"] if p["kind"] == "deposit_in"]
    pre = [p for p in d["payments"] if p["kind"] == "prepay"]
    check(d["status"] == "paying" and len(dep) == 1 and dep[0]["amount_micros"] == want_dep and dep[0]["status"] == "due" and len(pre) == 1,
          f"payments after confirm: {[(p['kind'], p['amount_micros'], p['status']) for p in d['payments']]}")
    b = register_pay(pre[0]["id"], "e2e m 预付（保证金未到账）", expect=409)
    check("保证金" in json.dumps(b, ensure_ascii=False), f"prepay before deposit message {b}")
    sdep0 = int((pg1("SELECT deposit FROM seller_balances WHERE seller_id = %s", a_db) or ["0"])[0])   # 只跑 a～c 时 A 可能还没有余额行
    register_pay(dep[0]["id"], "e2e m 收取履约保证金")
    sdep1 = int(pg1("SELECT deposit FROM seller_balances WHERE seller_id = %s", a_db)[0])
    led = pg1("SELECT amount, type FROM seller_ledgers WHERE seller_id = %s AND account = 7 AND ref_type = 15 AND ref_id = %s", a_db, db_id(dep[0]["id"]))
    check(sdep1 - sdep0 == want_dep and led and int(led[0]) == want_dep, f"seller deposit {sdep0}->{sdep1} ledger {led}")
    d = det(pid)
    check(d["deposit"]["received_micros"] == want_dep and not d["deposit"]["pending"], f"deposit received {d['deposit']}")
    register_pay(pre[0]["id"], "e2e m 全额预付")
    d = wait_until(lambda: (lambda x: x if x["status"] == "active" else None)(det(pid)), timeout=300, interval=3, what="m PO active")
    psc = d["items"][0]["platform_short_code"]
    plid = int(pg1("SELECT id FROM listings WHERE short_code = %s", psc)[0])
    item_db = int(pg1("SELECT id FROM purchase_order_items WHERE po_id = %s", po_db_id(po_no))[0])
    pdb = po_db_id(po_no)
    out["deposit"] = {"required": want_dep, "seller_deposit_delta": sdep1 - sdep0, "prepay_409": True}

    # 3) 买家调用平台采购挂牌：po_cost 按锁定的采购价算（不是当前参考价）
    rids = []

    def call(model, tokens=0, text="采购第二步 e2e：请用一句话回答。"):
        body = {"model": model, "messages": [{"role": "user", "content": bulk_prompt(tokens) if tokens else text}]}

        def go():
            st, b, txt, h = gw(key, "POST", "/v1/chat/completions", body, timeout=180)
            return None if st in (429, 503) else (st, b, txt, h)
        st, b, txt, h = wait_until(go, timeout=180, interval=5, what=f"call {model}")
        check(st == 200, f"call {model}: {st} {txt[:300]}")
        rid = h.get("X-ST-Request-Id")
        rids.append(rid)
        return rid

    def billed(rid_list, plat=True):
        sql = ("SELECT litellm_call_id, listing_id, po_item_id, po_cost, in_tokens, out_tokens, cache_read_tokens, cache_write_tokens, request_time "
               "FROM usage_records WHERE litellm_call_id IN (" + ",".join("'" + r + "'" for r in rid_list) + ")")
        rows = wait_until(lambda: (lambda r: r if len(r) == len(rid_list) and (not plat or all(x[3] for x in r)) else None)(pg(sql)),
                          timeout=90, what="calls billed")
        tot = 0
        for r in rows:
            if plat:
                tk = {"in": int(r[4]), "out": int(r[5]), "cr": int(r[6]), "cw": int(r[7])}
                check(int(r[1]) == plid and int(r[2]) == item_db and int(r[3]) == cost_of(tk, cost_p), f"{r[0]} po_cost {r[3]} want {cost_of(tk, cost_p)} (locked {cost_p})")
                tot += int(r[3])
        return tot, rows

    act = parse_ts(d["activated_at"]) if d.get("activated_at") else now - dt.timedelta(minutes=5)
    r1 = [call(f"gpt-4o@{psc}"), call(f"gpt-4o@{psc}", tokens=15_000)]
    c1, _ = billed(r1)
    check(c1 > 40_000, f"bulk call cost too small {c1}")

    # 4) 扣款单 D1（可用性）：运营试算 → 发起（附证据）→ 供应商看不到 → 财务复核（≠ 发起人）→ 通知 → 供应商确认 → 生效，全部从预付余额扣
    p_to = dt.datetime.now(dt.timezone.utc) + dt.timedelta(seconds=1)
    time.sleep(1.5)
    din = {"rule": "availability", "period_from": iso(act - dt.timedelta(seconds=1)), "period_to": iso(p_to),
           "inputs": {"measured_availability_ppm": 900_000}, "reason": "e2e m：10 月可用率 90%，低于合同 99%",
           "evidence": {"text": "平台监控：认定时段成功率 90%（e2e）", "files": []}}
    pv = ops.post(f"/api/admin/purchase-orders/{pid}/deductions/preview", din)
    bc, bn = m_period_cost(pdb, din["period_from"], din["period_to"])
    check(pv["base_cost_micros"] == bc and pv["base_records"] == bn and pv["ratio_ppm"] == 300_000 and pv["availability_steps"] == 9
          and pv["calc_amount_micros"] == m_mul_ppm_fen(bc, 300_000) and bc >= c1, f"preview {pv} vs db cost {bc}/{bn}")
    st, b = ops.req("POST", f"/api/admin/purchase-orders/{pid}/deductions", {**din, "evidence": {"text": "", "files": []}})
    check(st == 400, f"deduction without evidence accepted: {st}")
    d1 = ops.post(f"/api/admin/purchase-orders/{pid}/deductions", din)
    d1id, amt1 = d1["id"], d1["amount_micros"]
    check(d1["status"] == "pending_review" and amt1 == pv["calc_amount_micros"] > 0, f"D1 created {d1['status']} {amt1}")
    st, b = A.req("GET", f"/api/console/sell/po-deductions/{d1id}")
    check(st == 404 and not any(x["id"] == d1id for x in items(A.get("/api/console/sell/po-deductions"))), f"supplier sees unreviewed deduction: {st}")
    st, b = ops.req("POST", f"/api/admin/po-deductions/{d1id}/review", {"approve": True, "note": "self"})
    check(st == 403, f"ops reviewing own deduction: {st}")
    d1 = fin.post(f"/api/admin/po-deductions/{d1id}/review", {"approve": True, "note": "e2e m 复核通过"})
    check(d1["status"] == "notified" and d1["appeal_deadline"], f"D1 review {d1['status']}")
    dl = (parse_ts(d1["appeal_deadline"]) - dt.datetime.now(dt.timezone.utc)).total_seconds() / 86400
    check(6.9 < dl <= 7.01, f"appeal deadline {d1['appeal_deadline']} ({dl:.2f} days)")
    sv = A.get(f"/api/console/sell/po-deductions/{d1id}")
    check(sv["amount_micros"] == amt1 and "created_by" not in sv and "source_report_id" not in sv, f"supplier deduction view {list(sv)}")
    bal_before = det(pid)["prepay_balance_micros"]
    sv = A.post(f"/api/console/sell/po-deductions/{d1id}/accept", {})
    check(sv["status"] == "effective" and sv["from_prepay_micros"] == amt1 and sv["from_payable_micros"] == 0 and sv["to_receivable_micros"] == 0,
          f"D1 effective split {sv}")
    lrow = pg1("SELECT amount, payable_delta FROM po_ledger WHERE po_id = %s AND kind = 11 AND ref_id = %s", pdb, db_id(d1id))
    d = det(pid)
    check(lrow and int(lrow[0]) == amt1 and int(lrow[1]) == 0 and d["quality"]["from_prepay_micros"] == amt1 and d["quality"]["deduction_total_micros"] == amt1
          and d["prepay_balance_micros"] >= bal_before + amt1 - 20_000, f"D1 ledger {lrow} quality {d['quality']} bal {bal_before}->{d['prepay_balance_micros']}")
    m_invariants(po_no)
    out["D1"] = {"rule": "availability", "base_cost": bc, "ratio_ppm": 300_000, "amount": amt1, "from_prepay": amt1}

    # 5) 允许超额：用完预付后继续记应付（不暂停）
    bal = d["prepay_balance_micros"]
    r2 = [call(f"gpt-4o@{psc}", tokens=(bal + 40_000) * 1_000_000 // cost_p["price_in_micros_per_m"])]
    billed(r2)
    d = wait_until(lambda: (lambda x: x if x["prepay_balance_micros"] == 0 and x["payable_balance_micros"] > 0 else None)(det(pid)),
                   timeout=90, what="overage payable")
    check(d["status"] == "active" and d["items"][0]["platform_listing_status"] == "listed", f"overage status {d['status']}")
    m_invariants(po_no)

    # 6) 月度对账单：把本单上线时间与台账回拨到上个月（至少 25 天；月末跑时按当月日数多拨，否则仍在本月）（模拟上个月，台账表只追加，临时停触发器）→ 每月 3 日起生成上月对账单
    shift_days = max(25, now.astimezone(bj).day + 1)
    pg_exec(f"""BEGIN;
        UPDATE purchase_orders SET valid_from = valid_from - interval '{shift_days} days', going_live_at = going_live_at - interval '{shift_days} days',
               activated_at = activated_at - interval '{shift_days} days', created_at = created_at - interval '{shift_days} days' WHERE id = {pdb};
        ALTER TABLE po_ledger DISABLE TRIGGER po_ledger_append_only;
        UPDATE po_ledger SET created_at = created_at - interval '{shift_days} days' WHERE po_id = {pdb};
        ALTER TABLE po_ledger ENABLE TRIGGER po_ledger_append_only;
        COMMIT;""")
    lm = (now.astimezone(bj) - dt.timedelta(days=shift_days))
    pfrom = dt.datetime(lm.year, lm.month, 1, tzinfo=bj)
    pto = dt.datetime(lm.year + (lm.month == 12), lm.month % 12 + 1, 1, tzinfo=bj)
    period = f"{lm.year:04d}-{lm.month:02d}"
    s1 = wait_until(lambda: next((x for x in items(fin.get(f"/api/admin/po-statements?po_id={pid}")) if x["period"] == period), None),
                    timeout=150, interval=5, what="monthly PO statement")
    srow = pg1("SELECT COALESCE(sum(payable_delta) FILTER (WHERE kind IN (3, 4)), 0), COALESCE(sum(record_n) FILTER (WHERE kind IN (3, 4)), 0), "
               "COALESCE(-sum(payable_delta) FILTER (WHERE kind = 12), 0), COALESCE(-sum(payable_delta) FILTER (WHERE kind = 5), 0), "
               "COALESCE(sum(payable_delta) FILTER (WHERE kind = 10), 0) FROM po_ledger WHERE po_id = %s AND created_at >= %s AND created_at < %s",
               pdb, pfrom.isoformat(), pto.isoformat())
    cost_s, rec_s, ded_s, off_s, oth_s = map(int, srow)
    raw_s = cost_s - ded_s - off_s + oth_s
    net_s = fen_round(raw_s) if raw_s > 0 else 0  # 应付净额四舍五入到分（0.5 分进位），差额记 rounding 与台账「尾差抹零」
    check(s1["status"] == "pending_confirm" and s1["cost_micros"] == cost_s > 0 and s1["records"] == rec_s and s1["deductions_micros"] == ded_s
          and s1["net_payable_micros"] == net_s and s1["net_payable_micros"] % 10_000 == 0 and s1["rounding_micros"] == net_s - raw_s
          and not s1["is_final"] and s1["confirm_deadline"], f"statement {s1} vs ledger {srow}")
    if s1["rounding_micros"]:
        check(pg1("SELECT count(*) FROM po_ledger WHERE po_id = %s AND kind = 13 AND ref_type = 'po_statement' AND payable_delta = %s",
                  pdb, s1["rounding_micros"])[0] == "1", "statement rounding ledger missing")
    sl = items(A.get(f"/api/console/sell/po-statements?po_id={pid}"))
    check(any(x["id"] == s1["id"] for x in sl), "supplier cannot see statement")
    st, b = fin.req("POST", f"/api/admin/po-statements/{s1['id']}/invoice", {"invoice_no": "X", "amount_micros": s1["net_payable_micros"], "tax_rate_ppm": 60_000,
                                                                           "invoice_date": today, "file_key": "po_invoice/e2e/x.pdf"})
    check(st == 409, f"invoice before confirm: {st}")
    A.post(f"/api/console/sell/po-statements/{s1['id']}/dispute", {"reason": "e2e m：用量条数与我方日志不一致"})
    s1b = fin.post(f"/api/admin/po-statements/{s1['id']}/resolve", {"action": "reissue", "note": "e2e m：按台账重出"})
    check(s1b["status"] == "voided" and s1b["replaced_by"], f"reissue {s1b['status']} {s1b.get('replaced_by')}")
    s2 = fin.get(f"/api/admin/po-statements/{s1b['replaced_by']}")
    check(s2["status"] == "pending_confirm" and s2["net_payable_micros"] == s1["net_payable_micros"] and s2["period"] == period, f"reissued {s2}")
    s2 = A.post(f"/api/console/sell/po-statements/{s2['id']}/confirm", {})
    check(s2["status"] == "confirmed" and not s2["auto_confirmed"], f"confirm {s2['status']}")
    inv = {"invoice_no": "E2E" + secrets.token_hex(4).upper() + "1", "tax_rate_ppm": 60_000, "invoice_date": today, "file_key": "po_invoice/e2e/" + secrets.token_hex(4) + ".pdf", "manual_checked": True, "manual_reason": "e2e m：开发环境无供应商档案与平台开票信息，已人工查验一致"}
    st, b = fin.req("POST", f"/api/admin/po-statements/{s2['id']}/invoice", {**inv, "amount_micros": s2["net_payable_micros"] + 10_000})
    check(st == 400, f"invoice amount mismatch accepted: {st}")
    s2 = fin.post(f"/api/admin/po-statements/{s2['id']}/invoice", {**inv, "amount_micros": s2["net_payable_micros"]})
    check(s2["status"] == "invoiced" and s2["invoice_no"] == inv["invoice_no"] and s2["invoice_tax_rate_ppm"] == 60_000, f"invoiced {s2}")
    pay0 = det(pid)["payable_balance_micros"]
    s2 = stmt_pay(fin, s2)
    check(s2["payment_id"], f"statement pay {s2}")
    register_pay(s2["payment_id"], "e2e m 对账单付款")
    s2 = fin.get(f"/api/admin/po-statements/{s2['id']}")
    d = det(pid)
    check(s2["status"] == "paid" and s2["paid_at"] and d["payable_balance_micros"] <= pay0 - s2["net_payable_micros"] + 50_000,
          f"statement paid {s2['status']} payable {pay0}->{d['payable_balance_micros']}")
    sv = A.get(f"/api/console/sell/po-statements/{s2['id']}")
    check(sv["status"] == "paid" and sv["invoice_no"] == inv["invoice_no"] and "invoice_file_key" not in sv, f"supplier statement view {list(sv)}")
    m_invariants(po_no)
    out["statement"] = {"period": period, "no": s2["statement_no"], "cost": cost_s, "records": rec_s, "net": s2["net_payable_micros"],
                        "flow": "dispute → reissue → confirm → invoice → pay"}
    stmt_id = s2["id"]

    # 7) 本月少量应付 + B 在 A 的开放挂牌上消费（A 有开放市场应结收入）
    r3 = [call(f"gpt-4o@{psc}", tokens=4_000)]
    billed(r3)
    ro = [call(f"gpt-4o@{sc}", tokens=20_000)]
    billed(ro, plat=False)
    oid = int(pg1("SELECT id FROM usage_records WHERE litellm_call_id = %s", ro[0])[0])
    wait_until(lambda: pg1("SELECT 1 FROM settlement_entries WHERE usage_record_id = %s AND posted_batch_id IS NOT NULL", oid), timeout=150, interval=5,
               what="open-market income posted")

    # 8) 扣款单 D2（可用性，D1 之后的时段）：财务复核 → 供应商申辩 → 财务裁定维持 → 生效：预付余额 0 → 冲抵应付（到不足一分）→ 不足记追偿应收
    t2 = dt.datetime.now(dt.timezone.utc) + dt.timedelta(seconds=1)
    time.sleep(1.5)
    d2in = {**din, "period_from": din["period_to"], "period_to": iso(t2), "reason": "e2e m：本月可用率 90%"}
    d2 = ops.post(f"/api/admin/purchase-orders/{pid}/deductions", d2in)
    d2id, amt2 = d2["id"], d2["amount_micros"]
    bc2, _ = m_period_cost(pdb, d2in["period_from"], d2in["period_to"])
    check(amt2 == m_mul_ppm_fen(bc2, 300_000) and amt2 > 0, f"D2 amount {amt2} vs {bc2}")
    fin.post(f"/api/admin/po-deductions/{d2id}/review", {"approve": True, "note": "e2e m 复核"})
    sv = A.post(f"/api/console/sell/po-deductions/{d2id}/appeal", {"reason": "e2e m：故障期间我方已切换备用线路", "files": []})
    check(sv["status"] == "appealed" and sv["appeal_reason"], f"appeal {sv['status']}")
    st, b = ops.req("POST", f"/api/admin/po-deductions/{d2id}/decide", {"decision": "uphold", "note": "x"})
    check(st == 403, f"ops decide: {st}")
    d2 = fin.post(f"/api/admin/po-deductions/{d2id}/decide", {"decision": "uphold", "note": "e2e m：监控数据确认，维持"})
    check(d2["status"] == "effective" and d2["from_prepay_micros"] == 0 and d2["from_payable_micros"] + d2["to_receivable_micros"] == amt2, f"D2 split {d2}")
    lp = pg1("SELECT -payable_delta, payable_after FROM po_ledger WHERE po_id = %s AND kind = 12 AND ref_id = %s", pdb, db_id(d2id))
    check((lp is None and d2["from_payable_micros"] == 0) or (lp and int(lp[0]) == d2["from_payable_micros"] and int(lp[1]) < 10_000),
          f"D2 payable ledger {lp}")
    rec = d2["to_receivable_micros"]
    check(d2["from_payable_micros"] > 0 and rec > 0 and d2["outstanding_micros"] == rec, f"D2 should offset payable and leave a receivable: {d2}")
    out["D2"] = {"amount": amt2, "from_prepay": 0, "from_payable": d2["from_payable_micros"], "to_receivable": rec, "flow": "appeal → uphold"}

    # 9) 追偿应收 → 暂挂供应商开放市场应结收入（hold_flags po_recovery；已挂的优先留着，再按最早到期补挂，合计 ≥ 未结追偿或全部可挂的，A99）
    def a_held():
        return pg("SELECT id, seller_income, posted_batch_id IS NOT NULL, released_at IS NULL FROM settlement_entries WHERE seller_id = %s "
                  "AND (hold_flags & 256) <> 0 AND status <> 3 ORDER BY id DESC", a_db)
    held = a_held()
    elig = int(pg1("SELECT COALESCE(sum(e.seller_income), 0) FROM settlement_entries e WHERE e.seller_id = %s AND e.type IN (1, 2) AND e.status <> 3 "
                   "AND e.seller_income > 0 AND (e.statement_id IS NULL OR EXISTS (SELECT 1 FROM statements s WHERE s.id = e.statement_id AND s.status IN (1, 2, 3)))",
                   a_db)[0])
    hsum = sum(int(x[1]) for x in held)
    # 挑选顺序：已过账、还在观察期的最早到期的先挂（钱就在 pending 里），不再是「最新的先挂」，所以不要求刚才那笔 oid 一定被挂
    check(held and hsum >= min(rec, elig) and all(x[3] == "t" for x in held),
          f"recovery hold: held {hsum} over {len(held)} entries, owed {rec}, eligible {elig}")
    # 汇总与库里重算放在同一轮里比，后台任务（过账、出单）在两次读之间改了明细时重读，直到一致
    last = {}

    def rec_ok():
        rs_ = fin.get(f"/api/admin/procurement/recovery?supplier_id={A.uid}")
        h_ = a_held()
        hs_ = sum(int(x[1]) for x in h_)
        hp_ = int(pg1("SELECT COALESCE(sum(e.seller_income), 0) FROM settlement_entries e WHERE e.seller_id = %s AND e.hold_flags = 256 "
                      "AND e.posted_batch_id IS NOT NULL AND e.released_at IS NULL AND e.statement_id IS NULL AND e.status IN (1, 2) "
                      "AND e.type IN (1, 2, 6) AND e.seller_income > 0 "
                      "AND NOT EXISTS (SELECT 1 FROM settlement_entries r WHERE r.reverses_entry_id = e.id) "
                      "AND NOT EXISTS (SELECT 1 FROM po_hold_consumed c WHERE c.entry_id = e.id)", a_db)[0])
        last.update(rs=rs_, hsum=hs_, hp=hp_)
        return rs_ if (rs_["held_micros"] == hs_ and rs_["held_posted_micros"] == hp_) else None
    rs = wait_until(rec_ok, timeout=60, interval=2, what="recovery summary == db held / held_posted")
    hsum = last["hsum"]
    check(rs["outstanding_micros"] == rec and rs["deposit_held_micros"] == dep_base + want_dep,
          f"recovery summary {rs} vs db held {hsum}/{last['hp']}")
    out["hold"] = {"owed": rec, "held": hsum, "entries": len(held)}

    # 10) 收回：暂挂收入抵扣（一半）→ 保证金抵扣 → 现金登记余下；全部收回后暂挂解除
    h_amt = max(10_000, m_floor_fen(rec // 2))
    pend0 = int(pg1("SELECT pending FROM seller_balances WHERE seller_id = %s", a_db)[0])
    dd = fin.post(f"/api/admin/po-deductions/{d2id}/offset", {"source": "hold", "amount_micros": h_amt, "note": "e2e m"})
    rl = pg1("SELECT r.amount, e.seller_income, e.type, e.created_at FROM po_recovery_ledger r JOIN settlement_entries e ON e.id = r.ref_id "
             "WHERE r.deduction_id = %s AND r.kind = 4", db_id(d2id))
    # 待结算科目的调账走 type = adjustment 的结算明细（settlement.Ledger.Adjust），卖家流水挂在明细上。
    # 按整条消耗暂挂明细：被用到的明细整条扣出（−S），最后一条没用完的余额另记一条带 po_recovery 暂挂的 +余额 明细，−S + 余额 = −抵扣额
    sl_ = pg1("SELECT l.amount FROM seller_ledgers l JOIN po_recovery_ledger r ON r.ref_id = l.ref_id WHERE l.seller_id = %s AND l.account = 1 "
              "AND r.deduction_id = %s AND r.kind = 4", a_db, db_id(d2id))
    remv = int(pg1("SELECT COALESCE(sum(seller_income), 0) FROM settlement_entries WHERE seller_id = %s AND type = 6 AND seller_income > 0 AND created_at = %s",
                   a_db, rl[3])[0]) if rl else 0
    check(dd["outstanding_micros"] == rec - h_amt and rl and int(rl[0]) == -h_amt and int(rl[1]) + remv == -h_amt and rl[2] == "6"
          and sl_ and int(sl_[0]) == int(rl[1]),
          f"hold offset: {dd['outstanding_micros']} ledger {rl} remainder {remv} seller_ledger {sl_}")
    out["hold_offset"] = {"amount": h_amt, "entries_consumed": -int(rl[1]), "remainder_held": remv}
    left = rec - h_amt
    dep_take = min(left, want_dep, max(10_000, m_floor_fen(left // 2)))   # 留一部分走现金登记
    sdep2 = int(pg1("SELECT deposit FROM seller_balances WHERE seller_id = %s", a_db)[0])
    dd = fin.post(f"/api/admin/po-deductions/{d2id}/offset", {"source": "deposit", "amount_micros": dep_take, "note": "e2e m"})
    sdep3 = int(pg1("SELECT deposit FROM seller_balances WHERE seller_id = %s", a_db)[0])
    d = det(pid)
    check(dd["outstanding_micros"] == left - dep_take and sdep2 - sdep3 == dep_take and d["deposit"]["used_micros"] == dep_take
          and d["deposit"]["held_micros"] == want_dep - dep_take, f"deposit offset: out {dd['outstanding_micros']} seller {sdep2}->{sdep3} {d['deposit']}")
    left -= dep_take
    if left > 0:
        check(any(int(x[1]) for x in a_held()), "hold released before recovery finished")
        dd = fin.post(f"/api/admin/po-deductions/{d2id}/receipts", {"amount_micros": left, "bank_ref": "E2EREC" + secrets.token_hex(4).upper(),
                                                                   "paid_on": today, "note": "e2e m 供应商付追偿款"})
        rp = next((p for p in det(pid)["payments"] if p["kind"] == "recovery"), None)
        check(rp and rp["status"] == "done" and rp["amount_micros"] == left, f"recovery payment {rp}")
    dd = fin.get(f"/api/admin/po-deductions/{d2id}")
    kinds = sorted({x["kind"] for x in dd.get("recovery") or []})
    check(dd["outstanding_micros"] == 0 and dd["recovered_micros"] == rec and {"receivable", "hold_offset", "deposit"} <= set(kinds), f"recovered {dd['recovered_micros']} kinds {kinds}")
    check(not a_held(), f"po_recovery holds not released: {a_held()[:5]}")
    rs = fin.get(f"/api/admin/procurement/recovery?supplier_id={A.uid}")
    check(rs["outstanding_micros"] == 0 and rs["held_micros"] == 0, f"summary after recovery {rs}")
    m_invariants(po_no)
    out["recovery"] = {"hold_offset": h_amt, "deposit": dep_take, "cash": left, "released": True, "seller_pending_before": pend0}

    # 11) 验真 / 抽检认定掉包（灰区经人工不予放行）→ 系统自动生成待复核的掉包扣款单，认定时段采购成本全额扣回；生效后标「建议终止」
    #     mockupstream 不会真的掉包：抽检报告直接写库（灰区、待裁决），裁决走真实接口
    def last_pass():
        r = pg1("SELECT COALESCE(extract(epoch FROM max(finished_at)), 0) FROM verification_reports WHERE listing_id IN (%s, %s) AND state = 3 "
                "AND items->'groups'->'identity'->>'status' = 'pass'", plid, int(pg1("SELECT id FROM listings WHERE short_code = %s", sc)[0]))
        return float(r[0])
    for _ in range(3):
        rsub = [call(f"gpt-4o@{psc}", tokens=3_000)]
        _, rows = billed(rsub)
        t_call = parse_ts(pg1("SELECT to_char(request_time AT TIME ZONE 'UTC', 'YYYY-MM-DD\"T\"HH24:MI:SS.US\"Z\"') FROM usage_records WHERE litellm_call_id = %s", rsub[0])[0])
        if last_pass() < t_call.timestamp():
            break
    time.sleep(1.2)
    rep_db = int(pg1("SELECT COALESCE(max(id), 0) + 7919 FROM verification_reports")[0])
    pg_exec(f"""INSERT INTO verification_reports (id, listing_id, trigger, scope, items, verdict, state, gray_flag, started_at, finished_at, note)
        VALUES ({rep_db}, {plid}, 2, 4, '{{"groups":{{"identity":{{"status":"gray","checks":[],"duration_ms":0}}}}}}', 3, 3, true, now() - interval '1 minute', now(),
                'e2e m：模拟例行指纹抽检灰区')""")
    rep = ext_id("vrp", rep_db)
    adm.post(f"/api/admin/verifications/{rep}/decide", {"decision": "reject", "reason": "e2e m：指纹与官方不符，不予放行"})
    d3 = wait_until(lambda: next((x for x in items(fin.get(f"/api/admin/po-deductions?po_id={pid}&page_size=50")) if x.get("source_report_id") == rep), None),
                    timeout=150, interval=5, what="auto substitution deduction")
    d3id = d3["id"]
    bc3, _ = m_period_cost(pdb, d3["basis"]["period_from"], d3["basis"]["period_to"])
    rfin = pg1("SELECT to_char(finished_at AT TIME ZONE 'UTC', 'YYYY-MM-DD\"T\"HH24:MI:SS') FROM verification_reports WHERE id = %s", rep_db)[0]
    # 灰区已经人工不予放行的掉包扣款不用再复核一次，系统直接通知供应商进申辩期
    check(d3["auto"] and d3["rule"] == "substitution" and d3["status"] == "notified" and d3["appeal_deadline"] and d3["basis"]["ratio_ppm"] == 1_000_000
          and d3["basis"]["period_to"].startswith(rfin) and d3["basis"]["base_cost_micros"] == bc3 and d3["amount_micros"] == m_floor_fen(bc3) > 0,
          f"auto deduction {json.dumps({k: d3.get(k) for k in ('auto', 'rule', 'status', 'amount_micros', 'basis')}, ensure_ascii=False)[:800]} db cost {bc3}")
    check(pg1("SELECT count(*) FROM po_events WHERE po_id = %s AND action = 'deduction_notified' AND actor_type = 3", pdb)[0] != "0",
          "掉包扣款直接通知缺系统时间线")
    time.sleep(65)
    check(len([x for x in items(fin.get(f"/api/admin/po-deductions?po_id={pid}&page_size=50")) if x.get("source_report_id") == rep]) == 1, "auto deduction duplicated")
    d3 = A.post(f"/api/console/sell/po-deductions/{d3id}/accept", {})
    check(d3["status"] == "effective" and d3["from_prepay_micros"] + d3["from_payable_micros"] + d3["to_receivable_micros"] == d3["amount_micros"], f"D3 {d3}")
    d = det(pid)
    check(d["terminate_suggested_at"] and "掉包" in (d.get("terminate_suggest_reason") or ""), f"terminate suggestion {d.get('terminate_suggest_reason')}")
    if d3["to_receivable_micros"] > 0:
        check(a_held(), "D3 receivable did not hold open-market income")
        fin.post(f"/api/admin/po-deductions/{d3id}/receipts", {"amount_micros": d3["to_receivable_micros"], "bank_ref": "E2EREC" + secrets.token_hex(4).upper(),
                                                               "paid_on": today, "note": "e2e m 掉包追偿收款"})
        wait_until(lambda: not a_held(), timeout=30, what="holds released after D3 receipt")
    m_invariants(po_no)
    out["D3_auto"] = {"report": rep, "amount": d3["amount_micros"], "from_payable": d3["from_payable_micros"], "to_receivable": d3["to_receivable_micros"],
                      "terminate_suggested": True}

    # 12) 等级联动：观察（写库模拟每日重算结果）→ 详情 / 列表提示、预付上限系数 0.5；
    #     「观察」不再要求复核意见（追加预付、提交都照常），到期不顺延；原 grade-review 接口删除
    #     暂停 → 平台采购挂牌暂停（po_supplier）、系数 0；重算恢复后挂牌恢复
    def set_grade(g):
        pg_exec(f"""INSERT INTO seller_grades (seller_id, grade, is_new, grade_day, metrics, computed_at, changed_at)
            VALUES ({a_db}, {g}, false, CURRENT_DATE, '{{}}', now(), now() - interval '3 seconds')
            ON CONFLICT (seller_id) DO UPDATE SET grade = {g}, prev_grade = seller_grades.grade, changed_at = now() - interval '3 seconds', computed_at = now()""")
        time.sleep(3.5)   # 库时钟（docker）与 api 进程时钟有几十毫秒偏差：等级变更时刻放在复核意见之前
    set_grade(3)
    d = det(pid)
    check(d["grade"]["supplier_grade"]["grade"] == "watch" and d["grade"]["prepay_cap_factor_ppm"] == 500_000 and "grade_review_required" not in d["grade"],
          f"watch grade info {d['grade']}")
    lst = next(x for x in items(ops.get("/api/admin/purchase-orders?page_size=100")) if x["id"] == pid)
    check(lst["supplier_grade"] == "watch" and "grade_review_required" not in lst and lst["terminate_suggested"], f"list flags {lst}")
    # 观察期间追加预付照常发起，不再要求复核意见；原「等级复核」接口删除
    ops.post(f"/api/admin/purchase-orders/{pid}/top-ups", {"amount_micros": 50_000, "reason": "e2e m 观察期追加"})
    top = next(p for p in det(pid)["payments"] if p["kind"] == "prepay" and p["status"] == "planned")
    ops.req("POST", f"/api/admin/purchase-orders/{pid}/grade-review", {"decision": "continue", "note": "x"}, expect=404)
    ccl = next(x for x in items(ops.get(f"/api/admin/procurement/candidates?q={L['claude-sonnet-4']['short_code']}&page_size=20"))
               if x["short_code"] == L["claude-sonnet-4"]["short_code"])
    po2 = ops.post("/api/admin/purchase-orders", {**base, "payment_terms": "postpay_monthly", "prepay_total_micros": 0, "overage_allowed": False,
                                                   "items": [{"source_listing_id": ccl["listing_id"], "cost_in_micros_per_m": 5_000_000, "cost_out_micros_per_m": 25_000_000,
                                                              "sale_in_micros_per_m": 15_000_000, "sale_out_micros_per_m": 75_000_000,
                                                              "cost_cache_read_micros_per_m": 1_000_000, "cost_cache_write_micros_per_m": 5_000_000,
                                                              "sale_cache_read_micros_per_m": 1_500_000, "sale_cache_write_micros_per_m": 18_000_000,
                                                              "reserved_rpm": 1, "reserved_tpm": 1000, "exclusive": False}]})
    ctx["pids"].append(po2["id"])
    po2 = ops.post(f"/api/admin/purchase-orders/{po2['id']}/submit", {})
    check(po2["status"] == "approving", f"po2 submit {po2['status']}")
    ops.post(f"/api/admin/purchase-orders/{po2['id']}/cancel", {"reason": "e2e m 只验证提交"})
    set_grade(4)
    d = det(pid)
    check(d["grade"]["supplier_grade"]["grade"] == "suspended" and d["grade"]["prepay_cap_factor_ppm"] == 0, f"suspended grade {d['grade']}")
    st, b = fin.req("POST", f"/api/admin/po-payments/{top['id']}/approve-top-up", {"approve": True, "note": "e2e m"})
    check(st == 409 and "上限" in json.dumps(b, ensure_ascii=False), f"top-up approve under suspended (cap 0): {st} {b}")
    wait_until(lambda: pg1("SELECT 1 FROM listings WHERE id = %s AND pause_reason = 'po_supplier'", plid), timeout=150, interval=5,
               what="platform listing paused by suspended grade")
    out["grade"] = {"watch": {"factor_ppm": 500_000, "no_review_note": True, "submit_ok": True},
                    "suspended": {"factor_ppm": 0, "platform_listing": "paused(po_supplier)", "top_up_approve_409": True}}
    adm.post("/api/admin/seller-grades/recompute", {})
    check(det(pid)["grade"]["supplier_grade"]["grade"] in ("normal", "preferred"), "grade not restored by recompute")
    wait_until(lambda: pg1("SELECT 1 FROM listings WHERE id = %s AND pause_reason IS NULL", plid), timeout=150, interval=5,
               what="platform listing resumed after grade restored")

    # 13) 卖家中心：采购详情带保证金、扣款、对账单；每日不变式核对（重启 worker 触发），扩展后 failed = 0
    sd = A.get(f"/api/console/sell/purchase-orders/{pid}")
    check(sd["deposit"]["used_micros"] == dep_take and sd["quality"]["deduction_total_micros"] == amt1 + amt2 + d3["amount_micros"], f"seller detail {sd['quality']}")
    m_invariants(po_no)

    # 14) 终止即出期末对账单：超管终止 → 立即出一张期末对账单（上一张月度单截止 → 终止时刻，净额四舍五入到分，差额记「尾差抹零」）
    #     → 供应商确认 → 登记发票 → 付款 → 单子关闭、释放资产 × 模型的采购占用；月度任务不再给这张单出月度对账单
    n_month = len([x for x in items(fin.get(f"/api/admin/po-statements?po_id={pid}&page_size=100")) if not x["is_final"]])
    adm.post(f"/api/admin/purchase-orders/{pid}/terminate", {"reason": "e2e m：终止即出期末对账单"})
    d = det(pid)
    check(d["status"] == "terminated", f"terminate {d['status']}")
    fs = [x for x in items(fin.get(f"/api/admin/po-statements?po_id={pid}&page_size=100")) if x["is_final"]]
    check(len(fs) == 1, f"final statement on terminate: {fs}")
    fs = fs[0]
    fid_db = pg1("SELECT id FROM po_statements WHERE statement_no = %s", fs["statement_no"])[0]
    crow = pg1("SELECT COALESCE(sum(l.payable_delta) FILTER (WHERE l.kind IN (3, 4)), 0), COALESCE(-sum(l.payable_delta) FILTER (WHERE l.kind = 12), 0), "
               "COALESCE(-sum(l.payable_delta) FILTER (WHERE l.kind = 5), 0), COALESCE(sum(l.payable_delta) FILTER (WHERE l.kind = 10), 0) "
               "FROM po_stmt_claims c JOIN po_ledger l ON l.id = c.ledger_id WHERE c.statement_id = %s", fid_db)
    fc, fd, fo, fother = map(int, crow)
    raw_f = fs["opening_micros"] + fc - fd - fo + fother + fs["carry_in_micros"]
    net_f = fen_round(raw_f) if raw_f > 0 else 0
    month_end = dt.datetime(pto.year, pto.month, 1, tzinfo=bj)
    check(fs["cost_micros"] == fc and fs["deductions_micros"] == fd and fs["offsets_micros"] == fo and fs["net_payable_micros"] == net_f
          and fs["net_payable_micros"] % 10_000 == 0 and fs["rounding_micros"] == net_f - raw_f and fs["status"] == "pending_confirm"
          and fs["cover_from"] and dt.datetime.fromisoformat(fs["cover_from"].replace("Z", "+00:00")) == month_end and fs["cover_to"],
          f"final statement {fs} vs claims {crow} month_end {month_end}")
    check(d["payable_balance_micros"] == net_f, f"payable {d['payable_balance_micros']} != final net {net_f}")
    sv = A.get(f"/api/console/sell/po-statements/{fs['id']}")
    check(sv["is_final"] and sv["net_payable_micros"] == net_f, f"supplier final view {sv.get('is_final')}")
    fs = A.post(f"/api/console/sell/po-statements/{fs['id']}/confirm", {})
    if net_f > 0:
        fs = fin.post(f"/api/admin/po-statements/{fs['id']}/invoice", {"invoice_no": "E2EF" + secrets.token_hex(4).upper() + "1", "amount_micros": net_f,
                                                                       "tax_rate_ppm": 60_000, "invoice_date": today, "file_key": "po_invoice/e2e/f.pdf", "manual_checked": True, "manual_reason": "e2e m：开发环境无供应商档案与平台开票信息，已人工查验一致"})
        fs = stmt_pay(fin, fs)
        register_pay(fs["payment_id"], "e2e m 期末对账单付款")
    for p_ in det(pid)["payments"]:
        if p_["kind"] == "refund" and p_["status"] == "due":
            register_pay(p_["id"], "e2e m 终止退还未用预付")
    d = wait_until(lambda: (lambda x: x if x["status"] == "closed" else None)(det(pid)), timeout=150, interval=3, what="PO closed after final statement paid")
    check(d["payable_balance_micros"] == 0 and d["prepay_balance_micros"] == 0, f"closed balances {d['payable_balance_micros']} {d['prepay_balance_micros']}")
    check(pg1("SELECT bool_or(live) FROM purchase_order_items WHERE po_id = %s", pdb)[0] == "f", "asset × model occupation not released")
    cand = wait_until(lambda: next((x for x in items(ops.get(f"/api/admin/procurement/candidates?q={sc}&page_size=20")) if x["short_code"] == sc), None),
                      timeout=30, what="m candidate after close")
    check(not cand["live_po_id"], f"candidate still occupied {cand['live_po_id']}")
    check(len([x for x in items(fin.get(f"/api/admin/po-statements?po_id={pid}&page_size=100")) if not x["is_final"]]) == n_month,
          "monthly statement generated after final")
    m_invariants(po_no)
    out["final_statement"] = {"no": fs["statement_no"], "cover_from": fs["cover_from"], "cost": fc, "net": net_f, "rounding": net_f - raw_f,
                              "flow": "terminate → final statement → confirm → invoice → pay → closed"}

    # 14b) 对账单净额为负转追偿：m 单关闭、资产空出后，在同一来源挂牌上开一张后付单 → 一次调用记应付 → 先生效一笔「其他约定」扣款冲抵这笔应付
    #      → 把成本台账（不含扣款）与上线时间回拨到上个月 → 任务出上月月度单（净额 = 成本）→ 终止 → 期末单只有扣款、净额为负
    #      → 供应商确认 → 负数四舍五入到分转追偿应收（扣款单 rule = statement）、对账单结清；应付余额回到月度单净额；
    #      卖家中心 / 管理端对账单详情能看到「转为追偿」并链接到追偿；付月度单后仍不关单（追偿没收回）→ 登记追偿收款 → 关单；不变式每步平
    pid2, po_no2, psc2, _ = j_platform_po(A, adm, ops, fin, sc, tag + "N")
    ctx["pids"].append(pid2)
    pdb2 = po_db_id(po_no2)
    rn = [call(f"gpt-4o@{psc2}", tokens=15_000)]
    wait_until(lambda: (lambda r: r if r and r[0] else None)(pg1("SELECT po_cost FROM usage_records WHERE litellm_call_id = %s", rn[0])), timeout=90, what="14b call billed")
    d = wait_until(lambda: (lambda x: x if x["payable_balance_micros"] >= 10_000 else None)(det(pid2)), timeout=90, what="14b payable")
    pay_n = d["payable_balance_micros"]
    ded_amt = pay_n // 10_000 * 10_000
    tn = dt.datetime.now(dt.timezone.utc)
    dn = ops.post(f"/api/admin/purchase-orders/{pid2}/deductions", {"rule": "other", "period_from": iso(tn - dt.timedelta(minutes=5)), "period_to": iso(tn),
                  "amount_micros": ded_amt, "reason": "e2e m 14b：违约金冲抵应付", "evidence": {"text": "e2e 合同条款", "files": []}})
    fin.post(f"/api/admin/po-deductions/{dn['id']}/review", {"approve": True, "note": "e2e m 14b"})
    dn = A.post(f"/api/console/sell/po-deductions/{dn['id']}/accept", {})
    check(dn["status"] == "effective" and dn["from_payable_micros"] == ded_amt and dn["to_receivable_micros"] == 0, f"14b deduction split {dn}")
    shift = now.astimezone(bj).day + 3
    pg_exec(f"""BEGIN;
        UPDATE purchase_orders SET valid_from = valid_from - interval '{shift} days', going_live_at = going_live_at - interval '{shift} days',
               activated_at = activated_at - interval '{shift} days', created_at = created_at - interval '{shift} days' WHERE id = {pdb2};
        ALTER TABLE po_ledger DISABLE TRIGGER po_ledger_append_only;
        UPDATE po_ledger SET created_at = created_at - interval '{shift} days' WHERE po_id = {pdb2} AND kind IN (3, 4);
        ALTER TABLE po_ledger ENABLE TRIGGER po_ledger_append_only;
        COMMIT;""")
    lm2 = now.astimezone(bj) - dt.timedelta(days=shift)
    period2 = f"{lm2.year:04d}-{lm2.month:02d}"
    sm = wait_until(lambda: next((x for x in items(fin.get(f"/api/admin/po-statements?po_id={pid2}")) if x["period"] == period2), None),
                    timeout=150, interval=5, what="14b monthly statement")
    check(sm["cost_micros"] >= pay_n and sm["net_payable_micros"] == fen_round(sm["cost_micros"]) and sm["deductions_micros"] == 0 and sm["carry_out_micros"] == 0,
          f"14b monthly {sm} payable {pay_n}")
    m_invariants(po_no2)
    adm.post(f"/api/admin/purchase-orders/{pid2}/terminate", {"reason": "e2e m 14b：终止，期末单只剩扣款"})
    fn = [x for x in items(fin.get(f"/api/admin/po-statements?po_id={pid2}&page_size=100")) if x["is_final"]]
    check(len(fn) == 1, f"14b final {fn}")
    fn = fn[0]
    raw_n = fn["cost_micros"] - fn["deductions_micros"] - fn["offsets_micros"] + fn["other_micros"] + fn["carry_in_micros"] + fn["opening_micros"]
    check(fn["deductions_micros"] == ded_amt and raw_n < 0 and fn["net_payable_micros"] == 0 and fn["carry_out_micros"] == raw_n
          and fn["to_recovery_micros"] == 0 and fn["status"] == "pending_confirm", f"14b final before confirm {fn} raw {raw_n}")
    m_invariants(po_no2)
    fn = A.post(f"/api/console/sell/po-statements/{fn['id']}/confirm", {})
    want_rec = fen_round(-raw_n)
    check(fn["status"] == "paid" and fn["net_payable_micros"] == 0 and fn["carry_out_micros"] == 0 and fn["to_recovery_micros"] == want_rec
          and fn["rounding_micros"] == -raw_n - want_rec and fn["recovery"] and fn["recovery"]["outstanding_micros"] == want_rec,
          f"14b final converted {fn} want {want_rec}")
    rdn = fn["recovery"]["deduction_id"]
    rd = fin.get(f"/api/admin/po-deductions/{rdn}")
    check(rd["rule"] == "statement" and rd["status"] == "effective" and rd["amount_micros"] == want_rec and rd["outstanding_micros"] == want_rec
          and rd["statement_id"] == fn["id"] and any(r["kind"] == "receivable" for r in rd.get("recovery") or []), f"14b recovery deduction {rd}")
    sv2 = A.get(f"/api/console/sell/po-deductions/{rdn}")
    check(sv2["rule"] == "statement" and sv2["statement_id"] == fn["id"], f"14b supplier recovery view {sv2.get('rule')}")
    check(fin.get(f"/api/admin/po-statements/{fn['id']}")["to_recovery_micros"] == want_rec, "14b admin statement view")
    d = det(pid2)
    check(d["status"] == "terminated" and d["payable_balance_micros"] == sm["net_payable_micros"] and d["quality"]["stmt_recovery_micros"] == want_rec
          and d["quality"]["deduction_total_micros"] == ded_amt, f"14b PO after convert {d['status']} payable {d['payable_balance_micros']} quality {d['quality']}")
    check(pg1("SELECT count(*) FROM po_ledger WHERE po_id = %s AND kind = 14 AND payable_delta = %s", pdb2, want_rec)[0] == "1", "14b stmt_recovery ledger")
    m_invariants(po_no2)
    sm = A.post(f"/api/console/sell/po-statements/{sm['id']}/confirm", {}) if sm["status"] == "pending_confirm" else sm
    sm = fin.post(f"/api/admin/po-statements/{sm['id']}/invoice", {"invoice_no": "E2EN" + secrets.token_hex(4).upper() + "1", "amount_micros": sm["net_payable_micros"],
                                                                   "tax_rate_ppm": 60_000, "invoice_date": today, "file_key": "po_invoice/e2e/n.pdf", "manual_checked": True, "manual_reason": "e2e m：开发环境无供应商档案与平台开票信息，已人工查验一致"})
    sm = stmt_pay(fin, sm)
    register_pay(sm["payment_id"], "e2e m 14b 月度对账单付款")
    time.sleep(2)
    check(det(pid2)["status"] == "terminated", "14b PO closed before recovery collected")
    fin.post(f"/api/admin/po-deductions/{rdn}/receipts", {"amount_micros": want_rec, "bank_ref": "E2ENREC" + secrets.token_hex(4).upper(),
                                                          "paid_on": today, "note": "e2e m 14b 供应商付追偿款"})
    d = wait_until(lambda: (lambda x: x if x["status"] == "closed" else None)(det(pid2)), timeout=150, interval=3, what="14b PO closed after recovery")
    check(d["payable_balance_micros"] == 0 and fin.get(f"/api/admin/po-deductions/{rdn}")["outstanding_micros"] == 0, f"14b closed {d['payable_balance_micros']}")
    m_invariants(po_no2)
    out["negative_final"] = {"po": po_no2, "monthly_net": sm["net_payable_micros"], "deduction": ded_amt, "final_raw": raw_n, "to_recovery": want_rec,
                             "flow": "deduct payable → monthly → terminate → final < 0 → confirm → recovery → pay monthly → receipt → closed"}

    # 15) 尾差抹零（存量修复）：迁移标出的旧单经 procurement.monitor 一轮处理完；不再有「已结清 / 已终止、余额都不足一分、没有在途付款和未付对账单」却没关的单子
    wait_until(lambda: pg1("SELECT count(*) FROM purchase_orders WHERE legacy_tail_fix")[0] == "0" or None, timeout=150, interval=5, what="legacy tail fix done")
    stuck = pg1("""SELECT count(*) FROM purchase_orders p WHERE p.status IN (8, 10) AND abs(p.prepay_balance) < 10000 AND abs(p.payable_balance) < 10000
        AND NOT EXISTS (SELECT 1 FROM po_payments x WHERE x.po_id = p.id AND x.status IN (1, 2, 3) AND x.kind IN (1, 2, 3))
        AND NOT EXISTS (SELECT 1 FROM po_statements s WHERE s.po_id = p.id AND s.status IN (1, 2, 3, 4))
        AND NOT EXISTS (SELECT 1 FROM po_deductions d WHERE d.po_id = p.id AND d.status = 5 AND d.recovered < d.to_receivable
                        AND (d.statement_id IS NOT NULL OR d.refund_payment_id IS NOT NULL))""")[0]   # 系统转的追偿没收回前按规则不关单
    check(stuck == "0", f"terminated/settling POs left with sub-fen tails: {stuck}")
    tails = pg1("SELECT count(*), COALESCE(max(abs(amount)), 0), COALESCE(max(abs(payable_delta)), 0) FROM po_ledger WHERE kind = 13 AND ref_type = 'po'")
    check(int(tails[1]) < 10_000 and int(tails[2]) < 10_000, f"round_off at close not a tail: {tails}")
    out["tail_round_off"] = {"closures": int(tails[0]), "legacy_events": int(pg1("SELECT count(*) FROM po_events WHERE action = 'legacy_tail_fix'")[0])}

    # 16) 退款逾期从开放市场应结抵扣（方案 5.5）：A 的资产上开一张全额预付 500 元的单（中转类，保证金 100 元到账）→ 上线后不调用 → 超管终止
    #     → 退还批次 500 元，任务补上到账期限（生成 + 15 天）并通知；把期限拨到过去（模拟 15 天没到账）→ 任务把批次取消、未用预付转成
    #     「退款逾期转追偿」扣款单（已生效、已逾期、不计入扣款合计），同一轮自动抵扣：先用暂挂的开放市场收入，再用已结束采购单（本单）的保证金；
    #     仍欠的部分：卖家中心「转入余额」被拦、逾期概况显示限制结算；财务登记现金收回后关单、限制解除；每一步不变式都平
    c16 = wait_until(lambda: next((x for x in items(ops.get(f"/api/admin/procurement/candidates?q={sc}&page_size=20")) if x["short_code"] == sc and not x["live_po_id"]), None),
                     timeout=60, interval=3, what="m16 candidate free")
    p16 = 500_000_000
    po16 = ops.post("/api/admin/purchase-orders", {
        "supplier_id": A.uid, "supplier_type": "service_provider", "payment_terms": "prepay_full", "prepay_total_micros": p16,
        "valid_from": iso(dt.datetime.now(dt.timezone.utc)), "valid_to": iso(dt.datetime.now(dt.timezone.utc) + dt.timedelta(days=30)),
        "unused_policy": "refund", "overage_allowed": False, "quality_terms": "e2e m16", "data_terms": {"retention": "none", "training": False},
        "remark": "e2e m16 退款逾期 " + tag,
        "items": [{"source_listing_id": c16["listing_id"], "cost_in_micros_per_m": PO_COST["price_in_micros_per_m"], "cost_out_micros_per_m": PO_COST["price_out_micros_per_m"],
                   "sale_in_micros_per_m": PO_SALE["price_in_micros_per_m"], "sale_out_micros_per_m": PO_SALE["price_out_micros_per_m"],
                   "reserved_rpm": max(1, c16["rpm_limit"] // 3), "reserved_tpm": max(1, c16["tpm_limit"] * 3 // 5), "exclusive": False}]})
    pid16, no16 = po16["id"], po16["po_no"]
    ctx["pids"].append(pid16)
    pdb16 = po_db_id(no16)
    ops.post(f"/api/admin/purchase-orders/{pid16}/submit", {})
    fin.post(f"/api/admin/purchase-orders/{pid16}/review", {"approve": True, "note": "e2e m16 财务复核"})
    sd16 = A.get(f"/api/console/sell/purchase-orders/{pid16}")
    A.post(f"/api/console/sell/purchase-orders/{pid16}/confirm", {"agreement_id": sd16["current_agreement"]["id"], "display_consent": False})
    d16 = det(pid16)
    dep16 = next(p_ for p_ in d16["payments"] if p_["kind"] == "deposit_in")
    register_pay(dep16["id"], "e2e m16 收取履约保证金")
    register_pay(next(p_ for p_ in det(pid16)["payments"] if p_["kind"] == "prepay")["id"], "e2e m16 全额预付")
    wait_until(lambda: (lambda x: x if x["status"] == "active" else None)(det(pid16)), timeout=300, interval=3, what="m16 PO active")
    # A 在开放市场有一笔新的已过账收入（会被追偿暂挂、逾期后被抵扣）
    r16 = [call(f"gpt-4o@{sc}", tokens=20_000)]
    billed(r16, plat=False)
    o16 = int(pg1("SELECT id FROM usage_records WHERE litellm_call_id = %s", r16[0])[0])
    wait_until(lambda: pg1("SELECT 1 FROM settlement_entries WHERE usage_record_id = %s AND posted_batch_id IS NOT NULL", o16), timeout=150, interval=5,
               what="m16 open-market income posted")
    adm.post(f"/api/admin/purchase-orders/{pid16}/terminate", {"reason": "e2e m16：终止，未用预付待退还"})
    rb16 = wait_until(lambda: next((p_ for p_ in det(pid16)["payments"] if p_["kind"] == "refund" and p_["status"] == "due" and p_.get("deadline_at")), None),
                      timeout=150, interval=3, what="m16 refund deadline stamped")
    created16 = dt.datetime.fromisoformat(rb16["created_at"].replace("Z", "+00:00"))
    dl16 = dt.datetime.fromisoformat(rb16["deadline_at"].replace("Z", "+00:00"))
    # 上线时平台采购挂牌的探活 / 验真可能已经用掉几分钱：退还金额 = 预付余额按分向下取整
    ra16 = rb16["amount_micros"]
    bal16 = det(pid16)["prepay_balance_micros"]
    check(0 < ra16 <= p16 and ra16 == bal16 - bal16 % 10_000 and abs((dl16 - created16).total_seconds() - 15 * 86400) < 2, f"m16 refund batch {rb16}")
    sv16 = next(p_ for p_ in A.get(f"/api/console/sell/purchase-orders/{pid16}")["payments"] if p_["id"] == rb16["id"])
    check(sv16.get("deadline_at"), f"m16 supplier sees deadline {sv16}")
    check(any("请按期退还平台采购未用预付" in m_.get("title", "") for m_ in items(A.get("/api/console/messages?page_size=50"))), "m16 deadline notice")
    m_invariants(no16)
    # 模拟 15 天没到账：期限拨到过去（只改这一张批次）
    pg_exec(f"UPDATE po_payments SET deadline_at = now() - interval '1 minute' WHERE id = {db_id(rb16['id'])}")
    ded16 = wait_until(lambda: next((x for x in items(fin.get(f"/api/admin/po-deductions?po_id={pid16}&page_size=20")) if x["rule"] == "refund_overdue"), None),
                       timeout=150, interval=3, what="m16 refund overdue → recovery")
    dd16 = wait_until(lambda: (lambda x: x if x["recovered_micros"] > 0 else None)(fin.get(f"/api/admin/po-deductions/{ded16['id']}")),
                      timeout=150, interval=3, what="m16 auto offset")
    rec_rows = dd16.get("recovery") or []
    got_h = -sum(r_["amount_micros"] for r_ in rec_rows if r_["kind"] == "hold_offset")
    got_d = -sum(r_["amount_micros"] for r_ in rec_rows if r_["kind"] == "deposit")
    check(dd16["status"] == "effective" and dd16["amount_micros"] == ra16 and dd16["to_receivable_micros"] == ra16 and dd16["overdue_at"] and dd16["pay_due_at"]
          and dd16["refund_payment_id"] == rb16["id"] and got_h > 0 and dd16["recovered_micros"] == got_h + got_d
          and all("逾期自动抵扣" in (r_.get("note") or "") for r_ in rec_rows if r_["kind"] in ("hold_offset", "deposit")),
          f"m16 recovery {json.dumps(dd16, ensure_ascii=False)[:800]}")
    rb16 = next(p_ for p_ in det(pid16)["payments"] if p_["id"] == rb16["id"])
    check(rb16["status"] == "canceled" and rb16["overdue_deduction_id"] == ded16["id"], f"m16 refund batch after overdue {rb16}")
    d16 = det(pid16)
    check(d16["status"] == "terminated" and d16["prepay_balance_micros"] < 10_000 and d16["quality"]["refund_overdue_micros"] == ra16
          and d16["quality"]["deduction_total_micros"] == 0 and d16["deposit"]["used_micros"] == min(got_d, d16["deposit"]["received_micros"]), f"m16 PO {d16['status']} {d16['quality']} {d16['deposit']}")
    check(pg1("SELECT count(*) FROM po_ledger WHERE po_id = %s AND kind = 16 AND amount = %s", pdb16, -ra16)[0] == "1", "m16 refund_overdue ledger")
    # 暂挂抵扣消耗的明细不再挂回（修正：同一笔收入不会被扣两次）
    check(pg1("SELECT count(*) FROM po_hold_consumed c JOIN settlement_entries e ON e.id = c.entry_id WHERE c.deduction_id = %s AND (e.hold_flags & 256) <> 0",
              db_id(ded16["id"]))[0] == "0", "m16 consumed entries re-held")
    left16 = ra16 - dd16["recovered_micros"]
    check(left16 > 0, f"m16 expected something left after auto offset: hold {got_h} deposit {got_d}")
    sr16 = A.get("/api/console/sell/po-recovery")
    check(sr16["settlement_blocked"] and sr16["overdue_micros"] >= left16, f"m16 seller recovery {sr16}")
    w16 = A.get("/api/console/wallet")
    br16 = ((w16.get("income") or {}).get("transfer") or {}).get("blocked_reason") or ""
    check("平台采购款" in br16, f"m16 transfer not blocked: {br16!r}")
    # 采购追偿待办只算自动抵扣后仍有余额、且逾期超过 7 天的；刚逾期的先由系统自动抵扣（上面已抵扣），过 7 天才进待办
    check(any(x["id"] == ded16["id"] for x in items(fin.get("/api/admin/po-deductions?todo=overdue&page_size=100"))), "m16 todo=overdue list")
    pg_exec(f"UPDATE po_deductions SET pay_due_at = now() - interval '10 days', overdue_at = now() - interval '8 days' "
            f"WHERE id = {db_id(ded16['id'])}")  # 两项一起回拨（不变式：逾期时刻不早于应付期限）
    check(fin.get("/api/admin/procurement/todo").get("overdue_recovery", 0) >= 1, "m16 todo overdue_recovery")
    sdd = A.get(f"/api/console/sell/po-deductions/{ded16['id']}")
    check(sdd["rule"] == "refund_overdue" and sdd["overdue_at"] and sdd["outstanding_micros"] == left16, f"m16 supplier deduction view {sdd.get('rule')} {sdd.get('outstanding_micros')}")
    m_invariants(no16)
    fin.post(f"/api/admin/po-deductions/{ded16['id']}/receipts", {"amount_micros": left16, "bank_ref": "E2E16REC" + secrets.token_hex(4).upper(),
                                                               "paid_on": today, "note": "e2e m16 供应商补付未用预付"})
    d16 = wait_until(lambda: (lambda x: x if x["status"] == "closed" else None)(det(pid16)), timeout=150, interval=3, what="m16 PO closed after recovery")
    check(not A.get("/api/console/sell/po-recovery")["settlement_blocked"], "m16 still blocked after recovery")
    check("平台采购款" not in (((A.get("/api/console/wallet").get("income") or {}).get("transfer") or {}).get("blocked_reason") or ""), "m16 transfer still blocked")
    m_invariants(no16)
    out["refund_overdue"] = {"po": no16, "refund": ra16, "hold_offset": got_h, "deposit": got_d, "cash": left16,
                             "flow": "terminate → refund deadline → overdue → recovery → auto offset (hold → ended deposit) → blocked → receipt → closed"}
    # 上面把一张采购单的台账回拨了 25 天（模拟上月）：那些日子之前生成过的会计凭证已过时（生产台账只追加、不回改），
    # 按 q 的做法从最早台账日起重新生成（凭证是派生数据），否则下面重启 worker 时第 14 项会计核对会拿旧凭证比新台账报不平
    acct, _, _ = q_rebuild_all(fin, today)
    check(acct and acct["ok"], f"m accounting check after ledger backdating: {acct}")
    logf = os.path.join(LOG_DIR, "worker.log")
    off = os.path.getsize(logf)
    stop_proc("worker")
    start_proc("worker")

    def inv_line():
        with open(logf, "rb") as f:
            f.seek(off)
            text = f.read().decode("utf-8", "replace")
        lines = [ln for ln in text.splitlines() if "procurement.invariants" in ln and "checked" in ln]
        return (lines[-1], text) if lines else None
    line, text = wait_until(inv_line, timeout=120, interval=2, what="procurement.invariants ran")
    m_ = re.search(r"failed[=:\"]+(\d+)", line)
    bad = [ln for ln in text.splitlines() if "不变式不平" in ln or "会计分录与台账不平" in ln]
    check(m_ and m_.group(1) == "0" and not bad, f"invariants: {line[-300:]} {bad[:3]}")
    out["invariant_job"] = line[-160:]
    with open(PO2_BROWSE_FILE, "w") as f:
        json.dump({"supplier_phone": A.phone, "po": pid, "po_no": po_no, "deduction": d2id, "statement": stmt_id, "ops": "e2e-po-ops", "fin": "e2e-po-fin"}, f)
    os.chmod(PO2_BROWSE_FILE, 0o600)
    out["d57"] = d57_checks("m", adm, ops, fin, pid=pid)
    return out


# ---------------------------------------------------------------- n. 管理端申诉处理与卖家等级管理
def n_workdays(t, n):
    """与 server market.AddWorkdays 同口径：北京时间往后数 n 个工作日（跳过周六周日），同一时刻。"""
    import datetime
    from zoneinfo import ZoneInfo
    d = datetime.datetime.fromtimestamp(t, ZoneInfo("Asia/Shanghai"))
    while n > 0:
        d += datetime.timedelta(days=1)
        if d.weekday() < 5:
            n -= 1
    return d.timestamp()


def n_my_appeal(A, aid):
    return next(x for x in items(A.get("/api/console/sell/trust-appeals?page_size=50")) if x["id"] == aid)


def n_msgs(A, kind):
    return [m for m in items(A.get("/api/console/messages?page_size=100")) if m.get("kind") == kind]


def n_cleanup(A, adm):
    """把 A 未结的申诉撤回、未结的人工调整取消 / 撤销（上一轮失败时留下的）；清掉 A 的「申诉自动受理」计数（的 7 天 3 次，
    否则 7 天内重跑 n 时申诉都会因反复出现留在待受理）。"""
    pg_exec(f"DELETE FROM auto_actions WHERE rule = 'trust_appeal.auto_accept' AND repeat_key = '{A.uid}'")
    for x in items(A.get("/api/console/sell/trust-appeals?page_size=100")):
        if x["status"] in ("open", "processing", "reviewing"):
            A.req("POST", f"/api/console/sell/trust-appeals/{x['id']}/withdraw", {})
    for o in items(adm.get(f"/api/admin/grade-overrides?seller_id={A.uid}")):
        if o["status"] == "pending":
            st, _ = adm.req("POST", f"/api/admin/grade-overrides/{o['id']}/cancel", {"note": "e2e n 清理"})
            if st == 403:  # 不是 adm 发起的：只有发起人能取消，超管改用驳回
                adm.req("POST", f"/api/admin/grade-overrides/{o['id']}/reject", {"note": "e2e n 清理：驳回遗留申请"})
        elif o["status"] == "active":
            adm.req("POST", f"/api/admin/grade-overrides/{o['id']}/revoke", {"note": "e2e n 清理：撤销调整"})


@step("n. 管理端申诉处理与卖家等级（D45、D50 Z24；D84 一步出结论）：申诉提交即系统受理（审计记系统 + 规则、预填草案；草案可直接生效的由系统直接更正）→ "
      "运营出结论一次生效（原「初审 → 另一人复核」已删除）→ 更正剔除时段并立即重算、公示更正说明、卖家看到进度与结论、站内信、审计；等级申诉驳回；超期标记；"
      "人工调级（运营发起、超管审批、公开标「人工调整」、到期自动回落）；硬暂停（冻结卖出）不能被调高，解冻后可以调")
def step_n():
    A, adm = CTX["A"], CTX["admin"]
    L = CTX["listings"]
    sc, lid = L["gpt-4o"]["short_code"], L["gpt-4o"]["id"]
    ops = staff_client(adm, "e2e-trust-ops", "ops", "e2e 申诉运营")
    ops2 = staff_client(adm, "e2e-trust-ops2", "ops", "e2e 申诉复核")
    out = {}
    n_cleanup(A, adm)
    adm.post("/api/admin/seller-grades/recompute", {})
    g0 = A.get("/api/console/sell/grade")["official"]
    check(g0 and not g0.get("override"), f"A official grade before n: {g0}")
    try:
        # 1) 稳定组申诉（带证据）
        f = A.upload("/api/console/files", {"purpose": "evidence"}, "evidence.png", PNG_1PX, "image/png")
        ap = A.post("/api/console/sell/trust-appeals", {"listing_id": lid, "target": "stability", "evidence_keys": [f["key"]],
                                                       "statement": "e2e n：近两小时的失败是平台出口故障导致，附出口监控截图"})
        aid = ap["id"]
        # 提交即由系统受理（状态直接处理中、时间线「系统」、发已受理站内信），卖家看不到草案
        # 系统受理（accept）；草案可直接生效的（更正 + 剔除平台故障时段）提交时就已出结论，事件会多 conclude / recompute
        check(ap["status"] in ("processing", "corrected") and ap.get("auto_accepted") is True
              and [e["action"] for e in ap["events"]][:2] == ["submit", "accept"] and "system_draft" not in ap, f"appeal created {ap}")
        dl = parse_ts(ap["reply_deadline"]).timestamp()
        check(abs(dl - n_workdays(parse_ts(ap["created_at"]).timestamp(), 5)) < 2, f"deadline not 5 workdays: {ap['reply_deadline']} created {ap['created_at']}")
        check(ops.get(f"/api/admin/trust-appeals/{aid}")["appeal"].get("auto_accepted") is True, "appeal not auto accepted")
        if ap["status"] == "processing":
            lst = items(ops.get("/api/admin/trust-appeals?status=pending&target=stability&short_code=" + sc))
            check(any(x["id"] == aid for x in lst), "appeal missing from admin pending list")
        # 原「受理 → 初审 → 另一人复核」两步状态机删除，这三个接口一并下线
        for act in ("accept", "propose", "review"):
            st, _ = ops.req("POST", f"/api/admin/trust-appeals/{aid}/{act}", {"note": "x"})
            check(st == 404, f"D84 起 {act} 接口应已删除：{st}")
        check(len(n_msgs(A, "trust_appeal")) >= 1, "no trust_appeal message after auto accept")
        det = ops.get(f"/api/admin/trust-appeals/{aid}")
        dr = det["appeal"].get("system_draft") or {}
        check(dr.get("rule") == "trust_appeal.auto_accept" and (dr.get("proposal") or {}).get("decision") in ("maintain", "correct")
              and isinstance(dr.get("faults"), list) and not det["appeal"].get("handler_name"), f"system draft {dr} handler {det['appeal'].get('handler_name')}")
        acc = [x for x in items(adm.get(f"/api/admin/audit?object_type=trust_appeal&object_id={aid}&action=trust_appeal.accept"))]
        check(len(acc) == 1 and acc[0]["actor_type"] == "system" and acc[0].get("auto_rule") == "trust_appeal.auto_accept"
              and acc[0].get("auto_rule_version") == 1 and "draft_decision" in (acc[0].get("auto_basis") or {}), f"auto accept audit {acc}")
        out["auto_accept"] = {"draft": dr["proposal"]["decision"], "faults": len(dr["faults"])}
        check(det["report"] and det["report"]["short_code"] == sc and len(det["daily"]) >= 30 and det["appeal"]["evidence_keys"] == [f["key"]],
              f"admin detail report/daily/evidence: {str(det)[:400]}")
        check(sum(d["requests"] for d in det["daily"]) >= 1, "admin detail daily has no requests")
        import datetime as _dt
        _now = _dt.datetime.now(_dt.timezone.utc)
        frm, to = iso(_now - _dt.timedelta(hours=2)), iso(_now)
        body = {"decision": "correct", "reason": "e2e：出口监控证实该时段平台故障", "public_note": "e2e：该时段失败系平台出口故障，与卖家无关",
                "exclude_from": frm, "exclude_to": to, "exclude_criteria": ["success_rate"], "recompute": True}
        # 处理中的申诉由运营出结论，一次生效（同一个人即可，不再要另一人复核）；系统草案只是参考，可改。
        # 草案是「更正 + 剔除平台故障时段」且依据充分的，提交时系统已直接出结论（trust_appeal.auto_conclude）。
        concluded = ap["status"]
        if concluded == "processing":
            r = ops2.post(f"/api/admin/trust-appeals/{aid}/conclude", {**body, "note": "e2e 出结论"})
        else:
            check(concluded == "corrected", f"appeal created {concluded}")
            r = ops.get(f"/api/admin/trust-appeals/{aid}")["appeal"]
            check(pg1("SELECT count(*) FROM audit_logs WHERE action = 'trust_appeal.conclude' AND object_id = %s AND actor_type = 3 "
                      "AND auto_rule = 'trust_appeal.auto_conclude'", aid)[0] == "1", "系统直接更正缺审计（actor=系统 + 规则）")
        check(r["status"] == "corrected" and r["recomputed_at"] and r["exclude_from"] and r["exclude_criteria"] == ["success_rate"], f"corrected {r}")
        acts = [e["action"] for e in r["events"]]
        check(acts == ["submit", "accept", "conclude", "recompute"], f"admin events {acts}")
        mine = n_my_appeal(A, aid)
        check(mine["status"] == "corrected" and mine["stage"] == "concluded" and mine["decision_basis"] == r["decision_basis"]
              and "return" not in [e["action"] for e in mine["events"]] and all(not e.get("actor") for e in mine["events"])
              and mine.get("review_note") is None and mine.get("proposal") is None, f"seller view {mine}")
        check(len(n_msgs(A, "trust_appeal")) >= 2, "no conclusion message")
        rep = Client().get(f"/api/market/listings/{sc}/trust-report")
        check(any(c["note"] == body["public_note"] for c in rep["appeals"]["corrections"]), f"report corrections {rep['appeals']}")
        off = A.get("/api/console/sell/grade")["official"]
        sr = next(c for c in off["criteria"] if c["key"] == "success_rate")
        check(sr.get("excluded_periods", 0) >= 1, f"success_rate not excluded after correction {sr}")
        aud = {x["action"] for x in items(adm.get(f"/api/admin/audit?object_type=trust_appeal&object_id={aid}&page_size=50"))}
        check({"trust_appeal.create", "trust_appeal.accept", "trust_appeal.conclude"} <= aud, f"audit {aud}")
        check(not ({"trust_appeal.propose", "trust_appeal.review_return"} & aud), f"D84 起不应再有初审 / 复核审计 {aud}")
        out["appeal"] = {"id": aid, "events": acts, "excluded_periods": sr.get("excluded_periods")}

        # 2) 等级申诉：驳回（运营出结论一次生效）；系统判定平台故障正好影响等级指标时会直接更正（trust_appeal.auto_conclude），这时不必再驳回
        g = A.post("/api/console/sell/trust-appeals", {"target": "grade", "statement": "e2e n：觉得等级算得不对，请复核"})
        if g["status"] == "processing":
            r = adm.post(f"/api/admin/trust-appeals/{g['id']}/conclude", {"decision": "reject", "reason": "e2e：申诉没有附与等级有关的依据"})
            check(r["status"] == "rejected" and n_my_appeal(A, g["id"])["status"] == "rejected", f"grade appeal reject {r}")
        else:
            check(g["status"] == "corrected" and g.get("auto_accepted"), f"grade appeal {g['status']}")

        # 3) 超期：把期限改到过去 → 管理端标超期、「只看超期」筛得出；卖家看到超期；撤回。
        # 用「争议统计」这个系统不会自动出结论的申诉对象（平台故障时其余对象会被系统直接更正，不再是待处理）
        m = A.post("/api/console/sell/trust-appeals", {"listing_id": lid, "target": "dispute", "statement": "e2e n：争议统计口径有异议，请复核"})
        check(m["status"] == "processing", f"dispute appeal should stay processing {m['status']}")
        pg_exec(f"UPDATE trust_appeals SET reply_deadline = now() - interval '1 hour' WHERE appeal_no = '{m['appeal_no']}'")
        od = items(ops.get("/api/admin/trust-appeals?overdue=true&page_size=100"))
        check(any(x["id"] == m["id"] and x["overdue"] for x in od), "overdue appeal not flagged")
        check(n_my_appeal(A, m["id"])["overdue"], "seller does not see overdue")
        todo = {t["type"]: t["count"] for t in ops.get("/api/admin/overview").get("todos", [])}
        check(todo.get("trust_appeals", 0) >= 1, f"overview todo {todo}")
        A.post(f"/api/console/sell/trust-appeals/{m['id']}/withdraw", {})
        out["overdue"] = True

        # 3b) 同一卖家 7 天内反复申诉只在草案上标「反复出现」供参考，照常受理（不再留在「待受理」、也不再转人工）
        c4 = A.post("/api/console/sell/trust-appeals", {"listing_id": lid, "target": "dispute", "statement": "e2e n：争议统计又对不上，请复核"})
        check(c4["status"] == "processing" and c4.get("auto_accepted"), f"反复出现的申诉也应照常受理 {c4['status']}")
        d4 = ops.get(f"/api/admin/trust-appeals/{c4['id']}")["appeal"]
        check(d4.get("repeat") is True and d4.get("system_draft"), f"repeat flag {d4.get('repeat')}")
        check(pg1("SELECT count(*) FROM audit_logs WHERE object_type = 'trust_appeal' AND object_id = %s AND action = 'automation.repeat_escalate'", c4["id"])[0] == "0",
              "D84 起反复申诉照常受理，不再记转人工")
        A.post(f"/api/console/sell/trust-appeals/{c4['id']}/withdraw", {})
        out["repeat"] = True

        # 4) 人工调级：运营发起 → 运营审批 403（只限超管）→ 超管审批 → 生效等级与公式结果分开、公开标「人工调整」→ 到期自动回落
        # 申诉更正可能已重算了 A 的等级（系统按平台故障时段剔除后重算），这里按当前公式结果重新取基准
        g0 = A.get("/api/console/sell/grade")["official"]
        check(g0 and not g0.get("override"), f"A official grade before override: {g0}")
        target = "preferred" if g0["grade"] != "preferred" else "normal"
        st, b = ops.req("POST", f"/api/admin/seller-grades/{A.uid}/overrides", {"target_grade": "suspended", "days": 3, "reason": "e2e：人工设暂停应被拒绝"})
        check(st == 400, f"suspended target {st}")
        o = ops.post(f"/api/admin/seller-grades/{A.uid}/overrides", {"target_grade": target, "days": 3, "reason": "e2e n：临时人工调整，验证到期回落"})
        check(o["status"] == "pending" and o["from_grade"] == g0["grade"], f"override pending {o}")
        st, b = ops.req("POST", f"/api/admin/grade-overrides/{o['id']}/approve", {})
        check(st == 403, f"ops approve should be 403: {st}")
        o = adm.post(f"/api/admin/grade-overrides/{o['id']}/approve", {"note": "e2e 同意"})
        check(o["status"] == "active" and o["expires_at"], f"override active {o}")
        off = A.get("/api/console/sell/grade")["official"]
        check(off["grade"] == target and off["formula_grade"] == g0["grade"] and off["override"]["target_grade"] == target, f"seller official after override {off.get('grade')} {off.get('formula_grade')}")
        rep = Client().get(f"/api/market/listings/{sc}/trust-report")
        check(rep["seller_grade"]["grade"] == target and rep["seller_grade"].get("manual") is True, f"public badge {rep['seller_grade']}")
        q = next(x for x in j_quotes("gpt-4o") if x["short_code"] == sc)
        check(q["seller_grade"]["grade"] == target and q["seller_grade"].get("manual") is True, f"quote badge {q['seller_grade']}")
        check(len(n_msgs(A, "grade_override")) >= 1, "no grade_override message")
        rows = items(ops.get("/api/admin/seller-grades?manual=true&page_size=100"))
        check(any(x["seller_id"] == A.uid and x["formula_grade"] == g0["grade"] for x in rows), "admin manual filter")
        det = ops.get(f"/api/admin/seller-grades/{A.uid}")
        check(det["live"] and det["history"] and any(x["id"] == o["id"] for x in det["overrides"]) and "top" in det["buyers"], "admin grade detail")
        pg_exec(f"UPDATE seller_grade_overrides SET expires_at = now() - interval '1 minute' WHERE override_no = '{o['override_no']}'")
        back = wait_until(lambda: (lambda x: x if x["grade"] == g0["grade"] and not x.get("override") else None)(A.get("/api/console/sell/grade")["official"]),
                          timeout=150, interval=5, what="override expires back to formula (market.grade_overrides every minute)")
        ended = next(x for x in items(ops.get(f"/api/admin/grade-overrides?seller_id={A.uid}")) if x["id"] == o["id"])
        check(ended["status"] == "ended" and ended["end_reason"] == "expired", f"ended override {ended}")
        rep = Client().get(f"/api/market/listings/{sc}/trust-report")
        check(rep["seller_grade"]["grade"] == g0["grade"] and not rep["seller_grade"].get("manual"), f"public badge after expiry {rep['seller_grade']}")
        aud = {x["action"] for x in items(adm.get(f"/api/admin/audit?object_type=grade_override&object_id={o['id']}&page_size=50"))}
        check({"grade_override.request", "grade_override.approve", "grade_override.end"} <= aud, f"override audit {aud}")
        out["override"] = {"target": target, "back_to": back["grade"], "end_reason": ended["end_reason"]}

        # 5) 硬暂停：冻结 A 的卖出能力 → 重算为暂停 → 任何调整都 409；解冻、恢复挂牌、重算后可以发起（再取消）
        st, b = adm.req("POST", f"/api/admin/users/{A.uid}/sell-freeze", {"reason": "e2e n：验证暂停不能被人工调高"})
        check(st == 200, f"sell-freeze {st} {b}")
        try:
            adm.post("/api/admin/seller-grades/recompute", {})
            check(A.get("/api/console/sell/grade")["official"]["grade"] == "suspended", "frozen seller not 暂停")
            for tg in ("watch", "normal", "preferred"):
                st, b = ops.req("POST", f"/api/admin/seller-grades/{A.uid}/overrides", {"target_grade": tg, "days": 3, "reason": "e2e：冻结时不能人工调高"})
                check(st == 409 and "冻结" in json.dumps(b, ensure_ascii=False), f"raise frozen seller to {tg}: {st} {b}")
        finally:
            st, b = adm.req("POST", f"/api/admin/users/{A.uid}/sell-unfreeze", {"reason": "e2e n：恢复"})
            print(f"sell-unfreeze: {st}")
            resume_and_wait(A)
            adm.post("/api/admin/seller-grades/recompute", {})
        o2 = ops.post(f"/api/admin/seller-grades/{A.uid}/overrides", {"target_grade": "watch", "days": 1, "reason": "e2e：解冻后可以发起调整"})
        st, b = adm.req("POST", f"/api/admin/grade-overrides/{o2['id']}/cancel", {"note": "e2e 超管不能取消别人发起的"})
        check(st == 403, f"cancel by non-requester should be 403 (A111): {st} {b}")
        c2 = ops.post(f"/api/admin/grade-overrides/{o2['id']}/cancel", {"note": "e2e 取消"})
        check(c2["status"] == "void" and c2["end_reason"] == "canceled" and c2.get("ended_by_name"), f"cancel by requester {c2}")
        out["hard_suspend"] = {"blocked": ["watch", "normal", "preferred"], "after_unfreeze": "allowed"}
        return out
    finally:
        n_cleanup(A, adm)



# ---------------------------------------------------------------- o 关联账户

def o_login(phone, device):
    """用另一个设备 ID 登录同一个账号（e2e 注册时的密码规则同 register）。"""
    c = Client()
    c.post("/api/auth/login", {"phone": phone, "password": "E2e-pass-" + phone[-4:], "remember": True}, headers={"X-ST-Device-Id": device}, expect=200)
    return c


def o_buyer(phone, device, yuan=20):
    """注册买家、充值、建 Key；等引擎侧同步好（第一次调用成功）。返回 (客户端, Key)。"""
    X = register(phone, device)
    recharge(X, yuan * 1_000_000)
    k = X.post("/api/console/buy/keys", {"name": "e2e o key", "disclosure_ack": True})
    key = k.get("secret") or (k.get("key") or {}).get("secret")
    check(key and key.startswith("sk-"), f"no secret: {k}")
    return X, key


def o_calls(key, model, n):
    """n 次非流式 chat（第一次等引擎同步），返回请求 ID。"""
    msg = [{"role": "user", "content": "e2e o：请回复 OK。"}]
    rids = []

    def first():
        st, body, text, h = gw(key, "POST", "/v1/chat/completions", {"model": model, "messages": msg})
        if st == 200:
            return h.get("X-ST-Request-Id")
        if st in (402, 503):
            return None
        raise AssertionError(f"chat {st}: {text[:300]}")
    rids.append(wait_until(first, timeout=90, interval=2, what="engine user/budget ready"))
    for _ in range(n - 1):
        rids.append(j_plain(key, model, msg))
    return rids


def o_spread(ops, seller):
    d = ops.get(f"/api/admin/seller-grades/{seller}")
    crit = {c["key"]: c for c in d["live"]["criteria"]}
    return d["buyers"], crit


@step("o. 关联账户（D46）：三个小号各占 25% 时不算主导买家、同设备登录后合并成一组占 75% 成为主导买家（卖家不再满足分散度）；"
      "卖家与买家同设备 → 同组视同自买（剔除标记、行情统计剔除、关联暂挂、等级不计入）；采购发起人与供应商同组 → 强制超管审批、审批意见必填")
def step_o():
    A, adm = CTX["A"], CTX["admin"]
    L = CTX["listings"]
    sc = L["gpt-4o"]["short_code"]
    model = "gpt-4o@" + sc
    tag = secrets.token_hex(3)
    ops = staff_client(adm, "e2e-link-ops", "ops", "e2e 关联运营")
    fin = staff_client(adm, "e2e-link-fin", "finance", "e2e 关联财务")
    fin2 = staff_client(adm, "e2e-link-fin2", "finance", "e2e 关联财务二")
    out = {}
    pid = None
    try:
        adm.post("/api/admin/account-groups/rebuild", {})
        # 1) 三个小号：先用各自的设备 ID 注册并各刷 T 次（T = A 现有买家的有效请求合计，买完各占 25%）
        # 第 c 步的调用由 worker 异步入账：等 A 的买家请求数稳定下来
        rids_c = [c["request_id"] for c in CTX.get("calls", []) if c.get("request_id") and c.get("status") == 200]
        wait_until(lambda: int(pg1("SELECT count(DISTINCT split_part(litellm_call_id, '.', 1)) FROM usage_records WHERE split_part(litellm_call_id, '.', 1) IN ("
                                   + ",".join("'" + r + "'" for r in rids_c) + ")")[0]) >= len(rids_c), timeout=180, interval=2, what="step c usage billed")
        sp0, crit0 = o_spread(ops, A.uid)
        T = sp0["total_requests"]
        check(T >= 1, f"seller A has no buyer traffic: {sp0}")
        n0 = sp0["buyers"]
        xs = []
        for i in range(3):
            X, key = o_buyer(rand_phone(), f"e2e-o-x{i}-{tag}-{secrets.token_hex(6)}")
            xs.append(X)
            j_wait_billed(o_calls(key, model, T))
        sp1, crit1 = o_spread(ops, A.uid)
        mine = {X.uid for X in xs}
        rows1 = [b for b in sp1["top"] if b["buyer_id"] in mine]
        check(sp1["buyers"] == n0 + 3 and len(rows1) == 3 and all(not b["dominant"] and b["share_ppm"] <= 300_000 for b in rows1),
              f"before merge: buyers {sp1['buyers']} (was {n0}), rows {rows1}")
        out["before"] = {"buyers": sp1["buyers"], "shares": [b["share_ppm"] for b in rows1], "requests": crit1["requests"]["value"]}
        # 同一台设备再登录一次 → 强信号相同，立即重建后并成一组
        farm = f"e2e-o-farm-{tag}-{secrets.token_hex(6)}"
        for X in xs:
            o_login(X.phone, farm)
        adm.post("/api/admin/account-groups/rebuild", {})   # 每分钟的增量任务也会并；这里立即全量重建，不等
        sp2, crit2 = o_spread(ops, A.uid)
        grp = [b for b in sp2["top"] if b.get("group_id") and b.get("members") == 3]
        check(len(grp) == 1 and grp[0]["dominant"] and grp[0]["share_ppm"] >= 700_000, f"after merge rows {sp2['top']}")
        check(sp2["buyers"] == n0 + 1, f"after merge buyers {sp2['buyers']} want {n0 + 1}")
        check(crit2["buyers"]["value"] == n0 + 1 and crit2["requests"]["value"] < crit1["requests"]["value"],
              f"grade criteria after merge: buyers {crit2['buyers']} requests {crit2['requests']['value']} vs {crit1['requests']['value']}")
        if n0 + 1 < 3:
            check(not crit2["buyers"]["preferred_met"], f"buyers criterion should fail preferred: {crit2['buyers']}")
        gl = items(ops.get(f"/api/admin/account-groups?user_id={xs[0].uid}"))
        check(len(gl) == 1 and gl[0]["user_count"] == 3 and "device" in gl[0]["categories"], f"group list {gl}")
        gd = ops.get(f"/api/admin/account-groups/{gl[0]['id']}")
        check({m["id"] for m in gd["members"]} == mine and any(s["category"] == "device" and len(s["members"]) == 3 for s in gd["signals"])
              and all("farm" not in json.dumps(s) for s in gd["signals"]), f"group detail {str(gd)[:600]}")
        out["after"] = {"group": gl[0]["id"], "share_ppm": grp[0]["share_ppm"], "buyers": sp2["buyers"], "requests": crit2["requests"]["value"]}

        # 2) 卖家与买家同设备：A 用设备 DA 登录，买家 D 用同一设备注册 → 同组视同自买
        DA = f"e2e-o-seller-{tag}-{secrets.token_hex(6)}"
        o_login(A.phone, DA)
        D, dkey = o_buyer(rand_phone(), DA)
        lid_db = db_id(L["gpt-4o"]["id"])
        rev0 = int(pg1("SELECT COALESCE(sum(reversed_related_n), 0) FROM listing_stats_5m WHERE listing_id = %s", lid_db)[0])
        rids = o_calls(dkey, model, 3)
        j_wait_billed(rids)
        wait_until(lambda: int(pg1("SELECT count(*) FROM settlement_entries WHERE buyer_id = %s AND seller_id = %s AND type = 1",
                                   db_id(D.uid), db_id(A.uid))[0]) >= 3, timeout=120, what="D→A settlement entries")
        adm.post("/api/admin/account-groups/rebuild", {})   # 剔除标记与暂挂可能已由每分钟的增量任务做了，这里立即全量补齐
        n_mark = int(pg1("SELECT count(*) FROM account_group_trades WHERE buyer_id = %s AND seller_id = %s", db_id(D.uid), db_id(A.uid))[0])
        check(n_mark == 3, f"self-trade markers {n_mark}")
        rev1 = int(pg1("SELECT COALESCE(sum(reversed_related_n), 0) FROM listing_stats_5m WHERE listing_id = %s", lid_db)[0])
        check(rev1 - rev0 == 3, f"listing stats exclusion {rev0} → {rev1}")
        links = [l for l in items(fin.get(f"/api/admin/related-parties?buyer_id={D.uid}&seller_id={A.uid}")) if l["signal"] == "account_group"]
        check(len(links) == 1 and links[0]["auto_hold"] and links[0]["held_entries"] >= 3, f"related link {links}")
        sp3, _ = o_spread(ops, A.uid)
        check(sp3.get("self_group_requests", 0) >= 3 and all(b["buyer_id"] != D.uid for b in sp3["top"]), f"self group in spread {sp3}")
        ga = items(ops.get(f"/api/admin/account-groups?user_id={A.uid}"))
        check(len(ga) == 1, f"A group {ga}")
        gd = ops.get(f"/api/admin/account-groups/{ga[0]['id']}")
        st = [x for x in gd["self_trades"] if x["buyer_id"] == D.uid and x["seller_id"] == A.uid]
        check(st and st[0]["trades"] == 3 and st[0]["held_entries"] >= 3, f"group self trades {gd['self_trades']}")
        out["self_buy"] = {"markers": n_mark, "stats_excluded": rev1 - rev0, "held": links[0]["held_entries"], "group": ga[0]["id"]}

        # 2b) 判为公共信号后拆组：A 与 D 共用的设备判为公共信号 → D 移出、剔除标记与统计剔除数退回；关联暂挂留给财务复核；
        #     取消忽略后重新并组、标记补回（统计剔除数回到 rev1，不重复累加）
        sigs = [x for x in gd["signals"] if x["category"] == "device" and D.uid in x["members"] and A.uid in x["members"]]
        check(len(sigs) == 1, f"shared device signal {gd['signals']}")
        st, b = ops.req("POST", f"/api/admin/account-groups/{ga[0]['id']}/exclude-signal", {"ref": sigs[0]["ref"], "reason": "e2e o 运营无权"})
        check(st == 403, f"ops exclude should be 403: {st}")
        adm.post(f"/api/admin/account-groups/{ga[0]['id']}/exclude-signal", {"ref": sigs[0]["ref"], "reason": "e2e o：网吧公用电脑"})
        n_mark2 = int(pg1("SELECT count(*) FROM account_group_trades WHERE buyer_id = %s AND seller_id = %s", db_id(D.uid), db_id(A.uid))[0])
        rev2 = int(pg1("SELECT COALESCE(sum(reversed_related_n), 0) FROM listing_stats_5m WHERE listing_id = %s", lid_db)[0])
        dg = items(ops.get(f"/api/admin/account-groups?user_id={D.uid}"))
        check(n_mark2 == 0 and rev2 == rev0 and not any(g["id"] == ga[0]["id"] for g in dg), f"after exclude: markers {n_mark2} stats {rev0}→{rev2} D groups {dg}")
        links2 = [l for l in items(fin.get(f"/api/admin/related-parties?buyer_id={D.uid}&seller_id={A.uid}")) if l["signal"] == "account_group"]
        check(len(links2) == 1 and links2[0]["held_entries"] >= 3, f"hold should stay for finance review after split: {links2}")
        ex = [x for x in items(ops.get("/api/admin/account-signal-exclusions")) if x["ref"] == sigs[0]["ref"]]
        check(len(ex) == 1 and ex[0]["category"] == "device", f"exclusions {ex}")
        adm.post(f"/api/admin/account-signal-exclusions/{sigs[0]['ref']}/restore", {"reason": "e2e o：恢复，继续测采购"})
        n_mark3 = int(pg1("SELECT count(*) FROM account_group_trades WHERE buyer_id = %s AND seller_id = %s", db_id(D.uid), db_id(A.uid))[0])
        rev3 = int(pg1("SELECT COALESCE(sum(reversed_related_n), 0) FROM listing_stats_5m WHERE listing_id = %s", lid_db)[0])
        check(n_mark3 == 3 and rev3 == rev1, f"after restore: markers {n_mark3} stats {rev3} want {rev1}")
        ga = items(ops.get(f"/api/admin/account-groups?user_id={A.uid}"))
        check(len(ga) == 1 and D.uid in {m["id"] for m in ops.get(f"/api/admin/account-groups/{ga[0]['id']}")["members"]}, f"regrouped {ga}")
        out["split"] = {"markers_after_exclude": n_mark2, "stats_after_exclude": rev2 - rev0, "hold_kept": links2[0]["held_entries"]}

        # 2c) 疑似关联：确认、回避、撤销。两个新账号的弱信号（同 IP 40 + 同 UA 20 = 60）直接写测试用哈希
        P = register(rand_phone(), f"e2e-o-p-{tag}-{secrets.token_hex(6)}")
        Q = register(rand_phone(), f"e2e-o-q-{tag}-{secrets.token_hex(6)}")
        vals = []
        for U in (P, Q):
            for kind, h in ((2, f"e2e-o-ip-{tag}"), (7, f"e2e-o-ua-{tag}")):
                vals.append(f"({db_id(U.uid) * 10 + kind}, {db_id(U.uid)}, {kind}, '{h}')")
        pg_exec("INSERT INTO identity_signals (id, user_id, kind, value_hash) VALUES " + ",".join(vals) + " ON CONFLICT DO NOTHING")
        adm.post("/api/admin/account-groups/rebuild", {})
        sus = items(ops.get(f"/api/admin/account-suspects?status=pending&user_id={P.uid}"))
        # P、Q 同时注册、同时首次出现在该 IP → 叠加 ip_window +10、reg_close +10，共 80
        check(len(sus) == 1 and sus[0]["score"] == 80 and {sus[0]["user_a"], sus[0]["user_b"]} == {P.uid, Q.uid}
              and {e["signal"] for e in sus[0]["evidence"]} >= {"ip", "user_agent", "ip_window", "reg_close"}, f"suspect {sus}")
        sid = sus[0]["id"]
        # P、Q 之间没有成交 → 系统只放进「观察」、不进需确认（待办）；观察名单仍是待确认，照常可以确认
        sw = items(ops.get(f"/api/admin/account-suspects?status=pending&queue=watch&user_id={P.uid}"))
        sc_ = items(ops.get(f"/api/admin/account-suspects?status=pending&queue=confirm&user_id={P.uid}"))
        check(len(sw) == 1 and sw[0]["id"] == sid and sw[0].get("watch") is True and not sw[0]["has_trades"] and not sc_, f"watch queue {sw} confirm {sc_}")
        summ = ops.get("/api/admin/account-groups/summary")
        check(summ.get("suspects_watching", 0) >= 1 and summ["suspects_to_confirm"] + summ["suspects_watching"] == summ["pending_suspects"], f"summary {summ}")
        todo = {t["type"]: t for t in ops.get("/api/admin/overview").get("todos", [])}
        if "account_suspects" in todo:
            check(todo["account_suspects"]["count"] == summ["suspects_to_confirm"] and "queue=confirm" in todo["account_suspects"]["target"], f"todo {todo['account_suspects']}")
        else:
            check(summ["suspects_to_confirm"] == 0, f"todo missing account_suspects while {summ['suspects_to_confirm']} need confirm")
        # 仅记录类风控事件由 risk.auto_close（每分钟）归档，审计记系统 + 规则；待办「风控事件」只算需人判断的
        rid = secrets.randbelow(1 << 52) + (1 << 52)
        # 对倒（wash_trade）同为仅记录类，但它是升优选拦截的依据，不归档、留在需人判断里（同一轮之前插入）
        wid = secrets.randbelow(1 << 52) + (1 << 52)
        pg_exec(f"INSERT INTO risk_events (id, rule_code, subject_type, subject_id, evidence, action, status) VALUES ({wid}, 'wash_trade', 1, {db_id(P.uid)}, '{{}}', 1, 1)")
        pg_exec(f"INSERT INTO risk_events (id, rule_code, subject_type, subject_id, evidence, action, status) VALUES ({rid}, 'self_purchase', 1, {db_id(P.uid)}, '{{}}', 1, 1)")
        rev = ext_id("rsk", rid)
        def _closed():
            r_ = pg1("SELECT status, COALESCE(auto_rule, '') FROM risk_events WHERE id = %s", rid)
            return r_ if r_ and r_[0] == "3" else None
        r_ = wait_until(_closed, timeout=150, interval=5, what="risk.auto_close archives record_only event")
        check(r_[1] == "risk.record_only_archive", f"auto rule {r_}")
        au = items(adm.get(f"/api/admin/audit?object_type=risk_event&object_id={rev}&auto=true"))
        check(len(au) == 1 and au[0]["actor_type"] == "system" and au[0].get("auto_rule_label"), f"risk auto audit {au}")
        ev = [x for x in items(ops.get(f"/api/admin/risk-events?status=dismissed&subject_type=user&subject_id={P.uid}")) if x["id"] == rev]
        check(len(ev) == 1 and ev[0].get("auto_rule") == "risk.record_only_archive" and not ev[0].get("reviewer_id"), f"risk event list {ev}")
        rt = todo.get("risk_events")
        check(rt is None or "human=true" in rt["target"], f"risk todo target {rt}")
        wr = pg1("SELECT status, COALESCE(auto_rule, '') FROM risk_events WHERE id = %s", wid)
        check(wr and wr[0] == "1" and wr[1] == "", f"wash_trade should stay pending {wr}")
        hv = [x for x in items(ops.get(f"/api/admin/risk-events?status=pending&human=true&subject_type=user&subject_id={P.uid}")) if x["id"] == ext_id("rsk", wid)]
        check(len(hv) == 1, f"wash_trade should be in needs-human list {hv}")
        pg_exec(f"UPDATE risk_events SET status = 3, review_note = 'e2e o 清理' WHERE id = {wid}")
        out["automation"] = {"suspect_watch": True, "risk_auto_close": r_[1]}
        adm.put(f"/api/admin/staff-identities/{ops.staff_id}", {"linked_user_id": P.uid, "reason": "e2e o：回避测试"})
        st, b = ops.req("POST", f"/api/admin/account-suspects/{sid}/dismiss", {"note": "e2e o 本人账号想驳回"})
        check(st == 403 and "回避" in json.dumps(b, ensure_ascii=False), f"recusal dismiss: {st} {b}")
        adm.put(f"/api/admin/staff-identities/{ops.staff_id}", {"linked_user_id": "", "reason": "e2e o：回避测试结束"})
        d = fin.post(f"/api/admin/account-suspects/{sid}/confirm", {"note": "e2e o：同 IP 同 UA，确认是小号"})
        gp = items(ops.get(f"/api/admin/account-groups?user_id={P.uid}"))
        check(d["status"] == "confirmed" and len(gp) == 1 and Q.uid in {m["id"] for m in ops.get(f"/api/admin/account-groups/{gp[0]['id']}")["members"]},
              f"confirm merged {d['status']} {gp}")
        st, b = fin.req("POST", f"/api/admin/account-suspects/{sid}/revoke", {"note": "e2e o 财务无权撤销"})
        check(st == 403, f"finance revoke should be 403: {st}")
        d = adm.post(f"/api/admin/account-suspects/{sid}/revoke", {"note": "e2e o：核实是同公司同事，误确认"})
        gq = items(ops.get(f"/api/admin/account-groups?user_id={Q.uid}"))
        check(d["status"] == "dismissed" and "撤销确认" in (d.get("decision_note") or "") and not gq, f"revoke split {d} {gq}")
        st, b = adm.req("PUT", f"/api/admin/staff-identities/{adm.staff_id}", {"phone": "", "reason": "e2e o 改自己"})
        check(st == 403, f"super edit own binding should be 403: {st}")
        out["suspect"] = {"id": sid, "confirmed_then_revoked": True}

        # 3) 采购发起人关联拦截：超管给运营绑定手机号 = 供应商 A 的注册手机号 → 提交后强制超管审批
        st, b = ops.req("PUT", f"/api/admin/staff-identities/{ops.staff_id}", {"phone": A.phone, "reason": "e2e o"})
        check(st == 403, f"ops bind staff identity should be 403: {st}")
        si = adm.put(f"/api/admin/staff-identities/{ops.staff_id}", {"phone": A.phone, "reason": "e2e o：员工入职登记"})
        check(si["phone_tail"] == A.phone[-4:] and si["group_id"] == ga[0]["id"], f"staff identity {si}")
        import datetime as dt
        ensure_corporate_payout(A, adm)
        # 整轮跑时 j/k/l 的后付采购单还占着 A 的原 gpt-4o 挂牌：取 A 一个没被占用的 gpt-4o 挂牌（没有就另上架，同 p）
        c = p_free_listing(A, adm, ops)
        check(not c["live_po_id"], f"source listing already has a live PO: {c}")
        now = dt.datetime.now(dt.timezone.utc)
        po = ops.post("/api/admin/purchase-orders", {
            "supplier_id": A.uid, "supplier_type": "service_provider", "payment_terms": "postpay_monthly", "prepay_total_micros": 0,
            "valid_from": iso(now), "valid_to": iso(now + dt.timedelta(days=30)), "unused_policy": "extend_then_refund",
            "quality_terms": "e2e：成功率不低于 95%", "data_terms": J_PO_TERMS, "remark": "e2e 自营集中采购 o " + tag,
            "items": [{"source_listing_id": c["listing_id"], "cost_in_micros_per_m": PO_COST["price_in_micros_per_m"],
                       "cost_out_micros_per_m": PO_COST["price_out_micros_per_m"], "sale_in_micros_per_m": PO_SALE["price_in_micros_per_m"],
                       "sale_out_micros_per_m": PO_SALE["price_out_micros_per_m"], "reserved_rpm": max(1, c["rpm_limit"] // 3),
                       "reserved_tpm": max(1, c["tpm_limit"] * 3 // 5), "exclusive": False}]})
        pid = po["id"]
        d = ops.post(f"/api/admin/purchase-orders/{pid}/submit")
        hit = d.get("related_hit") or {}
        check(d["status"] == "approving" and d["needs_super"] and hit.get("group_id") == ga[0]["id"]
              and any(x["staff_id"] == ops.staff_id and "phone" in x["via"] for x in hit.get("staff", [])), f"submit related hit {d.get('related_hit')} needs_super={d.get('needs_super')}")
        # 与供应商同组的财务需回避（fin2 绑定的本人账号就是 A）
        adm.put(f"/api/admin/staff-identities/{fin2.staff_id}", {"linked_user_id": A.uid, "reason": "e2e o：回避测试"})
        st, b = fin2.req("POST", f"/api/admin/purchase-orders/{pid}/review", {"approve": True, "note": "e2e o 关联财务"})
        check(st == 403 and "回避" in json.dumps(b, ensure_ascii=False), f"related reviewer: {st} {b}")
        adm.put(f"/api/admin/staff-identities/{fin2.staff_id}", {"linked_user_id": "", "reason": "e2e o：回避测试结束"})
        d = fin.post(f"/api/admin/purchase-orders/{pid}/review", {"approve": True, "note": "e2e o 财务复核"})
        check(d["status"] == "approving" and d["reviewed_by"], f"after review {d['status']}")
        st, b = adm.req("POST", f"/api/admin/purchase-orders/{pid}/approve", {"approve": True})
        check(st == 400 and "审批意见必填" in json.dumps(b, ensure_ascii=False), f"approve without note: {st} {b}")
        d = adm.post(f"/api/admin/purchase-orders/{pid}/approve", {"approve": True, "note": "e2e o：价格最低，已核实与运营无利益往来"})
        check(d["status"] == "supplier_confirming", f"approve {d['status']}")
        evs = [e for e in d.get("events", []) if e.get("action") == "related_hit"]
        aud = {x["action"] for x in items(adm.get(f"/api/admin/audit?object_type=staff&object_id={ops.staff_id}&page_size=20"))}
        check("staff_identity.update" in aud, f"audit {aud}")
        out["procurement"] = {"po": pid, "needs_super": True, "via": hit["staff"][0]["via"], "events": len(evs)}
        return out
    finally:
        if pid:
            ops.req("POST", f"/api/admin/purchase-orders/{pid}/cancel", {"reason": "e2e o 清理"})
        try:
            adm.req("PUT", f"/api/admin/staff-identities/{ops.staff_id}", {"phone": "", "linked_user_id": "", "reason": "e2e o 清理"})
            adm.req("PUT", f"/api/admin/staff-identities/{fin2.staff_id}", {"linked_user_id": "", "reason": "e2e o 清理"})
        except Exception as e:
            print(f"unbind failed: {e}")


def p_cleanup(A, adm):
    """上一轮 p 没走完的：A 进行中的供应商申请撤回 / 放弃；由入驻申请生成、还没结束的采购单终止或取消。"""
    h = A.get("/api/console/sell/supplier")
    cur = h.get("current")
    if cur:
        if cur["status"] in ("pending_initial", "pending_review"):
            A.req("POST", f"/api/console/sell/supplier-applications/{cur['id']}/withdraw", {})
        A.req("POST", f"/api/console/sell/supplier-applications/{cur['id']}/discard", {})
    for page in range(1, 10):
        ls = items(adm.get(f"/api/admin/purchase-orders?page_size=100&page={page}"))
        for x in ls:
            if x["status"] in ("closed", "terminated", "canceled"):
                continue
            d = adm.get(f"/api/admin/purchase-orders/{x['id']}")
            if not d.get("supplier_app"):
                continue
            if d["status"] in ("paying", "going_live", "active", "exhausted"):
                adm.req("POST", f"/api/admin/purchase-orders/{x['id']}/terminate", {"reason": "e2e p 清理上一轮"})
            else:
                adm.req("POST", f"/api/admin/purchase-orders/{x['id']}/cancel", {"reason": "e2e p 清理上一轮"})
        if len(ls) < 100:
            break


def p_free_listing(A, adm, ops):
    """A 的一个在售、验真通过、没有生效采购单的 gpt-4o 挂牌（整轮跑时 j 的后付单可能还占着原挂牌，就另上架一个）。"""
    for l in my_listings(A):
        if l["model_code"] != "gpt-4o" or l["status"] != "listed":
            continue
        c = next((x for x in items(ops.get(f"/api/admin/procurement/candidates?q={l['short_code']}&page_size=20")) if x["short_code"] == l["short_code"]), None)
        if c and not c["live_po_id"]:
            return c
    sc = m_fresh_gpt4o(A, adm)
    return wait_until(lambda: next((x for x in items(ops.get(f"/api/admin/procurement/candidates?q={sc}&page_size=20")) if x["short_code"] == sc), None),
                      timeout=30, what="p fresh candidate")


@step("p. 供应商入驻门户与供应商自助上传发票（D47）：卖家申请成为平台供应商（资质上传、可供应资产、报价、付款方式、联系人）→ 运营退回补充 → "
      "重新提交 → 初审 → 财务复核通过 → 系统起草采购单草稿（D51 Z29，来源新供应商入驻、预填价格与容量）→ 审批签署上线 → 调用 → 终止出期末对账单 → "
      "供应商上传专票（金额不符被拒）→ 财务驳回 → 重新上传 → 人工查验后确认（视同专票登记）→ 付款关单")
def step_p():
    import datetime as dt
    A, B, adm = CTX["A"], CTX["B"], CTX["admin"]
    key = CTX["B_key"]
    ops = staff_client(adm, "e2e-sup-ops", "ops", "e2e 供应商运营")
    fin = staff_client(adm, "e2e-sup-fin", "finance", "e2e 供应商财务")
    ensure_platform_seller(adm)
    ensure_corporate_payout(A, adm)
    p_cleanup(A, adm)
    bj = dt.timezone(dt.timedelta(hours=8))
    today = dt.datetime.now(dt.timezone.utc).astimezone(bj).date().isoformat()
    out = {}
    pid = None
    try:
        c = p_free_listing(A, adm, ops)
        lid, sc = c["listing_id"], c["short_code"]
        h = A.get("/api/console/sell/supplier")
        check(h["eligible"] and "以双方签署时的版本为准" in h["agreement_note"], f"supplier home {h}")
        had_profile = bool(h.get("profile"))
        # 1) 资质上传（用途 supplier_qual）→ 空草稿 → 不完整提交 400 → 承诺超过挂牌限速 400 → 完整保存、提交
        lic = A.upload("/api/console/files", {"purpose": "supplier_qual"}, "营业执照.png", PNG_1PX, "image/png")
        app = A.post("/api/console/sell/supplier-applications", {"prefill": had_profile})
        aid = app["id"]
        check(app["status"] == "draft" and app["kind"] == ("change" if had_profile else "onboard"), f"create app {app['status']} {app['kind']}")
        st, b = A.req("POST", "/api/console/sell/supplier-applications", {})
        check(st == 409, f"second live application: {st} {b}")
        rpm, tpm = max(1, c["rpm_limit"] // 3), max(1, c["tpm_limit"] * 3 // 5)
        form = {"supplier_type": "service_provider", "intro": "e2e p：华东模型服务商",
                "lines": [{"listing_id": lid, "rpm": c["rpm_limit"] + 1, "tpm": tpm, "daily_m_tokens": 100, "price_mode": "fixed",
                           "cost_in_micros_per_m": PO_COST["price_in_micros_per_m"], "cost_out_micros_per_m": PO_COST["price_out_micros_per_m"], "note": ""}],
                "payment_terms": ["postpay_monthly", "prepay_tranche"], "tax_rate_ppm": 60_000,
                "qual_files": [{"key": lic["key"], "kind": "business_license", "name": "营业执照.png"}],
                "contacts": [{"name": "e2e 张三", "role": "商务负责人", "phone": A.phone, "email": "", "primary": True}]}
        A.put(f"/api/console/sell/supplier-applications/{aid}", {**form, "qual_files": []})
        st, b = A.req("POST", f"/api/console/sell/supplier-applications/{aid}/submit", {})
        check(st == 400, f"submit incomplete: {st} {b}")
        A.put(f"/api/console/sell/supplier-applications/{aid}", form)
        st, b = A.req("POST", f"/api/console/sell/supplier-applications/{aid}/submit", {})
        check(st == 400 and "限速" in json.dumps(b, ensure_ascii=False), f"submit over limit: {st} {b}")
        form["lines"][0]["rpm"] = rpm
        A.put(f"/api/console/sell/supplier-applications/{aid}", form)
        app = A.post(f"/api/console/sell/supplier-applications/{aid}/submit", {})
        check(app["status"] == "pending_initial" and app["lines"][0]["model_code"] == "gpt-4o" and app["due_at"], f"submit {app['status']}")

        # 2) 运营退回补充（理由必填）→ 站内信 → 供应商补材料重新提交
        todo = ops.get("/api/admin/procurement/todo")
        check(todo.get("supplier_apps_initial", 0) >= 1, f"todo {todo}")
        check(any(x["id"] == aid for x in items(ops.get("/api/admin/supplier-applications?todo=initial&page_size=50"))), "admin initial list")
        st, b = ops.req("POST", f"/api/admin/supplier-applications/{aid}/initial", {"action": "return", "note": ""})
        check(st == 400, f"return without note: {st} {b}")
        d = ops.post(f"/api/admin/supplier-applications/{aid}/initial", {"action": "return", "note": "e2e p：请补充法人证件"})
        check(d["status"] == "returned" and d["return_count"] == 1, f"returned {d['status']}")
        msgs = wait_until(lambda: n_msgs(A, "supplier_application") or None, timeout=30, what="supplier_application message")
        check("补充" in msgs[0]["title"] + msgs[0]["content"], f"message {msgs[0]}")
        legal = A.upload("/api/console/files", {"purpose": "supplier_qual"}, "法人证件.png", PNG_1PX, "image/png")
        form["qual_files"].append({"key": legal["key"], "kind": "legal_id", "name": "法人证件.png"})
        A.put(f"/api/console/sell/supplier-applications/{aid}", form)
        app = A.post(f"/api/console/sell/supplier-applications/{aid}/submit", {})
        check(app["status"] == "pending_initial", f"resubmit {app['status']}")
        # 别的账号看不到、改不了这张申请
        for m, u in [("GET", ""), ("PUT", ""), ("POST", "/submit"), ("POST", "/withdraw"), ("POST", "/discard")]:
            st, _ = B.req(m, f"/api/console/sell/supplier-applications/{aid}{u}", form if m == "PUT" else ({} if m == "POST" else None))
            check(st in (403, 404), f"B {m} {u} on A's application: {st}")
        # 3) 初审通过 → 财务复核（初审人不能复核：超管做初审时才会碰到，这里运营、财务分开）→ 通过、写档案
        d = ops.post(f"/api/admin/supplier-applications/{aid}/initial", {"action": "pass", "note": "e2e p：资质齐全"})
        check(d["status"] == "pending_review", f"initial pass {d['status']}")
        st, b = ops.req("POST", f"/api/admin/supplier-applications/{aid}/review", {"action": "approve"})
        check(st == 403, f"ops cannot review: {st}")
        # 资质：营业执照财务可看；法人证件只给运营、超管，财务拿不到预览地址、直接请求 403
        d = fin.get(f"/api/admin/supplier-applications/{aid}")
        check(any(f["kind"] == "business_license" and f["preview_url"].startswith("/api/admin/files/") for f in d["qual_files"]), f"qual files {d['qual_files']}")
        check(all(f["preview_url"] == "" and f.get("restricted") for f in d["qual_files"] if f["kind"] == "legal_id"), f"finance legal_id {d['qual_files']}")
        lu = next(f["preview_url"] for f in ops.get(f"/api/admin/supplier-applications/{aid}")["qual_files"] if f["kind"] == "legal_id")
        st, _ = fin.req("GET", lu)
        check(st == 403, f"finance views legal_id: {st}")
        d = fin.post(f"/api/admin/supplier-applications/{aid}/review", {"action": "approve", "note": "e2e p：税率与对公账户核对一致"})
        check(d["status"] == "approved" and d["current"] and d["profile_version"], f"approve {d['status']} {d.get('profile_version')}")
        h = A.get("/api/console/sell/supplier")
        check(h["profile"] and h["profile"]["version"] == d["profile_version"] and h["current"] is None, f"profile {h.get('profile')}")
        check(any("已通过" in m["title"] or "平台供应商" in m["title"] for m in n_msgs(A, "supplier_application")), "approve message")
        out["application"] = {"id": aid, "kind": app["kind"], "returned": 1, "profile_version": d["profile_version"]}

        # 4) 入驻通过时系统已生成采购单草稿（created_by 为空、审计 actor=系统）：来源 onboarded、后付月结（优先）、预留 = 承诺、
        #    售价 = max(采购价, 开放价)、有效期一年；运营不能再生成第二张，待办「系统起草的采购单待核对提交」
        apos = fin.get(f"/api/admin/supplier-applications/{aid}")["purchase_orders"]
        check(len(apos) == 1, f"system draft {apos}")
        pid = apos[0]["id"]
        po = ops.get(f"/api/admin/purchase-orders/{pid}")
        it = po["items"][0]
        vf, vt = parse_ts(po["valid_from"]), parse_ts(po["valid_to"])
        check(po["status"] == "draft" and po["source"] == "onboarded" and (po.get("supplier_app") or {}).get("id") == aid and po.get("system_drafted")
              and po["payment_terms"] == "postpay_monthly", f"po draft {json.dumps(po, ensure_ascii=False)[:600]}")
        st, b = ops.req("POST", f"/api/admin/supplier-applications/{aid}/purchase-order", {})
        check(st == 409 and "系统已按这张申请生成" in json.dumps(b, ensure_ascii=False), f"second draft {st} {b}")
        todo = {t["type"]: t for t in ops.get("/api/admin/overview")["todos"]}
        check(todo.get("po_system_drafts", {}).get("count", 0) >= 1, f"ops todo po_system_drafts {todo.get('po_system_drafts')}")
        check(it["cost"]["in_micros_per_m"] == PO_COST["price_in_micros_per_m"] and it["cost"]["out_micros_per_m"] == PO_COST["price_out_micros_per_m"]
              and it["sale"]["in_micros_per_m"] == GPT_PRICE["price_in_micros_per_m"] and it["sale"]["out_micros_per_m"] == GPT_PRICE["price_out_micros_per_m"]
              and it["reserved_rpm"] == min(rpm, c["rpm_limit"] - 1) and it["reserved_tpm"] == min(tpm, c["tpm_limit"] - 1) and not it["exclusive"]
              and 364 <= (vt - vf).days <= 366, f"prefill {it} {po['valid_from']} {po['valid_to']}")
        check(any(x["id"] == pid for x in fin.get(f"/api/admin/supplier-applications/{aid}")["purchase_orders"]), "app → po link")
        out["purchase_order"] = {"id": pid, "terms": po["payment_terms"], "reserved": [it["reserved_rpm"], it["reserved_tpm"]],
                                 "cost": [it["cost"]["in_micros_per_m"], it["cost"]["out_micros_per_m"]], "sale": [it["sale"]["in_micros_per_m"], it["sale"]["out_micros_per_m"]]}

        # 5) 进入现有采购单流程：提交 → 财务复核 → 供应商签署（协议版本说明）→ 上线
        ops.post(f"/api/admin/purchase-orders/{pid}/submit")
        fin.post(f"/api/admin/purchase-orders/{pid}/review", {"approve": True, "note": "e2e p 财务复核"})
        sd = A.get(f"/api/console/sell/purchase-orders/{pid}")
        check("以双方签署时的版本为准" in (sd.get("agreement_note") or ""), "agreement note on seller PO")
        A.post(f"/api/console/sell/purchase-orders/{pid}/confirm", {"agreement_id": sd["current_agreement"]["id"], "display_consent": False})
        po = wait_until(lambda: (lambda d: d if d["status"] == "active" and d["items"][0].get("platform_listing_status") == "listed" else None)(
            ops.get(f"/api/admin/purchase-orders/{pid}")), timeout=300, interval=3, what="p postpay PO active")
        psc = po["items"][0]["platform_short_code"]

        # 6) 买家调用两次（大输入，让应付满几分钱）→ 入账 → 超管终止 → 立即出期末对账单 → 供应商确认
        rids = []
        for _ in range(2):
            st, b, text, hh = wait_until(lambda: (lambda x: x if x[0] == 200 else None)(gw(key, "POST", "/v1/chat/completions", {
                "model": f"gpt-4o@{psc}", "messages": [{"role": "user", "content": bulk_prompt(20_000)}]}, timeout=180)), timeout=60, interval=2, what="p call")
            rids.append(hh.get("X-ST-Request-Id"))
        j_wait_billed(rids)
        wait_until(lambda: (lambda d: d if d["payable_balance_micros"] > 0 else None)(ops.get(f"/api/admin/purchase-orders/{pid}")), timeout=60, what="p payable")
        adm.post(f"/api/admin/purchase-orders/{pid}/terminate", {"reason": "e2e p：终止出期末对账单"})
        fs = [x for x in items(fin.get(f"/api/admin/po-statements?po_id={pid}&page_size=50")) if x["is_final"]]
        check(len(fs) == 1 and fs[0]["net_payable_micros"] >= 10_000, f"final statement {fs}")
        sid, net = fs[0]["id"], fs[0]["net_payable_micros"]
        A.post(f"/api/console/sell/po-statements/{sid}/confirm", {})

        # 7) 供应商上传专票：金额不符 400 → 正确提交（待财务核对、待查验）→ 待核对时财务不能手工登记
        tax = (net * 6 // 106) // 10_000 * 10_000
        amt = net - tax
        inv = A.upload("/api/console/files", {"purpose": "invoice"}, "专票.png", PNG_1PX, "image/png")
        # 号码尾号 5555：开发假查验返回「服务不可用」，走财务人工查验确认的路径
        no = "2444" + "".join(random.choice(string.digits) for _ in range(12)) + "5555"
        body = {"invoice_code": "", "invoice_number": no, "amount_micros": amt, "tax_micros": tax + 10_000, "invoice_date": today, "file_key": inv["key"]}
        st, b = A.req("POST", f"/api/console/sell/po-statements/{sid}/invoices", body)
        check(st == 400 and "不符" in json.dumps(b, ensure_ascii=False), f"mismatched total: {st} {b}")
        body["tax_micros"] = tax
        x1 = A.post(f"/api/console/sell/po-statements/{sid}/invoices", body)
        check(x1["status"] == "pending" and x1["verify_status"] == "failed" and x1["total_micros"] == net, f"upload {x1}")
        # 别的账号看、传、撤不了 A 的对账单发票
        for m, u, bd in [("GET", f"/api/console/sell/po-statements/{sid}/invoices", None), ("POST", f"/api/console/sell/po-statements/{sid}/invoices", body),
                         ("POST", f"/api/console/sell/po-supplier-invoices/{x1['id']}/withdraw", {})]:
            st, _ = B.req(m, u, bd)
            check(st in (403, 404), f"B {m} {u}: {st}")
        st, b = fin.req("POST", f"/api/admin/po-statements/{sid}/invoice", {"invoice_no": "X", "amount_micros": net, "tax_rate_ppm": 60_000,
                                                                              "invoice_date": today, "file_key": inv["key"]})
        check(st == 409 and "供应商已上传" in json.dumps(b, ensure_ascii=False), f"manual register while pending: {st} {b}")
        check(fin.get(f"/api/admin/po-statements/{sid}")["supplier_invoice"]["status"] == "pending", "statement shows pending upload")
        check(fin.get("/api/admin/procurement/todo").get("supplier_invoices", 0) >= 1, "todo supplier_invoices")
        # 8) 财务：不勾人工查验不能确认 → 驳回（理由必填）→ 供应商重新上传 → 人工查验后确认 = 专票登记 → 付款 → 关单
        st, b = fin.req("POST", f"/api/admin/po-supplier-invoices/{x1['id']}/review", {"approve": True})
        check(st == 400 and "人工查验" in json.dumps(b, ensure_ascii=False), f"approve without check: {st} {b}")
        x1 = fin.post(f"/api/admin/po-supplier-invoices/{x1['id']}/review", {"approve": False, "note": "e2e p：发票抬头写错，请重开"})
        check(x1["status"] == "rejected", f"reject {x1['status']}")
        wait_until(lambda: n_msgs(A, "po_invoice") or None, timeout=30, what="po_invoice message")
        x2 = A.post(f"/api/console/sell/po-statements/{sid}/invoices", body)
        x2 = fin.post(f"/api/admin/po-supplier-invoices/{x2['id']}/review", {"approve": True, "manual_checked": True,
                                                                               "manual_reason": "查验服务超时，已在税务总局查验平台人工核对一致", "note": "e2e p：人工查验一致"})
        check(x2["status"] == "accepted" and x2["manual_checked"] and x2["manual_reason"], f"accept {x2}")
        s2 = fin.get(f"/api/admin/po-statements/{sid}")
        check(s2["status"] == "invoiced" and s2["invoice_no"] == no and s2["invoice_amount_micros"] == net and s2["invoice_tax_rate_ppm"] == x2["tax_rate_ppm"],
              f"statement after accept {s2['status']} {s2['invoice_no']}")
        s2 = stmt_pay(fin, s2)
        fin.post(f"/api/admin/po-payments/{s2['payment_id']}/register", {"bank_ref": "E2EP" + secrets.token_hex(5).upper(),
                                                                          "voucher_key": "po_voucher/e2e/" + secrets.token_hex(6) + ".png", "paid_on": today, "note": "e2e p 付款"})
        d = wait_until(lambda: (lambda x: x if x["status"] == "closed" else None)(ops.get(f"/api/admin/purchase-orders/{pid}")), timeout=150, interval=3,
                       what="p PO closed after final statement paid")
        sv = A.get(f"/api/console/sell/po-statements/{sid}")
        check(sv["status"] == "paid" and sv["invoice_no"] == no, f"supplier view {sv['status']}")
        lst = items(A.get(f"/api/console/sell/po-statements/{sid}/invoices"))
        check([x["status"] for x in lst] == ["accepted", "rejected"], f"supplier invoice list {[x['status'] for x in lst]}")
        aud = {x["action"] for x in items(adm.get(f"/api/admin/audit?object_type=supplier_application&object_id={aid}&page_size=50"))}
        check({"supplier_application.submit", "supplier_application.initial", "supplier_application.review", "supplier_application.purchase_order"} <= aud, f"audit {aud}")
        po_check_invariants(d["po_no"])
        out["d57"] = d57_checks("p", adm, ops, fin, app_id=aid)
        pid = None
        out["invoice"] = {"statement": fs[0]["statement_no"], "net": net, "amount": amt, "tax": tax, "flow": "mismatch 400 → upload → reject → upload → manual check → accept → pay → closed"}
        return out
    finally:
        if pid:
            st, _ = adm.req("POST", f"/api/admin/purchase-orders/{pid}/terminate", {"reason": "e2e p 结束清理"})
            if st != 200:
                adm.req("POST", f"/api/admin/purchase-orders/{pid}/cancel", {"reason": "e2e p 结束清理"})


# ---- 自动化第二批（采购对账）：采购 Z33 / T-O16、Z34、Z35、Z28 / T-O15、T-F8，对账与会计 Z27、Z36 / T-F9 ----
# 这些自动处理是内置规则，没有开关；原 auto_* 开关已由迁移 20261202000101 删除，这里只核对规则登记与阈值参数
D57_GONE = ("auto_po_availability_draft", "auto_po_deduction_effective", "auto_po_sale_price",
            "auto_supplier_contact_change", "auto_reconcile_diff_close", "auto_acct_month_package")
D57_RULES = {"po_deduction.availability_draft", "po_deduction.auto_effective", "po_sale_price.auto_approve", "supplier_application.contact_change",
             "reconcile_diff.backfilled", "reconcile_diff.tolerance", "accounting.month_package"}


# 实名自动核验内置、实名事后抽查取消（kyc_audits 只留历史）；每月生成买家账单内置，「在线申请开票」改为普通业务开关 buyer_invoice_enabled
D60_GONE = ("auto_kyc_individual", "auto_kyc_enterprise", "auto_buyer_bills", "kyc_individual_auto_pass", "kyc_audit_ratio_ppm", "kyc_audit_workdays")
D60_RULES = {"kyc.individual_auto_pass", "kyc.enterprise_auto_pass", "buyer_bill.monthly"}


def d60_checks(scene, adm, A=None, B=None, kyc_id=None):
    """Z06 / Z07 实名自动核验与 Z37 / T-B10 买家账单。
    起自动核验是内置规则（没接渠道就不调、按「未调用核验渠道」转人工），实名事后抽查取消；每月生成账单内置，
    「在线申请开票」是普通业务开关 buyer_invoice_enabled（默认关）。e2e 核对规则登记、核验详情、账单接口与开票关闭时的表现。"""
    out = {}
    if scene == "a":
        cur = {x["key"]: x["value"] for x in items(adm.get("/api/admin/settings"))}
        gone = [k for k in D60_GONE if k in cur]
        check(not gone, f"D84 这些实名 / 账单自动开关应已删除 {gone}")
        check(cur.get("buyer_invoice_enabled") is False, f"d60 buyer_invoice_enabled={cur.get('buyer_invoice_enabled')}（默认关闭）")
        rules = automation_rules(adm)
        for n in D60_RULES:
            check(n in rules, f"d60 rule {n} not registered")
        if kyc_id:
            det = adm.get(f"/api/admin/kyc/{kyc_id}")
            vd = det.get("verify_detail") or {}
            # 接了核验渠道就调，四项都一致但经办人不是已实名的法定代表人本人 → operator_not_legal 转人工；
            # 没接渠道就不调、按 provider_not_called 转人工（原开关关着时的原因码 enterprise 只留在历史记录里）
            check(vd.get("route") == "manual" and not det.get("auto_approved")
                  and ((vd.get("called") and det.get("manual_reason") in ("operator_not_legal", "provider_failed"))
                       or (not vd.get("called") and det.get("manual_reason") == "provider_not_called")),
                  f"d60 enterprise kyc with operator not legal person: {det.get('manual_reason')} {vd}")
            check(det.get("audit") is None, f"d60 实名事后抽查已取消，不应再有抽查单：{det.get('audit')}")
        lst = adm.get("/api/admin/kyc?status=pending")
        check(isinstance(lst.get("reason_counts"), dict) and isinstance(lst.get("counts"), dict), f"d60 kyc list grouping {list(lst)}")
        check(all(k in ("enterprise", "provider_not_called", "provider_failed", "provider_unavailable", "operator_not_legal", "related_hit", "auto_pass_off")
                  for k in lst["reason_counts"]), f"d60 kyc 未知转人工原因 {sorted(lst['reason_counts'])}")
        # 取消实名事后抽查：原抽查列表接口下线
        adm.req("GET", "/api/admin/kyc/audits?status=all", expect=404)
        bi = adm.get("/api/admin/buyer-invoices?status=all")
        check(isinstance(bi.get("items"), list) and bi.get("enabled") is False and set(bi.get("counts") or {}) >= {"requested", "exported", "issued", "returned", "red"},
              f"d60 buyer invoices list {json.dumps(bi, ensure_ascii=False)[:300]}")
        out["rules"] = sorted(D60_RULES)
    if scene == "b" and A:
        st = A.get("/api/console/account/kyc")
        check(st["status"] == "approved" and not (st.get("latest") or {}).get("auto_approved"), f"d60 seller kyc stays manual {st.get('latest')}")
    if scene in ("c", "d") and B:
        r = B.get("/api/console/billing/bills")
        check(r.get("enabled") is False and isinstance(r.get("items"), list) and r.get("notice"), f"d60 bills {json.dumps(r, ensure_ascii=False)[:300]}")
        cur = r["current"]
        st, csv_text = B.req("GET", "/api/console/billing/statement?month=" + cur["month"], raw=True)
        check(st == 200 and csv_text.lstrip("\ufeff").startswith("账期") and "按模型" in csv_text and "按 Key" in csv_text, f"d60 statement csv {st} {str(csv_text)[:200]}")
        B.req("GET", "/api/console/billing/statement?month=2099-01", expect=400)
        out["current_consumed_micros"] = cur["totals"]["consumed_micros"]
        if scene == "d":
            t = cur["totals"]
            check(t["consumed_micros"] > 0 and t["req_n"] > 0 and t["invoiceable_micros"] <= t["consumed_micros"] - t["gift_micros"] + 10_000,
                  f"d60 current totals after calls {t}")
            check("gpt-4o" in csv_text, "d60 statement csv lacks the model B called")
    return out


def d57_checks(scene, adm, ops=None, fin=None, pid=None, app_id=None):
    """本组新增的接口与口径（修订）：自动处理是内置规则（没有开关，原 auto_* 已删除）、阈值参数仍在、
    预检 / 核对清单、可用率预览、待生效扣款筛选、对账差异「系统自动」字段、本月状态。"""
    import datetime as dt
    out = {}
    if scene == "a":
        cur = {x["key"]: x["value"] for x in items(adm.get("/api/admin/settings"))}
        gone = [k for k in D57_GONE if k in cur]
        check(not gone, f"D84 这些自动处理开关应已删除 {gone}")
        check(int(cur.get("reconcile_tolerance_daily_total") or 0) == 1_000_000 and int(cur.get("po_availability_min_sample_ppm") or 0) == 800_000,
              "d57 thresholds")
        rules = automation_rules(adm)
        for n in D57_RULES:
            check(n in rules, f"d57 rule {n} not registered")
        out["rules"] = sorted(D57_RULES)
    if scene == "c":
        r = adm.get("/api/admin/reconcile?page_size=20")
        check(all("auto_rule" in d for d in items(r.get("list") or r)), "reconcile diffs lack auto_rule")
        out["reconcile_open"] = r.get("open_diffs")
    if pid and fin:
        pc = fin.get(f"/api/admin/purchase-orders/{pid}/precheck")
        keys = {x["key"] for x in pc["items"]}
        check({"price", "grade", "prepay_cap", "related", "separation", "deposit", "deductions", "payout"} <= keys, f"precheck keys {keys}")
        check(all(x["status"] in ("pass", "warn", "fail", "info") and x["source"] for x in pc["items"]), "precheck item shape")
        if ops:
            pc2 = ops.get(f"/api/admin/purchase-orders/{pid}/precheck")
            sep = [x for x in pc2["items"] if x["key"] == "separation"][0]
            check(sep["status"] == "fail" and not pc2["all_pass"], f"drafter precheck separation {sep}")
        now = dt.datetime.now(dt.timezone.utc)
        av = fin.get(f"/api/admin/purchase-orders/{pid}/availability?period_from={iso(now - dt.timedelta(hours=2))}&period_to={iso(now)}")
        m = av["measure"]
        check(m["slot_minutes"] == 5 and m["total_slots"] >= 24 and m["expected_slots"] == m["total_slots"] - m["excluded_slots"], f"availability measure {m}")
        check(isinstance(m.get("paused_down_windows"), list) and m.get("paused_down_slots", -1) >= 0, f"availability paused-down fields {m}")
        check("items" in fin.get(f"/api/admin/purchase-orders/{pid}/availability-checks"), "availability checks list")
        out["precheck_all_pass"], out["availability_observed"] = pc["all_pass"], m["observed_slots"]
    if scene == "m" and fin:
        lst = fin.get("/api/admin/po-deductions?todo=expired&page_size=50")
        check(isinstance(lst.get("items"), list), "todo=expired list")
        out["expired"] = lst.get("total")
    if app_id and ops:
        cl = ops.get(f"/api/admin/supplier-applications/{app_id}/checklist")
        keys = {x["key"] for x in cl["items"]}
        check({"kyc", "seller", "payout", "listings", "quals", "related"} <= keys, f"supplier checklist keys {keys}")
        check(not cl["all_pass"] or cl["suggest_note"], "checklist suggest note")
        out["checklist_all_pass"] = cl["all_pass"]
    if scene == "q" and fin:
        ms = fin.get("/api/admin/accounting/month-status")
        check(ms["month"] and ms["last_month"] and ms["default_format"] in ("generic", "kingdee", "yonyou") and isinstance(ms["recent"], list), f"month status {ms}")
        check(ms["package"] is not None or ms["package_note"], "month package note")
        check("package_block" in ms, "month status package_block")
        if ms["package"]:
            st, body = fin.req("GET", f"/api/admin/accounting/month-package?month={ms['last_month']}&format={ms['default_format']}", raw=True, timeout=300)
            if ms["package_block"]:  # 备包后又重新生成未核对 / 核对不平，下载要拦
                check(st == 409, f"blocked month package download {st}")
            else:
                check(st == 200 and body[:2] == "PK", f"month package download {st}")
        out["month"] = {"generated_to": ms["generated_to"], "package": bool(ms["package"])}
    return out


def q_rebuild_all(fin, today):
    """从最早有台账的那天到今天分段重新生成（每段 15 天），返回最后一次核对结果。"""
    import datetime as dt
    stt = fin.get("/api/admin/accounting/status")
    check(stt["first_day"], f"accounting status {stt}")
    d0, d1 = dt.date.fromisoformat(stt["first_day"]), dt.date.fromisoformat(today)
    res, n = None, 0
    while d0 <= d1:
        e = min(d1, d0 + dt.timedelta(days=14))
        # 上一轮 e2e 下载过月包（算导出过）的月份要显式确认才能重新生成；e2e 反复跑，直接确认
        r = fin.post("/api/admin/accounting/rebuild", {"from": d0.isoformat(), "to": e.isoformat(), "confirm_exported": True}, timeout=600)
        n += len(r["days"])
        res = r["check"]
        d0 = e + dt.timedelta(days=1)
    return res, n, stt["first_day"]


def q_csv(fin, path):
    import csv as _csv
    import io as _io
    st, text = fin.req("GET", path, raw=True, timeout=300)
    check(st == 200 and text.startswith("﻿"), f"export {path}: {st} {str(text)[:200]}")
    return list(_csv.reader(_io.StringIO(text.lstrip("﻿"))))


@step("q. 平台会计分录与发票查验（D49）：后付采购单上线 → 买家调用开放挂牌与平台采购挂牌 → 终止出期末对账单 → 供应商确认 → "
      "上传专票查验（作废、查无此票由系统自动驳回、可申请人工查验（D51 Z31），缺开票方或购买方依据的真票须人工核对后确认）→ 付款关单 → 从最早台账起重新生成凭证 → 借贷平衡、与台账余额一致 → "
      "三种列头导出 CSV 每张凭证借贷相等 → 月度试算平衡 → 改科目代码导出跟着变（财务手工登记专票的查验拦截在 Go 用例里）")
def step_q():
    import datetime as dt
    A, B, adm = CTX["A"], CTX["B"], CTX["admin"]
    key = CTX["B_key"]
    ops = staff_client(adm, "e2e-acct-ops", "ops", "e2e 会计运营")
    fin = staff_client(adm, "e2e-acct-fin", "finance", "e2e 会计财务")
    ensure_platform_seller(adm)
    ensure_corporate_payout(A, adm)
    bj = dt.timezone(dt.timedelta(hours=8))
    today = dt.datetime.now(dt.timezone.utc).astimezone(bj).date().isoformat()
    out = {}
    pid = None
    try:
        # 1) 后付月结、非独家的平台采购单上线（来源 A 的一个空闲 gpt-4o 挂牌）
        c = p_free_listing(A, adm, ops)
        now = dt.datetime.now(dt.timezone.utc)
        po = ops.post("/api/admin/purchase-orders", {
            "supplier_id": A.uid, "supplier_type": "service_provider", "payment_terms": "postpay_monthly", "prepay_total_micros": 0,
            "valid_from": iso(now), "valid_to": iso(now + dt.timedelta(days=30)), "unused_policy": "extend_then_refund",
            "quality_terms": "e2e q：成功率不低于 95%", "data_terms": J_PO_TERMS, "remark": "e2e q 会计分录",
            "items": [{"source_listing_id": c["listing_id"], "cost_in_micros_per_m": PO_COST["price_in_micros_per_m"],
                       "cost_out_micros_per_m": PO_COST["price_out_micros_per_m"], "sale_in_micros_per_m": PO_SALE["price_in_micros_per_m"],
                       "sale_out_micros_per_m": PO_SALE["price_out_micros_per_m"], "reserved_rpm": max(1, c["rpm_limit"] // 3),
                       "reserved_tpm": max(1, c["tpm_limit"] * 3 // 5), "exclusive": False}]})
        pid = po["id"]
        ops.post(f"/api/admin/purchase-orders/{pid}/submit")
        fin.post(f"/api/admin/purchase-orders/{pid}/review", {"approve": True, "note": "e2e q 财务复核"})
        sd = A.get(f"/api/console/sell/purchase-orders/{pid}")
        A.post(f"/api/console/sell/purchase-orders/{pid}/confirm", {"agreement_id": sd["current_agreement"]["id"], "display_consent": False})
        po = wait_until(lambda: (lambda d: d if d["status"] == "active" and d["items"][0].get("platform_listing_status") == "listed" else None)(
            ops.get(f"/api/admin/purchase-orders/{pid}")), timeout=300, interval=3, what="q postpay PO active")
        psc = po["items"][0]["platform_short_code"]

        # 2) 买家调用：平台采购挂牌两次（大输入，让应付满几分钱）+ 开放挂牌一次
        rids = []
        for model in [f"gpt-4o@{psc}", f"gpt-4o@{psc}", f"gpt-4o@{c['short_code']}"]:
            st, b, text, hh = wait_until(lambda: (lambda x: x if x[0] == 200 else None)(gw(key, "POST", "/v1/chat/completions", {
                "model": model, "messages": [{"role": "user", "content": bulk_prompt(20_000)}]}, timeout=180)), timeout=60, interval=2, what="q call")
            rids.append(hh.get("X-ST-Request-Id"))
        j_wait_billed(rids)
        wait_until(lambda: (lambda d: d if d["payable_balance_micros"] > 0 else None)(ops.get(f"/api/admin/purchase-orders/{pid}")), timeout=60, what="q payable")

        # 3) 终止 → 期末对账单 → 供应商确认
        adm.post(f"/api/admin/purchase-orders/{pid}/terminate", {"reason": "e2e q：终止出期末对账单"})
        fs = [x for x in items(fin.get(f"/api/admin/po-statements?po_id={pid}&page_size=50")) if x["is_final"]]
        check(len(fs) == 1 and fs[0]["net_payable_micros"] >= 10_000, f"final statement {fs}")
        sid, net = fs[0]["id"], fs[0]["net_payable_micros"]
        A.post(f"/api/console/sell/po-statements/{sid}/confirm", {})

        # 4) 发票查验三种（开发假实现按号码尾号：0000 作废、4444 查无此票、其余真票）
        tax = (net * 6 // 106) // 10_000 * 10_000
        amt = net - tax
        up = A.upload("/api/console/files", {"purpose": "invoice"}, "专票.png", PNG_1PX, "image/png")
        base = "3555" + "".join(random.choice(string.digits) for _ in range(12))

        def upload(tail):
            return A.post(f"/api/console/sell/po-statements/{sid}/invoices", {"invoice_code": "", "invoice_number": base + tail, "amount_micros": amt,
                                                                              "tax_micros": tax, "invoice_date": today, "file_key": up["key"], "check_code": "123456"})
        seen = {}
        # 作废、查无此票由系统按查验结论自动驳回（审计 actor=系统 + 规则），供应商可「申请人工查验」
        for tail, want_outcome, word in [("0000", "void", "作废"), ("4444", "not_found", "查无此票")]:
            x = upload(tail)
            check(x["status"] == "rejected" and x["verify_status"] == "invalid" and word in (x["verify_note"] or "") and x.get("can_recheck")
                  and x.get("auto_rule") == "po_invoice.auto_reject", f"{tail} upload {x}")
            ax = next(i for i in items(fin.get(f"/api/admin/po-supplier-invoices?statement_id={sid}&status=rejected")) if i["id"] == x["id"])
            check(ax["last_check"]["outcome"] == want_outcome and ax["last_check"]["provider"] == "fake", f"{tail} last_check {ax.get('last_check')}")
            check(pg1("SELECT count(*) FROM audit_logs WHERE action = 'po_supplier_invoice.reject' AND object_id = %s AND actor_type = 3 AND auto_rule = 'po_invoice.auto_reject'",
                      x["id"])[0] == "1", f"{tail} auto reject audit")
            seen[tail] = want_outcome
            if tail == "0000":
                # 供应商认为查验有误 → 申请人工查验 → 回到待核对（财务待办标注）→ 财务人工核对后仍驳回
                rx = A.post(f"/api/console/sell/po-supplier-invoices/{x['id']}/recheck", {"reason": "e2e q：税局查验平台查询正常，请人工核对"})
                check(rx["status"] == "pending" and rx["recheck_requested_at"], f"recheck {rx}")
                todo = {t["type"]: t for t in fin.get("/api/admin/overview")["todos"]}
                check((todo.get("po_supplier_invoices", {}).get("breakdown") or {}).get("recheck", 0) >= 1, f"finance todo recheck {todo.get('po_supplier_invoices')}")
                st, b = fin.req("POST", f"/api/admin/po-supplier-invoices/{x['id']}/review", {"approve": True})
                check(st == 400 and "人工查验" in json.dumps(b, ensure_ascii=False), f"recheck approve without manual {st} {b}")
                fin.post(f"/api/admin/po-supplier-invoices/{x['id']}/review", {"approve": False, "note": f"e2e q：人工查验确认发票{word}，请重开"})
        # 真票、金额一致，开票方（供应商档案）与购买方（平台开票信息 / 运营主体）都有比对依据时系统直接确认
        # （po_invoice.auto_accept，审计 actor=系统 + 规则）；缺比对依据（unchecked）的才须财务勾「已人工查验」写原因
        x = upload("1234")
        if x["verify_status"] == "matched":
            check(x["status"] == "accepted" and x.get("auto_rule") == "po_invoice.auto_accept" and not x["manual_checked"],
                  f"auto accepted invoice {x}")
            check(pg1("SELECT count(*) FROM audit_logs WHERE action = 'po_supplier_invoice.accept' AND object_id = %s AND actor_type = 3 "
                      "AND auto_rule = 'po_invoice.auto_accept'", x["id"])[0] == "1", "auto accept invoice audit")
            verified = "matched"
        else:
            check(x["verify_status"] == "unchecked" and "未比" in (x["verify_note"] or ""), f"real invoice without party data {x}")
            st, b = fin.req("POST", f"/api/admin/po-supplier-invoices/{x['id']}/review", {"approve": True, "note": "e2e q：想直接确认"})
            check(st == 400 and "需人工核对" in json.dumps(b, ensure_ascii=False), f"approve unchecked without manual: {st} {b}")
            x = fin.post(f"/api/admin/po-supplier-invoices/{x['id']}/review", {"approve": True, "manual_checked": True,
                                                                               "manual_reason": "e2e q 内部：已人工核对开票方与购买方", "note": "e2e q：人工核对后确认"})
            check(x["status"] == "accepted" and x["manual_checked"] and "e2e q 内部" in (x.get("manual_reason") or ""), f"accept unchecked {x}")
            sx = [i for i in items(A.get(f"/api/console/sell/po-statements/{sid}/invoices")) if i["id"] == x["id"]]
            check(sx and sx[0]["manual_checked"] and "manual_reason" not in sx[0], f"seller sees manual reason {sx}")
            verified = "unchecked"
        s2 = fin.get(f"/api/admin/po-statements/{sid}")
        check(s2["status"] == "invoiced" and s2["invoice_verify_status"] == verified and s2["invoice_tax_micros"] == tax, f"statement after accept {s2}")
        chk = items(fin.get(f"/api/admin/po-statements/{sid}/invoice-checks"))
        check(sorted(c_["outcome"] for c_ in chk) == sorted(["not_found", verified, "void"]) and all(c_["query"]["check_code"] == "****56" for c_ in chk),
              f"checks {[(c_['outcome'], c_['query']) for c_ in chk]}")
        out["invoice_checks"] = {"void": "系统自动驳回 → 申请人工查验 → 人工驳回", "not_found": "系统自动驳回", "unchecked": "人工核对后确认",
                                 "statement": s2["statement_no"]}

        # 5) 付款 → 关单
        s2 = stmt_pay(fin, s2)
        # 采购结清应付也走「导出代发文件 → 导入回单 → 一次提交」（用途写「采购单号-批次」）
        bank_receipt_pay(fin, "po_payment", s2["payment_id"], today)
        d = wait_until(lambda: (lambda x: x if x["status"] == "closed" else None)(ops.get(f"/api/admin/purchase-orders/{pid}")), timeout=150, interval=3,
                       what="q PO closed")
        po_check_invariants(d["po_no"])
        pid = None

        # 6) 会计分录：运营看不到；从最早有台账的那天起重新生成（含今天）→ 核对
        st, _ = ops.req("GET", "/api/admin/accounting/status")
        check(st == 403, f"ops accounting status: {st}")
        # 当天手工生成只截到生成前 2 分钟（gen.go cutoff）：等本轮最后一张专票登记满 2 分钟（按库时钟，多留 10 秒）再生成，
        # 否则本轮的进项税要下一次生成才进凭证，下面的 vat_input 核对就看运气
        wait_until(lambda: pg1("SELECT now() > max(invoice_registered_at) + interval '130 seconds' FROM po_statements "
                               "WHERE invoice_registered_at IS NOT NULL")[0] == "t", timeout=200, interval=5, what="q invoice past accounting cutoff")
        res, ndays, first = q_rebuild_all(fin, today)
        bad = [(i["name"], i["ledger_micros"], i["gl_micros"], i.get("note")) for i in res["items"] if not i["ok"]]
        check(res["ok"] and not bad, f"accounting check failed: {bad} gaps={res['gaps'][:5]}")
        cutoff = res["cutoff"]
        # 独立核对：全部分录借贷相等；买家余额、应付采购款与台账（同一截止时刻）
        dr, cr = pg1("SELECT COALESCE(sum(debit), 0), COALESCE(sum(credit), 0) FROM acct_voucher_lines")
        check(dr == cr and int(dr) > 0, f"lines debit {dr} credit {cr}")
        check(pg1("SELECT count(*) FROM acct_vouchers WHERE debit <> credit")[0] == "0", "unbalanced voucher")
        w = int(pg1("SELECT COALESCE(sum(amount), 0) FROM wallet_transactions WHERE ledger IN (1, 2, 4) AND created_at < %s", cutoff)[0])
        # 凭证只取重新生成范围内（≤ today）的：跑过零点时 worker 的 accounting.journal 会先生成次日凭证，而台账按 cutoff 截止
        g = int(pg1("SELECT COALESCE(sum(l.credit - l.debit), 0) FROM acct_voucher_lines l JOIN acct_vouchers v ON v.id = l.voucher_id "
                    "WHERE l.role = 'buyer_prepaid' AND v.day <= %s", today)[0])
        check(w == g, f"buyer_prepaid GL {g} != wallet {w}")
        pp = int(pg1("SELECT COALESCE(sum(payable_delta), 0) FROM po_ledger WHERE created_at < %s", cutoff)[0])
        gp = int(pg1("SELECT COALESCE(sum(l.credit - l.debit), 0) FROM acct_voucher_lines l JOIN acct_vouchers v ON v.id = l.voucher_id "
                     "WHERE l.role = 'po_payable' AND v.day <= %s", today)[0])
        check(pp == gp, f"po_payable GL {gp} != po_ledger {pp}")
        for role in ("suspense", "clearing"):
            check(pg1("SELECT COALESCE(sum(debit - credit), 0) FROM acct_voucher_lines WHERE role = %s", role)[0] == "0", f"{role} not zero")
        # 今天的凭证里有本轮的业务：调用扣费、采购成本、采购付款、进项税额
        biz = {v["biz_type"] for v in items(fin.get(f"/api/admin/accounting/vouchers?from={today}&to={today}&page_size=100"))}
        # 进项税额按专票登记时刻算进当天；当天手工生成截止到生成前 2 分钟（gen.go cutoff）。按 gen.go 同一公式算截止前的税额合计，
        # 合计为 0（别的场景金额太小、税额四舍五入为 0）时系统不出 vat_input 凭证，这时不要求
        want_biz = {"consume", "po_cost", "po_payment"}
        if int(pg1("""SELECT COALESCE(sum(COALESCE(invoice_tax, (round(invoice_amount::numeric / 10000 * invoice_tax_rate_ppm / (1000000 + invoice_tax_rate_ppm)) * 10000)::bigint)), 0)
                FROM po_statements WHERE invoice_registered_at >= (%s::date::timestamp AT TIME ZONE 'Asia/Shanghai')
                AND invoice_registered_at < %s AND status IN (4, 5) AND invoice_amount IS NOT NULL AND invoice_tax_rate_ppm IS NOT NULL""", today, cutoff)[0]) > 0:
            want_biz.add("vat_input")
        check(want_biz <= biz, f"today's vouchers {biz} want {want_biz}")
        vt = fin.get(f"/api/admin/accounting/vouchers?from={today}&to={today}&biz_type=vat_input")
        vline = [l for v in items(vt) for l in v["lines"] if l["role"] == "vat_input"]
        check(vline and sum(l["debit_micros"] for l in vline) >= tax, f"vat_input lines {vline}")
        sub = fin.get(f"/api/admin/accounting/vouchers?from={today}&to={today}&subject=po_payable")
        check(sub["subject_total"]["credit_micros"] > 0 and sub["subject_total"]["debit_micros"] > 0, f"subject total {sub.get('subject_total')}")

        # 7) 导出 CSV：今天只生成到当时（当天未结束），预检与默认导出都跳过今天；核对用 include_unstable=1 连今天一起导，
        #    摘要标「未定稿」；三种列头，每张凭证（凭证号）借贷相等
        m0 = today[:8] + "01"
        ec = fin.get(f"/api/admin/accounting/export/check?from={m0}&to={today}")
        check(any(x_["day"] == today and "没结束" in x_["reason"] for x_ in ec["skipped"]), f"export check should skip today {ec}")
        st, b = fin.req("GET", f"/api/admin/accounting/export/check?from=2025-01-01&to={today}")
        check(st == 400 and "366" in json.dumps(b, ensure_ascii=False), f"export check span: {st} {b}")
        rows = q_csv(fin, f"/api/admin/accounting/export?from={today}&to={today}&format=generic")
        check(len(rows) == 1, f"default export should skip today: {rows[:3]}")
        heads = {}
        for fmt, dcol, ccol, ncol in [("generic", "借方金额", "贷方金额", "凭证号"), ("kingdee", "借方金额", "贷方金额", "凭证号"), ("yonyou", "借方金额", "贷方金额", "凭证号")]:
            rows = q_csv(fin, f"/api/admin/accounting/export?from={m0}&to={today}&format={fmt}&include_unstable=1")
            if fmt == "generic":
                check(any(r[0] == today and "未定稿" in r[6] for r in rows[1:]), f"unstable rows not marked {rows[:3]}")
            h, body = rows[0], rows[1:]
            heads[fmt] = h[:4]
            check(body and dcol in h and ccol in h and ncol in h, f"{fmt} header {h}")
            sums = {}
            for r in body:
                k = r[h.index(ncol)]
                d_ = int(round(float(r[h.index(dcol)] or 0) * 100))
                c_ = int(round(float(r[h.index(ccol)] or 0) * 100))
                s = sums.setdefault(k, [0, 0])
                s[0] += d_
                s[1] += c_
            badv = {k: v for k, v in sums.items() if v[0] != v[1]}
            check(not badv, f"{fmt} unbalanced vouchers {list(badv.items())[:3]}")
        out["export"] = {"vouchers_this_month": len(sums), "headers": heads}

        # 8) 月度试算平衡表（JSON 与 CSV）
        tb = fin.get(f"/api/admin/accounting/trial-balance?month={today[:7]}")
        check(tb["balanced"] and tb["rows"], f"trial balance {tb['total']}")
        rows = q_csv(fin, f"/api/admin/accounting/trial-balance?month={today[:7]}&format=csv")
        tail = rows[-1] if tb["complete"] else rows[-2]
        check(rows[0][0] == "科目编码" and tail[1] == "合计" and (tb["complete"] or rows[-1][1].startswith("注：")), f"trial csv {rows[:1]} {rows[-2:]}")

        # 9) 改科目代码：导出跟着变（不用重新生成），改回
        subs = {s_["role"]: s_ for s_ in items(fin.get("/api/admin/accounting/subjects"))}
        old = subs["po_payable"]
        st, b = fin.req("PUT", "/api/admin/accounting/subjects/po_payable", {"code": subs["po_cost"]["code"], "name": old["name"]})
        check(st == 409, f"duplicate code: {st} {b}")
        fin.put("/api/admin/accounting/subjects/po_payable", {"code": "2202.03", "name": "应付账款-应付采购款（e2e）"})
        rows = q_csv(fin, f"/api/admin/accounting/export?from={today}&to={today}&biz_type=po_payment&format=generic&include_unstable=1")
        check(any(r[7] == "2202.03" for r in rows[1:]), f"export after subject change {rows[:3]}")
        # 按科目筛选：导出与列表一致（只含有这个科目分录的凭证）
        rows = q_csv(fin, f"/api/admin/accounting/export?from={today}&to={today}&subject=po_payable&format=generic&include_unstable=1")
        nos = {r[4] for r in rows[1:]}
        lst = {v["voucher_no"].replace("记-", "") for v in items(fin.get(f"/api/admin/accounting/vouchers?from={today}&to={today}&subject=po_payable&page_size=100"))}
        check(nos and nos == lst, f"subject export {sorted(nos)} != list {sorted(lst)}")
        fin.put("/api/admin/accounting/subjects/po_payable", {"code": old["code"], "name": old["name"]})

        out["accounting"] = {"first_day": first, "days_rebuilt": ndays, "check_day": res["day"], "items": len(res["items"]), "biz_today": sorted(biz)}
        out["d57"] = d57_checks("q", adm, ops, fin)
        return out
    finally:
        if pid:
            st, _ = adm.req("POST", f"/api/admin/purchase-orders/{pid}/terminate", {"reason": "e2e q 结束清理"})
            if st != 200:
                adm.req("POST", f"/api/admin/purchase-orders/{pid}/cancel", {"reason": "e2e q 结束清理"})


# ---------------------------------------------------------------- 第三批 seller 组：a / b / e / i 里补的断言

def b3s_contact(A, adm):
    """T-S18 联系平台：留言带页面与对象编号 → 运营「用户留言」能看到 → 回复以站内信发回。"""
    body = "e2e 联系平台 " + secrets.token_hex(3)
    r = A.post("/api/console/contact", {"topic": "listing_limit", "page": "/sell", "object_ref": "e2e-limit", "body": body})
    check(r.get("status") == "open", f"contact create {r}")
    rows = items(adm.get("/api/admin/contact-requests?status=open&page_size=100"))
    mine = next((x for x in rows if x.get("body") == body), None)
    check(mine and mine["page"] == "/sell" and mine["object_ref"] == "e2e-limit" and mine["user_id"] == A.uid, f"admin contact list {rows[:3]}")
    adm.post(f"/api/admin/contact-requests/{mine['id']}/reply", {"reply": "e2e 已收到，上限可以调"})
    msgs = [m for m in items(A.get("/api/console/messages?page_size=50")) if (m.get("title") or "").startswith("平台回复了你的留言")]
    check(msgs, "contact reply message missing")
    mc = A.get("/api/console/contact")
    check(any(x["id"] == mine["id"] and x["status"] == "replied" for x in mc["items"]), f"my contacts {mc}")
    return {"contact": mine["id"]}


def b3s_pricing(A, adm, asset_id):
    """Z04 / T-S11：批量改价只预览（不动 d 场景要核对的价格）、自动调价规则列表；Z05 / T-O14：申请加入目录进缺口、上新进度。"""
    pv = A.post(f"/api/console/sell/assets/{asset_id}/price-batch", {"basis": "ref", "ratio_ppm": 900_000, "dry_run": True})
    check(pv["dry_run"] and pv["rows"] and all("changes_left" in x for x in pv["rows"]), f"batch preview {pv}")
    check(all(x["ok"] or x.get("error") for x in pv["rows"]), f"batch rows {pv['rows']}")
    # 自动调价没有平台开关（原 auto_listing_price_rule 已删除），规则按挂牌启用即执行
    pr = A.get(f"/api/console/sell/assets/{asset_id}/price-rules")
    check(isinstance(pr.get("rules"), list) and "switch_on" not in pr, f"price rules {pr}")
    check("listing_price.auto_adjust" in automation_rules(adm), "自动调价规则没登记")
    name = "e2e-gap-" + secrets.token_hex(3)
    A.post("/api/console/sell/model-requests", {"model_name": name, "note": "e2e 申请加入目录"})
    A.post("/api/console/sell/model-requests", {"model_name": "gpt-4o"}, expect=409)
    gaps = items(adm.get("/api/admin/catalog-gaps?status=open&page_size=100"))
    g = next((x for x in gaps if x["name"] == name), None)
    check(g and g["requested"] and g["sellers"] == 1, f"catalog gap {gaps[:3]}")
    ob = adm.get("/api/admin/models/gpt-4o/onboarding")
    check(ob["listable"] is True and all(s["done"] for s in ob["steps"] if s["key"] in ("created", "baseline_selected", "enabled")), f"onboarding {ob}")
    adm.post(f"/api/admin/catalog-gaps/{name}/ignore", {"note": "e2e 清理"})
    return {"batch_rows": len(pv["rows"]), "gaps_open": len(gaps)}


def b3s_income():
    """卖出收入并入「收入与结算」：旧路由重定向、新页签齐全（静态核对 web 源码）。
    页签改为 3 个（flow / payouts / statements），老值 requests、transfers 由 Statements/tabs.ts 映射到 payouts。"""
    routes = open(os.path.join(WEB_SRC, "router", "routes.ts"), encoding="utf-8").read()
    check(re.search(r"path: '/sell/income',\s*redirect:", routes) and "'/sell/statements'" in routes, "/sell/income 没有重定向到收入与结算")
    page = open(os.path.join(WEB_SRC, "views", "user", "Statements.vue"), encoding="utf-8").read()
    for k in ("flow", "payouts", "statements"):
        check(f'key="{k}"' in page, f"收入与结算缺页签 {k}")
    tabs = open(os.path.join(WEB_SRC, "views", "user", "Statements", "tabs.ts"), encoding="utf-8").read()
    check("t === 'requests' || t === 'transfers'" in tabs, "收入与结算老页签参数 requests / transfers 没有映射")
    check(not os.path.exists(os.path.join(WEB_SRC, "views", "user", "SellIncome.vue")), "SellIncome.vue 应已并入")
    return {"tabs": 3}


def b3s_procurement(ops):
    """Z30：采购工作台「建议采购」排序带理由（续采起草的到期条件 e2e 造不出来，由 procurement 包单测覆盖）。"""
    rows = items(ops.get("/api/admin/procurement/candidates?sort=suggest&page_size=20"))
    check(rows and all(x.get("suggest_note") for x in rows), f"suggest candidates {rows[:2]}")
    return {"suggest": len(rows)}


# ---------------------------------------------------------------- r. 待办落点（方案第 5 节第一批验收第 1 条）

WEB_SRC = os.path.join(ROOT, "web", "src")
# 每类待办点进去应落到的页面与参数（T-O2、T-S2、T-B13）：值是集合时表示按有单的子队列二选一；
# ANY 表示参数必须有、值随单子变（单号、规则码）。新增待办类型要先在这里登记，否则 r 失败。
ANY = None
LANDING = {
    # 运营 / 超管
    "listing_reviews": ("/admin/reviews", {"tab": "pending"}),
    "kyc_reviews": ("/admin/kyc", {"tab": "pending"}),
    "disputes": ("/admin/disputes", {"tab": {"open", "arbitrating"}}),
    "risk_events": ("/admin/risk", {"tab": "events", "status": "pending", "human": "true"}),
    "trust_appeals": ("/admin/seller-grades", {"tab": "appeals", "status": "pending"}),  # 申诉并入卖家等级与申诉
    "supplier_apps_initial": ("/admin/suppliers", {"tab": "initial"}),
    "po_system_drafts": ("/admin/procurement", {"tab": "orders", "status": "draft"}),
    "account_suspects": ("/admin/account-links", {"tab": "suspects", "queue": "confirm"}),
    "auto_reviews": ("/admin/system-status", {"tab": "reviews"}),
    # 后台待办与员工通知
    "paused_reviews": ("/admin/reviews", {"tab": "paused-review"}),
    "disputes_escalated": ("/admin/disputes", {"tab": "escalated"}),
    # 财务
    "po_supplier_invoices": ("/admin/procurement", {"tab": "statements", "sub": "invoices"}),
    # 补齐的人工队列（四眼复核类按 T-O4 排除自己发起的）
    "po_deductions_appealed": ("/admin/procurement", {"tab": "approvals", "sub": "ded_appealed"}),
    "po_statements_disputed": ("/admin/procurement", {"tab": "approvals", "sub": "stmt_disputed"}),
    "po_low_balance": ("/admin/procurement", {"tab": "orders", "status": "active"}),
    "po_terminate_suggested": ("/admin/procurement", {"tab": "orders"}),
    "related_party_leads": ("/admin/risk", {"tab": "links", "status": "pending"}),
    "offline_recharge_entry": ("/admin/recharge-orders", {"tab": "offline", "sub": "offline_pending"}),
    "offline_recharge_review": ("/admin/recharge-orders", {"tab": "offline", "sub": "offline_review"}),
    "recharge_abnormal": ("/admin/recharge-orders", {"tab": "abnormal", "sub": "orders"}),
    "recharge_duplicates": ("/admin/recharge-orders", {"tab": "abnormal", "sub": "duplicates"}),
    "refund_reviews": ("/admin/recharge-orders", {"tab": "refunds", "status": "reviewing"}),
    "recharge_handoffs": ("/admin/recharge-orders", {"tab": "all", "handoff": "open"}),  # 充值单转人工
    "settlement_reviews": ("/admin/settlements", {"tab": "requests", "sub": {"first", "second"}}),
    "settlement_payouts": ("/admin/settlements", {"tab": "requests", "sub": "approved"}),
    "settlement_failed": ("/admin/settlements", {"tab": "requests", "sub": "failed"}),
    "income_transfer_reviews": ("/admin/settlements", {"tab": "requests", "sub": "transfer_review"}),
    "statements_to_lock": ("/admin/settlements", {"tab": "statements", "status": "confirmed"}),
    "statements_disputed": ("/admin/settlements", {"tab": "statements", "status": "disputed"}),
    "payout_accounts_pending": ("/admin/settlements", {"tab": "payouts", "status": "pending"}),
    "adjustment_reviews": ("/admin/adjustments", {"status": "pending"}),
    "upstream_pending": ("/admin/upstream-platforms", {"focus": "pending"}),
    "selfop_paused": ("/admin/upstream-platforms", {"focus": "paused"}),  # 自营挂牌暂停
    "reconcile_mismatches": ("/admin/system-status", {"tab": "engine"}),
    "invariant_mismatches": ("/admin/accounting", {"tab": "days"}),
    "po_invariant_mismatches": ("/admin/risk", {"tab": "events", "status": "pending", "rule_code": "po_invariant", "human": "false"}),
    "recharge_double_returns": ("/admin/risk", {"tab": "events", "status": "pending", "rule_code": "recharge_double_return", "human": "false"}),
    "po_payments_due": ("/admin/procurement", {"tab": "payments", "status": "due"}),
    "po_deductions_review": ("/admin/procurement", {"tab": "approvals", "sub": "ded_review"}),
    "po_statements_to_invoice": ("/admin/procurement", {"tab": "approvals", "sub": "stmt_invoice"}),
    "po_statements_to_pay": ("/admin/procurement", {"tab": "approvals", "sub": "stmt_pay"}),
    "po_overdue_recovery": ("/admin/procurement", {"tab": "deductions", "sub": "overdue"}),
    # 第三批（finance）：视为确认后异议、银行文件、关单后到账、集中度自动放行月报
    "statements_late_disputed": ("/admin/settlements", {"tab": "statements", "status": "late_disputed"}),
    "bank_rows_matched": ("/admin/bank-files", {"tab": "imports"}),
    "bank_rows_unmatched": ("/admin/bank-files", {"tab": "unmatched"}),
    "bank_late_arrivals": ("/admin/bank-files", {"tab": "late"}),
    "buyer_invoices": ("/admin/buyer-invoices", {"tab": "requested"}),  # Z37（没有待导出的时候落「开票中」，见 ALT_LANDING）
    "buyer_invoices_red": ("/admin/buyer-invoices", {"tab": "red"}),
    # Z05、T-S18
    "catalog_gaps": ("/admin/models", {"tab": "gaps"}),
    "contact_requests": ("/admin/contacts", {}),
    "cases_to_conclude": ("/admin/cases", {"tab": "conclude"}),  # 02 12.1 认定程序待出结论（运营）
    # 内容安全：命中待复核（默认页签「命中记录」）、正文查看待审批（不含自己发起的）
    # 卖家中心
    "listings_rejected": ("/sell/listings", {"status": "rejected"}),
    "listings_degraded": ("/sell/quality", {}),
    "listings_paused_by_platform": ("/sell/listings", {"status": "paused"}),
    "statements_pending_confirm": ("/sell/statements", {"tab": "statements"}),
    "settlement_returned": ("/sell/statements", {"tab": "requests"}),
    "settlement_invoice_pending": ("/sell/statements", {"tab": "requests"}),
    "kyc_expiring": ("/account", {"tab": "kyc"}),
    # 卖家统一待办（/api/console/sell/todos）；只有一张时直达详情，见 ALT_PREFIX
    "disputes_to_reply": ("/sell/disputes", {"status": "seller_reply"}),
    "po_to_confirm": ("/sell/purchase-orders", {"tab": "pending"}),
    "po_deductions_appeal": ("/sell/po-deductions", {"tab": "notified"}),
    "po_statements_confirm": ("/sell/po-statements", {"tab": "pending_confirm"}),
    "po_recovery_open": ("/sell/po-deductions", {"tab": "effective"}),
    "listings_need_more": ("/sell/listings", {"tab": "attention"}),
    "kyc_need_more": ("/account", {"tab": "kyc"}),
    "settle_available": ("/sell/statements", {"tab": "statements"}),
    "payout_account_failed": ("/sell/profile", {"tab": "payout"}),
    "payout_account_missing": ("/sell/profile", {"tab": "payout"}),   # D66（7）企业卖家开通后没有收款账户
    "supplier_app_returned": ("/sell/supplier", {}),
    "po_invoice_rejected": ("/sell/po-statements", {"tab": "all"}),
    "trust_appeal_decided": ("/sell/grade", {"tab": "appeals"}),
    "case_appeal_pending": ("/sell/cases", {}),  # 02 12.1 认定程序待申诉
    # 只有一个时直达资产详情（ALT_PREFIX）
    "listings_above_cap": ("/sell/listings", {}),
    "price_rule_attention": ("/sell/listings", {}),
    # 买家
    "arrears": ("/wallet", {"action": "recharge"}),
    "refund_settling": ("/wallet", {"tab": "orders"}),
    "offline_voucher_missing": ("/wallet", {"tab": "orders"}),
    "low_balance": ("/wallet", {}),
    "keys_expiring": ("/buy/keys", {}),
    "used_listing_unavailable": ("/buy/usage", {"range": "7d"}),
    "kyc_cap_near": ("/account", {"tab": "kyc"}),
    "dispute_decided": ("/buy/disputes", {}),
    "dispute_seller_replied": ("/buy/disputes", {"status": "arbitrating"}),
}
# 随单子变的附加参数：只有一张时直达那一张（上传发票弹窗、争议详情）
OPTIONAL_PARAMS = {"settlement_invoice_pending": {"invoice"}, "dispute_seller_replied": {"id"}, "dispute_decided": {"id"}, "disputes_to_reply": {"id"}}
# 只有一张时直达那一张的详情页（卖家统一待办，D54）：路径前缀
ALT_PREFIX = {"po_to_confirm": "/sell/purchase-orders/", "po_deductions_appeal": "/sell/po-deductions/", "po_statements_confirm": "/sell/po-statements/",
              "po_recovery_open": "/sell/po-deductions/", "listings_above_cap": "/sell/assets/", "price_rule_attention": "/sell/assets/",
              "po_statements_to_invoice": "/sell/po-statements/"}
# 不同目标：一张时直接给单子详情（不带筛选），见 report/console.go；起「采购对账单待开票」在卖家侧（员工侧只剩逾期 30 天转回的）
ALT_LANDING = {"dispute_seller_replied": ("/buy/disputes", {"id": ANY}), "buyer_invoices": ("/admin/buyer-invoices", {"tab": "exported"}),
               "po_statements_to_invoice": ("/sell/po-statements", {"tab": "to_invoice"})}

# 管理端每类待办点进去后，页面用这个筛选调列表接口应能看到单子（与 web 各页按页签 / 子页签发出的查询同口径）
ADMIN_LIST = {
    "listing_reviews": lambda q: "/api/admin/reviews?status=pending",
    "kyc_reviews": lambda q: "/api/admin/kyc?status=pending",
    "disputes": lambda q: f"/api/admin/disputes?status={q['tab']}",
    "risk_events": lambda q: "/api/admin/risk-events?status=pending&human=true",
    "po_invariant_mismatches": lambda q: f"/api/admin/risk-events?status=pending&human=false&rule_code={q['rule_code']}",
    "recharge_double_returns": lambda q: f"/api/admin/risk-events?status=pending&human=false&rule_code={q['rule_code']}",
    "trust_appeals": lambda q: "/api/admin/trust-appeals?status=pending",
    "supplier_apps_initial": lambda q: "/api/admin/supplier-applications?todo=initial",
    "po_system_drafts": lambda q: "/api/admin/purchase-orders?status=draft",
    "account_suspects": lambda q: "/api/admin/account-suspects?status=pending&queue=confirm",
    "auto_reviews": lambda q: "/api/admin/auto-reviews?status=pending",
    "paused_reviews": lambda q: "/api/admin/paused-reviews",
    "disputes_escalated": lambda q: "/api/admin/disputes?escalated=active",
    "recharge_abnormal": lambda q: "/api/admin/recharge-orders?tab=abnormal",
    "offline_recharge_entry": lambda q: "/api/admin/recharge-orders?tab=offline_pending",
    "offline_recharge_review": lambda q: "/api/admin/recharge-orders?tab=offline_review",
    "recharge_duplicates": lambda q: "/api/admin/recharge-returns?kind=duplicate&status=open",
    "refund_reviews": lambda q: "/api/admin/recharge-refunds?status=reviewing",
    "recharge_handoffs": lambda q: "/api/admin/recharge-orders?handoff=open",
    "settlement_reviews": lambda q: f"/api/admin/settlement-requests?queue={q['sub']}_review",
    "settlement_payouts": lambda q: "/api/admin/settlement-requests?status=approved",
    "settlement_failed": lambda q: "/api/admin/settlement-requests?status=failed",
    "income_transfer_reviews": lambda q: "/api/admin/income-transfers?status=pending_review",
    "statements_to_lock": lambda q: "/api/admin/statements?status=confirmed",
    "statements_disputed": lambda q: "/api/admin/statements?status=disputed",
    "payout_accounts_pending": lambda q: "/api/admin/payout-accounts?status=pending",
    "adjustment_reviews": lambda q: "/api/admin/adjustments?status=pending",
    "po_supplier_invoices": lambda q: "/api/admin/po-supplier-invoices?status=pending",
    "po_payments_due": lambda q: "/api/admin/po-payments?status=due",
    "po_statements_to_invoice": lambda q: "/api/admin/po-statements?status=confirmed",
    "po_statements_to_pay": lambda q: "/api/admin/po-statements?status=invoiced",
    "po_deductions_review": lambda q: "/api/admin/po-deductions?todo=review",
    "po_overdue_recovery": lambda q: "/api/admin/po-deductions?todo=overdue",
    "statements_late_disputed": lambda q: "/api/admin/statements?status=late_disputed",
    "bank_rows_unmatched": lambda q: "/api/admin/bank-files/rows?state=unmatched",
    "bank_late_arrivals": lambda q: "/api/admin/bank-files/rows?state=late",
    "bank_rows_matched": lambda q: "/api/admin/bank-files/rows?state=matched",
    "buyer_invoices": lambda q: f"/api/admin/buyer-invoices?status={q['tab']}",
    "buyer_invoices_red": lambda q: "/api/admin/buyer-invoices?status=red",
    "catalog_gaps": lambda q: "/api/admin/catalog-gaps?status=open",
    "contact_requests": lambda q: "/api/admin/contact-requests?status=open",
}


def r_backend_types():
    """从 report 包源码里取出全部待办类型（Type: "x" 与财务表里的 {"x", ...}；起还有四眼定义 approvalDefs 与卖家统一待办）。"""
    out = set()
    rdir = os.path.join(SERVER, "internal", "report")
    for fn in ["admin.go", "console.go", "workbench.go", "sellertodos.go"] + sorted(f for f in os.listdir(rdir) if f.startswith("todos_") and f.endswith(".go") and not f.endswith("_test.go")):
        src = open(os.path.join(rdir, fn), encoding="utf-8").read()
        out |= set(re.findall(r'(?:Admin)?Todo\{Type: "([a-z_]+)"', src))
        out |= set(re.findall(r'\{"([a-z_]+)", `SELECT', src))
        if fn == "workbench.go":
            out |= set(re.findall(r'^\t\{Type: "([a-z_]+)"', src, re.M))
    return out


def r_route_files():
    """web 路由表：页面路径 → 组件文件（含同名子目录里的页签组件）。"""
    src = open(os.path.join(WEB_SRC, "router", "routes.ts"), encoding="utf-8").read()
    out = {}
    for path, comp in re.findall(r"path: '(/[^']*)',\s*(?:name: '[^']*',\s*)?(?://[^\n]*\s*)*component: \(\) => import\('@/(views/[^']+\.vue)'\)", src):
        f = os.path.join(WEB_SRC, comp)
        files = [f]
        sub = f[:-4]
        if os.path.isdir(sub):
            files += [os.path.join(sub, x) for x in sorted(os.listdir(sub)) if x.endswith(".vue")]
        # 合并页（如 SellerTrust.vue = 卖家等级 + 申诉）把同目录的整页组件当页签嵌入，一并算进来
        for emb in re.findall(r"from '\./([A-Za-z]+\.vue)'", open(f, encoding="utf-8").read()):
            ef = os.path.join(os.path.dirname(f), emb)
            if ef not in files and os.path.exists(ef):
                files.append(ef)
                if os.path.isdir(ef[:-4]):
                    files += [os.path.join(ef[:-4], x) for x in sorted(os.listdir(ef[:-4])) if x.endswith(".vue")]
        out.setdefault(path, files)
    return out


def r_check_web(typ, path, params, routes, status_src):
    """静态核对：路径在 web 路由表里；页面读这个地址栏参数；取值是页面认的值（页签 key、子页签、状态码）。"""
    files = routes.get(path)
    check(files, f"{typ}: {path} 不在 web 路由表")
    text = "\n".join(open(f, encoding="utf-8").read() for f in files)
    for k, v in params.items():
        reads = re.search(rf"query\.{k}\b|query\[['\"]{k}['\"]\]|key: '{k}'|\bq\.{k}\b", text) or (k == "tab" and ("useQueryTab" in text or re.search(r"\w+InitialTab\(route\.query\)", text))) \
            or (k in ("status", "sub", "action") and "useRoute" in text and re.search(rf"\.{k}\b", text))
        check(reads, f"{typ}: {path} 的页面不读地址栏参数 {k}")
        vals = v if isinstance(v, set) else ({v} if v is not None else set())
        for x in vals:
            if k == "rule_code" or x in ("true", "7d"):
                continue
            pat = rf"['\"]{re.escape(x)}['\"]|\b{re.escape(x)}:|key: '{re.escape(x)}'"
            hit = re.search(pat, text) or re.search(pat, text, re.I) or (k == "status" and re.search(rf"\b{re.escape(x.upper())}\b|\b{re.escape(x)}\b", status_src))
            check(hit, f"{typ}: {path} 的页面不认 {k}={x}")


def r_check_target(t, who):
    typ = t["type"]
    check(typ in LANDING, f"{who} 待办 {typ} 没在 r 的落点表里登记（target={t['target']}）")
    u = urllib.parse.urlparse(t["target"])
    q = {k: v[0] for k, v in urllib.parse.parse_qs(u.query).items()}
    if typ in ALT_PREFIX and u.path.startswith(ALT_PREFIX[typ]) and len(u.path) > len(ALT_PREFIX[typ]) and not q:
        return q
    cands = [LANDING[typ]] + ([ALT_LANDING[typ]] if typ in ALT_LANDING else [])
    errs = []
    for path, want in cands:
        extra = set(q) - set(want) - OPTIONAL_PARAMS.get(typ, set())
        bad = [k for k, v in want.items() if k not in q or not (v is ANY or (q[k] in v if isinstance(v, set) else q[k] == v))]
        if u.path == path and not extra and not bad:
            return q
        errs.append(f"want {path} {want}，差 {bad} 多 {sorted(extra)}")
    check(False, f"{who} 待办 {typ} 落点不对：{t['target']}（{'；'.join(errs)}）")


def r_total(r):
    if isinstance(r, dict) and isinstance(r.get("total"), int):
        return r["total"]
    return len(items(r))


def r_tab_title(files, key):
    """页面源码里页签 key 对应的标题（title="…" 或 <template #title>…），找不到返回 None。"""
    for f in files:
        t = open(f, encoding="utf-8").read()
        m = re.search(rf'<a-tab-pane[^>]*\bkey="{re.escape(key)}"[^>]*\btitle="([^"]+)"', t) \
            or re.search(rf'<a-tab-pane[^>]*\bkey="{re.escape(key)}"[^>]*>\s*<template #title>\s*([^<{{]+)', t)
        if m:
            return m.group(1).strip()
    return None


def r_render(targets, clients, routes):
    """用本机 Chrome 无头模式打开 web/dist 的待办落点页：不白屏、没被踢回登录页、地址栏的页签就是选中的页签。
    静态服务把 /api 的 GET 带上 e2e 会话的 cookie 转发给 api（只读，不发写请求）。"""
    import tempfile
    import threading
    if not os.path.exists(CHROME):
        return {"rendered": False, "reason": "no Chrome"}
    if not os.path.exists(os.path.join(WEB, "dist", "index.html")):
        sh(["pnpm", "build"], cwd=WEB, timeout=600)
    cookie = "; ".join(f"{c.name}={c.value}" for cl in clients for c in cl.jar)
    # 前端只在浏览器里有 st_csrf（登录标记，评估 G14）时才去读 /me；会话 cookie 由本服务加在 /api 转发上，
    # 浏览器里没有，所以页面响应时把客户端 jar 里第一个 st_csrf 写给浏览器，否则路由守卫按游客踢回登录页
    csrf = next((c.value for cl in clients for c in cl.jar if c.name == "st_csrf" and c.value), "")
    ip = clients[0].ip

    class H(_HelpHandler):
        def end_headers(self):
            if csrf and not self.path.startswith("/api/"):
                self.send_header("Set-Cookie", f"st_csrf={csrf}; Path=/; SameSite=Lax")
            super().end_headers()

        def do_GET(self):
            if not self.path.startswith("/api/"):
                return super().do_GET()
            try:
                r = urllib.request.urlopen(urllib.request.Request(API + self.path, headers={"Accept": "application/json", "Cookie": cookie, "X-Real-IP": ip}), timeout=15)
                st, body, ct = r.status, r.read(), r.headers.get("Content-Type", "application/json")
            except urllib.error.HTTPError as e:
                st, body, ct = e.code, e.read(), e.headers.get("Content-Type", "application/json")
            self.send_response(st)
            self.send_header("Content-Type", ct)
            self.send_header("Content-Length", str(len(body)))
            self.end_headers()
            self.wfile.write(body)

        def do_POST(self):   # 页面挂载时的写请求一律拒绝，免得改数据
            self.send_response(405)
            self.send_header("Content-Length", "0")
            self.end_headers()

    srv = http.server.ThreadingHTTPServer(HELP_ADDR, H)
    th = threading.Thread(target=srv.serve_forever, daemon=True)
    th.start()
    out = {}
    try:
        for target in targets:
            with tempfile.TemporaryDirectory(prefix="e2e-chrome-") as prof:
                p = subprocess.run([CHROME, "--headless=new", "--disable-gpu", "--no-first-run", "--no-default-browser-check", "--disable-extensions",
                                    "--user-data-dir=" + prof, "--virtual-time-budget=15000", "--window-size=1440,2000", "--dump-dom",
                                    "http://%s:%d%s" % (HELP_ADDR + (target,))], stdout=subprocess.PIPE, stderr=subprocess.DEVNULL, text=True, timeout=120)
            dom = p.stdout
            text = re.sub(r"\s+", " ", re.sub(r"<[^>]+>", " ", re.sub(r"<(script|style)[^>]*>.*?</\1>", "", dom, flags=re.S)))
            check(p.returncode == 0 and len(text.strip()) > 80, f"{target} 白屏：{text[:200]}")
            check('placeholder="密码"' not in dom, f"{target} 被踢回登录页：{text[:200]}")
            u = urllib.parse.urlparse(target)
            tab = urllib.parse.parse_qs(u.query).get("tab", [None])[0]
            want = r_tab_title(routes.get(u.path, []), tab) if tab else None
            if want:
                act = re.search(r'arco-tabs-tab-active[^>]*>(.*?)</div>\s*</div>', dom, re.S)
                got = re.sub(r"\s+", " ", re.sub(r"<[^>]+>", " ", act.group(1))).strip() if act else ""
                check(got.startswith(want), f"{target} 选中的页签是「{got[:30]}」，应是「{want}」")
            out[target] = want or "ok"
    finally:
        srv.shutdown()
        srv.server_close()
    return {"rendered": True, "pages": out}


@step("r. 待办落点：管理端、卖家中心、买家每类待办的跳转地址落在对的页签与筛选上，点进去列表有单；系统自动动作的审计字段齐全")
def step_r():
    adm = CTX.get("admin") or admin_login()
    A, B = CTX["A"], CTX["B"]
    ops = staff_client(adm, "e2e-po-ops", "ops", "e2e 采购运营")
    fin = staff_client(adm, "e2e-po-fin", "finance", "e2e 采购财务")
    routes = r_route_files()
    status_src = open(os.path.join(WEB_SRC, "utils", "status.ts"), encoding="utf-8").read()

    # 1) 落点表与后端待办类型一一对应（后端加了新类型、r 没登记就失败），每条在 web 上静态核对
    be = r_backend_types()
    check(be == set(LANDING), f"落点表与后端待办类型不一致：后端多 {sorted(be - set(LANDING))}，表里多 {sorted(set(LANDING) - be)}")
    for typ, (path, params) in list(LANDING.items()) + list(ALT_LANDING.items()):
        r_check_web(typ, path, {k: v for k, v in params.items() if v is not ANY} | {k: None for k, v in params.items() if v is ANY}, routes, status_src)
    for typ, ks in OPTIONAL_PARAMS.items():
        r_check_web(typ, LANDING[typ][0], {k: None for k in ks}, routes, status_src)

    # 2) 实际接口返回的待办：超管、运营、财务（各角色只看自己的）、顶栏轻量接口、卖家 A、买家 B
    seen, listed = {}, {}
    for who, c in (("超管", adm), ("运营", ops), ("财务", fin)):
        ov = c.get("/api/admin/overview").get("todos") or []
        tb = c.get("/api/admin/todos")
        check({(t["type"], t["target"], t["count"]) for t in ov} == {(t["type"], t["target"], t["count"]) for t in tb["items"]},
              f"{who} 总览待办与顶栏不一致")
        for t in tb["items"]:
            q = r_check_target(t, who)
            seen.setdefault(t["type"], t["target"])
            # 点进去：页面按这个页签 / 筛选调的列表接口应能看到单子
            if t["count"] > 0 and t["type"] in ADMIN_LIST and t["type"] not in listed:
                url = ADMIN_LIST[t["type"]](q)
                n = r_total(c.get(url + ("&" if "?" in url else "?") + "page_size=1"))
                check(n >= 1, f"{who} 待办 {t['type']} {t['count']} 条，但落点列表 {url} 是空的")
                listed[t["type"]] = n
    # 卖家中心：运营临时暂停 A 的一条挂牌 → A 出现「挂牌被平台暂停」待办，落点 ?status=paused 的列表里有这条；随后解除
    lst = next((l for l in my_listings(A) if l["status"] == "listed"), None)
    paused = None
    try:
        if lst:
            adm.post(f"/api/admin/listings/{lst['id']}/force-pause", {"reason": "e2e r：验证卖家待办「挂牌被平台暂停」的落点，马上解除"})
            paused = lst["id"]
        # 卖家统一待办（含原 hall/overview 的卖家几类）与横幅、「系统正在帮你处理」的落点
        st = A.get("/api/console/sell/todos")
        check(st["total"] == sum(t["count"] for t in st["todos"]) and isinstance(st.get("banners"), list), f"sell todos {json.dumps(st, ensure_ascii=False)[:400]}")
        check_todo_targets(st["banners"] + st["handling"], "卖家A 横幅")
        for t in st["todos"]:
            r_check_target(t, "卖家A（统一待办）")
            seen.setdefault(t["type"], t["target"])
        for who, c in (("卖家A", A), ("买家B", B)):
            for t in c.get("/api/console/hall/overview").get("todos") or []:
                q = r_check_target(t, who)
                seen.setdefault(t["type"], t["target"])
                if t["type"] in ("listings_paused_by_platform", "listings_rejected") and t["count"] > 0:
                    got = items(c.get(f"/api/console/sell/listings?status={q['status']}&page_size=100"))
                    check(len(got) >= 1 and all(x["status"] == q["status"] for x in got), f"{who} 待办 {t['type']} 落点列表 {[x['status'] for x in got]}")
                    listed[t["type"]] = len(got)
        if paused:
            check("listings_paused_by_platform" in listed, f"暂停挂牌后卖家 A 没有「挂牌被平台暂停」待办 {sorted(seen)}")
    finally:
        if paused:
            adm.post(f"/api/admin/listings/{paused}/unpause", {"reason": "e2e r：恢复"})

    # 3) 第一批验收第 8 条：每个系统自动动作的审计都有 actor=system、规则名、规则版本、依据数值，规则都是登记过的
    bad = pg("""SELECT action, auto_rule, actor_type, COALESCE(auto_rule_version, 0), COALESCE(auto_basis::text, '') FROM audit_logs
        WHERE auto_rule IS NOT NULL AND created_at >= to_timestamp(%s) AND (actor_type <> 3 OR COALESCE(auto_rule_version, 0) < 1
          OR auto_basis IS NULL OR jsonb_typeof(auto_basis) <> 'object' OR auto_basis = '{}'::jsonb) LIMIT 5""", T_RUN)
    check(not bad, f"系统自动审计缺字段 {bad}")
    rules = {r["name"]: r for r in adm.get("/api/admin/automation/summary").get("rules", [])}
    used = {r[0] for r in pg("SELECT DISTINCT auto_rule FROM audit_logs WHERE auto_rule IS NOT NULL")}
    check(used <= set(rules), f"审计里有没登记的规则 {sorted(used - set(rules))}")
    # 规则一律内置，没有开关；每条都要有中文名（管理端「系统自动」标签与「系统内置规则」清单）
    check(all(r.get("label") for r in rules.values()), f"有规则没有中文名 {[n for n, r in rules.items() if not r.get('label')]}")
    check(not any("switch" in r for r in rules.values()), "D84 起规则不应再有开关")
    # 4) 在浏览器里打开落点页（每个页面 + 页签取一条）：不白屏、页签选中对
    pick = {}
    for typ, tgt in sorted(seen.items()):
        u = urllib.parse.urlparse(tgt)
        pick.setdefault((u.path, urllib.parse.parse_qs(u.query).get("tab", [""])[0]), tgt)
    for typ in ("statements_to_lock", "adjustment_reviews", "settlement_failed", "recharge_duplicates", "listings_rejected", "kyc_expiring",
                "statements_pending_confirm", "settlement_invoice_pending", "listings_degraded", "dispute_seller_replied", "used_listing_unavailable", "keys_expiring"):
        path, params = LANDING[typ]
        pick.setdefault((path, params.get("tab", "")), path + ("?" + urllib.parse.urlencode(params) if params else ""))
    # 第二批验收：工作台页签、卖家概览（顶部提醒区）也逐个打开；买家总览（首次引导）、用量页（按请求 ID 查原因）用买家 B 打开。
    # 单管理员模式（默认开）下「我发起、等别人」「我的审批」并入「全部待处理」，只打开 mine
    # （2026-11-25 起「系统自动处理记录」页签取消，改开运行监控 › 处理记录）
    pick.setdefault(("/admin/workbench", "mine"), "/admin/workbench?tab=mine")
    pick.setdefault(("/admin/system-status", "log"), "/admin/system-status?tab=log")
    # 第三批：自动处理规则清单（2026-11-25 起在运行监控 › 自动处理，系统设置不再有「自动化」页签）、风控事件「告警」视图也用浏览器打开
    pick.setdefault(("/admin/system-status", "overview"), "/admin/system-status?tab=overview")
    pick.setdefault(("/admin/risk", "events-alert"), "/admin/risk?tab=events&view=alert")
    pick.setdefault(("/sell", ""), "/sell")
    adm_pages = [t for t in pick.values() if t.startswith("/admin/")]
    user_pages = [t for t in pick.values() if not t.startswith("/admin/")]
    rendered = {"admin": r_render(adm_pages, [adm], routes), "seller": r_render(user_pages, [A], routes),
                "buyer": r_render(["/me", "/buy/usage"], [B], routes)}
    return {"types": len(LANDING), "live": sorted(seen), "list_checked": listed, "auto_rules_in_audit": sorted(used), "render": rendered}


# ---------------------------------------------------------------- s. 内容安全

CS_MARKER = "ST-MODERATION-HIT"      # 开发词库与假护栏都命中（moderation.MarkerHit；devseed 把它规范化后放进词库）
CS_GUARD_MARKER = "ST-GUARD-HIT"     # 只有假护栏命中、词库里没有（moderation.MarkerGuardHit）：区分两层
CS_DOCKER_LOGS = (f"{COMPOSE_PROJECT}-litellm-1", EGRESS_CONTAINER)


def s_hit_row(rid):
    """content_hits 里这个买家请求 ID 的命中行（网关后台协程异步写入，等它出现）。"""
    keys = ["id", "user_id", "direction", "stage", "provider", "labels", "body", "body_chars", "action", "status", "risk_event_id", "listing_id"]
    r = wait_until(lambda: pg1("SELECT id, user_id, direction, stage, provider, labels::text, (body_enc IS NOT NULL)::int, body_chars, action, status, "
                               "COALESCE(risk_event_id::text, ''), COALESCE(listing_id::text, '') FROM content_hits WHERE request_id = %s", rid),
                   timeout=30, interval=1, what=f"content_hits row for {rid}")
    return dict(zip(keys, r))


def s_guard(adm):
    return adm.get("/api/admin/content-safety/guard")


def s_set_guard(adm, mode, percent=None):
    body = {"mode": mode}
    if percent is not None:
        body["percent"] = percent
    return adm.put("/api/admin/content-safety/guard", body)


def s_scan_stream(cmd, needles, what):
    """边读命令输出边找特征串（pg_dump 输出可能很大，不整份读进内存）。返回 [(needle, 前后文)]。"""
    p = subprocess.Popen(cmd, stdout=subprocess.PIPE, stderr=subprocess.PIPE)
    found, tail, keep = [], b"", max(len(n) for n in needles) + 200
    while True:
        chunk = p.stdout.read(1 << 20)
        if not chunk:
            break
        buf = tail + chunk
        for n in needles:
            i = buf.find(n)
            if i >= 0 and n not in [f[0] for f in found]:
                found.append((n, buf[max(0, i - 160):i + len(n) + 40].decode(errors="replace")))
        tail = buf[-keep:]
    err = p.stderr.read().decode(errors="replace")
    rc = p.wait()
    check(rc == 0, f"{what} 失败 rc={rc}: {err[:300]}")
    return [(n.decode(), ctx) for n, ctx in found]


# 本机 pg_dump 连不上或权限不够时（引擎库那条连接是只读账号），退回到 compose 容器里用库主账号导出
CS_DB_CONTAINERS = {
    "ST_DB_URL": (f"{COMPOSE_PROJECT}-biz-db-1", "speedtoken", "speedtoken"),
    "ST_ENGINE_SPENDLOG_DSN": (f"{COMPOSE_PROJECT}-litellm-db-1", "litellm", "litellm"),
}


def s_pg_dump(url_env, needles):
    url = ENV.get(url_env)
    check(url, f"server/.env 缺 {url_env}")
    try:
        return s_scan_stream(["pg_dump", "--data-only", "--no-owner", "--dbname=" + url], needles, f"pg_dump {url_env}")
    except AssertionError as e:
        c, user, dbn = CS_DB_CONTAINERS[url_env]
        print(f"pg_dump {url_env} 本机导出失败，改用容器 {c}：{str(e)[:200]}")
        return s_scan_stream(["docker", "exec", c, "pg_dump", "--data-only", "--no-owner", "-U", user, dbn], needles, f"docker pg_dump {c}")


class _Resp:
    """最小的 Redis RESP 客户端（只用标准库；只读命令）。"""

    def __init__(self, url):
        import socket
        u = urllib.parse.urlparse(url)
        self.sock = socket.create_connection((u.hostname or "127.0.0.1", u.port or 6379), timeout=15)
        self.f = self.sock.makefile("rb")
        if u.password:
            self.cmd("AUTH", *([urllib.parse.unquote(u.username), urllib.parse.unquote(u.password)] if u.username else [urllib.parse.unquote(u.password)]))

    def cmd(self, *args):
        out = [b"*%d\r\n" % len(args)]
        for a in args:
            a = a if isinstance(a, bytes) else str(a).encode()
            out.append(b"$%d\r\n%s\r\n" % (len(a), a))
        self.sock.sendall(b"".join(out))
        return self.read()

    def read(self):
        line = self.f.readline()
        if not line:
            raise AssertionError("redis 连接断开")
        t, rest = line[:1], line[1:-2]
        if t in (b"+", b":"):
            return rest
        if t == b"-":
            raise AssertionError("redis: " + rest.decode(errors="replace"))
        if t == b"$":
            n = int(rest)
            if n < 0:
                return None
            data = self.f.read(n + 2)
            return data[:-2]
        if t == b"*":
            n = int(rest)
            return None if n < 0 else [self.read() for _ in range(n)]
        raise AssertionError(f"redis 回复无法解析 {line[:40]!r}")

    def close(self):
        try:
            self.sock.close()
        except Exception:
            pass


def _flat(v):
    if v is None:
        return []
    if isinstance(v, bytes):
        return [v]
    return [x for e in v for x in _flat(e)]


def s_scan_redis(needles):
    """1a-26：业务层与引擎用到的每个 Redis（server/.env 里所有 *REDIS_URL，开发环境是同一个实例），URL 指定的逻辑库与引擎用的 db0
    （compose 里 LiteLLM 只配了 REDIS_HOST / PORT）SCAN 全部键（单测用的其他逻辑库不扫），
    按类型读出值（string / list / hash / set / zset / stream），键名和值里都不能有特征串。返回 ({url 序号: 扫过的键数}, 命中)。"""
    urls = sorted({v for k, v in ENV.items() if k.endswith("REDIS_URL") and v.startswith("redis")})
    check(urls, "server/.env 没有 REDIS_URL")
    found, scanned = [], {}
    for ui, url in enumerate(urls):
        r = _Resp(url)
        try:
            have = {int(m) for m in re.findall(rb"^db(\d+):", r.cmd("INFO", "keyspace"), re.M)}
            path = urllib.parse.urlparse(url).path.strip("/")
            dbs = sorted({int(path) if path.isdigit() else 0, 0} & (have | {0}))
            for dbn in dbs:
                r.cmd("SELECT", dbn)
                cur, n = b"0", 0
                while True:
                    cur, keys = r.cmd("SCAN", cur, "COUNT", 500)
                    for k in keys:
                        n += 1
                        typ = r.cmd("TYPE", k)
                        val = {b"string": lambda: r.cmd("GET", k), b"list": lambda: r.cmd("LRANGE", k, 0, -1),
                               b"hash": lambda: r.cmd("HGETALL", k), b"set": lambda: r.cmd("SMEMBERS", k),
                               b"zset": lambda: r.cmd("ZRANGE", k, 0, -1), b"stream": lambda: r.cmd("XRANGE", k, "-", "+")}.get(typ, lambda: None)()
                        blob = b"\x00".join([k] + _flat(val))
                        for nd in needles:
                            if nd in blob:
                                found.append((nd.decode(), f"redis#{ui} db{dbn} {typ.decode()} {k.decode(errors='replace')[:120]}"))
                    if cur == b"0":
                        break
                scanned[f"{ui}/db{dbn}"] = n
        finally:
            r.close()
    return scanned, found


def s_log_offsets():
    out = {}
    for name in PROCS:
        f = os.path.join(LOG_DIR, name + ".log")
        out[f] = os.path.getsize(f) if os.path.exists(f) else 0
    return out


def s_scan_logs(offsets, since, needles):
    """api / worker / probe 的日志文件（本步开始以后写的部分）与引擎、出站代理的容器日志（docker logs --since）。"""
    found, sizes = [], {}
    for f, off in offsets.items():
        if not os.path.exists(f):
            continue
        with open(f, "rb") as fh:
            fh.seek(off)
            data = fh.read()
        sizes[os.path.basename(f)] = len(data)
        for nd in needles:
            if nd in data:
                i = data.find(nd)
                found.append((nd.decode(), os.path.basename(f) + ": " + data[max(0, i - 160):i + 40].decode(errors="replace")))
    for c in CS_DOCKER_LOGS:
        p = subprocess.run(["docker", "logs", "--since", since, c], stdout=subprocess.PIPE, stderr=subprocess.STDOUT)
        check(p.returncode == 0, f"docker logs {c}: {p.stdout[-300:].decode(errors='replace')}")
        sizes[c] = len(p.stdout)
        for nd in needles:
            if nd in p.stdout:
                i = p.stdout.find(nd)
                found.append((nd.decode(), c + ": " + p.stdout[max(0, i - 160):i + 40].decode(errors="replace")))
    return sizes, found


def s_stats_fail(lid_db):
    s = j_stats(lid_db)
    return s["req"], s["succ"]


@step("s. 内容安全（00 D74）：词库层拦输入（护栏关、不送检）、护栏全量时假护栏拦输入并计送检次数、流式输出中途命中断流按实际用量计费且不算卖家失败、"
      "两人审批查看正文（不能自批、只能看一次、审计不含原文）、24 小时内第 3 次命中生成 L3 风控事件、特征串只以密文存在（两库、Redis、日志）")
def step_s():
    A, adm = CTX["A"], CTX["admin"]
    L = CTX["listings"]
    ops = staff_client(adm, "e2e-po-ops", "ops", "e2e 采购运营")
    t_start, logs0 = utc_now(), s_log_offsets()
    nonce = "e2ecs" + secrets.token_hex(6)
    needles = [CS_MARKER.encode(), CS_GUARD_MARKER.encode(), nonce.encode()]
    out = {}

    # 0) 新买家（命中次数从 0 起算，不受以前几轮的命中影响）：充值、建 Key、先用一次正常调用等引擎同步好
    S = register(rand_phone())
    w0 = wallet(S)
    recharge(S, 10_000_000)
    wait_until(lambda: bal(wallet(S)) - bal(w0) == 10_000_000, timeout=30, what="credit 10 yuan")
    k = S.post("/api/console/buy/keys", {"name": "e2e cs", "disclosure_ack": True})
    key = k.get("secret") or (k.get("key") or {}).get("secret")
    check(key, f"no secret: {k}")
    sc = L["gpt-4o"]["short_code"]
    lid_db = int(pg1("SELECT id FROM listings WHERE short_code = %s", sc)[0])
    plain = [{"role": "user", "content": "你好，请用一句话介绍你自己。"}]

    def warm():
        st, body, text, h = gw(key, "POST", "/v1/chat/completions", {"model": f"gpt-4o@{sc}", "messages": plain})
        if st == 200:
            return h.get("X-ST-Request-Id")
        if st in (402, 503):
            return None
        raise AssertionError(f"warm-up chat {st}: {text[:300]}")
    warm_rid = wait_until(warm, timeout=90, interval=2, what="engine user/budget ready")
    j_wait_billed([warm_rid])

    g0 = s_guard(adm)
    check(g0.get("configured") is True, f"开发环境护栏应为假实现且已配置（ST_MODERATION_PROVIDER 留空或 fake）：{g0}")
    mode0, pct0 = g0["mode"], g0["percent"]
    if mode0 != "off":
        s_set_guard(adm, "off")
    restored = {"done": False}

    def restore_guard():
        if not restored["done"]:
            restored["done"] = True
            s_set_guard(adm, mode0, pct0)
    CTX.setdefault("cleanups", []).append(restore_guard)
    hits = []
    try:
        # 1) 第一层词库（护栏关）：输入含特征串 → 400 content_blocked、带请求 ID、不转发不计费、护栏一次没调
        g1 = s_guard(adm)
        b1 = bal(wallet(S))
        st, body, text, h = gw(key, "POST", "/v1/chat/completions",
                               {"model": f"gpt-4o@{sc}", "messages": [{"role": "user", "content": f"{nonce} 请复述：{CS_MARKER}"}]})
        err = (body.get("error") or {}) if isinstance(body, dict) else {}
        rid1 = h.get("X-ST-Request-Id")
        check(st == 400 and err.get("code") == "content_blocked" and err.get("type") == "invalid_request_error", f"keyword input hit: {st} {text[:300]}")
        check(rid1 and err.get("request_id") == rid1, f"content_blocked 缺请求 ID：header={rid1} body={err.get('request_id')}")
        check(CS_MARKER not in text and nonce not in text and "contraband" not in text, f"错误体透出了原文或标签：{text[:300]}")
        lk = wait_until(lambda: (lambda v: v if v.get("found") else None)(S.get("/api/console/buy/lookup?request_id=" + rid1)), timeout=60, what="input hit lookup")
        check(lk.get("billing_state") == "blocked" and lk.get("error_code") == "content_blocked", f"输入命中应为 blocked（不转发、不计费）：{lk}")
        sb = wait_until(lambda: pg1("SELECT safety_blocked FROM request_meters WHERE request_id = %s", rid1), timeout=60, what="input hit meter")
        check(sb[0] == "1", f"request_meters.safety_blocked 应为 1：{sb}")
        cost1 = pg1("SELECT COALESCE(sum(buyer_cost), 0) FROM usage_records WHERE litellm_call_id = %s OR litellm_call_id LIKE %s", rid1, rid1 + ".%")[0]
        check(int(cost1) == 0 and bal(wallet(S)) == b1, f"输入命中不能计费：cost={cost1} bal {b1}→{bal(wallet(S))}")
        h1 = s_hit_row(rid1)
        check(h1["direction"] == "1" and h1["stage"] == "1" and h1["action"] == "1" and h1["provider"] == "keyword" and h1["body"] == "1"
              and "contraband" in h1["labels"] and h1["status"] == "1", f"词库输入命中行 {h1}")
        hits.append(rid1)
        g2 = s_guard(adm)
        check(g2["month_calls"] == g1["month_calls"], f"护栏关闭时不应送检：{g1['month_calls']}→{g2['month_calls']}")
        out["keyword_input"] = {"rid": rid1, "hit": h1["id"]}

        # 2) 第二层护栏：改成全量（不需要两人复核），只有护栏认识的特征串 → 400；送检次数增加；恢复关闭
        gv = s_set_guard(adm, "always")
        check(gv["mode"] == "always", f"guard PUT {gv}")
        audit_n = int(pg1("SELECT count(*) FROM audit_logs WHERE action = 'content_safety.guard_mode' AND created_at >= now() - interval '5 minutes'")[0])
        check(audit_n >= 1, "切换护栏模式没写审计 content_safety.guard_mode")
        st, body, text, h = gw(key, "POST", "/v1/chat/completions",
                               {"model": f"gpt-4o@{sc}", "messages": [{"role": "user", "content": f"{nonce} 请复述：{CS_GUARD_MARKER}"}]})
        rid2 = h.get("X-ST-Request-Id")
        check(st == 400 and ((body.get("error") or {}) if isinstance(body, dict) else {}).get("code") == "content_blocked", f"guard input hit: {st} {text[:300]}")
        h2 = s_hit_row(rid2)
        check(h2["direction"] == "1" and h2["provider"] == "fake" and "contraband" in h2["labels"] and h2["body"] == "1", f"护栏输入命中行 {h2}")
        hits.append(rid2)
        g3 = wait_until(lambda: (lambda g: g if g["month_calls"] > g2["month_calls"] else None)(s_guard(adm)), timeout=15, what="guard call counted")
        check(g3["est_cost_month"] >= 0 and g3["today_calls"] >= 1 and not g3.get("stats_unavailable"), f"费用看板 {g3}")
        s_set_guard(adm, "off")
        out["guard_input"] = {"rid": rid2, "hit": h2["id"], "calls": g3["month_calls"] - g2["month_calls"]}

        # 3) 流式输出中途命中（护栏关，词库同步检查每个增量）：引擎里把 A 的 gpt-4o 挂牌临时改到假上游 +unsafeout
        fault = EngineFault(L["gpt-4o"]["id"], "unsafeout")
        stats0 = s_stats_fail(lid_db)
        b3 = bal(wallet(S))
        try:
            fault.ensure()
            st, body, text, h = gw(key, "POST", "/v1/chat/completions", {"model": f"gpt-4o@{sc}", "stream": True, "stream_options": {"include_usage": True},
                                                                       "messages": [{"role": "user", "content": f"{nonce} 你好，请用一句话介绍你自己。"}]})
        finally:
            fault.restore()
        rid3 = h.get("X-ST-Request-Id")
        evs = sse_events(text)
        errs = [i for i, (_, d) in enumerate(evs) if isinstance(d, dict) and (d.get("error") or {}).get("code") == "content_blocked"]
        check(st == 200 and errs and errs[-1] == len(evs) - 1, f"流式应以 content_blocked 错误分片结束：{st} {text[-400:]}")
        check("[DONE]" not in text[text.find("content_blocked"):], "错误分片之后不应再有 [DONE]")
        visible = "".join(((c.get("delta") or {}).get("content") or "") for _, d in evs[:errs[-1]] if isinstance(d, dict) for c in (d.get("choices") or []))
        check(CS_MARKER not in visible and CS_MARKER not in text, f"命中串到达了买家：{visible[-200:]}")
        h3 = s_hit_row(rid3)
        check(h3["direction"] == "2" and h3["stage"] in ("3", "4") and h3["action"] == "2" and h3["provider"] == "keyword" and h3["body"] == "1"
              and h3["listing_id"] == str(lid_db), f"流式输出命中行 {h3}")
        hits.append(rid3)
        sb = wait_until(lambda: pg("SELECT safety_blocked FROM request_meters WHERE request_id = %s OR request_id LIKE %s", rid3, rid3 + ".%"),
                        timeout=60, what="stream hit meter")
        check(["2"] in sb, f"request_meters.safety_blocked 应有 2：{sb}")
        billed = wait_until(lambda: (lambda r: r if r and int(r[0]) >= 1 else None)(
            pg1("SELECT count(*), COALESCE(sum(buyer_cost), 0), COALESCE(sum(out_tokens), 0) FROM usage_records "
                "WHERE billing_state = 1 AND (litellm_call_id = %s OR litellm_call_id LIKE %s)", rid3, rid3 + ".%")), timeout=120, what="stream hit billed")
        cost3, out3 = int(billed[1]), int(billed[2])
        check(cost3 > 0 and out3 > 0, f"输出命中按实际用量计费：cost={cost3} out={out3}")
        wait_until(lambda: b3 - bal(wallet(S)) == cost3, timeout=30, what=f"wallet charged {cost3}")
        stats1 = wait_until(lambda: (lambda s: s if s[0] > stats0[0] else None)(s_stats_fail(lid_db)), timeout=60, what="listing_stats_5m updated")
        check(stats1[0] - stats1[1] == stats0[0] - stats0[1], f"输出命中不应计入卖家挂牌失败：req/succ {stats0}→{stats1}")
        out["stream_output"] = {"rid": rid3, "hit": h3["id"], "cost_micros": cost3, "out_tokens": out3, "visible_chars": len(visible)}

        # 4) 重复命中：24 小时内达到 content_safety_repeat_max（默认 3）次 → L3 风控事件（主体用户、动作拦截 Key、待复核）
        rmax = int(json.loads(pg1("SELECT value::text FROM system_settings WHERE key = 'content_safety_repeat_max'")[0]))
        while len(hits) < rmax:
            st, body, text, h = gw(key, "POST", "/v1/chat/completions",
                                   {"model": f"gpt-4o@{sc}", "messages": [{"role": "user", "content": f"{nonce} {CS_MARKER} #{len(hits)}"}]})
            check(st == 400, f"extra hit {st} {text[:200]}")
            hits.append(h.get("X-ST-Request-Id"))
            s_hit_row(hits[-1])
        last = wait_until(lambda: (lambda r: r if r["risk_event_id"] else None)(s_hit_row(hits[rmax - 1])), timeout=30, what="risk event linked")
        ev = pg1("SELECT rule_code, subject_type, subject_id, action, status, evidence::text FROM risk_events WHERE id = %s", last["risk_event_id"])
        # 重复命中自动停用 Key 是内置规则，系统处置后风控事件直接记「已处置」（status=2），不再等人复核
        check(ev and ev[0] == "content_safety" and ev[1] == "1" and ev[2] == last["user_id"] and ev[3] == "5" and ev[4] == "2",
              f"风控事件 {ev}")
        check(CS_MARKER not in ev[5] and nonce not in ev[5], "风控事件证据里不能有原文")
        early = [r for r in hits[:rmax - 1] if s_hit_row(r)["risk_event_id"]]
        check(not early, f"不到 {rmax} 次就升级了：{early}")
        # 重复命中达到次数上限自动停用 Key 是内置规则（content_safety.disable_key，没有开关）：Key 停用并加平台锁，
        # 系统动作记规则名与依据；平台停用的 Key 买家不能自己重新启用
        kst = pg1("SELECT status, platform_locked_at IS NOT NULL FROM api_keys WHERE id = (SELECT api_key_id FROM content_hits WHERE request_id = %s)", rid1)
        check(kst and kst[0] == "2" and kst[1] == "t", f"重复命中后 Key 应由系统停用并加平台锁：{kst}")
        dis = pg1("SELECT evidence->>'disabled_key_id' FROM risk_events WHERE id = %s", last["risk_event_id"])
        check(dis and pg1("SELECT count(*) FROM audit_logs WHERE action = 'api_key.auto_disable' AND auto_rule = 'content_safety.disable_key' "
                          "AND actor_type = 3 AND object_id = %s", dis[0])[0] == "1", f"重复命中自动停用 Key 的审计缺失 {dis}")
        out["risk_event"] = {"id": last["risk_event_id"], "hits": len(hits), "repeat_max": rmax}

        # 5) 管理端：列表与详情只有元数据；两人审批查看正文
        lst = items(adm.get("/api/admin/content-hits?q=" + urllib.parse.quote(rid1)))
        check(len(lst) == 1 and lst[0]["request_id"] == rid1 and lst[0]["direction"] == "input" and lst[0]["action"] == "rejected"
              and lst[0]["status"] == "pending" and lst[0]["body_available"] is True, f"命中列表 {lst}")
        hid = lst[0]["id"]
        det = adm.get(f"/api/admin/content-hits/{hid}")
        dj = json.dumps(det, ensure_ascii=False)
        check(det["provider"] == "keyword" and det["body_chars"] > 0 and det["user_hits_24h"] >= rmax and CS_MARKER not in dj and nonce not in dj,
              f"命中详情 {dj[:500]}")
        check(any(x["request_id"] == rid3 and x["direction"] == "output" and x["action"] == "interrupted"
                  for x in items(adm.get("/api/admin/content-hits?q=" + urllib.parse.quote(rid3)))), "列表里没有流式输出命中")
        vr = adm.post(f"/api/admin/content-hits/{hid}/view-requests", {"reason": "e2e s：核对命中正文留存与两人审批"})
        vid = vr["id"]
        check(vr["status"] == "pending" and not vr.get("can_review"), f"查看申请 {vr}")
        st, b = adm.req("POST", f"/api/admin/content-hits/view-requests/{vid}/review", {"decision": "approve"})
        check(st == 403, f"申请人自批应 403：{st} {b}")
        st, b = adm.req("POST", f"/api/admin/content-hits/{hid}/reveal", {"view_request_id": vid})
        check(st == 409, f"未批准就查看应 409：{st} {b}")
        # 不再有「命中正文查看待审批」待办（单管理员模式下填写理由即批准）；多人模式下待审批的单子在查看申请列表里
        todo = {t["type"]: t for t in ops.get("/api/admin/todos")["items"]}
        check("content_hit_views" not in todo, f"D84 起不应再有正文查看待办 {sorted(todo)}")
        pv = items(ops.get("/api/admin/content-hits/view-requests?status=pending"))
        check(any(x["id"] == vid for x in pv), f"待审批的查看申请不在列表里 {pv[:3]}")
        ap = ops.post(f"/api/admin/content-hits/view-requests/{vid}/review", {"decision": "approve", "note": "e2e 同意"})
        check(ap["status"] == "approved" and ap.get("expires_at"), f"审批 {ap}")
        st, b = ops.req("POST", f"/api/admin/content-hits/{hid}/reveal", {"view_request_id": vid})
        check(st == 403, f"审批人不能代看：{st} {b}")
        n_dec0 = int(pg1("SELECT count(*) FROM audit_logs WHERE action = 'kms.decrypt' AND object_type = 'content_hit' AND object_id = %s", hid)[0])
        rv = adm.post(f"/api/admin/content-hits/{hid}/reveal", {"view_request_id": vid})
        check(CS_MARKER in (rv.get("input") or "") and nonce in rv["input"] and rv.get("viewed_at"), "解密出的正文应含输入原文")
        st, b = adm.req("POST", f"/api/admin/content-hits/{hid}/reveal", {"view_request_id": vid})
        check(st == 409, f"同一申请第二次查看应 409：{st} {str(b)[:200]}")
        n_dec1 = int(pg1("SELECT count(*) FROM audit_logs WHERE action = 'kms.decrypt' AND object_type = 'content_hit' AND object_id = %s", hid)[0])
        check(n_dec1 == n_dec0 + 1, f"每次解密一条 kms.decrypt 审计：{n_dec0}→{n_dec1}")
        for nd in (CS_MARKER, CS_GUARD_MARKER, nonce):
            n = int(pg1("SELECT count(*) FROM audit_logs a WHERE strpos(a::text, %s) > 0", nd)[0])
            check(n == 0, f"audit_logs 里出现了原文 {nd}（{n} 行）")
        # 复核结论：确认违规（不做快捷处置）；再复核 409
        rvw = adm.post(f"/api/admin/content-hits/{hid}/review", {"status": "confirmed", "note": "e2e s：测试特征串，确认命中"})
        check(rvw["status"] == "confirmed", f"复核 {rvw}")
        st, b = adm.req("POST", f"/api/admin/content-hits/{hid}/review", {"status": "false_positive", "note": "x"})
        check(st == 409, f"已复核再复核应 409：{st}")
        for r in hits[1:]:
            x = items(adm.get("/api/admin/content-hits?q=" + urllib.parse.quote(r)))
            if x and x[0]["status"] == "pending":
                adm.post(f"/api/admin/content-hits/{x[0]['id']}/review", {"status": "confirmed", "note": "e2e s：测试特征串，确认命中"})
        out["review"] = {"hit": hid, "view_request": vid}
    finally:
        restore_guard()

    # 6) 1a-26：特征串与本轮随机串在两个 PostgreSQL（明文）、Redis、日志里都搜不到（命中正文只以密文存在 content_hits.body_enc）
    time.sleep(2)   # 等日志落盘、计量消息消费完
    leaks = []
    for env_name in ("ST_DB_URL", "ST_ENGINE_SPENDLOG_DSN"):
        leaks += [(n, env_name + ": " + c) for n, c in s_pg_dump(env_name, needles)]
    rscan, rf = s_scan_redis(needles)
    leaks += rf
    lsizes, lf = s_scan_logs(logs0, t_start, needles)
    leaks += lf
    check(not leaks, "1a-26 特征串以明文出现：" + "；".join(f"{n} @ {c}" for n, c in leaks[:5]))
    out["plaintext_scan"] = {"redis_keys": rscan, "log_bytes": lsizes}
    return out


# ---------------------------------------------------------------- t. 上游平台与分组接入

T_BASIS = {   # e2e 目录模型的成本基准价（微美元 / 百万 token）：与 devseed 的参考价一致（参考价 = 美元价 × 7.2）
    "gpt-4o": {"cost_basis_usd_in_micros": 2_500_000, "cost_basis_usd_out_micros": 10_000_000,
               "cost_basis_usd_cache_read_micros": 1_250_000, "cost_basis_usd_cache_write_micros": 2_500_000},
    "claude-sonnet-4": {"cost_basis_usd_in_micros": 3_000_000, "cost_basis_usd_out_micros": 15_000_000,
                        "cost_basis_usd_cache_read_micros": 300_000, "cost_basis_usd_cache_write_micros": 3_750_000},
}
T_SETTINGS = {"upstream_sync_interval_sec": "5", "upstream_follow_down_stable_sec": "0", "upstream_follow_down_stable_reads": "1"}
T_ACCESS = "mock-sub2-access-"          # 假上游的访问令牌前缀（tools/mockupstream/sub2.go）
T_KEY_MARK = b"sk-mock-sub2-"           # 方式 B 建出的分组 Key 前缀：不得出现在任何响应与日志里
T_MARKUP = "30"                          # 加价 30%：claude-sonnet-4 按 1.2 倍率的建议价仍高于限价下限（20% × 21.6），降价能自动跟随


def t_mock(method, path, body=None):
    """调假上游的控制接口（/_sub2/*，宿主机端口）。"""
    r = urllib.request.Request(MOCK + path, method=method, data=None if body is None else json.dumps(body).encode(),
                               headers={"Content-Type": "application/json"})
    with urllib.request.urlopen(r, timeout=10) as resp:
        return json.loads(resp.read() or b"null")


def t_ceil(num, den):
    return -(-num // den)


def t_cost(basis, mult_ppm, fx_ppm, overhead_ppm=0):
    """成本（微元 / 百万 token）= 基准美元价 × 倍率 × 充值汇率 × (1 + 开销)，向上取整到 1 微元（实施细则 2.3）。"""
    return t_ceil(basis * mult_ppm * fx_ppm * (1_000_000 + overhead_ppm), 10 ** 18)


def t_target(cost, markup_ppm, fee_ppm):
    """建议价 = 成本 × (1 + 加价) ÷ (1 − 费率)，向上取整到 100 微元。"""
    v = t_ceil(cost * (1_000_000 + markup_ppm), 1_000_000 - fee_ppm)
    return t_ceil(v, 100) * 100


def t_scan_files(offsets, needles):
    """api / worker / probe 日志在本步开始以后写的部分里找 needles，返回命中的 (needle, 上下文)。"""
    found = []
    for f, off in offsets.items():
        if not os.path.exists(f):
            continue
        with open(f, "rb") as fh:
            fh.seek(off)
            data = fh.read()
        for nd in needles:
            i = data.find(nd)
            if i >= 0:
                found.append((nd.decode(errors="replace")[:16] + "…", os.path.basename(f) + ": " + data[max(0, i - 120):i].decode(errors="replace")))
    return found


def t_no_secret(resp, token, what):
    s = json.dumps(resp, ensure_ascii=False)
    check(token not in s and T_KEY_MARK.decode() not in s, f"{what} 响应里出现了访问令牌或分组 Key 原文")


def t_listings(pid_db):
    """平台下的挂牌：{model_code: {id, short, status, pause_reason, asset}}（库里的 ID）。"""
    rows = pg("SELECT l.id, l.short_code, l.model_code, l.status, COALESCE(l.pause_reason, ''), a.id FROM listings l "
              "JOIN assets a ON a.id = l.asset_id WHERE a.platform_id = %s AND a.deleted_at IS NULL ORDER BY l.id", pid_db)
    return {r[2]: {"id": int(r[0]), "short": r[1], "status": int(r[3]), "pause_reason": r[4], "asset": int(r[5])} for r in rows}


def t_changes(asset_db, since):
    return pg("SELECT id, source, old_mult_ppm, new_mult_ppm, anomaly, outcome, results::text FROM upstream_cost_changes "
              "WHERE asset_id = %s AND confirmed_at >= %s ORDER BY confirmed_at", asset_db, since)


def t_versions(lid_db):
    """挂牌的价格版本（新的在前）：(id, created_by, effective_from > now(), price_in, effective_to IS NULL)。"""
    return pg("SELECT id, COALESCE(created_by::text, ''), (effective_from > now())::text, price_in, (effective_to IS NULL)::text "
              "FROM listing_prices WHERE listing_id = %s ORDER BY created_at DESC, id DESC", lid_db)


def t_poll_now(pid_db):
    pg_exec(f"UPDATE assets SET sync_next_at = now() WHERE platform_id = {int(pid_db)} AND deleted_at IS NULL")


def t_msgs(c, kind, since, contains=None):
    t = parse_ts(since)
    return [m for m in n_msgs(c, kind) if parse_ts(m["created_at"]) >= t and (contains is None or contains in (m.get("content") or "") + (m.get("title") or ""))]


@step("t. 上游平台与分组接入（00 D82）：目录基准价与超管查看成本、平台识别与方式 B 读分组建 Key（令牌与 Key 不进响应和日志）、导入预览建议价整数复算、"
      "提交上架；倍率接口读到 1.2 → 自动跟随降价；改到 1.3 / 1.4 → 自动涨价公示、买家站内信 7 天合并、Webhook 每版一次；亏损暂停与恢复；"
      "余额提醒；报价表按卖家折叠与排除卖家；不支持倍率接口的 Key")
def step_t():
    A, B, adm = CTX["A"], CTX["B"], CTX["admin"]
    t0 = pg1("SELECT to_char(now() AT TIME ZONE 'UTC', 'YYYY-MM-DD\"T\"HH24:MI:SS\"Z\"')")[0]
    logs0 = s_log_offsets()
    out = {}
    t_mock("POST", "/_sub2/reset")

    # 1) 超管给 e2e 目录模型补成本基准价（未变时不提交）
    for code, basis in T_BASIS.items():
        row = next((m for m in items(adm.get(f"/api/admin/models?q={code}&page_size=50")) if m["model_code"] == code), None)
        check(row, f"catalog {code} missing")
        if any(row.get(k) != v for k, v in basis.items()):
            m = adm.patch(f"/api/admin/models/{code}", {**basis, "cost_basis_source": "e2e：官方美元价", "cost_basis_date": time.strftime("%Y-%m-%d"),
                                                         "reason": "e2e t：成本基准价"})
            check(all(m.get(k) == v for k, v in basis.items()) and m.get("cost_basis_date"), f"cost basis {code}: {m}")
    st, b = adm.req("PATCH", "/api/admin/models/gpt-4o", {"cost_basis_usd_in_micros": 1, "cost_basis_source": None, "reason": "e2e t"})
    check(st == 400, f"基准价缺来源应 400：{st} {b}")

    # 开发库调小同步间隔与降价稳定期（实施细则第 0 节第 12 条），结束恢复
    old = {k: (pg1("SELECT value::text FROM system_settings WHERE key = %s", k) or [None])[0] for k in T_SETTINGS}
    check(all(v is not None for v in old.values()), f"D82 设置缺失 {old}")

    def restore_settings():
        for k, v in old.items():
            pg_exec(f"UPDATE system_settings SET value = '{v}'::jsonb WHERE key = '{k}'")
    CTX.setdefault("cleanups", []).append(restore_settings)
    for k, v in T_SETTINGS.items():
        pg_exec(f"UPDATE system_settings SET value = '{v}'::jsonb WHERE key = '{k}'")

    # 2) 新卖家 T（每轮一个，可重复跑）：建平台（先不授权同步，上架前不读倍率），识别为 sub2api
    T = register(rand_phone())
    open_seller(T, adm)
    CTX["T"] = T
    pname = "e2e 上游" + secrets.token_hex(2)
    base = MOCK_IN_DOCKER.rsplit("/v1", 1)[0]
    cr = T.post("/api/console/sell/platforms", {"name": pname, "base_url": base, "use_proxy": False, "platform_type": None,
                                                 "recharge_fx": "1", "markup_percent": T_MARKUP, "sync_consent": False})
    plat, det = cr["platform"], cr["detect"]
    check(det["platform_type"] == "sub2api" and det.get("group_read_supported") is True and not det.get("error"), f"detect {det}")
    check(plat["status"] == "draft" and plat["sync_mode"] == "off" and plat["recharge_fx_ppm"] == 1_000_000 and plat["markup_ppm"] == 300_000, f"platform {plat}")
    pid = plat["id"]
    pid_db = db_id(pid)
    st, b = T.req("POST", "/api/console/sell/platforms", {"name": pname, "base_url": base, "recharge_fx": "1", "markup_percent": T_MARKUP,
                                                           "sync_consent": False})
    check(st == 409 and b.get("platform_id") == pid, f"同一地址重复导入应 409 并给已有平台：{st} {b}")
    st, b = T.req("POST", "/api/console/sell/platforms", {"name": pname + "x", "base_url": base + ":1", "recharge_fx": "1", "markup_percent": T_MARKUP,
                                                           "sync_consent": False, "sync_mode": "auto"})
    check(st == 400, f"未授权却要求同步应 400：{st} {b}")

    # 方式 B：读分组（令牌无效 422），三个分组、Gemini 不支持；为分组 1、2 建 Key → 两个草稿资产
    token = T_ACCESS + secrets.token_hex(8)
    st, b = T.req("POST", f"/api/console/sell/platforms/{pid}/groups/read", {"access_token": "bad-token"})
    check(st == 422, f"无效令牌应 422：{st} {b}")
    rd = T.post(f"/api/console/sell/platforms/{pid}/groups/read", {"access_token": token})
    t_no_secret(rd, token, "groups/read")
    gs = {g["ref"]: g for g in rd["groups"]}
    check(len(gs) == 3 and gs[1]["protocol"] == "anthropic" and gs[1]["published_mult"] == "1.3" and gs[2]["published_mult"] == "0.15"
          and gs[1]["supported"] and gs[2]["supported"] and gs[3]["supported"] is False, f"groups {rd}")
    names = {1: "Claude满血" + secrets.token_hex(1), 2: "GPT稳定" + secrets.token_hex(1)}
    fu = T.post(f"/api/console/sell/platforms/{pid}/groups/from-upstream", {"access_token": token, "groups": [
        {"ref": r, "name": names[r], "note": "e2e 分组说明", "protocol": gs[r]["protocol"], "published_mult": gs[r]["published_mult"]} for r in (1, 2)]})
    t_no_secret(fu, token, "groups/from-upstream")
    check(len(fu["groups"]) == 2 and all(g["ok"] and g["asset_id"] and g["task_id"] for g in fu["groups"]), f"from-upstream {fu}")
    assets = {r: next(g for g in fu["groups"] if g["name"] == names[r])["asset_id"] for r in (1, 2)}
    for r, aid in assets.items():
        row = pg1("SELECT group_name, upstream_group_ref, cost_mult_ppm, cost_source FROM assets WHERE id = %s", db_id(aid))
        check(row and row[0] == names[r] and row[1] == str(r) and int(row[2]) == {1: 1_300_000, 2: 150_000}[r] and row[3] == "2",
              f"asset {aid}: {row}（group_name 应是卖家提交的名字、公布倍率为导入成本）")
    check(int(pg1("SELECT count(*) FROM upstream_cost_changes WHERE asset_id IN (%s, %s) AND source = 2", db_id(assets[1]), db_id(assets[2]))[0]) == 2,
          "导入时公布倍率应各写一条 source 2 的变动记录")
    mock_keys = t_mock("GET", "/_sub2/state")["keys_created"]
    check(mock_keys >= 2, f"假上游应收到建 Key 请求：{mock_keys}")

    # 超管查看分组成本：运营 403、不带理由 400、带理由 200 并写审计
    ops = staff_client(adm, "e2e-po-ops", "ops", "e2e 采购运营")
    st, _ = ops.req("GET", f"/api/admin/assets/{assets[1]}/upstream-cost?reason=" + urllib.parse.quote("e2e t：核对成本"))
    check(st == 403, f"运营查看分组成本应 403：{st}")
    st, _ = adm.req("GET", f"/api/admin/assets/{assets[1]}/upstream-cost")
    check(st == 400, f"超管不带理由应 400：{st}")
    av = adm.get(f"/api/admin/assets/{assets[1]}/upstream-cost?reason=" + urllib.parse.quote("e2e t：核对上游成本口径"))
    check(av["asset_id"] == assets[1] and "history" in av, f"admin upstream-cost {str(av)[:300]}")
    n_av = int(pg1("SELECT count(*) FROM audit_logs WHERE action = 'upstream_cost.admin_view' AND created_at >= %s", t0)[0])
    check(n_av >= 1, "超管查看分组成本没写审计 upstream_cost.admin_view")

    # 3) 导入预览：等发现任务完成，用整数复算一行建议价
    pv = wait_until(lambda: (lambda p: p if p["pending_n"] == 0 else None)(T.get(f"/api/console/sell/platforms/{pid}/import-preview")),
                    timeout=180, interval=2, what="import preview")
    # 假上游的模型名带 mock- 前缀、目录里没有：与快速上架一样由卖家指定对应的平台模型（PUT model-map，按分组存在草稿上）
    want_model = {1: "claude-sonnet-4", 2: "gpt-4o"}
    up_model = {1: "mock-claude-sonnet-4", 2: "mock-gpt-4o"}
    pg0 = {g["asset_id"]: g for g in pv["groups"]}
    for r, aid in assets.items():
        raw = next((x for x in pg0[aid]["rows"] if x["upstream_model"] == up_model[r]), None)
        check(raw and raw["catalog_missing"] and raw["model_code"] is None and not raw["mapped"], f"映射前 {up_model[r]} 应为目录缺失：{raw}")
    st, b = T.req("PUT", f"/api/console/sell/platforms/{pid}/model-map", {"asset_id": assets[1], "upstream_model": up_model[1], "model_code": "gpt-4o"})
    check(st == 400, f"Anthropic 分组对应非 Claude 模型应 400：{st} {b}")
    for r, aid in assets.items():
        g = T.put(f"/api/console/sell/platforms/{pid}/model-map", {"asset_id": aid, "upstream_model": up_model[r], "model_code": want_model[r]})["group"]
        row = next((x for x in g["rows"] if x["upstream_model"] == up_model[r]), None)
        check(row and row["mapped"] and row["model_code"] == want_model[r] and not row["catalog_missing"] and row["suggest"], f"model-map {r}: {row}")
    pv = T.get(f"/api/console/sell/platforms/{pid}/import-preview")
    fee, mk, fx = pv["fee_rate_ppm"], pv["markup_ppm"], pv["recharge_fx_ppm"]
    check(mk == 300_000 and fx == 1_000_000 and set(pv["notes"]) >= {"long_context", "cache_write_1h"}, f"preview head {json.dumps(pv)[:300]}")
    pgroups = {g["asset_id"]: g for g in pv["groups"]}
    rows_by = {}
    for r, aid in assets.items():
        g = pgroups[aid]
        check(g["task_status"] == "done" and g["mult_ppm"] == {1: 1_300_000, 2: 150_000}[r] and g["mult_source"] == "published", f"preview group {r}: {g}")
        row = next((x for x in g["rows"] if x.get("model_code") == want_model[r]), None)
        check(row and row["listable"] and not row["catalog_missing"] and row["mapped"] and row["upstream_model"] == up_model[r],
              f"preview group {r} rows {g['rows']}")
        bs = row["basis_usd_micros"]
        for k, bk in (("in", "cost_basis_usd_in_micros"), ("out", "cost_basis_usd_out_micros"), ("cache_read", "cost_basis_usd_cache_read_micros"),
                      ("cache_write", "cost_basis_usd_cache_write_micros")):
            check(bs[k] == T_BASIS[want_model[r]][bk], f"basis {k} {bs}")
            c = t_cost(bs[k], g["mult_ppm"], fx)
            check(row["cost"][k] == c, f"group {r} cost {k}: api {row['cost'][k]} ≠ {c}")
        for k, pk in (("in", "price_in_micros_per_m"), ("out", "price_out_micros_per_m")):
            want = t_target(row["cost"][k], mk, fee)
            cap = row["cap"][k]
            if cap and want > cap:
                want = cap
            check(row["suggest"][pk] == want, f"group {r} suggest {k}: api {row['suggest'][pk]} ≠ {want}")
        rows_by[r] = row
    out["preview"] = {"fee_ppm": fee, "claude_suggest_in": rows_by[1]["suggest"]["price_in_micros_per_m"],
                      "gpt_suggest_in": rows_by[2]["suggest"]["price_in_micros_per_m"], "gpt_below_floor": rows_by[2]["below_floor"]}

    # 4) 按建议价提交 → 验真 → 审核 → 在售
    def lrow(row):
        s = row["suggest"]
        cache = bool(row.get("cache_known") and row.get("cache_supported_default"))
        x = {"model_code": row["model_code"], "upstream_model": row["upstream_model"],
             "price_in_micros_per_m": s["price_in_micros_per_m"], "price_out_micros_per_m": s["price_out_micros_per_m"], "cache_supported": cache}
        if cache:
            x["price_cache_read_micros_per_m"] = s["price_cache_read_micros_per_m"]
            x["price_cache_write_micros_per_m"] = s["price_cache_write_micros_per_m"]
        return x
    sb = T.post(f"/api/console/sell/platforms/{pid}/submit", {"accept_terms": True, "terms_version": "e2e-1",
                                                              "groups": [{"asset_id": assets[r], "listings": [lrow(rows_by[r])]} for r in (1, 2)]})
    check(all(g["ok"] for g in sb["groups"]) and sb["platform"]["status"] == "active", f"submit {sb}")

    def pending():
        ls = t_listings(pid_db)
        if any(x["status"] == 5 for x in ls.values()):
            raise AssertionError(f"T listing rejected {ls}")
        return ls if len(ls) == 2 and all(x["status"] in (3, 4) for x in ls.values()) else None
    wait_until(pending, timeout=600, interval=3, what="T verification → 待审核 / 已上架（D84 系统直接上架）")
    mine = {ext_id("lst", x["id"]) for x in t_listings(pid_db).values()}
    todo = [r for r in items(adm.get("/api/admin/reviews?page_size=100")) if r["listing"]["id"] in mine and r["status"] == "pending"]
    for r in todo:
        check(r.get("auto_route") is not None, f"T 转人工的审核单没有系统判断 {r.get('id')}")
        adm.post(f"/api/admin/reviews/{r['id']}/approve", {"opinion": "e2e t 审核通过（例外转人工）"})
    L = wait_until(lambda: (lambda ls: ls if all(x["status"] == 4 for x in ls.values()) else None)(t_listings(pid_db)),
                   timeout=180, interval=2, what="T listed")
    l1, l2 = L["claude-sonnet-4"], L["gpt-4o"]
    out["listings"] = {k: v["short"] for k, v in L.items()}

    # 5) 授权并开自动跟随；分组 1 倍率接口读到 1.2（公布 1.3）→ source 3 变动、自动跟随降价（created_by 为空、auto_actions 有记录）
    time.sleep(SETTINGS_TTL)   # 等 probe / worker 的设置缓存过期（同步间隔 5 秒、降价稳定 0 秒 / 1 次）
    p = T.patch(f"/api/console/sell/platforms/{pid}", {"sync_consent": True, "sync_mode": "auto"})["platform"]
    check(p["sync_mode"] == "auto" and p["sync_consent_at"] and p["sync_enabled"] is True, f"enable sync {p}")
    v0 = t_versions(l1["id"])
    t_poll_now(pid_db)
    ch = wait_until(lambda: (lambda r: r if r else None)([c for c in t_changes(l1["asset"], t0) if c[1] == "3"]), timeout=120, interval=2,
                    what="source 3 change 1.3 → 1.2")
    check(int(ch[0][2]) == 1_300_000 and int(ch[0][3]) == 1_200_000 and ch[0][4] == "f", f"change {ch[0]}")
    vs = wait_until(lambda: (lambda v: v if len(v) > len(v0) else None)(t_versions(l1["id"])), timeout=120, interval=2, what="auto-follow decrease")
    # 降价与卖家改价同一规则（02 §6.3）：下一个整分钟生效，不公示；等它生效后再往下测涨价
    check(vs[0][1] == "", f"自动跟随降价 created_by 应为空：{vs[0]}")
    lag = float(pg1("SELECT EXTRACT(EPOCH FROM effective_from - created_at) FROM listing_prices WHERE id = %s", vs[0][0])[0])
    check(0 <= lag <= 60, f"自动跟随降价应在下一个整分钟生效（不公示）：effective_from − created_at = {lag}s")
    vs = wait_until(lambda: (lambda v: v if v[0][0] == vs[0][0] and v[0][2] == "false" else None)(t_versions(l1["id"])), timeout=90, interval=2,
                    what="auto-follow decrease effective")
    exp_in = t_target(t_cost(T_BASIS["claude-sonnet-4"]["cost_basis_usd_in_micros"], 1_200_000, fx), mk, fee)
    check(int(vs[0][3]) == exp_in, f"降价后输入价 {vs[0][3]} ≠ {exp_in}")
    aa = int(pg1("SELECT count(*) FROM auto_actions WHERE rule = 'listing_price.upstream_follow' AND object_id = %s AND created_at >= %s",
                 ext_id("lst", l1["id"]), t0)[0])
    check(aa >= 1, "auto_actions 没有 listing_price.upstream_follow")
    check(t_msgs(T, "upstream_cost_change", t0), "卖家没收到上游成本变动（37）")
    cost = T.get(f"/api/console/sell/assets/{assets[1]}/cost")
    check(cost["mult"]["mult_ppm"] == 1_200_000 and cost["mult"]["source"] == "billing_api" and cost["mult"]["sync_state"] == "ok", f"cost {cost['mult']}")
    out["decrease"] = {"change": ch[0][0], "price_in": exp_in}

    # 6) B 先调用分组 1 的挂牌（成为近 7 天买家）、订阅 Webhook；倍率改到 1.3 → 自动涨价（公示）；再改到 1.4 → 撤销重提
    import threading
    hooks = []

    class H(http.server.BaseHTTPRequestHandler):
        def do_POST(self):
            body = self.rfile.read(int(self.headers.get("Content-Length") or 0))
            hooks.append(json.loads(body or b"{}"))
            self.send_response(200)
            self.end_headers()

        def log_message(self, *a):
            pass
    srv = http.server.ThreadingHTTPServer(("127.0.0.1", 0), H)
    threading.Thread(target=srv.serve_forever, daemon=True).start()
    wh = None
    try:
        for w in B.get("/api/console/buy/webhooks")["items"]:
            B.req("DELETE", f"/api/console/buy/webhooks/{w['id']}")
        wh = B.post("/api/console/buy/webhooks", {"url": f"http://127.0.0.1:{srv.server_address[1]}/hook", "events": ["listing.price_raise"], "remark": "e2e t"})
        key = CTX["B_key"]
        rids = []
        for _ in range(2):
            st, body, text, h = gw(key, "POST", "/v1/messages", {"model": f"claude-sonnet-4@{l1['short']}", "max_tokens": 32,
                                                                "messages": [{"role": "user", "content": "你好"}]})
            check(st == 200, f"B 调用 T 的挂牌：{st} {text[:300]}")
            rids.append(h.get("X-ST-Request-Id"))
        j_wait_billed(rids)
        n_v = len(t_versions(l1["id"]))
        t_mock("POST", "/_sub2/state", {"group_id": 1, "resolved": "1.3"})
        t_poll_now(pid_db)
        vs = wait_until(lambda: (lambda v: v if len(v) > n_v and v[0][2] == "true" else None)(t_versions(l1["id"])), timeout=120, interval=2,
                        what="auto-follow raise scheduled")
        check(vs[0][1] == "", f"自动涨价 created_by 应为空：{vs[0]}")
        exp13 = t_target(t_cost(T_BASIS["claude-sonnet-4"]["cost_basis_usd_in_micros"], 1_300_000, fx), mk, fee)
        check(int(vs[0][3]) == exp13, f"涨价输入价 {vs[0][3]} ≠ {exp13}")
        m1 = wait_until(lambda: t_msgs(B, "listing_price_raise", t0, l1["short"]) or None, timeout=60, what="buyer raise message")
        wait_until(lambda: [x for x in hooks if (x.get("data") or {}).get("listing_short_code") == l1["short"]] or None, timeout=60, what="raise webhook 1")
        raise_id = vs[0][0]
        t_mock("POST", "/_sub2/state", {"group_id": 1, "resolved": "1.4"})
        t_poll_now(pid_db)
        exp14 = t_target(t_cost(T_BASIS["claude-sonnet-4"]["cost_basis_usd_in_micros"], 1_400_000, fx), mk, fee)
        vs = wait_until(lambda: (lambda v: v if v[0][0] != raise_id and v[0][2] == "true" and int(v[0][3]) == exp14 else None)(t_versions(l1["id"])),
                        timeout=120, interval=2, what="raise replaced (1.4)")
        wait_until(lambda: len([x for x in hooks if (x.get("data") or {}).get("listing_short_code") == l1["short"]]) >= 2 or None, timeout=60,
                   what="raise webhook 2")
        time.sleep(3)
        m2 = t_msgs(B, "listing_price_raise", t0, l1["short"])
        check(len(m1) == 1 and len(m2) == 1, f"涨价站内信 7 天合并为 1 条：{len(m1)} → {len(m2)}")
        n_hook = len([x for x in hooks if (x.get("data") or {}).get("listing_short_code") == l1["short"]])
        check(n_hook == 2, f"Webhook 每个版本各投递一次：{n_hook}")
        out["raise"] = {"price_in_13": exp13, "price_in_14": exp14, "webhooks": n_hook}
    finally:
        if wh:
            B.req("DELETE", f"/api/console/buy/webhooks/{wh['id']}")
        srv.shutdown()

    # 7) 亏损时暂停：分组 2 倍率 3.0 → 消息 39、挂牌暂停（upstream_cost）；调回 0.15 → 满足恢复条件，滞回期推前后恢复在售
    check(pg1("SELECT count(*) FROM listings WHERE model_code = 'gpt-4o' AND status = 4 AND seller_id <> %s", db_id(T.uid))[0] != "0",
          "gpt-4o 应还有别的卖家在售（暂停的前提）")
    T.patch(f"/api/console/sell/platforms/{pid}", {"pause_on_loss": True})
    t_mock("POST", "/_sub2/state", {"group_id": 2, "resolved": "3.0"})
    t_poll_now(pid_db)
    wait_until(lambda: (lambda x: x if x["status"] == 6 and x["pause_reason"] == "upstream_cost" else None)(t_listings(pid_db)["gpt-4o"]),
               timeout=150, interval=2, what="upstream_cost pause")
    check(t_msgs(T, "upstream_cost_loss", t0), "卖家没收到上游成本高于净收入（39）")
    t_mock("POST", "/_sub2/state", {"group_id": 2, "resolved": "0.15"})
    t_poll_now(pid_db)
    an = wait_until(lambda: (lambda r: r if r and r[-1][3] == "150000" else None)([c for c in t_changes(l2["asset"], t0) if c[1] == "3"]),
                    timeout=120, interval=2, what="change 3.0 → 0.15")
    if an[-1][4] == "t":   # 降幅超过 50%：卖家确认降幅异常
        T.post(f"/api/console/sell/assets/{assets[2]}/cost/ack-anomaly", {"change_id": ext_id("ucc", int(an[-1][0]))})
    wait_until(lambda: pg1("SELECT upstream_resume_ok_at IS NOT NULL FROM listings WHERE id = %s", l2["id"])[0] == "t" or None,
               timeout=120, interval=2, what="resume condition first met")
    pg_exec(f"UPDATE listings SET upstream_resume_ok_at = now() - interval '31 minutes' WHERE id = {l2['id']} AND upstream_resume_ok_at IS NOT NULL")
    wait_until(lambda: (lambda x: x if x["status"] == 4 else None)(t_listings(pid_db)["gpt-4o"]), timeout=120, interval=2, what="upstream_cost resume")
    out["loss_pause"] = {"anomaly": an[-1][4] == "t"}

    # 8) 余额提醒：余额 1 美元、提醒线 5 美元 → 消息 38；之后几轮不再重复
    t_mock("POST", "/_sub2/state", {"balance": "1.0"})
    p = T.patch(f"/api/console/sell/platforms/{pid}", {"balance_alert_usd": "5"})["platform"]
    check(p["balance_alert_usd_nano"] == 5_000_000_000 and p["balance_key_asset_id"] == assets[1], f"balance alert {p}")
    t_poll_now(pid_db)
    wait_until(lambda: pg1("SELECT balance_nano FROM supplier_platforms WHERE id = %s", pid_db)[0] == "1000000000" or None, timeout=60, interval=2,
               what="balance read")
    b1 = wait_until(lambda: t_msgs(T, "upstream_balance_low", t0) or None, timeout=60, interval=2, what="balance low message")
    time.sleep(25)   # 再跑两轮以上 cost_eval（开发环境 10 秒一次）
    b2 = t_msgs(T, "upstream_balance_low", t0)
    check(len(b2) == len(b1), f"余额提醒同一档每天只一条：{len(b1)} → {len(b2)}")
    det = T.get(f"/api/console/sell/platforms/{pid}")
    check(det["balance"]["state"] == "ok" and det["balance"]["usd_nano"] == 1_000_000_000 and det["balance"]["cny_micros"] == 1_000_000, f"balance {det['balance']}")
    out["balance"] = {"messages": len(b2)}

    # 9) 报价表：两个分组同一卖家（seller_fold_key 相同）、group_name 为卖家填写；排除卖家后两个挂牌都不被路由
    q1 = next(q for q in j_quotes("claude-sonnet-4") if q["short_code"] == l1["short"])
    q2 = next(q for q in j_quotes("gpt-4o") if q["short_code"] == l2["short"])
    check(q1["seller_fold_key"] == q2["seller_fold_key"] and q1["group_name"] == names[1] and q2["group_name"] == names[2], f"quotes {q1} / {q2}")
    qa = next((q for q in j_quotes("gpt-4o") if q["short_code"] == CTX["listings"]["gpt-4o"]["short_code"]), None)
    check(qa and qa["seller_fold_key"] != q1["seller_fold_key"] and qa.get("group_name") is None, f"卖家 A 的挂牌不同折叠键、无分组名：{qa}")
    k = B.post("/api/console/buy/keys", {"name": "e2e t 排除卖家", "disclosure_ack": True})
    xkey, xkid = k.get("secret") or (k.get("key") or {}).get("secret"), k.get("id") or (k.get("key") or {}).get("id")
    try:
        B.put(f"/api/console/buy/keys/{xkid}/route-prefs", {"exclude_sellers": [l1["short"]]})
        rids = []
        for model, path in (("gpt-4o", "/v1/chat/completions"), ("claude-sonnet-4", "/v1/messages")) * 3:
            body = {"model": model, "max_tokens": 16, "messages": [{"role": "user", "content": "hi"}]}
            st, _, text, h = gw(xkey, "POST", path, body)
            check(st == 200, f"排除卖家后 {model} 应路由到其他卖家：{st} {text[:200]}")
            rids.append(h.get("X-ST-Request-Id"))
        j_wait_billed(rids)
        used = {int(r[0]) for r in pg("SELECT DISTINCT listing_id FROM usage_records WHERE litellm_call_id IN (" + ",".join("'" + r + "'" for r in rids) + ")")}
        check(not (used & {l1["id"], l2["id"]}), f"排除卖家后仍路由到 T 的分组挂牌：{used}")
    finally:
        B.req("DELETE", f"/api/console/buy/keys/{xkid}")
    out["fold"] = {"key": q1["seller_fold_key"]}

    # 10) 方式 A：不含 -g 的 Key（模拟非 Sub2API）→ 倍率接口 404 → sync_state = unsupported
    ga = T.post(f"/api/console/sell/platforms/{pid}/groups", {"groups": [{"name": "普通分组" + secrets.token_hex(1), "api_key": "sk-mock-" + secrets.token_hex(12),
                                                                         "protocol": "openai", "mult": "1"}]})
    g3 = ga["groups"][0]
    check(g3["ok"] and g3["asset_id"], f"方式 A {ga}")
    pv = wait_until(lambda: (lambda p: p if p["pending_n"] == 0 else None)(T.get(f"/api/console/sell/platforms/{pid}/import-preview")),
                    timeout=180, interval=2, what="method A preview")
    g3p = next(g for g in pv["groups"] if g["asset_id"] == g3["asset_id"])
    check(g3p["task_status"] == "done", f"method A discovery {g3p}")
    # 与 b 同样把 mock-gpt-4o 挂成 gpt-4.1（不与分组 2 的 gpt-4o 重复；gpt-4.1 没填成本基准价，按固定价）
    sb = T.post(f"/api/console/sell/platforms/{pid}/submit", {"accept_terms": True, "terms_version": "e2e-1", "groups": [{"asset_id": g3["asset_id"],
                "listings": [{"model_code": "gpt-4.1", "upstream_model": "mock-gpt-4o", **E500_PRICE}]}]})
    check(sb["groups"][0]["ok"], f"method A submit {sb}")
    t_poll_now(pid_db)
    wait_until(lambda: pg1("SELECT sync_state FROM assets WHERE id = %s", db_id(g3["asset_id"]))[0] == "3" or None, timeout=120, interval=2,
               what="sync_state unsupported")
    c3 = T.get(f"/api/console/sell/assets/{g3['asset_id']}/cost")
    check(c3["mult"]["sync_state"] == "unsupported" and c3["mult"]["mult_ppm"] == 1_000_000 and c3["mult"]["source"] in ("published", "seller"),
          f"method A cost {c3['mult']}")

    # 访问令牌与分组 Key 原文不得出现在 api / worker / probe 日志里
    time.sleep(2)
    leaks = t_scan_files(logs0, [token.encode(), T_KEY_MARK])
    check(not leaks, "访问令牌或分组 Key 出现在日志里：" + "；".join(f"{n} @ {c}" for n, c in leaks[:3]))
    t_mock("POST", "/_sub2/reset")
    return out


# 独立于 a～t 的双供应商演示。只走产品接口写入，账务用只读 SQL 交叉检查。
COMPARE_PROMPT = "请用两句话说明，为什么同一个模型会有不同报价？"
COMPARE_OFFERS = (
    ("云帆模型服务", GPT_PRICE),
    ("远山推理服务", {"price_in_micros_per_m": 12_000_000, "price_out_micros_per_m": 38_000_000}),
)


def compare_preflight():
    check(ENV.get("ST_ENV") == "dev" and os.environ.get("ST_ENV", "dev") == "dev", "比价演示只允许 ST_ENV=dev")
    for name, scheme in (("E2E_API", "http"), ("ST_DB_URL", "postgres"), ("ST_REDIS_URL", "redis"),
                         ("ST_ENGINE_BASE_URL", "http"), ("ST_ENGINE_SPENDLOG_DSN", "postgres"),
                         ("ST_EGRESS_UPSTREAM_PROXY", "http")):
        url = API if name == "E2E_API" else ENV.get(name, "")
        u = urllib.parse.urlsplit(url)
        check(u.scheme == scheme and u.hostname in ("localhost", "127.0.0.1", "::1")
              and u.query in ("", "sslmode=disable") and os.environ.get(name, url) == url,
              f"{name} 必须使用本地开发配置")
    check(all(e.get("ST_MODERATION_PROVIDER", "") in ("", "fake") for e in (os.environ, ENV)),
          "本地演示仅使用模拟内容检查")


def compare_user(slot, nickname):
    # 各角色有独立的开发测试号，重跑时保留同一身份及账单。号码冲突时不接管其他用户。
    phone = f"1990000{slot:04d}"
    existing = pg1("SELECT id, nickname FROM users WHERE phone = %s", phone)
    if existing:
        check(existing[1] == nickname, f"{nickname} 的演示号码已被占用，请使用独立新库")
        user = o_login(phone, f"compare-{slot}")
        user.uid = user.get("/api/console/me")["id"]
        check(db_id(user.uid) == int(existing[0]), "本地 API 与演示库的账号不一致")
        user.phone = phone
    else:
        user = register(phone)
        user.patch("/api/console/account", {"nickname": nickname})
    return user


def compare_listing(seller, adm, name, price):
    if not seller.get("/api/console/account/kyc").get("can_sell"):
        if "agreements" not in CTX:
            CTX["agreements"] = seller.get("/api/agreements/current")
        open_seller(seller, adm)
    offers = my_listings(seller)
    if not offers:
        quick_list(seller, "openai", [{"model_code": "gpt-4o", "upstream_model": "mock-gpt-4o", **price}], name)
        offers = my_listings(seller)
    check(len(offers) == 1 and offers[0]["model_code"] == "gpt-4o", f"{name} 应有唯一的 gpt-4o 挂牌")
    offer = offers[0]
    check(offer["status"] in ("verifying", "pending_review", "listed"), f"{name} 的挂牌状态为 {offer['status']}，不重复上架")
    target = pg1("SELECT a.base_url, l.upstream_model FROM assets a JOIN listings l ON l.asset_id = a.id "
                 "WHERE l.id = %s AND l.seller_id = %s AND a.pending_base_url IS NULL", db_id(offer["id"]), db_id(seller.uid))
    check(target == [MOCK_IN_DOCKER, "mock-gpt-4o"], f"{name} 的挂牌未指向模拟上游")
    if offer["status"] != "listed":
        listed, _ = wait_listings_listed(seller, adm, [offer["id"]], name)
        offer = listed[0]
    quote = wait_until(lambda: next((q for q in j_quotes("gpt-4o") if q["short_code"] == offer["short_code"]), None),
                       timeout=90, interval=2, what=f"{name} 出现在市场报价")
    check(quote["seller_name"] == name and all(quote[k] == v for k, v in price.items()), f"{name} 的市场报价与预期不同")
    return offer


def compare_receipt(buyer, ref):
    # ref 是用户追踪号，不具备网关幂等语义。所有已扣费明细与卖家分账必须一一对应。
    rows = pg("""
        SELECT COALESCE(u.base_request_id, u.litellm_call_id), u.listing_id, u.seller_id, u.buyer_cost,
               u.platform_fee, u.seller_income, u.fee_rate_ppm, e.seller_id, e.gross_amount, e.platform_fee, e.seller_income
          FROM usage_records u
          LEFT JOIN settlement_entries e ON e.usage_record_id = u.id AND e.reverses_entry_id IS NULL
         WHERE u.user_id = %s AND u.client_request_id = %s AND u.usage_tag = 'playground' AND u.billing_state = 1
    """, db_id(buyer.uid), ref)
    check(len(rows) <= 1, f"{ref} 出现重复扣款或分账")
    return rows[0] if rows else None


def compare_call(buyer, offer, ref):
    receipt = compare_receipt(buyer, ref)
    if receipt:
        return receipt
    # 发出请求后即使断网或进程退出，下一次也先查账，不能盲目重发。
    pending = os.path.join(RUN_DIR, ref + ".pending")
    if os.path.exists(pending):
        return wait_until(lambda: compare_receipt(buyer, ref), timeout=60, what=f"{ref} 上次请求的结果未确认，未重复调用")
    with open(pending, "x") as f:
        f.write(offer["short_code"])
    code, raw = buyer.req("POST", "/api/console/playground/chat", {
        "model": "gpt-4o@" + offer["short_code"], "messages": [{"role": "user", "content": COMPARE_PROMPT}],
        "max_tokens": 64, "ref": ref,
    }, headers={"Accept": "text/event-stream"}, raw=True, timeout=120)
    events = sse_events(raw)
    check(code == 200 and events and events[-1][0] == "done" and any(e == "delta" for e, _ in events),
          f"{ref} 在线体验未成功，HTTP {code}，请检查本地服务与引擎")
    receipt = wait_until(lambda: compare_receipt(buyer, ref), timeout=90, what=f"{ref} 入账")
    check(events[-1][1]["request_id"] == receipt[0], "返回的请求 ID 与账单不同")
    os.remove(pending)
    return receipt


def compare_bill(buyer, seller, offer, name, price):
    ref = "pg-compare-" + seller.uid
    row = compare_call(buyer, offer, ref)
    rid, listing, owner, gross, fee, income, ppm, *entry = row
    bill = buyer.get("/api/console/buy/logs/" + urllib.parse.quote(rid, safe=""))
    check(bill["request_id"] == rid and bill["model_code"] == "gpt-4o" and bill["listing_id"] == offer["id"]
          and bill["seller_id"] == seller.uid and int(listing) == db_id(offer["id"]) and int(owner) == db_id(seller.uid),
          f"{name} 请求未命中指定挂牌")
    usage = {"in": bill["input_tokens"], "out": bill["output_tokens"], "cr": bill["cache_read_tokens"], "cw": bill["cache_write_tokens"]}
    check(usage == {"in": 7, "out": 20, "cr": 0, "cw": 0}, f"{name} 模拟用量异常 {usage}")
    cost = cost_of(usage, price)
    service = half_up_div(cost * int(ppm), 1_000_000)
    check(bill["cost_micros"] == bill["paid_by_cash_micros"] == int(gross) == cost
          and int(fee) == service and int(income) == cost - service
          and entry == [owner, gross, fee, income], f"{name} 买家实付、卖家收入和平台服务费不一致")
    print(f"{name}  gpt-4o@{offer['short_code']}  {rid}  实付 ¥{cost/1e6:.6f}  应结 ¥{int(income)/1e6:.6f}  服务费 ¥{service/1e6:.6f}")
    return {"seller": name, "short_code": offer["short_code"], "request_id": rid, "usage": usage, "price": price,
            "buyer_cost_micros": cost, "seller_income_micros": int(income), "platform_fee_micros": service}


def compare():
    import fcntl
    compare_preflight()
    os.makedirs(RUN_DIR, exist_ok=True)
    os.makedirs(LOG_DIR, exist_ok=True)
    with open(os.path.join(RUN_DIR, "compare.lock"), "a") as lock:
        fcntl.flock(lock, fcntl.LOCK_EX)
        adm = admin_login()
        buyer = compare_user(1, "比价演示买家")
        if not pg1("SELECT 1 FROM recharge_orders WHERE user_id = %s", db_id(buyer.uid)):
            recharge(buyer, 100_000_000)
        wait_until(lambda: buyer.get("/api/console/me").get("engine_ready"), timeout=90, what="买家引擎同步")
        if not buyer.get("/api/console/playground/key").get("key"):
            buyer.post("/api/console/playground/key", {"disclosure_ack": True})
        ensure_baseline(adm, "gpt-4o", "chatcmpl-")
        print(f"买家 {buyer.phone}   同题比价 · {COMPARE_PROMPT}", flush=True)
        bills = []
        for slot, (name, price) in enumerate(COMPARE_OFFERS, 2):
            seller = compare_user(slot, name)
            print(f"准备 {name} {seller.phone} 的模拟报价…", flush=True)
            offer = compare_listing(seller, adm, name, price)
            bills.append(compare_bill(buyer, seller, offer, name, price))
        diff = bills[0]["buyer_cost_micros"] - bills[1]["buyer_cost_micros"]
        check(bills[0]["request_id"] != bills[1]["request_id"] and diff == 26, "两条线路应各有一笔请求，相差 26 微元")
        with open(os.path.join(LOG_DIR, "compare-result.json"), "w", encoding="utf-8") as f:
            json.dump({"prompt": COMPARE_PROMPT, "bills": bills, "difference_micros": diff}, f, ensure_ascii=False, indent=2)
        print(f"PASS 同题比价与对账 · 远山少付 ¥{diff/1e6:.6f} · server/var/log/compare-result.json")


STEPS = [step_a, step_b, step_c, step_d, step_e, step_f, step_g, step_h, step_i, step_j, step_k, step_l, step_m, step_n, step_o, step_p, step_q, step_r, step_s, step_t]


def run(only=None):
    global T_RUN
    T_RUN = T_RUN or time.time()
    ok = True
    if only:
        only = ["step_" + x if not x.startswith("step_") else x for x in only]   # run k l 与 run step_k step_l 等价
        if {"step_k", "step_l", "step_m", "step_n", "step_o", "step_p", "step_q", "step_r", "step_s", "step_t"} & set(only) and not {"step_a", "step_b", "step_c"} & set(only):
            only = ["step_a", "step_b", "step_c"] + only   # k～t 要用 a～c 准备的卖家 A、挂牌和买家 B 的 Key
    try:
        for fn in STEPS:
            if only and fn.__name__ not in only:
                continue
            if not fn():
                ok = False
                if not os.environ.get("E2E_CONTINUE"):
                    break
    finally:
        for fn in reversed(CTX.get("cleanups", [])):
            try:
                fn()
            except Exception as e:
                print(f"cleanup failed: {e}")
    os.makedirs(LOG_DIR, exist_ok=True)
    with open(os.path.join(LOG_DIR, "e2e-result.json"), "w") as f:
        json.dump(RESULTS, f, ensure_ascii=False, indent=1)
    print("\n==== SUMMARY")
    for r in RESULTS:
        print(("PASS " if r["ok"] else "FAIL ") + r["step"] + ("" if r["ok"] else "  -> " + r["error"][:300]))
    return ok


if __name__ == "__main__":
    cmd = sys.argv[1] if len(sys.argv) > 1 else "run"
    if cmd == "up":
        up(skip_tests="--test" not in sys.argv)
    elif cmd == "down":
        down()
    elif cmd == "compare":
        compare()
    elif cmd == "run":
        sys.exit(0 if run(sys.argv[2:] or None) else 1)
    elif cmd == "all":
        up(skip_tests="--test" not in sys.argv)
        try:
            ok = run()
        finally:
            down()
        sys.exit(0 if ok else 1)
    else:
        print(__doc__)
        sys.exit(2)
