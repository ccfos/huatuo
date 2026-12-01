# Copyright 2026 The HuaTuo Authors
#
# Licensed under the Apache License, Version 2.0 (the "License");
# you may not use this file except in compliance with the License.
# You may obtain a copy of the License at
#
# http://www.apache.org/licenses/LICENSE-2.0
#
# Unless required by applicable law or agreed to in writing, software
# distributed under the License is distributed on an "AS IS" BASIS,
# WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
# See the License for the specific language governing permissions and
# limitations under the License.

import json
import os
from pathlib import Path
import shutil
import subprocess
import tarfile
import tempfile
import textwrap
import unittest


SCRIPTS = Path(__file__).resolve().parent


class MatrixTest(unittest.TestCase):
    def matrix(self, event, selection):
        result = subprocess.run(
            [SCRIPTS / "vm-test/matrix.sh", event, selection], capture_output=True, text=True,
        )
        if result.returncode:
            return result, []
        matrix = json.loads(result.stdout)
        return result, [entry["os"] for entry in matrix["include"]]

    def test_pr_representative_guests(self):
        result, guests = self.matrix("pull_request", "all")
        self.assertEqual(result.returncode, 0, result.stderr)
        self.assertEqual(set(guests), {
            "rocky8", "openeuler22.03", "openeuler24.03", "ubuntu26.04", "ubuntu20.04"
        })
        self.assertEqual(len(guests), 5)

    def test_main_full_matrix(self):
        result, guests = self.matrix("push", "rocky8")
        self.assertEqual(result.returncode, 0, result.stderr)
        self.assertEqual(len(guests), 13)
        self.assertIn("ubuntu20.04", guests)
        self.assertIn("debian12", guests)

    def test_manual_selection(self):
        result, guests = self.matrix("workflow_dispatch", " rocky8, ubuntu20.04 ")
        self.assertEqual(result.returncode, 0, result.stderr)
        self.assertEqual(set(guests), {"rocky8", "ubuntu20.04"})

    def test_manual_all(self):
        result, guests = self.matrix("workflow_dispatch", "all")
        self.assertEqual(result.returncode, 0, result.stderr)
        self.assertEqual(len(guests), 13)

    def test_invalid_manual_selection(self):
        for selection in ("   ", ",,", "unknown-distro", "rocky8,unknown-distro"):
            with self.subTest(selection=selection):
                result, _ = self.matrix("workflow_dispatch", selection)
                self.assertNotEqual(result.returncode, 0)

    def test_local_matrix_parallel_limits_and_failure_logs(self):
        with tempfile.TemporaryDirectory() as directory:
            root = Path(directory)
            scripts = root / ".github/workflows/scripts"
            (scripts / "vm-test").mkdir(parents=True)
            for name in (
                "qemu-local-test.sh", "vm-test/matrix.sh", "vm-test/lib_logging.sh",
                "vm-test/qemu-package-generated.sh",
            ):
                shutil.copy2(SCRIPTS / name, scripts / name)
            subprocess.run(["git", "init", "-q"], cwd=root, check=True)
            subprocess.run(
                ["git", "-c", "user.name=Fixture", "-c", "user.email=fixture@example.invalid",
                 "-c", "commit.gpgsign=false", "commit", "--allow-empty", "-qm", "fixture"],
                cwd=root, check=True,
            )

            def stub(path, body):
                path.write_text("#!/usr/bin/env bash\nset -euo pipefail\n" + textwrap.dedent(body))
                path.chmod(0o755)

            stub(root / "make", """\
                case "$*" in
                    'gen-build PORTABLE_GENERATION=1')
                        [[ $PORTABLE_WORKTREE_CHECK == 0 ]]
                        printf '%s\\n' 'generated' >> "$RUNNER_TEMP/generated"
                        printf '%s\\n' 'portable sources' > fixture-generated.go
                        ;;
                    '--no-print-directory list-portable-generated-files')
                        printf '%s\\n' fixture-generated.go
                        ;;
                    *) exit 2 ;;
                esac
            """)
            stub(scripts / "qemu-0-host-init.sh", 'echo "$1" >> "$RUNNER_TEMP/host-init"\n')
            stub(scripts / "qemu-1-start-vm.sh", """\
                distro=$2
                [[ $VM_IMAGE_REF == huatuo/os-distro-test:"$distro".amd64-* ]]
                printf 'VM_NAME=%s\\n' "$distro" > "$VM_CONTEXT_OUTPUT"
                touch "$RUNNER_TEMP/$distro-started"
                if [[ $distro == debian12 ]]; then
                    [[ -f "$RUNNER_TEMP/ubuntu24.04-cleaned" || -f "$RUNNER_TEMP/ubuntu22.04-cleaned" ]]
                    exit 0
                fi
                timeout 10s bash -c 'until [[ -f "$RUNNER_TEMP/ubuntu24.04-started" && -f "$RUNNER_TEMP/ubuntu22.04-started" ]]; do sleep 0.05; done'
                if [[ $distro == ubuntu24.04 ]]; then
                    echo 'boot failed' >&2
                    exit 17
                fi
            """)
            stub(scripts / "vm-test/qemu-sync-generated.sh", 'test -s "$1"\n')
            stub(scripts / "qemu-2-run-in-vm.sh", """\
                echo "$1"
                if [[ $1 == --integration-e2e && $VM_NAME == ubuntu22.04 ]]; then
                    echo '[INTEGRATION] FAIL: guest test failed' >&2
                    for ((line = 1; line <= 35; line++)); do echo "test output $line"; done
                    exit 42
                fi
            """)
            stub(scripts / "qemu-3-cleanup.sh", 'touch "$RUNNER_TEMP/$VM_NAME-cleaned"\n')
            logs = root / "logs"
            logs.mkdir()

            result = subprocess.run(
                [scripts / "qemu-local-test.sh", "--os", "ubuntu24.04,ubuntu22.04,debian12", "--jobs", "2"],
                env={**os.environ, "RUNNER_TEMP": str(logs), "PATH": f"{root}:{os.environ['PATH']}"},
                capture_output=True, text=True, timeout=20,
            )

            self.assertEqual(result.returncode, 1, result.stdout + result.stderr)
            self.assertEqual((logs / "host-init").read_text(), "amd64\n")
            self.assertEqual((logs / "generated").read_text(), "generated\n")
            self.assertIn("[debian12] PASS", result.stdout)
            self.assertIn("[ubuntu24.04] start failed with status 17", result.stderr)
            self.assertIn("boot failed", result.stderr)
            self.assertIn("[ubuntu22.04] test failed with status 42", result.stderr)
            self.assertIn("guest test failed", result.stderr)
            for distro in ("ubuntu24.04", "ubuntu22.04", "debian12"):
                self.assertTrue((logs / f"{distro}-cleaned").is_file())
            run_dir, = logs.glob("huatuo-qemu-matrix.*")
            commit = subprocess.check_output(["git", "rev-parse", "HEAD"], cwd=root)
            with tarfile.open(run_dir / "portable-generated.tar") as archive:
                self.assertEqual(archive.getnames(), [
                    "fixture-generated.go", "_output/portable-generated.commit",
                ])
                self.assertEqual(archive.extractfile("fixture-generated.go").read(), b"portable sources\n")
                self.assertEqual(archive.extractfile("_output/portable-generated.commit").read(), commit)
            self.assertIn("guest test failed", (run_dir / "ubuntu22.04/test.log").read_text())
            self.assertEqual((run_dir / "debian12/test.log").read_text(), "--integration-e2e\n")


if __name__ == "__main__":
    unittest.main()
