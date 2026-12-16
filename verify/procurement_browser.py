"""Run the five-role browser drill against a disposable local SpeedToken installation."""

import argparse
import base64
from contextlib import ExitStack
import json
import os
from pathlib import Path
import secrets
import shutil
import socket
import subprocess
import tempfile
import time

ROOT = Path(__file__).resolve().parents[1]

# Seed the prerequisites only. Creating an order and every subsequent transition use the UI.
FIXTURE = r"""
BEGIN;
INSERT INTO users (id, phone, nickname, kyc_type, can_sell)
VALUES (71001, '13900000001', '云帆模型服务', 2, true),
       (71002, '13900000002', '平台自营', 2, true);
INSERT INTO wallets (user_id) VALUES (71001), (71002) ON CONFLICT DO NOTHING;
INSERT INTO seller_profiles (user_id, status, is_self_operated)
VALUES (71001, 2, false), (71002, 2, true);
INSERT INTO payout_accounts (id,user_id,holder_name,account_no_enc,account_no_tail,
  account_no_hash,bank_name,account_kind,status,verified_at,is_default)
VALUES (71003,71001,'云帆演示有限公司','\x00','8888','sample','演示银行',1,2,now(),true);
INSERT INTO assets (id,seller_id,name,base_url,base_host,api_key_cipher,dek_wrapped,kek_version,api_key_fingerprint)
VALUES (71004,71001,'云帆标准线路','https://relay.example/v1','relay.example','\x00','\x00','v1','sample');
INSERT INTO listings (id,asset_id,seller_id,model_code,upstream_model,protocol,source_tag,
  short_code,status,verify_status,rpm_limit,tpm_limit,engine_state)
VALUES (71005,71004,71001,'deepseek-chat','deepseek-chat',1,2,'demo01',4,1,100,1000000,2);
INSERT INTO listing_prices (id,listing_id,price_in,price_out,price_cache_read,price_cache_write,effective_from)
VALUES (71006,71005,1800000,7200000,500000,1800000,now()-interval '7 days');
UPDATE listings SET current_price_id=71006 WHERE id=71005;
UPDATE system_settings SET value='false' WHERE key IN ('approval_single_admin','po_deposit_relay');
UPDATE system_settings SET value='500000000' WHERE key='po_review_threshold';
UPDATE system_settings SET value='100000000' WHERE key='po_payment_review_threshold';
COMMIT;
"""

CHECKS = """
SELECT json_build_object(
  'orders', (SELECT count(*) FROM purchase_orders),
  'closed', (SELECT count(*) FROM purchase_orders WHERE status=9),
  'paid', (SELECT sum(prepay_paid) FROM purchase_orders),
  'refunded', (SELECT sum(refunded) FROM purchase_orders),
  'balance', (SELECT sum(prepay_balance) FROM purchase_orders),
  'postings', (SELECT count(*) FROM po_ledger WHERE kind IN (1,6)),
  'net', (SELECT sum(amount) FROM po_ledger),
  'dual_reviews', (SELECT count(*) FROM po_payments p
     JOIN staff a ON a.id=p.registered_by JOIN staff b ON b.id=p.reviewed_by
     WHERE p.status=4 AND a.username='fin_a' AND b.username='fin_b' AND p.voucher_key IS NOT NULL),
  'returned', (SELECT count(*) FROM audit_logs WHERE action='purchase_order.return'),
  'submissions', (SELECT count(*) FROM audit_logs WHERE action='purchase_order.submit'),
  'payment_reviews', (SELECT count(*) FROM audit_logs WHERE action='po_payment.review')
);
"""
EXPECTED = dict(orders=1, closed=1, paid=700000000, refunded=700000000, balance=0,
                postings=3, net=0, dual_reviews=3, returned=2, submissions=3, payment_reviews=4)


def free_port():
    with socket.socket() as s:
        s.bind(("127.0.0.1", 0))
        return s.getsockname()[1]


def wait_for(port, proc):
    for _ in range(200):
        if proc.poll() is not None:
            raise RuntimeError("本地服务提前退出")
        try:
            with socket.create_connection(("127.0.0.1", port), timeout=0.2):
                return
        except OSError:
            time.sleep(0.1)
    raise RuntimeError("等待本地服务启动超时")


def stop(proc):
    if proc.poll() is None:
        proc.terminate()
        try:
            proc.wait(timeout=8)
        except subprocess.TimeoutExpired:
            proc.kill()
            proc.wait()


