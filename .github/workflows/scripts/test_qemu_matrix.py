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


def stub(path, body):
    path.write_text("#!/usr/bin/env bash\nset -euo pipefail\n" + textwrap.dedent(body))
    path.chmod(0o755)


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

    def test_matrix_settings(self):
        config = json.loads((SCRIPTS / "vm-test/matrix.json").read_text())
        expected = {}
        for row in config["distros"]:
            guest = {**config["defaults"], **row}
            guest["test_env"] = {**config["defaults"]["test_env"], **row.get("test_env", {})}
            expected[row["os"]] = guest
            self.assertEqual(guest["test_env"]["TEST_INTEGRATION_WORKERS"], "3")
            self.assertTrue(all(isinstance(value, str) for value in guest["test_env"].values()))
        for event, selection in (("push", ""), ("pull_request", ""), ("workflow_dispatch", "fedora44,ubuntu20.04")):
            with self.subTest(event=event):
                result, _ = self.matrix(event, selection)
                self.assertEqual(result.returncode, 0, result.stderr)
                for guest in json.loads(result.stdout)["include"]:
                    self.assertEqual(guest, expected[guest["os"]])
                    prefix = f"huatuo/os-distro-test:{guest['os']}.{guest['arch']}-"
                    self.assertTrue(guest["vm_image_ref"].startswith(prefix))
        self.assertEqual([name for name, row in expected.items() if row["cache_vm_package"]], ["fedora44"])
        self.assertEqual(expected["fedora44"]["vm_start_timeout_minutes"], 35)
        self.assertEqual(expected["fedora44"]["vm_image_pull_timeout_minutes"], 25)
        self.assertEqual(expected["openeuler24.03"]["vm_prepare_timeout_minutes"], 45)

    def test_invalid_matrix_settings(self):
        with tempfile.TemporaryDirectory() as directory:
            root = Path(directory)
            script = shutil.copy2(SCRIPTS / "vm-test/matrix.sh", root)
            shutil.copy2(SCRIPTS / "vm-test/test_env.jq", root)
            config = json.loads((SCRIPTS / "vm-test/matrix.json").read_text())
            for key, value in (
                ("vm_prepare_timeout_minutes", 0), ("vm_test_timeout_minutes", 1.5),
                ("vm_start_timeout_minutes", "20"), ("vm_image_pull_timeout_minutes", -1),
                ("pull_request_matrix", "false"), ("cache_vm_package", 1), ("os", "ubuntu24.04"),
                ("vm_image_ref", "bad image"), ("unexpected", True), ("test_env", None),
                ("TEST_INTEGRATION_WORKERS", 3), ("TEST_INTEGRATION_WORKERS", "9"),
                ("TEST_KUBELET_SYNC_RBAC_MODE", "unknown"), ("TEST_IO_DISK", ""),
                ("TEST_IO_DISK", "/dev/"), ("TEST_KUBELET_SYNC_HOST_FIELD", "invalid"),
                ("TEST_PROFILER_NATIVE_REQUIRE_SPLIT_CGROUP_V1", "true"),
                ("TEST_PROFILER_NATIVE_CONTAINERD_ENABLED", False),
                ("TEST_PROFILER_NATIVE_DOCKER_IMAGE", "bad\nimage"), ("TEST_CGROUP_MODE", "unified"),
                ("TEST_SECRET", "unsafe"), ("VM_SSH_KEY", "/root/key"),
            ):
                with self.subTest(key=key, value=value):
                    change = {key: value}
                    if key.isupper():
                        change = {"test_env": change}
                    config["distros"][0] = {"os": "fixture", "vm_image_ref": "fixture:latest", **change}
                    (root / "matrix.json").write_text(json.dumps(config))
                    result = subprocess.run([script, "push"], capture_output=True, text=True)
                    self.assertNotEqual(result.returncode, 0)
                    self.assertIn(key, result.stderr)

    def test_vm_test_environment(self):
        with tempfile.TemporaryDirectory() as directory:
            root = Path(directory)
            scripts = root / ".github/workflows/scripts"
            vm = scripts / "vm-test"
            vm.mkdir(parents=True)
            for name in ("matrix.sh", "matrix.json", "test_env.jq", "lib_logging.sh", "lib_exit_codes.sh",
                         "qemu-cleanup-guest.sh"):
                shutil.copy2(SCRIPTS / "vm-test" / name, vm)
            for name in ("qemu-1-start-vm.sh", "qemu-2-run-in-vm.sh"):
                shutil.copy2(SCRIPTS / name, scripts)
            stub(vm / "qemu-prepare-vm-package.sh", """\
                echo "$9" >> "$RUNNER_TEMP/package-actions"
                if [[ $9 == --verify-only ]]; then
                    test -x "$4/bin/vm-runner"
                    exit
                fi
                mkdir -p "$4/bin"
                touch "$4/release.json"
                cp "$RUNNER_TEMP/runner" "$4/bin/vm-runner"
            """)
            stub(root / "runner", """\
                [[ $6 == --env-output ]]
                echo 'VM_NAME=guest VM_IP=localhost VM_MAC=unused VM_SSH_KEY=unused' > "$7"
            """)
            stub(root / "sudo", """\
                case "$1" in
                    virsh) echo "file disk vda $RUNNER_TEMP/base.qcow2" ;;
                    qemu-img) touch "$5" ;;
                    realpath|test|mkdir|stat) exec "$@" ;;
                    *) exit 1 ;;
                esac
            """)
            stub(vm / "qemu-sync-source.sh", 'test -s "$1"\n')
            # Reproduce SSH command joining and run the guest with a clean environment.
            stub(root / "ssh", """\
                while [[ $1 != root@localhost ]]; do shift; done
                shift
                exec env -i PATH="$PATH" sh -c "$*"
            """)
            stub(vm / "run-guest-tests.sh", """\
                jq -cn '$ENV | with_entries(select(.key | startswith("TEST_")))'
            """)
            context = root / "context"
            env = {"PATH": f"{root}:{os.environ['PATH']}", "VM_CONTEXT_FILE": str(context),
                   "RUNNER_TEMP": str(root), "TEST_SECRET": "hidden", "TEST_CGROUP_MODE": "stale"}
            config = json.loads((vm / "matrix.json").read_text())
            defaults = config["defaults"]["test_env"]
            start = scripts / "qemu-1-start-vm.sh"
            run = scripts / "qemu-2-run-in-vm.sh"

            def boot(distro, **overrides):
                context.write_text("")
                result = subprocess.run([start, "amd64", distro], env={**env, **overrides},
                                        capture_output=True, text=True)
                self.assertEqual(result.returncode, 0, result.stderr)
                self.assertNotIn("VM_TEST_ENV_JSON", context.read_text())
                return dict(line.split("=", 1) for line in context.read_text().splitlines())["VM_ENV_FILE"]

            def check_guest(path, expected, *flags):
                result = subprocess.run([run, *flags], text=True, capture_output=True,
                                        env={**env, "VM_ENV_FILE": path, "TEST_INTEGRATION_WORKERS": "8",
                                             "VM_TEST_ENV_JSON": "invalid"})
                self.assertEqual(result.returncode, 0, result.stderr)
                self.assertEqual(json.loads(next(line for line in result.stdout.splitlines()
                                                 if line.startswith("{"))), expected)

            for distro, rbac, split in (("ubuntu20.04", "Legacy", "1"), ("openeuler22.03", "", "1"),
                                        ("openeuler24.03", "", "0"), ("custom", "", "0")):
                with self.subTest(distro=distro):
                    path = boot(distro, VM_IMAGE_REF="fixture:custom")
                    check_guest(path, {**defaults, "TEST_INTEGRATION_WORKERS": "1",
                                       "TEST_KUBELET_SYNC_RBAC_MODE": rbac,
                                       "TEST_PROFILER_NATIVE_REQUIRE_SPLIT_CGROUP_V1": split})

            for bad in ("", "{}", "null", "[]", json.dumps(defaults) + " {}"):
                result = subprocess.run([start], env={**env, "VM_TEST_ENV_JSON": bad}, capture_output=True)
                self.assertNotEqual(result.returncode, 0)
            for key, value in (("TEST_IO_DISK", ""), ("TEST_INTEGRATION_WORKERS", "0")):
                result = subprocess.run([start], env={**env, key: value}, capture_output=True)
                self.assertNotEqual(result.returncode, 0)

            (vm / "matrix.json").unlink()
            cache = dict(VM_TEST_ENV_JSON=json.dumps(defaults), VM_PACKAGE_CACHE_DIR=str(root / "cache"))
            for _ in range(2):
                check_guest(boot("fedora44", **cache), defaults, "--prepare-only")
            self.assertEqual((root / "package-actions").read_text().splitlines()[-2:], ["--pull", "--verify-only"])

            matrix = {**defaults, "TEST_KUBELET_SYNC_RBAC_MODE": "Legacy",
                      "TEST_PROFILER_NATIVE_REQUIRE_SPLIT_CGROUP_V1": "1"}
            overrides = {"TEST_INTEGRATION_WORKERS": "5", "TEST_IO_DISK": "/dev/vdb",
                         "TEST_APISERVER_NATIVE_IMAGE": "a 'quote' $(echo unsafe) ; $HOME"}
            local = boot("fixture", VM_TEST_ENV_JSON=json.dumps(matrix), **overrides)
            ci = boot("fixture", VM_TEST_ENV_JSON=json.dumps(matrix), GITHUB_ACTIONS="true",
                      TEST_KUBELET_SYNC_RBAC_MODE="", TEST_PROFILER_NATIVE_REQUIRE_SPLIT_CGROUP_V1="0", **overrides)
            for flag in ("--prepare-only", "--test-only", "--integration-e2e"):
                check_guest(local, {**matrix, **overrides}, flag)
                check_guest(ci, matrix, flag)

            # Cleanup must reject a disk from another run before attempting removal.
            with Path(local).open("a") as output:
                output.write(f"VM_IO_DISK_FILE={ci}\n")
            result = subprocess.run([vm / "qemu-cleanup-guest.sh", local], env=env, text=True, capture_output=True)
            self.assertNotEqual(result.returncode, 0)
            self.assertIn("test disk does not belong to this run", result.stderr)

            for data in ("", json.dumps({**matrix, "VM_SSH_KEY": "secret"})):
                Path(local).write_text(f"VM_IP=localhost VM_SSH_KEY=unused\nVM_TEST_ENV_JSON='{data}'\n")
                result = subprocess.run([run], env={**env, "VM_ENV_FILE": local}, capture_output=True)
                self.assertNotEqual(result.returncode, 0)

    def test_invalid_manual_selection(self):
        for selection in ("   ", ",,", "rocky8,", "unknown-distro", "rocky8,unknown-distro", "all,invalid"):
            with self.subTest(selection=selection):
                result, _ = self.matrix("workflow_dispatch", selection)
                self.assertNotEqual(result.returncode, 0)

    def test_local_matrix_parallel_limits_and_failure_logs(self):
        with tempfile.TemporaryDirectory() as directory:
            root = Path(directory)
            scripts = root / ".github/workflows/scripts"
            (scripts / "vm-test").mkdir(parents=True)
            for name in (
                "qemu-local-test.sh", "vm-test/matrix.sh", "vm-test/matrix.json", "vm-test/lib_logging.sh",
                "vm-test/qemu-package-generated.sh", "vm-test/test_env.jq",
            ):
                shutil.copy2(SCRIPTS / name, scripts / name)
            config_path = scripts / "vm-test/matrix.json"
            config = json.loads(config_path.read_text())
            debian = next(entry for entry in config["distros"] if entry["os"] == "debian12")
            debian.update(vm_prepare_timeout_minutes=23, vm_test_timeout_minutes=72,
                          test_env={"TEST_INTEGRATION_WORKERS": "5"})
            config_path.write_text(json.dumps(config))
            subprocess.run(["git", "init", "-q"], cwd=root, check=True)
            subprocess.run(
                ["git", "-c", "user.name=Fixture", "-c", "user.email=fixture@example.invalid",
                 "-c", "commit.gpgsign=false", "commit", "--allow-empty", "-qm", "fixture"],
                cwd=root, check=True,
            )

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
            stub(root / "timeout", """\
                if [[ ${!#} == --prepare-only ]]; then
                    echo "$4" > "$RUNNER_TEMP/$VM_NAME-prepare-timeout"
                elif [[ ${!#} == --integration-e2e ]]; then
                    echo "$4 $(jq -r .TEST_INTEGRATION_WORKERS "$RUNNER_TEMP/$VM_NAME.json")" > "$RUNNER_TEMP/$VM_NAME-test-settings"
                fi
                PATH="${PATH#*:}" exec timeout "$@"
            """)
            stub(scripts / "qemu-1-start-vm.sh", """\
                distro=$2
                echo "$VM_TEST_ENV_JSON" > "$RUNNER_TEMP/$distro.json"
                [[ $VM_IMAGE_REF == huatuo/os-distro-test:"$distro".amd64-* ]]
                printf 'VM_NAME=%s\\n' "$distro" > "$VM_CONTEXT_FILE"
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

            env = {**os.environ, "RUNNER_TEMP": str(logs), "PATH": f"{root}:{os.environ['PATH']}"}
            env.pop("TEST_INTEGRATION_WORKERS", None)
            result = subprocess.run(
                [scripts / "qemu-local-test.sh", "--os", "ubuntu24.04,ubuntu22.04,debian12,openeuler24.03", "--jobs", "2"],
                env=env, capture_output=True, text=True, timeout=20,
            )

            self.assertEqual(result.returncode, 1, result.stdout + result.stderr)
            self.assertEqual((logs / "host-init").read_text(), "amd64\n")
            self.assertEqual((logs / "generated").read_text(), "generated\n")
            self.assertIn("[debian12] PASS", result.stdout)
            self.assertIn("[openeuler24.03] PASS", result.stdout)
            self.assertEqual((logs / "debian12-prepare-timeout").read_text(), "23m\n")
            self.assertEqual((logs / "debian12-test-settings").read_text(), "72m 5\n")
            self.assertEqual((logs / "openeuler24.03-prepare-timeout").read_text(), "45m\n")
            self.assertEqual((logs / "openeuler24.03-test-settings").read_text(), "90m 3\n")
            self.assertIn("[ubuntu24.04] start failed with status 17", result.stderr)
            self.assertIn("boot failed", result.stderr)
            self.assertIn("[ubuntu22.04] test failed with status 42", result.stderr)
            self.assertIn("guest test failed", result.stderr)
            for distro in ("ubuntu24.04", "ubuntu22.04", "debian12", "openeuler24.03"):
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
