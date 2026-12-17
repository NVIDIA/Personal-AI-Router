# SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
# SPDX-License-Identifier: Apache-2.0

"""Run with python3 test_purge.py on Debian or Ubuntu."""

import json
import os
from pathlib import Path
import pwd
import shutil
import subprocess
import sys
import tempfile
import unittest


HOOK = Path(__file__).with_name("after-remove.sh")


def write(path, data, mode=0o600):
    path.parent.mkdir(parents=True, exist_ok=True)
    path.write_text(data)
    path.chmod(mode)


class DebianPurgeTest(unittest.TestCase):
    def setUp(self):
        tmp = tempfile.TemporaryDirectory()
        self.addCleanup(tmp.cleanup)
        directory = Path(tmp.name)
        self.home = directory / "QA user"
        self.app = self.home / ".config/Nvidia Corporation/Personal AI Router"
        self.marker = self.app / "engine-bin/lmstudio/installed-by-pair.json"
        self.lm = self.home / ".lmstudio"
        self.cli = self.lm / "bin/lms"
        self.daemon = self.lm / "llmster/0.1.2-1/llmster"
        self.bundle = self.daemon.parent / ".bundle/library.so"
        self.location = self.lm / ".internal/llmster-install-location.json"
        self.model = self.lm / "models/weights.gguf"
        self.custom = self.lm / "custom models/weights.gguf"
        self.ollama = self.app / "engine-bin/ollama/ollama"
        self.vllm = self.home / ".nvpair/engine-bin/vllm/bin/vllm"
        for path in (self.cli, self.daemon, self.bundle, self.model, self.custom, self.ollama, self.vllm):
            write(path, path.name)
        write(self.location, json.dumps({"path": str(self.daemon)}))
        write(self.marker, '{"engine":"lmstudio"}')

        # Keep the system launcher and desktop caches outside this test.
        shims = directory / "tools"
        write(shims / "getent", '#!/bin/sh\nprintf "qa:x:1000:1000::%s:/bin/sh\\n" "$FIXTURE_HOME"\n', 0o700)
        write(shims / "rm", '''#!/bin/sh
[ "$1:$2" = "-f:/usr/bin/pair-package-test" ] && exit 0
for arg do
  case "$arg" in -rf|"$FIXTURE_HOME"/*) ;; *) exit 90 ;; esac
done
exec /bin/rm "$@"
''', 0o700)
        for command in ("cut", "find", "rmdir", "runuser"):
            (shims / command).symlink_to(shutil.which(command) or "/usr/sbin/" + command)
        self.env = dict(os.environ, SUDO_USER=pwd.getpwuid(os.getuid()).pw_name,
                        FIXTURE_HOME=str(self.home), PATH=str(shims))
        self.postrm = directory / "postrm"
        text = HOOK.read_text().replace("${executable}", "pair-package-test")
        write(self.postrm, text.replace("${sanitizedProductName}", "pair-package-test"), 0o700)

    def run_hook(self, action):
        result = subprocess.run([self.postrm, action], env=self.env, text=True,
                                capture_output=True, check=True, timeout=25)
        self.assertEqual(self.model.read_text(), "weights.gguf")
        self.assertEqual(self.custom.read_text(), "weights.gguf")
        return result.stderr

    def test_purge_removes_managed_runtimes_and_preserves_models(self):
        older = self.lm / "llmster/0.1.1-1/llmster"
        write(older, "old daemon")
        unrelated = self.lm / "llmster/1.2.3/.bundle/user-file"
        write(unrelated, "user data")
        self.assertEqual(self.run_hook("purge"), "")
        for path in (self.cli, self.daemon, self.bundle, older, self.location,
                     self.marker, self.ollama, self.vllm):
            self.assertFalse(path.exists(), path)
        self.assertEqual(unrelated.read_text(), "user data")
        self.assertEqual(self.run_hook("purge"), "")

    def test_remove_and_upgrade_keep_the_engine_until_purge(self):
        for action in ("upgrade", "remove"):
            self.assertEqual(self.run_hook(action), "")
            for path in (self.cli, self.daemon, self.marker, self.ollama, self.vllm):
                self.assertTrue(path.is_file(), path)
        self.assertEqual(self.run_hook("purge"), "")
        self.assertFalse(self.cli.exists())
        self.assertFalse(self.marker.exists())

    def test_purge_leaves_external_runtime_without_a_valid_marker(self):
        for value in (None, "invalid JSON", '{"engine":"ollama"}', " " * 4097):
            with self.subTest(marker=value and value[:20]):
                self.marker.unlink(missing_ok=True)
                if value is not None:
                    write(self.marker, value)
                self.assertEqual(self.run_hook("purge"), "")
                self.assertTrue(self.cli.is_file())
                self.assertTrue(self.daemon.is_file())
                self.assertTrue(self.location.is_file())
        target = self.home / "outside-marker"
        write(target, '{"engine":"lmstudio"}')
        self.marker.parent.mkdir(parents=True)
        self.marker.symlink_to(target)
        self.run_hook("purge")
        self.assertTrue(self.cli.is_file())
        self.assertTrue(target.is_file())

    def test_unrecognized_daemon_location_retains_ownership_for_retry(self):
        write(self.location, json.dumps({"path": str(self.home / "other/llmster")}))
        self.assertIn("retaining the LM Studio ownership record", self.run_hook("purge"))
        self.assertTrue(self.marker.is_file())
        self.assertTrue(self.daemon.is_file())
        self.assertTrue(self.cli.is_file())
        self.assertFalse(self.ollama.exists())
        write(self.location, json.dumps({"path": str(self.daemon)}))
        self.assertEqual(self.run_hook("purge"), "")
        self.assertFalse(self.daemon.exists())
        self.assertFalse(self.marker.exists())

    def test_relocated_home_and_linked_runtime_are_left_alone(self):
        pointer = self.home / ".lmstudio-home-pointer"
        write(pointer, str(self.home / "relocated LM Studio"))
        self.assertIn("retaining", self.run_hook("purge"))
        self.assertTrue(self.cli.is_file())
        pointer.unlink()
        real_dir = self.home / "external bin"
        self.cli.parent.rename(real_dir)
        self.cli.parent.symlink_to(real_dir, target_is_directory=True)
        self.assertIn("retaining", self.run_hook("purge"))
        self.assertTrue((real_dir / "lms").is_file())
        self.assertTrue(self.marker.is_file())

    def test_purge_keeps_the_cli_shared_with_the_desktop_app(self):
        desktop = self.lm / ".internal/app-install-location.json"
        write(desktop, json.dumps({"path": str(self.home / "Programs/LM Studio")}))
        self.assertEqual(self.run_hook("purge"), "")
        self.assertTrue(desktop.is_file())
        self.assertTrue(self.cli.is_file())
        self.assertFalse(self.daemon.exists())
        self.assertFalse(self.marker.exists())

    def test_unrecognized_version_directory_preserves_the_engine(self):
        self.location.unlink()
        self.daemon.parent.rename(self.daemon.parent.with_name("preview"))
        self.assertIn("retaining", self.run_hook("purge"))
        self.assertTrue(self.cli.exists())
        self.assertTrue(self.marker.exists())

    def test_executable_shared_by_hard_link_keeps_the_ownership_record(self):
        other = self.home / "shared executable"
        os.link(self.daemon, other)
        self.assertIn("retaining", self.run_hook("purge"))
        self.assertTrue(self.cli.exists())
        self.assertTrue(self.daemon.exists())
        self.assertTrue(other.exists())
        self.assertTrue(self.marker.exists())

    def test_linked_app_data_keeps_ownership_and_unrelated_files(self):
        target = self.home / "shared config"
        self.app.rename(target)
        self.app.symlink_to(target, target_is_directory=True)
        write(target / "unrelated", "keep")
        self.assertIn("retaining", self.run_hook("purge"))
        self.assertEqual((target / "unrelated").read_text(), "keep")
        self.assertTrue(self.marker.is_file())
        self.assertTrue(self.daemon.is_file())

    def test_purge_stops_only_the_managed_daemon(self):
        external = self.home / "external daemon/llmster"
        external.parent.mkdir()

        def start_daemon(path):
            # Give each process its own executable inode, as two installations would have.
            shutil.copy2(sys.executable, path)
            return subprocess.Popen(
                [str(path), "-S", "-c", "import time; time.sleep(60)"],
                env={**os.environ, "PYTHONHOME": sys.base_prefix},
            )

        with start_daemon(external) as other, start_daemon(self.daemon) as managed:
            try:
                self.assertEqual(self.run_hook("purge"), "")
                self.assertEqual(managed.wait(timeout=2), -15)
                self.assertIsNone(other.poll())
            finally:
                other.terminate()
                if managed.poll() is None:
                    managed.terminate()


if __name__ == "__main__":
    unittest.main()
