"""双供应商演示的离线回归。运行 python3 -I verify/test_compare.py，无需启动服务。"""
import contextlib
import importlib.util
import io
import json
import os
from pathlib import Path
import tempfile
import unittest
from unittest.mock import Mock, mock_open, patch


def load_script(env):
    # 只读取仓库模板，导入 e2e 时不接触本地 .env。
    here = Path(__file__).resolve().parent
    spec = importlib.util.spec_from_file_location("compare_e2e", here / "e2e.py")
    script = importlib.util.module_from_spec(spec)
    template = (here.parent / "server/.env.example").read_text(encoding="utf-8")
    with patch.dict(os.environ, env, clear=True), patch("builtins.open", mock_open(read_data=template)):
        spec.loader.exec_module(script)
    return script


demo = load_script({})


class CompareTest(unittest.TestCase):
    def setUp(self):
        temp = tempfile.TemporaryDirectory()
        self.addCleanup(temp.cleanup)
        self.root = Path(temp.name)
        for p in (patch.multiple(demo, LOG_DIR=temp.name, RUN_DIR=temp.name), patch.dict(os.environ, {}, clear=True)):
            p.start()
            self.addCleanup(p.stop)

    def test_engine_startup(self):
        ready = contextlib.nullcontext(Mock(status=200))
        busy = demo.urllib.error.HTTPError(demo.ENGINE, 503, "loading", {}, None)
        with patch.object(demo.urllib.request, "urlopen", side_effect=[ConnectionResetError(), busy, ready]) as fetch, \
                patch.object(demo.time, "sleep") as wait:
            demo.wait_engine()
            self.assertEqual(wait.call_count, 2)
            self.assertEqual(fetch.call_count, 3)
            for call in fetch.call_args_list:
                self.assertEqual(call.args, (demo.ENGINE + "/health/liveliness",))

    def test_engine_startup_limits(self):
        with patch.object(demo.urllib.request, "urlopen", side_effect=ConnectionRefusedError()):
            with self.assertRaisesRegex(SystemExit, "LiteLLM"):
                demo.wait_engine(timeout=0)
        error = demo.urllib.error.HTTPError(demo.ENGINE, 403, "denied", {}, None)
        with patch.object(demo.urllib.request, "urlopen", side_effect=error) as fetch:
            with self.assertRaises(demo.urllib.error.HTTPError):
                demo.wait_engine()
            fetch.assert_called_once()

    def test_compose_names(self):
        custom = load_script({"COMPOSE_PROJECT_NAME": "demo02"})
        self.assertEqual(demo.EGRESS_CONTAINER, "speedtoken-egress-1")
        self.assertEqual(custom.CS_DOCKER_LOGS, ("demo02-litellm-1", "demo02-egress-1"))
        self.assertEqual(custom.CS_DB_CONTAINERS["ST_DB_URL"][0], "demo02-biz-db-1")
        self.assertEqual(custom.CS_DB_CONTAINERS["ST_ENGINE_SPENDLOG_DSN"][0], "demo02-litellm-db-1")

    def test_only_local_simulators(self):
        demo.compare_preflight()
        for key, bad in [("ST_ENV", "prod"), ("ST_MODERATION_PROVIDER", "external"),
                         ("ST_DB_URL", "postgres://db.invalid/test"), ("ST_ENGINE_BASE_URL", "http://localhost.invalid")]:
            with self.subTest(key=key), patch.dict(demo.ENV, {key: bad}), self.assertRaises(AssertionError):
                demo.compare_preflight()
        with patch.object(demo, "API", "https://example.invalid"), self.assertRaises(AssertionError):
            demo.compare_preflight()
        client = Mock()
        client.post.return_value = {"order_no": "demo", "pay_url": "https://example.invalid/api/dev/mockpay/demo"}
        with self.assertRaises(AssertionError):
            demo.recharge(client, 100_000_000)
        client.req.assert_not_called()

    def test_foreign_account_is_left_alone(self):
        with patch.object(demo, "pg1", return_value=["100", "other"]), patch.object(demo, "o_login") as login:
            with self.assertRaises(AssertionError):
                demo.compare_user(1, "比价演示买家")
            login.assert_not_called()

    def test_listing_reuse_and_source(self):
        seller = Mock(uid="usr_2")
        seller.get.return_value = {"can_sell": True}
        name, price = demo.COMPARE_OFFERS[0]
        offer = {"id": "lst_3", "short_code": "abc", "status": "listed", "model_code": "gpt-4o"}
        target = [demo.MOCK_IN_DOCKER, "mock-gpt-4o"]
        with patch.object(demo, "quick_list") as create, patch.object(demo, "pg1", return_value=target) as lookup, \
                patch.object(demo, "my_listings", side_effect=[[], [offer], [offer], [offer]]), \
                patch.object(demo, "j_quotes", return_value=[{"short_code": "abc", "seller_name": name, **price}]):
            for _ in range(2):
                self.assertEqual(demo.compare_listing(seller, None, name, price), offer)
            lookup.return_value = ["https://example.invalid", "mock-gpt-4o"]
            with self.assertRaises(AssertionError):
                demo.compare_listing(seller, None, name, price)
            create.assert_called_once()

    def test_two_runs_match_and_submit_once_per_seller(self):
        buyer = Mock(uid="usr_1")
        sellers = [Mock(uid=f"usr_{n}") for n in (2, 3)]
        offers = [{"id": "lst_4", "short_code": "cloud"}, {"id": "lst_5", "short_code": "mountain"}]
        receipts, logs = {}, {}

        def send(method, path, body, **kw):
            self.assertEqual((method, path), ("POST", "/api/console/playground/chat"))
            self.assertEqual(body["messages"], [{"role": "user", "content": demo.COMPARE_PROMPT}])
            idx = ["gpt-4o@cloud", "gpt-4o@mountain"].index(body["model"])
            rid = f"req_{idx}"
            cost, fee, income = [("870", "70", "800"), ("844", "68", "776")][idx]
            owner = str(2 + idx)
            receipts[body["ref"]] = [rid, str(4 + idx), owner, cost, fee, income, "80000", owner, cost, fee, income]
            logs[rid] = {"input_tokens": 7, "output_tokens": 20, "cache_read_tokens": 0, "cache_write_tokens": 0,
                         "request_id": rid, "model_code": "gpt-4o", "listing_id": offers[idx]["id"], "seller_id": sellers[idx].uid,
                         "cost_micros": int(cost), "paid_by_cash_micros": int(cost)}
            return 200, 'event: delta\ndata: {"c":"ok"}\n\nevent: done\ndata: ' + json.dumps({"request_id": rid}) + '\n\n'

        def get(path):
            if path == "/api/console/me":
                return {"engine_ready": True}
            if path == "/api/console/playground/key":
                return {"key": {"ready": True}}
            return logs[path.split("/")[-1]]

        buyer.req.side_effect = send
        buyer.get.side_effect = get
        with contextlib.redirect_stdout(io.StringIO()), patch.object(demo, "admin_login"), patch.object(demo, "ensure_baseline"), \
                patch.object(demo, "compare_user", side_effect=[buyer, *sellers] * 2), patch.object(demo, "recharge") as recharge, \
                patch.object(demo, "pg1", side_effect=[None, ["1"]]), patch.object(demo, "compare_listing", side_effect=offers * 2), \
                patch.object(demo, "compare_receipt", side_effect=lambda b, ref: receipts.get(ref)):
            report = self.root / "compare-result.json"
            demo.compare()
            original = report.read_bytes()
            demo.compare()
            self.assertEqual(report.read_bytes(), original)
            self.assertEqual(json.loads(original)["difference_micros"], 26)
            self.assertEqual(buyer.req.call_count, 2)
            recharge.assert_called_once()
            receipts["pg-compare-usr_2"][-1] = "799"
            with self.assertRaisesRegex(AssertionError, "收入"):
                demo.compare_bill(buyer, sellers[0], offers[0], *demo.COMPARE_OFFERS[0])

    def test_duplicate_entries_stop_the_run(self):
        with patch.object(demo, "pg", return_value=[["req_1"], ["req_1"]]), self.assertRaisesRegex(AssertionError, "重复"):
            demo.compare_receipt(Mock(uid="usr_1"), "pg-compare-usr_2")

    def test_unknown_outcome_waits_instead_of_resending(self):
        buyer = Mock()
        buyer.req.side_effect = TimeoutError()
        with patch.object(demo, "compare_receipt", side_effect=[None, None, ["req_1"]]):
            with self.assertRaises(TimeoutError):
                demo.compare_call(buyer, {"short_code": "cloud"}, "pg-demo")
            self.assertEqual(demo.compare_call(buyer, {"short_code": "cloud"}, "pg-demo"), ["req_1"])
            buyer.req.assert_called_once()


if __name__ == "__main__":
    unittest.main()