def start_redis(stack, tmp):
    if shutil.which("redis-server"):
        port = free_port()
        proc = subprocess.Popen(["redis-server", "--bind", "127.0.0.1", "--port", str(port),
                                 "--dir", str(tmp), "--save", "", "--appendonly", "no"],
                                stdout=subprocess.DEVNULL)
        stack.callback(stop, proc)
        wait_for(port, proc)
        return port
    cid = subprocess.check_output(["docker", "run", "--rm", "-d", "-p", "127.0.0.1::6379",
                                   "redis:7.4-alpine"], text=True).strip()
    stack.callback(subprocess.run, ["docker", "stop", cid], stdout=subprocess.DEVNULL, check=True)
    address = subprocess.check_output(["docker", "port", cid, "6379/tcp"], text=True)
    return int(address.strip().rsplit(":", 1)[1])


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--binary", type=Path, default=ROOT / "server/bin/speedtoken")
    parser.add_argument("--dist", type=Path, default=ROOT / "web/dist")
    parser.add_argument("--out", type=Path, help="将演练截图和核账结果写入新目录")
    args = parser.parse_args()
    if not args.binary.is_file() or not (args.dist / "index.html").is_file():
        parser.error("请先在仓库根目录运行 make build")
    if args.out:
        args.out.mkdir(mode=0o700, parents=True, exist_ok=False)
    with ExitStack() as stack:
        tmp = Path(stack.enter_context(tempfile.TemporaryDirectory(prefix="st-po-", dir="/tmp")))
        data = tmp / "pg"
        # Keep all PG commands on our private socket, including cleanup.
        pg = {k: v for k, v in os.environ.items() if not k.startswith(("PG", "ST_"))}
        pg.update(PGUSER="po_demo", PGDATABASE="postgres", PGHOST=str(tmp), PGPORT="15486")
        def run(*cmd, stdin=None, env=pg):
            return subprocess.run(cmd, env=env, check=True, cwd=tmp, input=stdin, text=True,
                                  stdout=subprocess.PIPE).stdout
        run("initdb", "-D", data, "-U", "po_demo", "-A", "trust", "-E", "UTF8", "--locale=C")
        run("pg_ctl", "-D", data, "-l", tmp / "postgres.log", "-o",
            f"-h '' -k {tmp} -p 15486 -c fsync=off", "-w", "start")
        stack.callback(run, "pg_ctl", "-D", data, "-m", "fast", "-w", "stop")
        redis = start_redis(stack, tmp)
        port = free_port()
        def random_password():
            return "Local-5" + secrets.token_hex(12)
        staff = {name: random_password() for name in ("admin", "ops", "fin_a", "fin_b")}
        sms = str(100000 + secrets.randbelow(900000))
        env = dict(pg, ST_ENV="test", ST_ENV_FILE=str(tmp / "empty.env"),
                   ST_DB_URL=f"postgres://po_demo@/postgres?host={tmp}&port=15486&sslmode=disable",
                   ST_REDIS_URL=f"redis://127.0.0.1:{redis}/0", ST_HTTP_ADDR=f"127.0.0.1:{port}",
                   ST_HASH_PEPPER=secrets.token_hex(32), ST_FILE_DIR=str(tmp / "files"),
                   ST_MASTER_KEY=base64.b64encode(secrets.token_bytes(32)).decode(),
                   ST_DEV_SMS_CODE=sms, ST_DEV_SKIP_TOTP="1", ST_COOKIE_SECURE="false",
                   ST_SEED_ADMIN_PASSWORD=staff["admin"], ST_ENGINE_BASE_URL="http://127.0.0.1:1")
        binary = args.binary.resolve()
        run(binary, "migrate", env=env)
        run(binary, "seed", env=env)
        for name, label in (("ops", "采购运营"), ("fin_a", "财务甲"), ("fin_b", "财务乙")):
            run(binary, "admin-create", "--role", "ops" if name == "ops" else "finance",
                "--username", name, "--display-name", label, stdin=staff[name]+"\n", env=env)
        def sql(statement):
            return run("psql", "-XAtq", "-v", "ON_ERROR_STOP=1", stdin=statement)
        sql(FIXTURE)
        log = stack.enter_context((tmp / "api.log").open("w"))
        proc = subprocess.Popen([binary, "api"], cwd=tmp, env=env, stdout=log, stderr=log)
        stack.callback(stop, proc)
        wait_for(port, proc)
        output = args.out.resolve() if args.out else tmp
        payload = dict(port=port, dist=str(args.dist.resolve()), out=str(output), staff=staff,
                       sms=sms, voucher=str(tmp / "sample-receipt.png"))
        subprocess.run(["node", ROOT / "verify/procurement-browser.cjs"], check=True,
                       input=json.dumps(payload), text=True, env=pg, cwd=ROOT)
        report = json.loads(sql(CHECKS))
        if report != EXPECTED:
            raise RuntimeError(f"台账或操作记录与预期不符 {report}")
        (output / "ledger.json").write_text(json.dumps(report, indent=2)+"\n", encoding="utf-8")
        print("PASS", report)


if __name__ == "__main__":
    main()
