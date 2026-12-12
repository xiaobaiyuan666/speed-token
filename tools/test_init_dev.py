"""初始化测试仅读取仓库的配置模板，所有写入都在独立临时目录。"""

import base64
import importlib.util
import os
from pathlib import Path
import shutil
import stat
import tempfile
import unittest
from unittest.mock import patch
from urllib.parse import urlsplit

ROOT = Path(__file__).resolve().parents[1]
spec = importlib.util.spec_from_file_location("init_dev", ROOT / "tools/init_dev.py")
init_dev = importlib.util.module_from_spec(spec)
spec.loader.exec_module(init_dev)


def read_env(path):
    return dict(line.split("=", 1) for line in path.read_text(encoding="utf-8").splitlines()
                if line.strip() and not line.startswith("#"))


class InitDevTest(unittest.TestCase):
    def setUp(self):
        temp = tempfile.TemporaryDirectory()
        self.addCleanup(temp.cleanup)
        self.root = Path(temp.name)
        for directory in ("deploy", "server"):
            (self.root / directory).mkdir()
            shutil.copy(ROOT / directory / ".env.example", self.root / directory)
        self.deploy = self.root / "deploy/.env"
        self.server = self.root / "server/.env"
        # 不依赖 Go 编译缓存。密钥对本身的加解密在服务端测试中验证。
        stub = patch.object(init_dev.subprocess, "run")
        self.run_go = stub.start()
        self.addCleanup(stub.stop)
        self.run_go.return_value.stdout = (
            "# keygen\nST_EGRESS_SEAL_KEYS=test:private=\nST_EGRESS_SEAL_PUBLIC=test:public=\n"
        )

    def test_matching_private_files(self):
        init_dev.initialize(self.root)
        for path in (self.deploy, self.server):
            self.assertEqual(stat.S_IMODE(path.stat().st_mode), 0o600)
            self.assertNotIn("<", "".join(read_env(path).values()))
        deploy, server = read_env(self.deploy), read_env(self.server)
        self.assertEqual(urlsplit(server["ST_DB_URL"]).password, deploy["BIZ_DB_PASSWORD"])
        self.assertEqual(urlsplit(server["ST_ENGINE_SPENDLOG_DSN"]).password, deploy["LITELLM_DB_PASSWORD"])
        self.assertNotEqual(deploy["BIZ_DB_PASSWORD"], deploy["LITELLM_DB_PASSWORD"])
        self.assertTrue(deploy["LITELLM_MASTER_KEY"].startswith("sk-"))
        self.assertEqual(server["ST_ENGINE_MASTER_KEY"], deploy["LITELLM_MASTER_KEY"])
        self.assertEqual(server["ST_ENGINE_CALLBACK_TOKEN"], deploy["ST_GATEWAY_SECRET"])
        self.assertEqual(len(base64.b64decode(server["ST_MASTER_KEY"], validate=True)), 32)
        self.assertGreaterEqual(len(server["ST_HASH_PEPPER"]), 16)
        self.assertEqual(deploy["ST_EGRESS_SEAL_KEYS"], "test:private=")
        self.assertEqual(server["ST_EGRESS_SEAL_PUBLIC"], "test:public=")
        self.assertNotIn("ST_EGRESS_SEAL_KEYS", server)
        self.assertRegex(server["ST_DEV_SMS_CODE"], r"^\d{6}$")
        self.assertGreaterEqual(len(server["ST_SEED_ADMIN_PASSWORD"]), 16)
        with self.assertRaises(FileExistsError):
            init_dev.initialize(self.root)
        self.assertEqual((read_env(self.deploy), read_env(self.server)), (deploy, server))

    def test_existing_second_file_and_broken_symlink(self):
        self.server.write_bytes(b"keep")
        with self.assertRaises(FileExistsError):
            init_dev.initialize(self.root)
        self.assertEqual(self.server.read_bytes(), b"keep")
        self.assertFalse(self.deploy.exists())
        self.server.unlink()
        self.deploy.symlink_to(self.server)
        with self.assertRaises(FileExistsError):
            init_dev.initialize(self.root)
        self.assertTrue(self.deploy.is_symlink())
        self.assertFalse(self.server.exists())
        self.run_go.assert_not_called()

    def test_concurrent_creator_keeps_its_file(self):
        original = os.open

        def race(path, flags, mode):
            if path == self.server:
                self.server.write_bytes(b"keep")
            return original(path, flags, mode)

        with patch.object(os, "open", race), self.assertRaises(FileExistsError):
            init_dev.initialize(self.root)
        self.assertEqual(self.server.read_bytes(), b"keep")
        self.assertFalse(self.deploy.exists())

    def test_invalid_input_leaves_no_files(self):
        with self.server.with_name(".env.example").open("a", encoding="utf-8") as template:
            template.write("\nEXTRA=<UNKNOWN>\n")
        with self.assertRaisesRegex(ValueError, "占位符"):
            init_dev.initialize(self.root)
        self.run_go.return_value.stdout = "ST_EGRESS_SEAL_PUBLIC=test:public=\n"
        with self.assertRaisesRegex(ValueError, "密钥对"):
            init_dev.initialize(self.root)
        self.assertFalse(self.deploy.exists())
        self.assertFalse(self.server.exists())


if __name__ == "__main__":
    unittest.main()
