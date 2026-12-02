// Copyright 2026 The HuaTuo Authors
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
// http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

package provider

import (
	"bufio"
	"bytes"
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/ccfos/huatuo/internal/profiler/memray"
	"github.com/ccfos/huatuo/internal/profiling/pipeline"
	"github.com/ccfos/huatuo/internal/profiling/profile"
)

func TestPythonMemoryEntryFromArgs(t *testing.T) {
	for _, test := range []struct {
		name string
		args []string
		want string
	}{
		{name: "interactive", want: "python"},
		{name: "script", args: []string{"/srv/private/app.py", "--token", "secret"}, want: "app.py"},
		{name: "script flags", args: []string{"-I", "-u", "app.py"}, want: "app.py"},
		{name: "module", args: []string{"-m", "service.worker", "--token=secret"}, want: "service.worker"},
		{name: "module flags", args: []string{"-B", "-m", "service.worker"}, want: "service.worker"},
		{name: "inline code", args: []string{"-c", "print('secret')"}, want: "python"},
		{name: "attached code", args: []string{"-cprint('secret')"}, want: "python"},
		{name: "combined flags", args: []string{"-uc", "secret"}, want: "python"},
		{name: "warning value", args: []string{"-W", "secret", "app.py"}, want: "python"},
		{name: "empty warning value", args: []string{"-W", "", "app.py"}, want: "python"},
		{name: "extended option", args: []string{"-X", "secret", "app.py"}, want: "python"},
		{name: "long option value", args: []string{"--check-hash-based-pycs", "always", "app.py"}, want: "python"},
		{name: "unknown option", args: []string{"--unknown", "secret", "app.py"}, want: "python"},
		{name: "stdin", args: []string{"-"}, want: "python"},
		{name: "empty argument", args: []string{"", "secret"}, want: "python"},
		{name: "missing module", args: []string{"-m"}, want: "python"},
		{name: "empty module", args: []string{"-m", "", "secret"}, want: "python"},
		{name: "invalid module", args: []string{"-m", "print('secret')"}, want: "python"},
		{name: "empty module component", args: []string{"-m", "service..worker"}, want: "python"},
		{name: "option terminator", args: []string{"--", "/srv/app.py", "secret"}, want: "app.py"},
		{name: "missing terminated script", args: []string{"--"}, want: "python"},
		{name: "unrecognized script", args: []string{"secret"}, want: "python"},
		{name: "script with control characters", args: []string{"secret\napp.py"}, want: "python"},
	} {
		t.Run(test.name, func(t *testing.T) {
			if got := pythonMemoryEntryFromArgs(test.args); got != test.want {
				t.Fatalf("pythonMemoryEntryFromArgs() = %q, want %q", got, test.want)
			}
		})
	}
}

func TestAdaptMemrayInjectorScript(t *testing.T) {
	original := `call (void*)dlopen($libpath, $rtld_now)
eval "sharedlibrary %s", $libpath
p (int)memray_spawn_client($port) ? "FAILURE" : "SUCCESS"`

	got := adaptMemrayInjectorScript(original, "memray_schedule_client_direct")
	for _, want := range []string{
		"dlopen($target_libpath, $rtld_now)",
		`dlsym($handle, "memray_schedule_client_direct")`,
		"$fn == 0",
	} {
		if !strings.Contains(got, want) {
			t.Fatalf("adapted script does not contain %q:\n%s", want, got)
		}
	}
	if strings.Contains(got, "sharedlibrary") {
		t.Fatalf("adapted script still loads symbols by path:\n%s", got)
	}
}

func TestBuildAttachPayloadForDuration(t *testing.T) {
	payload := buildAttachPayload(
		"make_tracker()", 5, "/tmp/memray", "/tmp/session", 12345,
	)
	for _, want := range []string{
		`MEMRAY_PYTHON_PATH = "/tmp/memray"`,
		"tracker = make_tracker()",
		`SESSION_PATH = "/tmp/session"`,
		"LIVE_PORT = 12345",
		"session.activate(5)",
		`if getattr(memray, "_huatuo_attach_owner", None) is not self:`,
	} {
		if !strings.Contains(payload, want) {
			t.Fatalf("attach payload does not contain %q", want)
		}
	}
}

// Give the payload realistic module origins without building a C extension.
const memrayPayloadNativeFixture = `
import importlib.util
import os
import sys
import types
native = types.ModuleType("memray._memray")
native.__file__ = os.path.join(os.path.dirname(__file__), "_memray.so")
native.__spec__ = importlib.util.spec_from_file_location(native.__name__, native.__file__)
sys.modules.setdefault(native.__name__, native)
`

