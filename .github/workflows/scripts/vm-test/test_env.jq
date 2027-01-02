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

# Guest inputs are a closed set. Host credentials and detected values never cross SSH.
def profiler_images:
  ["TEST_PROFILER_JAVA_DOCKER_IMAGE", "TEST_PROFILER_JAVA_CONTAINERD_IMAGE",
   "TEST_PROFILER_NATIVE_DOCKER_IMAGE", "TEST_PROFILER_NATIVE_CONTAINERD_IMAGE"];

def local_inputs:
  profiler_images + ["TEST_INTEGRATION_WORKERS", "TEST_IO_DISK", "TEST_IO_CONTAINER_IMAGE",
    "TEST_APISERVER_NATIVE_IMAGE", "TEST_APISERVER_GO_IMAGE", "TEST_APISERVER_JAVA_IMAGE",
    "TEST_APISERVER_PYTHON_IMAGE", "TEST_APISERVER_NODE", "TEST_PROFILER_NATIVE_CONTAINERD_ENABLED",
    "TEST_KUBELET_SYNC_NODE", "TEST_KUBELET_SYNC_CA_FILE", "TEST_KUBELET_SYNC_HOST_FIELD",
    "TEST_KUBELET_SYNC_PRIORITY_CLASS"];

def validate_test_env:
  ["TEST_KUBELET_SYNC_RBAC_MODE", "TEST_PROFILER_NATIVE_REQUIRE_SPLIT_CGROUP_V1"] as $policy
  | if type != "object" then error("test_env must be an object") else . end
  | (keys - local_inputs - $policy) as $unknown
  | (profiler_images + ["TEST_INTEGRATION_WORKERS", "TEST_IO_DISK"] + $policy - keys) as $missing
  | if $unknown != [] then error("unsupported test_env keys: \($unknown)")
    elif $missing != [] then error("missing test_env keys: \($missing)")
    else . end
  | reduce keys[] as $key (.;
      .[$key] as $value
      | if ($value | type) != "string" or ($value | test("[[:cntrl:]]")) then
          error("\($key) must be a string without control characters")
        elif $key == "TEST_KUBELET_SYNC_RBAC_MODE" then
          if $value == "" or $value == "Legacy" then . else error("\($key) must be empty or Legacy") end
        elif $key == "TEST_INTEGRATION_WORKERS" and ($value | test("^[1-8]$") | not) then
          error("\($key) must be an integer from 1 to 8")
        elif $key == "TEST_IO_DISK" and ($value | test("^/dev/[^/].*") | not) then
          error("\($key) must name a dedicated block device under /dev/")
        elif $key == "TEST_KUBELET_SYNC_HOST_FIELD" and $value != "status.hostIP" and $value != "spec.nodeName" then
          error("\($key) must be status.hostIP or spec.nodeName")
        elif ($key == "TEST_PROFILER_NATIVE_REQUIRE_SPLIT_CGROUP_V1" or $key == "TEST_PROFILER_NATIVE_CONTAINERD_ENABLED")
             and $value != "0" and $value != "1" then error("\($key) must be 0 or 1")
        elif ($value | test("^\\s*$")) then error("\($key) must not be blank")
        else . end);

# Slurp so multiple JSON documents cannot produce multiple SSH commands.
def vm_test_env:
  if length != 1 then error("expected one VM_TEST_ENV_JSON object") else .[0] | validate_test_env end;

def apply_local_overrides:
  if $ENV.GITHUB_ACTIONS == "true" then .
  else
    reduce local_inputs[] as $key (.; if $ENV[$key] != null then .[$key] = $ENV[$key] else . end)
    | validate_test_env
  end;
