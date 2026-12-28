#!/usr/bin/env bash

# Copyright 2026 The HuaTuo Authors.
#
# Licensed under the Apache License, Version 2.0 (the "License");
# you may not use this file except in compliance with the License.
# You may obtain a copy of the License at
#
#     http://www.apache.org/licenses/LICENSE-2.0
#
# Unless required by applicable law or agreed to in writing, software
# distributed under the License is distributed on an "AS IS" BASIS,
# WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
# See the License for the specific language governing permissions and
# limitations under the License.

# Helm renders the actual ConfigMap and DaemonSet. Exercise the collector's
# startup parser without requiring a cluster or starting privileged services.
set -euo pipefail

source "${ROOT_DIR}/integration/lib.sh"
source "${ROOT_DIR}/integration/config.sh"

require_commands helm python3
python3 -c 'import yaml' 2> /dev/null || skip "Helm integration requires PyYAML"

config="$(mktemp -d "${HUATUO_BAMAI_TEST_TMPDIR}/helm.XXXXXX")/source.conf"
{
	write_config_bamai_auth
	printf '[Log]\nLevel = "debug"\n'
} > "${config}"

python3 - "${ROOT_DIR}/build/charts" "${HUATUO_BAMAI_BIN}" "${config}" << 'PY'
from pathlib import Path
import subprocess
import sys

import yaml

chart, binary, source = map(Path, sys.argv[1:])
key = "config-key.conf"


def render(path=None):
    command = ["helm", "template", "mount-test", chart, "--set-file", f"config.content={source}",
               "--set-string", f"config.fileName={key}"]
    if path is not None:
        command.extend(["--set-string", f"config.mountPath={path}"])
    resources = {doc["kind"]: doc for doc in yaml.safe_load_all(
        subprocess.check_output(command, text=True, timeout=20)) if doc}
    container = resources["DaemonSet"]["spec"]["template"]["spec"]["containers"][0]
    mount = next(m for m in container["volumeMounts"] if m["name"] == "huatuo-bamai-config-volume")
    expected = path or Path("/home/huatuo-bamai/conf/huatuo-bamai.conf")
    assert mount["mountPath"] == str(expected) and mount["subPath"] == key, mount
    assert container["command"] == ["./bin/huatuo-bamai"]
    assert container["args"] == [
        "--region", "pre-test", "--config-dir", str(expected.parent), "--config", expected.name
    ], container["args"]
    return container["args"], resources["ConfigMap"]["data"][key]


render()
path = source.parent / "custom directory" / "renamed config.conf"
args, content = render(path)
path.parent.mkdir(exist_ok=True)


def probe():
    # CLI Before loads and applies the file before Action rejects the extra
    # argument. Stop at that boundary to avoid initializing BPF or listeners.
    result = subprocess.run([binary, *args, "config-probe"], capture_output=True,
                            text=True, timeout=10)
    assert result.returncode != 0
    return result.stdout + result.stderr


missing = probe()
assert "load config" in missing and str(path) in missing, missing
path.write_text(content)
loaded = probe()
assert "log level set to" in loaded and "debug" in loaded and "from config file" in loaded, loaded
assert "unexpected positional arguments: [config-probe]" in loaded, loaded
PY