func writeMemrayPayloadFixture(t *testing.T, pythonPath, packageSource string) {
	t.Helper()
	packagePath := filepath.Join(pythonPath, "memray")
	if err := os.MkdirAll(packagePath, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(packagePath, "__init__.py"), []byte(memrayPayloadNativeFixture+packageSource), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(packagePath, "_memray.so"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
}

func TestAttachPayloadRestoresImportPaths(t *testing.T) {
	if _, err := exec.LookPath("python3"); err != nil {
		t.Skip("python3 is required to evaluate the attach payload")
	}
	work := t.TempDir()
	applicationPath := filepath.Join(work, "application")
	runtimePath := filepath.Join(work, "runtime")
	writeMemrayPayloadFixture(t, applicationPath, "\nraise RuntimeError('import resolved to the application Memray')\n")
	for path, source := range map[string]string{
		filepath.Join(applicationPath, "huatuo_import_probe.py"): "origin = 'application'\n",
		filepath.Join(runtimePath, "huatuo_import_probe.py"):     "origin = 'runtime'\n",
	} {
		if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(source), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	writeMemrayPayloadFixture(t, runtimePath, `
import os
import sys

application_extra = os.environ["HUATUO_APPLICATION_EXTRA_PATH"]
if application_extra not in sys.path:
    sys.path.append(application_extra)
if os.environ["HUATUO_IMPORT_PATH_CASE"] == "application entry":
    inserted_path = sys.path[0]
    sys.huatuo_application_entry = (" " + inserted_path)[1:]
    assert sys.huatuo_application_entry is not inserted_path
    sys.path.insert(0, sys.huatuo_application_entry)
if os.environ["HUATUO_IMPORT_PATH_CASE"] == "import failure":
    raise ImportError("import failure")

class Tracker:
    def __init__(self):
        if os.environ["HUATUO_IMPORT_PATH_CASE"] == "constructor failure":
            raise RuntimeError("constructor failure")
    def __enter__(self):
        if os.environ["HUATUO_IMPORT_PATH_CASE"] == "enter failure":
            raise RuntimeError("enter failure")
    def __exit__(self, *args):
        if os.environ["HUATUO_IMPORT_PATH_CASE"] == "exit failure":
            raise RuntimeError("exit failure")
`)
	for _, reason := range []string{"normal", "cancel", "import failure", "constructor failure", "enter failure", "exit failure", "application entry"} {
		t.Run(reason, func(t *testing.T) {
			sessionPath := filepath.Join(work, "session")
			payload := buildAttachPayload("memray.Tracker()", 0, runtimePath, sessionPath, 0)
			harness := `
import importlib.util
import os
import sys

application_path = ` + pythonStringLiteral(applicationPath) + `
runtime_path = ` + pythonStringLiteral(runtimePath) + `
sys.path[:0] = [application_path, runtime_path]
baseline = list(sys.path)
application_extra = ` + pythonStringLiteral(filepath.Join(work, "application-extra")) + `
os.environ["HUATUO_APPLICATION_EXTRA_PATH"] = application_extra
reason = ` + pythonStringLiteral(reason) + `
os.environ["HUATUO_IMPORT_PATH_CASE"] = reason
payload = ` + pythonStringLiteral(payload) + `
probe_before = importlib.util.find_spec("huatuo_import_probe").origin

def check_paths():
    expected = baseline + [application_extra]
    if reason == "application entry":
        expected.insert(0, sys.huatuo_application_entry)
        assert sys.path[0] is sys.huatuo_application_entry
    assert sys.path == expected, (sys.path, expected)
    if reason != "application entry":
        assert importlib.util.find_spec("huatuo_import_probe").origin == probe_before

def run_payload(expected_error=None):
    with open(` + pythonStringLiteral(sessionPath) + `, "w"):
        pass
    namespace = {}
    try:
        exec(payload, namespace)
    except Exception as error:
        assert expected_error is not None and expected_error in str(error), str(error)
    else:
        assert expected_error is None, expected_error
    check_paths()
    return namespace

expected_error = reason if reason in {"import failure", "constructor failure", "enter failure"} else None
first = run_payload(expected_error)
if expected_error is None:
    try:
        if reason == "cancel":
            os.unlink(first["SESSION_PATH"])
            first["session"].cancel_if_requested()
        else:
            first["session"].deactivate()
    except RuntimeError as error:
        assert reason == "exit failure" and str(error) == "exit failure", str(error)
    else:
        assert reason != "exit failure"
check_paths()

# Retry and rejected duplicate payloads must not change application imports.
os.environ["HUATUO_IMPORT_PATH_CASE"] = "normal"
second = run_payload()
run_payload("already active")
second["session"].deactivate()
check_paths()
if reason != "application entry":
    import huatuo_import_probe
    assert huatuo_import_probe.origin == "application"
`
			ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
			defer cancel()
			if output, err := exec.CommandContext(ctx, "python3", "-c", harness).CombinedOutput(); err != nil {
				t.Fatalf("evaluate import-path cleanup: %v\n%s", err, output)
			}
		})
	}
}

func TestAttachPayloadRejectsForeignMemray(t *testing.T) {
	if _, err := exec.LookPath("python3"); err != nil {
		t.Skip("python3 is required to evaluate the attach payload")
	}
	work := t.TempDir()
	bundledPath := filepath.Join(work, "bundled")
	applicationPath := filepath.Join(work, "application")
	writeMemrayPayloadFixture(t, bundledPath, "\n__version__ = 'bundled'\n")
	writeMemrayPayloadFixture(t, applicationPath, "\n__version__ = 'application'\n")
	sessionPath := filepath.Join(work, "session")
	if err := os.WriteFile(sessionPath, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	payload := buildAttachPayload("unexpected_tracker()", 0, bundledPath, sessionPath, 0)
	for _, test := range []struct {
		name       string
		originPath string
		wantModule string
	}{
		{"application package", applicationPath, "memray"},
		{"bundled package with foreign extension", bundledPath, "memray._memray"},
	} {
		t.Run(test.name, func(t *testing.T) {
			harness := `
import importlib.util
import os
import sys

origin_path = ` + pythonStringLiteral(test.originPath) + `
sys.path.insert(0, origin_path)
import memray
del sys.path[0]

native = sys.modules["memray._memray"]
expected_module = ` + pythonStringLiteral(test.wantModule) + `
if expected_module == "memray._memray":
    native.__file__ = os.path.join(` + pythonStringLiteral(applicationPath) + `, "memray", "_memray.so")
    native.__spec__ = importlib.util.spec_from_file_location(native.__name__, native.__file__)

def unexpected_tracker():
    raise AssertionError("tracker construction ran for a mismatched runtime")

original_path = list(sys.path)
original_version = memray.__version__
try:
    exec(` + pythonStringLiteral(payload) + `, {"unexpected_tracker": unexpected_tracker})
except Exception as error:
    assert "Memray module " + expected_module + " is not from the selected runtime" in str(error), str(error)
else:
    raise AssertionError("attached with a mismatched Memray runtime")

assert sys.path == original_path
assert sys.modules["memray"] is memray and sys.modules["memray._memray"] is native
assert memray.__version__ == original_version
assert getattr(memray, "_huatuo_attach_owner", None) is None
assert getattr(memray, "_last_tracker", None) is None
`
			ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
			defer cancel()
			if output, err := exec.CommandContext(ctx, "python3", "-c", harness).CombinedOutput(); err != nil {
				t.Fatalf("evaluate mismatched Memray runtime: %v\n%s", err, output)
			}
		})
	}
}

func TestAttachPayloadSessionOwnership(t *testing.T) {
	_, err := exec.LookPath("python3")
	if err != nil {
		t.Skip("python3 is required to evaluate the attach payload")
	}
	work := t.TempDir()
	writeMemrayPayloadFixture(t, work, "")
	sessionPath := filepath.Join(work, "session")
	retryPath := filepath.Join(work, "retry")
	payload := buildAttachPayload("Tracker()", 0, work, sessionPath, 0)
	retryPayload := buildAttachPayload("Tracker()", 0, work, retryPath, 0)
	// No Memray installation: verify session-file removal permits a retry,
	// and an old callback cannot stop the new session.
	harness := `
import json
import os
import threading
counts = {"entered": 0, "exited": 0}
deactivated = threading.Event()
class Tracker:
    def __enter__(self):
        counts["entered"] += 1
    def __exit__(self, *args):
        counts["exited"] += 1
        deactivated.set()
payload = ` + pythonStringLiteral(payload) + `
with open(` + pythonStringLiteral(sessionPath) + `, "w"):
    pass
first = {"Tracker": Tracker}
exec(payload, first)
memray = first["memray"]
old_callback = first["session"].deactivate
duplicate_error = ""
try:
    exec(payload, {"Tracker": Tracker})
except Exception as error:
    duplicate_error = str(error)
os.unlink(first["SESSION_PATH"])
first["session"].cancel_if_requested()
if not deactivated.wait(2):
    raise RuntimeError("session-file removal did not deactivate the tracker")
with first["session"].lock:
    if memray._last_tracker is not None or memray._huatuo_attach_owner is not None:
        raise RuntimeError("cancellation did not release session ownership")
second = {"Tracker": Tracker}
with open(` + pythonStringLiteral(retryPath) + `, "w"):
    pass
try:
    exec(payload, {"Tracker": Tracker})
except Exception as error:
    assert "canceled before activation" in str(error), str(error)
else:
    raise AssertionError("late payload started after its session file was removed")
exec(` + pythonStringLiteral(retryPayload) + `, second)
old_callback()
print(json.dumps({
    "entered": counts["entered"], "exited": counts["exited"],
    "duplicate_error": duplicate_error,
    "current_survives": memray._last_tracker is second["session"].tracker
        and memray._huatuo_attach_owner is second["session"],
}))
`
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	output, err := exec.CommandContext(ctx, "python3", "-c", harness).Output()
	if err != nil {
		t.Fatalf("evaluate attach payload: %v", err)
	}
	var result struct {
		Entered         int    `json:"entered"`
		Exited          int    `json:"exited"`
		DuplicateError  string `json:"duplicate_error"`
		CurrentSurvives bool   `json:"current_survives"`
	}
	if err := json.Unmarshal(output, &result); err != nil {
		t.Fatalf("decode payload result %q: %v", output, err)
	}
	if result.Entered != 2 || result.Exited != 1 || !result.CurrentSurvives ||
		!strings.Contains(result.DuplicateError, "Memray session already active") {
		t.Fatalf("unexpected tracker ownership: %+v", result)
	}
}

func TestAttachPayloadCancelsPendingConnection(t *testing.T) {
	if _, err := exec.LookPath("python3"); err != nil {
		t.Skip("python3 is required to evaluate the attach payload")
	}
	for _, reason := range []string{"cancel", "timeout", "constructor failure"} {
		t.Run(reason, func(t *testing.T) {
			work := t.TempDir()
			writeMemrayPayloadFixture(t, work, "")
			payload := buildAttachPayload("memray.Tracker()", 0, work, filepath.Join(work, "session"), 0)
			// Match SocketDestination's blocking constructor, not __enter__.
			// The Python subprocess deadline also bounds a leaked activation lock.
			harness := `
import os
import socket
import sys
import threading
payload = ` + pythonStringLiteral(payload) + `
reason = ` + pythonStringLiteral(reason) + `
env = {}
baseline_path = list(sys.path)
exec(payload.rsplit("\nsession.activate(", 1)[0], env)
memray = env["memray"]
with open(env["SESSION_PATH"], "w"):
    pass
assert sys.path == baseline_path, "Memray import retained a temporary path"
env["CONNECTION_TIMEOUT"] = 0.15 if reason == "timeout" else 10
counts = {"entered": 0, "exited": 0}
errors = []
listening = threading.Event()
constructor_finished = threading.Event()
constructor_failed = False
port = 0

class Tracker:
    def __init__(self):
        global constructor_failed, port
        if reason == "constructor failure" and not constructor_failed:
            constructor_failed = True
            raise RuntimeError("constructor failed")
        with socket.socket() as listener:
            listener.setsockopt(socket.SOL_SOCKET, socket.SO_REUSEADDR, 1)
            listener.bind(("127.0.0.1", port))
            listener.listen(1)
            port = listener.getsockname()[1]
            env["LIVE_PORT"] = port
            listening.set()
            connection, _ = listener.accept()
            connection.close()
        constructor_finished.set()

    def __enter__(self):
        counts["entered"] += 1

    def __exit__(self, *args):
        counts["exited"] += 1

memray.Tracker = Tracker
baseline_threads = set(threading.enumerate())
def activate():
    try:
        env["session"].activate(0)
    except Exception as error:
        errors.append(str(error))

activation = threading.Thread(target=activate, daemon=True)
activation.start()
if reason != "constructor failure":
    assert listening.wait(2), "constructor did not reach accept"
if reason == "cancel":
    # This must fail immediately, not wait for the starting session's lock.
    try:
        env["AttachSession"]().activate(0)
    except Exception as error:
        assert "already active" in str(error), str(error)
    else:
        raise AssertionError("duplicate session was accepted during startup")
    os.unlink(env["SESSION_PATH"])

activation.join(2)
assert not activation.is_alive(), "canceled constructor remained blocked"
expected_error = "constructor failed" if reason == "constructor failure" else "canceled or timed out"
assert len(errors) == 1 and expected_error in errors[0], errors
assert counts == {"entered": 0, "exited": 0}, counts
assert getattr(memray, "_huatuo_attach_owner", None) is None, "startup retained ownership"
assert set(threading.enumerate()) == baseline_threads, "startup watcher leaked"
assert sys.path == baseline_path, "failed startup changed the import path"
if reason != "constructor failure":
    assert constructor_finished.is_set(), "constructor was not released"

# Reuse the same port and lock for a real connection after failed startup.
listening.clear()
constructor_finished.clear()
errors.clear()
env["CONNECTION_TIMEOUT"] = 10
with open(env["SESSION_PATH"], "w"):
    pass
activation = threading.Thread(target=activate, daemon=True)
activation.start()
assert listening.wait(2), "next session did not bind after failed startup"
with socket.create_connection(("127.0.0.1", port), timeout=1):
    pass
activation.join(2)
assert not activation.is_alive() and not errors, errors
assert constructor_finished.is_set()
watcher = env["session"].threads[0]
env["session"].deactivate()
watcher.join(1)
assert counts == {"entered": 1, "exited": 1}, counts
assert set(threading.enumerate()) == baseline_threads, "completed session leaked a thread"
assert sys.path == baseline_path, "retry changed the import path"
`
			ctx, cancel := context.WithTimeout(t.Context(), 8*time.Second)
			defer cancel()
			if output, err := exec.CommandContext(ctx, "python3", "-c", harness).CombinedOutput(); err != nil {
				t.Fatalf("evaluate startup cancellation: %v\n%s", err, output)
			}
		})
	}
}

func TestTailLinesBoundsGDBOutput(t *testing.T) {
	for _, test := range []struct {
		name   string
		output string
		lines  int
		want   string
	}{
		{name: "empty", lines: 40},
		{name: "no lines", output: "failure", lines: 0},
		{name: "short output", output: "stdout\nstderr", lines: 40, want: "stdout\nstderr"},
		{name: "line limit", output: "old\nstdout\nstderr", lines: 2, want: "stdout\nstderr"},
		{name: "long line", output: strings.Repeat("x", 64<<10) + "failure", lines: 40, want: strings.Repeat("x", (8<<10)-len("failure")) + "failure"},
	} {
		t.Run(test.name, func(t *testing.T) {
			got := tailLines(test.output, test.lines)
			if len(got) > 8<<10 || got != test.want {
				t.Fatalf("tailLines() retained %d bytes, want %d matching bytes", len(got), len(test.want))
			}
		})
	}
}

func TestMemrayAttachControlResult(t *testing.T) {
	if outcome := os.Getenv("HUATUO_MEMRAY_INJECTION_HELPER"); outcome != "" {
		// Let the target handle the payload before fake GDB returns.
		var port string
		for _, arg := range os.Args {
			if value, ok := strings.CutPrefix(arg, "-ex=set $port="); ok {
				port = value
			}
		}
		conn, err := net.DialTimeout("unix", os.Getenv("HUATUO_MEMRAY_TEST_CONTROL"), time.Second)
		if err != nil {
			t.Fatal(err)
		}
		if err := conn.SetDeadline(time.Now().Add(time.Second)); err != nil {
			t.Fatal(err)
		}
		if _, err := fmt.Fprintln(conn, port); err != nil {
			t.Fatal(err)
		}
		if _, err := io.Copy(io.Discard, conn); err != nil {
			t.Fatal(err)
		}
		_ = conn.Close()
		if outcome != "failure" {
			fmt.Fprintln(os.Stdout, "MEMRAY: Attached to process.")
			fmt.Fprintln(os.Stdout, "SUCCESS")
			return
		}
		fmt.Fprintln(os.Stdout, "mock GDB stdout diagnostic")
		fmt.Fprintln(os.Stderr, "mock GDB stderr diagnostic")
		os.Exit(1)
	}

	t.Run("injection failure requests cancellation", func(t *testing.T) {
		testMemrayAttachControlResult(t, "failure")
	})
	t.Run("early control success drains short capture", func(t *testing.T) {
		testMemrayAttachControlResult(t, "success")
	})
	t.Run("late control error", func(t *testing.T) {
		testMemrayAttachControlResult(t, "late-control-error")
	})
}

func testMemrayAttachControlResult(t *testing.T, outcome string) {
	t.Helper()

	work := t.TempDir()
	commands := filepath.Join(work, "memray", "commands")
	if err := os.MkdirAll(commands, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(commands, "_attach.gdb"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	testBinary, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	wrapper := "#!/bin/sh\nexec \"$HUATUO_MEMRAY_TEST_BINARY\" '-test.run=^TestMemrayAttachControlResult$' -- \"$@\"\n"
	gdbPath := filepath.Join(work, "gdb")
	if err := os.WriteFile(gdbPath, []byte(wrapper), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(gdbPath, 0o700); err != nil {
		t.Fatal(err)
	}
	payloadPath := filepath.Join(work, "payload.py")
	controlPath := filepath.Join(work, "control.sock")
	controlListener, err := net.Listen("unix", controlPath)
	if err != nil {
		t.Fatal(err)
	}
	defer controlListener.Close()
	t.Setenv("PATH", work+string(os.PathListSeparator)+os.Getenv("PATH"))
	t.Setenv("HUATUO_MEMRAY_INJECTION_HELPER", outcome)
	t.Setenv("HUATUO_MEMRAY_TEST_BINARY", testBinary)
	t.Setenv("HUATUO_MEMRAY_TEST_CONTROL", controlPath)
	identity, err := openMemrayProcessIdentity(os.Getpid())
	if err != nil {
		t.Fatal(err)
	}
	defer identity.close()
	timeout := 5 * time.Second
	if outcome == "success" {
		timeout = time.Second
	}
	if outcome != "failure" {
		// Leave the capture budget to the control and data exchange,
		// not the race runtime's exit delay in the fake GDB child.
		t.Setenv("GORACE", os.Getenv("GORACE")+" atexit_sleep_ms=0")
	}
	ctx, cancel := context.WithTimeout(t.Context(), timeout)
	defer cancel()
	stopControlClose := context.AfterFunc(ctx, func() { _ = controlListener.Close() })
	defer stopControlClose()
	deadline, _ := ctx.Deadline()
	controlErr := make(chan error, 1)
	go func() {
		controlErr <- func() error {
			gdbConn, err := controlListener.Accept()
			if err != nil {
				return err
			}
			defer gdbConn.Close()
			if err := gdbConn.SetDeadline(deadline); err != nil {
				return err
			}
			port, err := bufio.NewReader(gdbConn).ReadString('\n')
			if err != nil {
				return err
			}
			// The captured target owns this connection, not its mock GDB child.
			conn, err := net.DialTimeout("tcp", net.JoinHostPort("127.0.0.1", strings.TrimSpace(port)), time.Second)
			if err != nil {
				return err
			}
			defer conn.Close()
			if err := conn.SetDeadline(deadline); err != nil {
				return err
			}
			payload, err := io.ReadAll(conn)
			if err != nil {
				return err
			}
			if outcome == "failure" {
				return os.WriteFile(payloadPath, payload, 0o600)
			}

			if outcome == "success" {
				// Send the empty success reply before exposing the live socket.
				if err := conn.Close(); err != nil {
					return err
				}
			}
			_, portLine, ok := strings.Cut(string(payload), "\nLIVE_PORT = ")
			if !ok {
				return errors.New("Memray payload has no live port")
			}
			livePort, _, _ := strings.Cut(portLine, "\n")
			liveListener, err := net.Listen("tcp", net.JoinHostPort("127.0.0.1", livePort))
			if err != nil {
				return err
			}
			defer liveListener.Close()
			stopLiveClose := context.AfterFunc(ctx, func() { _ = liveListener.Close() })
			defer stopLiveClose()
			if err := gdbConn.Close(); err != nil {
				return err
			}
			liveConn, err := liveListener.Accept()
			if err != nil {
				return err
			}
			defer liveConn.Close()
			if err := liveConn.SetDeadline(deadline); err != nil {
				return err
			}
			if outcome == "late-control-error" {
				// Deliver a valid trailer after the old two-second startup
				// wait, but before reporting the failed payload.
				select {
				case <-time.After(2500 * time.Millisecond):
				case <-ctx.Done():
					return ctx.Err()
				}
			}
			if _, err := liveConn.Write(memrayTestStream(identity.namespacePID)); err != nil {
				return err
			}
			if outcome == "late-control-error" {
				select {
				case <-time.After(200 * time.Millisecond):
				case <-ctx.Done():
					return ctx.Err()
				}
				_, err := io.WriteString(conn, "late payload failure")
				return err
			}
			_, err = io.Copy(io.Discard, liveConn)
			return err
		}()
	}()
	profiler := &pythonMemoryProfiler{config: Config{Duration: time.Second}}
	err = profiler.runMemraySession(identity, ctx, work, "/unused/_inject.so", work, "bytes", func([]memray.StackDelta) error {
		t.Error("fixture emitted unexpected samples")
		return nil
	})
	_ = controlListener.Close()
	if outcome == "late-control-error" {
		if receiveErr := <-controlErr; receiveErr != nil {
			t.Fatalf("target failed to send trailer and control error: %v", receiveErr)
		}
		if err == nil || !strings.Contains(err.Error(), "control channel error: memray control response: late payload failure") {
			t.Fatalf("session error = %v, want late control failure despite a valid trailer", err)
		}
		return
	}
	if outcome == "success" {
		// A nil result requires reading a valid trailer, not just socket EOF.
		// Cancel on failure so an unconnected live listener cannot linger.
		if err != nil {
			cancel()
		}
		if receiveErr := <-controlErr; err != nil || receiveErr != nil {
			t.Fatalf("one-second session: profiler error = %v, target error = %v", err, receiveErr)
		}
		return
	}
	if receiveErr := <-controlErr; receiveErr != nil {
		t.Fatalf("target control payload: %v", receiveErr)
	}
	if err == nil || !strings.Contains(err.Error(), "run GDB injector") || ctx.Err() != nil {
		t.Fatalf("session error = %v, context error = %v, want GDB failure before cancellation", err, ctx.Err())
	}
	for _, diagnostic := range []string{"mock GDB stdout diagnostic", "mock GDB stderr diagnostic"} {
		if !strings.Contains(err.Error(), diagnostic) {
			t.Fatalf("injection error omitted %q: %v", diagnostic, err)
		}
	}
	payload, err := os.ReadFile(payloadPath)
	if err != nil {
		t.Fatal(err)
	}
	var sessionPath string
	for _, line := range strings.Split(string(payload), "\n") {
		if value, ok := strings.CutPrefix(line, "SESSION_PATH = "); ok {
			if err := json.Unmarshal([]byte(value), &sessionPath); err != nil {
				t.Fatal(err)
			}
		}
	}
	if !strings.HasPrefix(sessionPath, fmt.Sprintf("/tmp/.huatuo-memray-session-%d-", identity.pid)) {
		t.Fatalf("unexpected Memray session path %q", sessionPath)
	}
	t.Cleanup(func() { _ = os.Remove(sessionPath) })
	if _, err := os.Stat(sessionPath); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("uncertain injection left its session file: stat error = %v", err)
	}
}

func memrayTestStream(pid uint64) []byte {
	header := binary.LittleEndian.AppendUint32([]byte("memray\x00"), 12)
	header = binary.LittleEndian.AppendUint32(header, 0)
	header = append(header, make([]byte, 35)...)
	header = binary.LittleEndian.AppendUint32(header, uint32(pid))
	header = append(header, make([]byte, 19)...)
	return append(header, 1) // trailer
}

func TestMemrayControlConnectionOwnership(t *testing.T) {
	if address := os.Getenv("HUATUO_MEMRAY_CONTROL_HELPER_ADDRESS"); address != "" {
		conn, err := net.DialTimeout("tcp", address, time.Second)
		if err != nil {
			t.Fatal(err)
		}
		defer conn.Close()
		if err := conn.SetReadDeadline(time.Now().Add(5 * time.Second)); err != nil {
			t.Fatal(err)
		}
		payload, err := io.ReadAll(conn)
		if err != nil || len(payload) != 0 {
			t.Fatalf("foreign control peer received %q, %v; want close without payload", payload, err)
		}
		return
	}

	identity, err := openMemrayProcessIdentity(os.Getpid())
	if err != nil {
		t.Fatal(err)
	}
	defer identity.close()
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	stopClose := context.AfterFunc(ctx, func() { _ = listener.Close() })
	defer stopClose()
	deadline, _ := ctx.Deadline()
	const payload = "target payload"
	serverErr := make(chan error, 1)
	serverDone := make(chan struct{})
	go func() {
		defer close(serverDone)
		conn, err := identity.acceptControlConnection(listener)
		if err == nil {
			defer conn.Close()
			err = conn.SetWriteDeadline(deadline)
			if err == nil {
				_, err = io.WriteString(conn, payload)
			}
		}
		serverErr <- err
	}()
	defer func() {
		_ = listener.Close()
		<-serverDone
	}()

	testBinary, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	// A different PID in the same netns must be rejected before the real
	// target connects, without receiving any bytes or consuming the session.
	command := exec.CommandContext(ctx, testBinary, "-test.run=^TestMemrayControlConnectionOwnership$")
	command.Env = append(os.Environ(), "HUATUO_MEMRAY_CONTROL_HELPER_ADDRESS="+listener.Addr().String())
	if output, err := command.CombinedOutput(); err != nil {
		t.Fatalf("foreign control peer: %v\n%s", err, output)
	}
	conn, err := net.DialTimeout("tcp", listener.Addr().String(), time.Second)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	if err := conn.SetReadDeadline(deadline); err != nil {
		t.Fatal(err)
	}
	got, err := io.ReadAll(conn)
	if err != nil || string(got) != payload {
		t.Fatalf("target control peer received %q, %v; want %q", got, err, payload)
	}
	if err := <-serverErr; err != nil {
		t.Fatal(err)
	}
}

func TestMemraySocketOwnership(t *testing.T) {
	if os.Getenv("HUATUO_MEMRAY_SOCKET_HELPER") == "1" {
		listener, err := net.Listen("tcp", os.Getenv("HUATUO_MEMRAY_SOCKET_ADDRESS"))
		if err != nil {
			t.Fatal(err)
		}
		defer listener.Close()
		fmt.Println(listener.Addr())
		conn, err := listener.Accept()
		if err != nil {
			t.Fatal(err)
		}
		defer conn.Close()
		claimedPID, err := strconv.ParseInt(os.Getenv("HUATUO_MEMRAY_SOCKET_PID"), 10, 32)
		if err != nil {
			t.Fatal(err)
		}
		// Send a complete stream claiming the victim's PID, not our own.
		if _, err := conn.Write(memrayTestStream(uint64(claimedPID))); err != nil {
			t.Fatal(err)
		}
		if _, err := io.Copy(io.Discard, conn); err != nil {
			t.Fatal(err)
		}
		return
	}

	identity, err := openMemrayProcessIdentity(os.Getpid())
	if err != nil {
		t.Fatal(err)
	}
	defer identity.close()
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer listener.Close()
	address := listener.Addr().(*net.TCPAddr)
	if owned, err := identity.ownsSocket(address, nil); !owned || err != nil {
		t.Fatalf("target listener ownership = %t, %v", owned, err)
	}
	if err := listener.Close(); err != nil {
		t.Fatal(err)
	}
	testBinary, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	command := exec.CommandContext(ctx, testBinary, "-test.run=^TestMemraySocketOwnership$")
	command.Env = append(os.Environ(), "HUATUO_MEMRAY_SOCKET_HELPER=1",
		"HUATUO_MEMRAY_SOCKET_ADDRESS="+address.String(),
		fmt.Sprintf("HUATUO_MEMRAY_SOCKET_PID=%d", identity.namespacePID))
	var stderr bytes.Buffer
	command.Stderr = &stderr
	stdout, err := command.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := command.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_ = command.Process.Kill()
		_ = command.Wait()
	})
	boundAddress, err := bufio.NewReader(stdout).ReadString('\n')
	if err != nil || strings.TrimSpace(boundAddress) != address.String() {
		_ = command.Process.Kill()
		_ = command.Wait()
		t.Fatalf("replacement listener = %q, %v; stderr: %s", boundAddress, err, stderr.String())
	}
	if owned, err := identity.ownsSocket(address, nil); owned || err != nil {
		t.Fatalf("foreign listener ownership = %t, %v", owned, err)
	}
	peer, err := openMemrayProcessIdentity(command.Process.Pid)
	if err != nil {
		t.Fatal(err)
	}
	defer peer.close()
	conn, err := net.DialTimeout("tcp", address.String(), time.Second)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	if err := peer.validateDataConnection(ctx, conn); err != nil {
		t.Fatalf("accepted socket was not recognized: %v", err)
	}
	foreignCtx, cancelForeign := context.WithTimeout(ctx, 100*time.Millisecond)
	defer cancelForeign()
	if err := identity.validateDataConnection(foreignCtx, conn); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("foreign data connection error = %v, want ownership rejection", err)
	}
	if err := conn.SetReadDeadline(time.Now().Add(time.Second)); err != nil {
		t.Fatal(err)
	}
	// PID checks alone accept this forgery; production checks ownership first.
	decoder, header, err := memray.NewStreamDecoder(conn, memray.Options{})
	if err != nil {
		t.Fatalf("foreign stream fixture is invalid: %v", err)
	}
	if err := identity.validateStreamHeader(header); err != nil {
		t.Fatalf("spoofed header did not claim the expected PID: %v", err)
	}
	if ok, err := decoder.NextRecord(); ok || err != nil {
		t.Fatalf("foreign stream trailer = %t, %v", ok, err)
	}
}

func TestMemrayStreamHeaderUsesNamespacePID(t *testing.T) {
	identity, err := openMemrayProcessIdentity(os.Getpid())
	if err != nil {
		t.Fatal(err)
	}
	defer identity.close()
	for _, test := range []struct {
		name         string
		namespacePID uint64
		headerPID    int32
		wantError    bool
	}{
		{"current target", identity.namespacePID, int32(identity.namespacePID), false},
		{"nested namespace", uint64(identity.pid) + 1, int32(identity.pid) + 1, false},
		{"host PID is not namespace PID", uint64(identity.pid) + 1, int32(identity.pid), true},
		{"zero PID", identity.namespacePID, 0, true},
		{"negative PID", identity.namespacePID, -1, true},
		{"missing identity PID", 0, int32(identity.pid), true},
	} {
		t.Run(test.name, func(t *testing.T) {
			target := &memrayProcessIdentity{
				pid: identity.pid, namespacePID: test.namespacePID, startTime: identity.startTime, pidfd: -1,
			}
			err := target.validateStreamHeader(memray.Header{Pid: test.headerPID})
			if (err != nil) != test.wantError {
				t.Fatalf("header PID %d, namespace PID %d: %v", test.headerPID, test.namespacePID, err)
			}
		})
	}
}

func TestCreateMemraySessionFile(t *testing.T) {
	root, err := os.OpenRoot(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer root.Close()

	const sessionFile = ".huatuo-memray-session"
	if err := createMemraySessionFile(root, sessionFile); err != nil {
		t.Fatal(err)
	}
	if err := createMemraySessionFile(root, sessionFile); !errors.Is(err, os.ErrExist) {
		t.Fatalf("recreate session file: %v, want exclusive creation", err)
	}
	info, err := root.Stat(sessionFile)
	if err != nil {
		t.Fatal(err)
	}
	if info.Mode().Perm() != 0o600 {
		t.Fatalf("session file mode = %v, want 0600", info.Mode().Perm())
	}
}

func TestAttachPayloadNonRootSessionFile(t *testing.T) {
	if os.Geteuid() != 0 {
		t.Skip("root is required to create a root-owned session for a non-root target")
	}
	if _, err := exec.LookPath("python3"); err != nil {
		t.Skip("python3 is required to evaluate the attach payload")
	}
	work, err := os.MkdirTemp("/tmp", "huatuo-memray-session-test-")
	if err != nil {
		t.Fatal(err)
	}
	defer os.Remove(work)
	if err := os.Chmod(work, os.ModeSticky|0o777); err != nil { // #nosec G302 -- reproduce a shared sticky /tmp.
		t.Fatal(err)
	}
	tmp, err := os.OpenRoot(work)
	if err != nil {
		t.Fatal(err)
	}
	defer tmp.Close()
	if err := createMemraySessionFile(tmp, "failed"); err != nil {
		t.Fatal(err)
	}
	if err := tmp.Remove("failed"); err != nil {
		t.Fatal(err)
	}
	if err := createMemraySessionFile(tmp, "retry"); err != nil {
		t.Fatal(err)
	}
	defer func() {
		if err := tmp.Remove("retry"); err != nil {
			t.Errorf("remove test Memray session file: %v", err)
		}
	}()

	pythonPath := filepath.Join(work, "runtime")
	defer os.RemoveAll(pythonPath)
	failedPayload := buildAttachPayload("Tracker()", 0, pythonPath, filepath.Join(work, "failed"), 0)
	retryPath := filepath.Join(work, "retry")
	retryPayload := buildAttachPayload("Tracker()", 0, pythonPath, retryPath, 0)
	harness := `
import os
import sys
try:
    os.setgid(65534)
    os.setuid(65534)
except PermissionError:
    sys.exit(77)

class Tracker:
    def __enter__(self):
        pass
    def __exit__(self, *args):
        pass

package_path = os.path.join(` + pythonStringLiteral(pythonPath) + `, "memray")
os.makedirs(package_path)
with open(os.path.join(package_path, "__init__.py"), "w") as package:
    package.write(` + pythonStringLiteral(memrayPayloadNativeFixture) + `)
with open(os.path.join(package_path, "_memray.so"), "w"):
    pass

retry_path = ` + pythonStringLiteral(retryPath) + `
assert os.path.exists(retry_path)
try:
    os.unlink(retry_path)
except PermissionError:
    pass
else:
    raise AssertionError("target could unlink the profiler's session file")
try:
    exec(` + pythonStringLiteral(failedPayload) + `, {"Tracker": Tracker})
except Exception as error:
    assert "canceled before activation" in str(error), str(error)
else:
    raise AssertionError("failed session activated after profiler cleanup")
env = {"Tracker": Tracker}
exec(` + pythonStringLiteral(retryPayload) + `, env)
memray = env["memray"]
assert env["session"].tracker is not None and memray._last_tracker is env["session"].tracker
env["session"].deactivate()
assert memray._last_tracker is None and os.path.exists(retry_path)
`
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	if output, err := exec.CommandContext(ctx, "python3", "-c", harness).CombinedOutput(); err != nil {
		var exitErr *exec.ExitError
		if errors.As(err, &exitErr) && exitErr.ExitCode() == 77 {
			t.Skip("test process cannot drop privileges")
		}
		t.Fatalf("evaluate attach payload as a non-root target: %v\n%s", err, output)
	}
}

func TestMemraySessionOwnership(t *testing.T) {
	identity, err := openMemrayProcessIdentity(os.Getpid())
	if err != nil {
		t.Fatal(err)
	}
	defer identity.close()
	first, err := identity.lockSession()
	if err != nil {
		t.Fatal(err)
	}
	defer first.Close()
	second, err := identity.lockSession()
	if err == nil {
		second.Close()
		t.Fatal("second session acquired an active target")
	}
	if !strings.Contains(err.Error(), "session already active") {
		t.Fatalf("unexpected lock failure: %v", err)
	}
	if err := first.Close(); err != nil {
		t.Fatal(err)
	}
	next, err := identity.lockSession()
	if err != nil {
		t.Fatalf("completed session did not release ownership: %v", err)
	}
	defer next.Close()

	stale := &memrayProcessIdentity{pid: identity.pid, startTime: identity.startTime + 1, pidfd: -1}
	if lock, err := stale.lockSession(); err == nil {
		lock.Close()
		t.Fatal("stale process identity acquired ownership")
	}
}

func TestPythonStringLiteral(t *testing.T) {
	if got := pythonStringLiteral(`/tmp/a'b"c\d`); got != `"/tmp/a'b\"c\\d"` {
		t.Fatalf("escaped path literal = %q", got)
	}
}

func TestPythonMemoryReadBeforeStart(t *testing.T) {
	profiler := &pythonMemoryProfiler{}
	err := profiler.ReadDataLoop(context.Background(), func(*pipeline.SampleBatch) error { return nil })
	if err == nil || !strings.Contains(err.Error(), "not started") {
		t.Fatalf("ReadDataLoop() error = %v, want not-started error", err)
	}
}

func TestCollectMemrayProcesses(t *testing.T) {
	attachErr := errors.New("attach failed")
	for _, test := range []struct {
		name       string
		firstError error
		stop       bool
		wantError  error
	}{
		{name: "both processes complete"},
		{name: "one process fails", firstError: attachErr, wantError: attachErr},
		{name: "normal stop with complete sessions", stop: true},
		{name: "normal stop with an incomplete process", stop: true, wantError: context.Canceled},
		{name: "normal stop preserves joined failure", firstError: errors.Join(context.Canceled, attachErr), stop: true, wantError: attachErr},
	} {
		t.Run(test.name, func(t *testing.T) {
			deadline, stopDeadline := context.WithTimeout(t.Context(), 5*time.Second)
			defer stopDeadline()
			ctx, cancel := context.WithCancelCause(deadline)
			defer cancel(nil)
			processes := []pythonMemoryProcess{{pid: 10}, {pid: 20}}
			started := make(chan int, len(processes))
			release := make(chan struct{})
			bothStarted := make(chan struct{})
			siblingCanceled := make(chan error, 1)
			done := make(chan error, 1)
			go func() {
				done <- collectMemrayProcesses(ctx, processes, func(ctx context.Context, process pythonMemoryProcess) error {
					started <- process.pid
					if process.pid == 10 {
						select {
						case <-bothStarted:
						case <-ctx.Done():
							return ctx.Err()
						}
						if test.stop {
							<-ctx.Done()
							if test.wantError != nil {
								return errors.Join(ctx.Err(), test.firstError)
							}
						}
						return test.firstError
					}
					if !test.stop && test.firstError != nil {
						<-ctx.Done()
						siblingCanceled <- context.Cause(ctx)
						return ctx.Err()
					}
					// A normal stop allows this process to drain on its own.
					select {
					case <-release:
						if test.stop && !profile.IsNormalStop(ctx) {
							return errors.New("sibling lost the normal stop cause")
						}
						return nil
					case <-deadline.Done():
						return deadline.Err()
					}
				})
			}()

			for range processes {
				select {
				case <-started:
				case <-deadline.Done():
					t.Fatal("admitted processes did not start concurrently")
				}
			}
			close(bothStarted)
			if test.stop {
				cancel(profile.ErrStopRequested)
				select {
				case err := <-done:
					t.Fatalf("collection finished before the sibling drained: %v", err)
				default:
				}
			}
			close(release)
			select {
			case err := <-done:
				if !errors.Is(err, test.wantError) {
					t.Fatalf("collection error = %v, want %v", err, test.wantError)
				}
				if err != nil && !strings.Contains(err.Error(), "PID 10") {
					t.Fatalf("collection error lacks the failed PID: %v", err)
				}
				if !test.stop && test.firstError != nil {
					select {
					case cause := <-siblingCanceled:
						if !errors.Is(cause, test.firstError) || !strings.Contains(cause.Error(), "PID 10") {
							t.Fatalf("sibling cancellation cause = %v, want PID 10's original failure", cause)
						}
					default:
						t.Fatal("collection returned before the sibling observed cancellation")
					}
				}
			case <-deadline.Done():
				t.Fatal("collection did not finish")
			}
		})
	}
}

func TestPythonMemoryFinalize(t *testing.T) {
	profiler := &pythonMemoryProfiler{}
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	enqueue := func(*pipeline.SampleBatch) error {
		t.Error("Finalize emitted samples after the session drain")
		return nil
	}
	if err := profiler.Finalize(ctx, enqueue); err != nil {
		t.Fatalf("Finalize() error = %v, want nil", err)
	}
	cancel()
	if err := profiler.Finalize(ctx, enqueue); !errors.Is(err, context.Canceled) {
		t.Fatalf("Finalize() error = %v, want cancellation", err)
	}
}

func TestPythonMemoryRejectsUnstartedCapture(t *testing.T) {
	for _, cause := range []error{profile.ErrCollectionDurationElapsed, profile.ErrStopRequested} {
		t.Run(cause.Error(), func(t *testing.T) {
			identity, err := openMemrayProcessIdentity(os.Getpid())
			if err != nil {
				t.Fatal(err)
			}
			defer identity.close()
			profiler := &pythonMemoryProfiler{targets: []pythonMemoryProcess{{pid: os.Getpid(), identity: identity}}}
			ctx, cancel := context.WithCancelCause(t.Context())
			cancel(cause)
			err = profiler.ReadDataLoop(ctx, func(*pipeline.SampleBatch) error {
				t.Error("unstarted capture emitted samples")
				return nil
			})
			if err == nil || !strings.Contains(err.Error(), "incomplete Memray capture") {
				t.Fatalf("unstarted capture error = %v, want incomplete capture", err)
			}
		})
	}
}

func TestMemrayHeaderReadStopsOnContextCancellation(t *testing.T) {
	writer, reader := net.Pipe()
	defer writer.Close()
	defer reader.Close()

	ctx, cancel := context.WithCancel(context.Background())
	stopReadInterrupt := interruptMemrayHeaderReadOnContextDone(ctx, reader)
	defer stopReadInterrupt()

	errCh := make(chan error, 1)
	go func() {
		_, _, err := memray.NewStreamDecoder(reader, memray.Options{})
		errCh <- err
	}()
	cancel()

	select {
	case err := <-errCh:
		if err == nil {
			t.Fatal("NewStreamDecoder() returned nil error after cancellation")
		}
	case <-time.After(time.Second):
		t.Fatal("NewStreamDecoder() remained blocked after cancellation")
	}
}

type memrayHeaderDeadlineBarrier struct {
	net.Conn
	started chan struct{}
	release chan struct{}
}

func (conn *memrayHeaderDeadlineBarrier) SetReadDeadline(deadline time.Time) error {
	if !deadline.IsZero() {
		close(conn.started)
		<-conn.release
	}
	return conn.Conn.SetReadDeadline(deadline)
}

func TestMemrayHeaderCancellationHandoffPreservesTrailer(t *testing.T) {
	for _, cause := range []error{profile.ErrCollectionDurationElapsed, profile.ErrStopRequested} {
		t.Run(cause.Error(), func(t *testing.T) {
			writer, reader := net.Pipe()
			defer writer.Close()
			defer reader.Close()
			barrier := &memrayHeaderDeadlineBarrier{
				Conn: reader, started: make(chan struct{}), release: make(chan struct{}),
			}
			release := sync.OnceFunc(func() { close(barrier.release) })
			ctx, cancel := context.WithCancelCause(t.Context())
			defer cancel(context.Canceled)
			stopHeader := interruptMemrayHeaderReadOnContextDone(ctx, barrier)
			defer stopHeader()
			defer release()
			cancel(cause)
			select {
			case <-barrier.started:
			case <-time.After(time.Second):
				t.Fatal("header cancellation callback did not start")
			}

			handoffDone := make(chan struct{})
			go func() {
				stopHeader()
				close(handoffDone)
			}()
			select {
			case <-handoffDone:
				t.Fatal("handoff did not wait for the header callback")
			case <-time.After(10 * time.Millisecond):
			}
			release()
			select {
			case <-handoffDone:
			case <-time.After(time.Second):
				t.Fatal("handoff remained blocked after the callback finished")
			}
			// The deferred stop also runs after the explicit handoff.
			stopHeader()
			if err := reader.SetReadDeadline(time.Time{}); err != nil {
				t.Fatal(err)
			}
			stopStream := closeMemrayStreamOnContextDone(ctx, reader, memrayShutdownGracePeriod)
			defer stopStream()
			if err := writer.SetWriteDeadline(time.Now().Add(time.Second)); err != nil {
				t.Fatal(err)
			}
			writeErr := make(chan error, 1)
			go func() {
				_, err := writer.Write([]byte{1}) // Memray trailer.
				writeErr <- err
			}()
			var trailer [1]byte
			if _, err := io.ReadFull(reader, trailer[:]); err != nil {
				t.Fatalf("trailer could not drain after header handoff: %v", err)
			}
			if err := <-writeErr; err != nil || trailer[0] != 1 {
				t.Fatalf("trailer = %v, write error = %v", trailer, err)
			}
		})
	}
}

func TestMemrayStreamReadStopsAfterCancellationGrace(t *testing.T) {
	for _, cause := range []error{profile.ErrCollectionDurationElapsed, profile.ErrStopRequested} {
		t.Run(cause.Error(), func(t *testing.T) {
			writer, reader := net.Pipe()
			defer writer.Close()
			defer reader.Close()
			ctx, cancel := context.WithCancelCause(context.Background())
			defer cancel(context.Canceled)
			stop := closeMemrayStreamOnContextDone(ctx, reader, 20*time.Millisecond)
			defer stop()

			readDone := make(chan struct{})
			readErr := make(chan error, 1)
			go func() {
				defer close(readDone)
				var record [2]byte
				_, err := io.ReadFull(reader, record[:])
				readErr <- err
			}()
			t.Cleanup(func() {
				_ = reader.Close()
				<-readDone
			})
			if err := writer.SetWriteDeadline(time.Now().Add(time.Second)); err != nil {
				t.Fatal(err)
			}
			if _, err := writer.Write([]byte{1}); err != nil {
				t.Fatal(err)
			}
			// No flush loop is running to notice cancellation or close the socket.
			cancel(cause)
			select {
			case err := <-readErr:
				if !errors.Is(err, io.ErrClosedPipe) {
					t.Fatalf("partial read error = %v, want closed pipe", err)
				}
			case <-time.After(time.Second):
				t.Fatal("partial read remained blocked after cancellation grace")
			}
		})
	}
}

func TestMemrayStreamWatchdogStopsWithSession(t *testing.T) {
	writer, reader := net.Pipe()
	defer writer.Close()
	defer reader.Close()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	stop := closeMemrayStreamOnContextDone(ctx, reader, 0)
	// Normal session completion must join the watcher without waiting for ctx.
	stop()
	cancel()
	if err := reader.SetReadDeadline(time.Now().Add(time.Second)); err != nil {
		t.Fatalf("completed session's watcher closed the connection: %v", err)
	}
}

func TestMemrayUnknownVersionDoesNotInvokeGDB(t *testing.T) {
	// A live non-Python process exercises the same unresolved ABI case as a
	// statically linked, unversioned Python binary without risking injection.
	target := exec.Command("sleep", "30")
	if err := target.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_ = target.Process.Kill()
		_ = target.Wait()
	})
	identity, err := openMemrayProcessIdentity(target.Process.Pid)
	if err != nil {
		t.Fatal(err)
	}
	defer identity.close()
	binDir := t.TempDir()
	marker := filepath.Join(binDir, "gdb-called")
	gdbPath := filepath.Join(binDir, "gdb")
	if err := os.WriteFile(gdbPath, []byte("#!/bin/sh\n: > \"$MEMRAY_TEST_GDB_MARKER\"\nexit 1\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(gdbPath, 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", binDir)
	t.Setenv("MEMRAY_TEST_GDB_MARKER", marker)
	for _, layout := range []string{"legacy", "single runtime"} {
		t.Run(layout, func(t *testing.T) {
			bundle := t.TempDir()
			pythonPath := filepath.Join(bundle, "python")
			if layout == "single runtime" {
				pythonPath = filepath.Join(bundle, "runtimes", "py3.9", "python")
			}
			packagePath := filepath.Join(pythonPath, "memray")
			for name, content := range map[string]string{
				"__init__.py":                            "# memray",
				"commands/_attach.gdb":                   "call dlopen($libpath, 2)",
				"_memray.cpython-39-x86_64-linux-gnu.so": "extension",
				"_inject.cpython-39-x86_64-linux-gnu.so": "memray_schedule_client_direct",
			} {
				path := filepath.Join(packagePath, name)
				if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
					t.Fatal(err)
				}
			}
			profiler := &pythonMemoryProfiler{config: Config{Duration: time.Second}}
			ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
			defer cancel()
			err := profiler.runMemrayProcess(ctx, pythonMemoryProcess{
				pid: identity.pid, identity: identity, bundlePath: bundle,
			}, func([]memray.StackDelta) error {
				t.Fatal("unidentified target produced allocation data")
				return nil
			})
			if err == nil || !strings.Contains(err.Error(), "cannot detect target Python version") {
				t.Fatalf("runMemrayProcess() = %v, want unknown-version rejection", err)
			}
			if _, err := os.Stat(marker); !os.IsNotExist(err) {
				t.Fatalf("GDB was started for an unidentified target: %v", err)
			}
			if err := identity.validate(); err != nil {
				t.Fatalf("target did not survive rejection: %v", err)
			}
		})
	}
}

func TestPythonMemoryStartRejectsTooManyTargets(t *testing.T) {
	// Start only checks that GDB exists before validating targets; never run it.
	binDir := t.TempDir()
	if err := os.Symlink("/proc/self/exe", filepath.Join(binDir, "gdb")); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", binDir)
	profiler := &pythonMemoryProfiler{config: Config{
		PIDs:                 []int{1, 2},
		Duration:             time.Second,
		MaxProfilerProcesses: 1,
	}}
	err := profiler.Start(context.Background())
	if err == nil || !strings.Contains(err.Error(), "maximum=1, required=2") {
		t.Fatalf("Start() error = %v, want target-count rejection before attach", err)
	}
	if len(profiler.targets) != 0 {
		t.Fatalf("Start() prepared %d targets before rejecting the request", len(profiler.targets))
	}
}

func TestParsePythonMemoryStackMode(t *testing.T) {
	tests := []struct {
		value string
		want  memray.StackMode
	}{
		{"", memray.StackModePython},
		{"python", memray.StackModePython},
		{"hybrid", memray.StackModeHybrid},
		{"native", memray.StackModeNative},
	}
	for _, test := range tests {
		got, err := parsePythonMemoryStackMode(test.value)
		if err != nil {
			t.Fatalf("parsePythonMemoryStackMode(%q): %v", test.value, err)
		}
		if got != test.want {
			t.Fatalf("parsePythonMemoryStackMode(%q) = %d, want %d", test.value, got, test.want)
		}
	}

	if _, err := parsePythonMemoryStackMode("mixed"); err == nil {
		t.Fatal("parsePythonMemoryStackMode(mixed) returned nil error")
	}
}
