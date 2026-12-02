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
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	promprocfs "github.com/prometheus/procfs"
	"golang.org/x/sys/unix"

	"github.com/ccfos/huatuo/internal/executil"
	"github.com/ccfos/huatuo/internal/log"
	"github.com/ccfos/huatuo/internal/pod"
	"github.com/ccfos/huatuo/internal/profiler/memray"
	pythonruntime "github.com/ccfos/huatuo/internal/profiler/runtime/python"
	"github.com/ccfos/huatuo/internal/profiling/pipeline"
	"github.com/ccfos/huatuo/internal/profiling/profile"
	"github.com/ccfos/huatuo/internal/utils/netutil"
	"github.com/ccfos/huatuo/pkg/types"
)

type pythonMemoryProcess struct {
	pid        int
	bundlePath string
	identity   *memrayProcessIdentity
	labels     []types.ProfileLabel
}

type pythonMemoryProfiler struct {
	config       Config
	targets      []pythonMemoryProcess
	stackMode    memray.StackMode
	mergeThreads bool
}

const (
	memrayHeaderReadTimeout           = 10 * time.Second
	memrayShutdownGracePeriod         = 2 * time.Second
	memrayControlResponseTimeout      = 12 * time.Second
	maxMemrayControlResponseSizeBytes = 1 << 20
)

type memrayProcessIdentity struct {
	pid          int
	namespacePID uint64
	startTime    uint64
	pidfd        int
	closeOnce    sync.Once
}

func readMemrayProcessStartTime(pid int) (uint64, error) {
	process, err := promprocfs.NewProc(pid)
	if err != nil {
		return 0, err
	}
	stat, err := process.Stat()
	if err != nil {
		return 0, err
	}
	return stat.Starttime, nil
}

func openMemrayProcessIdentity(pid int) (*memrayProcessIdentity, error) {
	identity := &memrayProcessIdentity{pid: pid, pidfd: -1}
	if pidfd, err := unix.PidfdOpen(pid, 0); err == nil {
		identity.pidfd = pidfd
	} else if errors.Is(err, unix.ESRCH) {
		return nil, fmt.Errorf("target PID %d exited before identity capture", pid)
	}

	startTime, err := readMemrayProcessStartTime(pid)
	if err != nil {
		identity.close()
		return nil, fmt.Errorf("read target PID %d start time: %w", pid, err)
	}
	identity.startTime = startTime
	identity.namespacePID, err = readMemrayNamespacePID(pid)
	if err != nil {
		identity.close()
		return nil, err
	}
	if err := identity.validate(); err != nil {
		identity.close()
		return nil, err
	}
	return identity, nil
}

func readMemrayNamespacePID(pid int) (uint64, error) {
	process, err := promprocfs.NewProc(pid)
	if err != nil {
		return 0, err
	}
	status, err := process.NewStatus()
	if err != nil {
		return 0, fmt.Errorf("read target PID %d namespace PID: %w", pid, err)
	}
	if len(status.NSpids) > 0 {
		return status.NSpids[len(status.NSpids)-1], nil
	}
	// Old kernels can omit NSpid; the visible PID is safe only in our PID namespace.
	selfNS, err := os.Readlink("/proc/self/ns/pid")
	if err != nil {
		return 0, err
	}
	targetNS, err := os.Readlink(fmt.Sprintf("/proc/%d/ns/pid", pid))
	if err != nil {
		return 0, err
	}
	if selfNS != targetNS {
		return 0, fmt.Errorf("cannot determine namespace PID for target PID %d: NSpid is unavailable", pid)
	}
	return uint64(pid), nil
}

func (identity *memrayProcessIdentity) validateStreamHeader(header memray.Header) error {
	if err := identity.validate(); err != nil {
		return err
	}
	if header.Pid <= 0 || identity.namespacePID == 0 || uint64(header.Pid) != identity.namespacePID {
		return fmt.Errorf("Memray stream PID %d does not match target PID %d (namespace PID %d)",
			header.Pid, identity.pid, identity.namespacePID)
	}
	return nil
}

// ownsSocket inspects the target's network namespace and file descriptors.
// A TCP table entry alone proves nothing: every process in that netns sees it.
func (identity *memrayProcessIdentity) ownsSocket(server, client *net.TCPAddr) (bool, error) {
	if err := identity.validate(); err != nil {
		return false, err
	}
	fs, err := promprocfs.NewFS(fmt.Sprintf("/proc/%d", identity.pid))
	if err != nil {
		return false, err
	}
	sockets, err := fs.NetTCP() //nolint:staticcheck // Read the target netns without switching the profiler's thread.
	if err != nil {
		return false, fmt.Errorf("read target PID %d TCP sockets: %w", identity.pid, err)
	}
	process, err := promprocfs.NewProc(identity.pid)
	if err != nil {
		return false, err
	}
	fds, err := process.FileDescriptorTargets()
	if err != nil {
		return false, fmt.Errorf("read target PID %d socket descriptors: %w", identity.pid, err)
	}
	for _, socket := range sockets {
		if socket.LocalPort != uint64(server.Port) || !socket.LocalAddr.Equal(server.IP) {
			continue
		}
		if client == nil {
			if socket.St != 0x0a { // TCP_LISTEN
				continue
			}
		} else if (socket.St != 0x01 && socket.St != 0x08) || // TCP_ESTABLISHED or TCP_CLOSE_WAIT
			socket.RemPort != uint64(client.Port) || !socket.RemAddr.Equal(client.IP) {
			continue
		}
		if socket.Inode != 0 && slices.Contains(fds, fmt.Sprintf("socket:[%d]", socket.Inode)) {
			return true, identity.validate()
		}
	}
	return false, nil
}

// The session owner closes listener on cancellation, including while Accept blocks.
func (identity *memrayProcessIdentity) acceptControlConnection(listener net.Listener) (net.Conn, error) {
	for {
		conn, err := listener.Accept()
		if err != nil {
			return nil, err
		}
		targetAddress, targetOK := conn.RemoteAddr().(*net.TCPAddr)
		profilerAddress, profilerOK := conn.LocalAddr().(*net.TCPAddr)
		if !targetOK || !profilerOK {
			_ = conn.Close()
			return nil, errors.New("Memray control connection must use TCP")
		}
		// The target is the client here; its connected socket must match both
		// endpoints and belong to the captured PID, not just the same netns.
		owned, err := identity.ownsSocket(targetAddress, profilerAddress)
		if err != nil {
			_ = conn.Close()
			return nil, err
		}
		if owned {
			return conn, nil
		}
		_ = conn.Close()
		log.Debugf("memray rejected foreign control connection from %s for PID %d", targetAddress, identity.pid)
	}
}

func (identity *memrayProcessIdentity) validateDataConnection(ctx context.Context, conn net.Conn) error {
	server, serverOK := conn.RemoteAddr().(*net.TCPAddr)
	client, clientOK := conn.LocalAddr().(*net.TCPAddr)
	if !serverOK || !clientOK {
		return errors.New("Memray data connection must use TCP")
	}
	ctx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	ticker := time.NewTicker(10 * time.Millisecond)
	defer ticker.Stop()
	for {
		owned, err := identity.ownsSocket(server, client)
		if err != nil {
			return err
		}
		if owned {
			return nil
		}
		// accept() can lag the dial; verify its inode once the target owns it.
		select {
		case <-ctx.Done():
			return fmt.Errorf("Memray data connection at %s is not owned by target PID %d: %w", server, identity.pid, ctx.Err())
		case <-ticker.C:
		}
	}
}

func (identity *memrayProcessIdentity) validate() error {
	if identity == nil {
		return errors.New("missing Memray target identity")
	}
	if identity.pidfd >= 0 {
		if err := unix.PidfdSendSignal(identity.pidfd, 0, nil, 0); err != nil {
			return fmt.Errorf("target PID %d is no longer running: %w", identity.pid, err)
		}
	}
	startTime, err := readMemrayProcessStartTime(identity.pid)
	if err != nil {
		return fmt.Errorf("revalidate target PID %d: %w", identity.pid, err)
	}
	if startTime != identity.startTime {
		return fmt.Errorf(
			"target PID %d identity changed: start time was %d, now %d",
			identity.pid,
			identity.startTime,
			startTime,
		)
	}
	return nil
}

func (identity *memrayProcessIdentity) close() {
	if identity == nil {
		return
	}
	identity.closeOnce.Do(func() {
		if identity.pidfd >= 0 {
			_ = unix.Close(identity.pidfd)
		}
	})
}

// An abstract Unix socket provides a cross-process lock without stale files or
// a writable /run directory. The target payload guards agents in other namespaces.
func (identity *memrayProcessIdentity) lockSession() (*net.UnixConn, error) {
	if err := identity.validate(); err != nil {
		return nil, err
	}
	pidNamespace, err := os.Readlink("/proc/self/ns/pid")
	if err != nil {
		return nil, fmt.Errorf("read profiler PID namespace: %w", err)
	}
	name := fmt.Sprintf("@huatuo-memray-%s-%d-%d", pidNamespace, identity.pid, identity.startTime)
	lock, err := net.ListenUnixgram("unixgram", &net.UnixAddr{Net: "unixgram", Name: name})
	if err != nil {
		if errors.Is(err, unix.EADDRINUSE) {
			return nil, fmt.Errorf("Memray session already active for PID %d (start time %d)", identity.pid, identity.startTime)
		}
		return nil, fmt.Errorf("lock Memray session: %w", err)
	}
	if err := identity.validate(); err != nil {
		_ = lock.Close()
		return nil, err
	}
	return lock, nil
}

func pyBoolLiteral(v bool) string {
	if v {
		return "True"
	}
	return "False"
}

func interruptMemrayHeaderReadOnContextDone(ctx context.Context, conn net.Conn) func() {
	done := make(chan struct{})
	stop := context.AfterFunc(ctx, func() {
		defer close(done)
		// A successful header read may race cancellation. Interrupt the read
		// without closing the socket that must drain the stream's trailer.
		_ = conn.SetReadDeadline(time.Now())
	})
	var stopOnce sync.Once
	return func() {
		stopOnce.Do(func() {
			if !stop() {
				<-done
			}
		})
	}
}

func setMemrayHeaderReadDeadline(ctx context.Context, conn net.Conn) error {
	deadline := time.Now().Add(memrayHeaderReadTimeout)
	if contextDeadline, ok := ctx.Deadline(); ok && contextDeadline.Before(deadline) {
		deadline = contextDeadline
	}
	return conn.SetReadDeadline(deadline)
}

// The shutdown bound must not depend on the flush loop reaching ctx.Done.
// Keep the connection open briefly for the target's final records and trailer.
func closeMemrayStreamOnContextDone(ctx context.Context, conn net.Conn, grace time.Duration) func() {
	finished := make(chan struct{})
	done := make(chan struct{})
	go func() {
		defer close(done)
		select {
		case <-finished:
			return
		case <-ctx.Done():
		}
		timer := time.NewTimer(grace)
		defer timer.Stop()
		select {
		case <-finished:
		case <-timer.C:
			_ = conn.Close()
		}
	}()
	return func() {
		close(finished)
		<-done
	}
}

func targetHasDifferentNetNamespace(pid int) (bool, error) {
	selfNamespace, err := netutil.NetNamespaceInumByPID(os.Getpid())
	if err != nil {
		return false, fmt.Errorf("read profiler netns: %w", err)
	}
	targetNamespace, err := netutil.NetNamespaceInumByPID(pid)
	if err != nil {
		return false, fmt.Errorf("read target PID %d netns: %w", pid, err)
	}
	return selfNamespace != targetNamespace, nil
}

func dialLivePort(ctx context.Context, pid, port int, timeout time.Duration) (net.Conn, error) {
	addr := fmt.Sprintf("127.0.0.1:%d", port)
	inTargetNetNS, err := targetHasDifferentNetNamespace(pid)
	if err != nil {
		return nil, err
	}
	if !inTargetNetNS {
		dialer := net.Dialer{Timeout: timeout}
		return dialer.DialContext(ctx, "tcp", addr)
	}
	return dialInNetNS(ctx, pid, addr, timeout)
}

func listenInNetNS(pid int, addr string) (net.Listener, error) {
	selfNS, err := os.Open("/proc/self/ns/net")
	if err != nil {
		return nil, fmt.Errorf("open self netns: %w", err)
	}
	defer selfNS.Close()

	targetNS, err := os.Open(fmt.Sprintf("/proc/%d/ns/net", pid))
	if err != nil {
		return nil, fmt.Errorf("open target netns: %w", err)
	}
	defer targetNS.Close()

	runtime.LockOSThread()
	restored := false
	defer func() {
		if restored {
			runtime.UnlockOSThread()
		}
	}()

	if err := unix.Setns(int(targetNS.Fd()), unix.CLONE_NEWNET); err != nil {
		restored = true
		return nil, fmt.Errorf("setns to target: %w", err)
	}

	ln, err := net.Listen("tcp", addr)

	restoreErr := unix.Setns(int(selfNS.Fd()), unix.CLONE_NEWNET)
	if restoreErr != nil {
		if ln != nil {
			_ = ln.Close()
		}
		return nil, fmt.Errorf("restore netns: %w", restoreErr)
	}
	restored = true
	if err != nil {
		return nil, err
	}
	return ln, nil
}

func pickFreePortInNetNS(pid int) (int, error) {
	ln, err := listenInNetNS(pid, "127.0.0.1:0")
	if err != nil {
		return 0, err
	}
	defer ln.Close()
	return ln.Addr().(*net.TCPAddr).Port, nil
}

func dialInNetNS(ctx context.Context, pid int, addr string, timeout time.Duration) (net.Conn, error) {
	selfNS, err := os.Open("/proc/self/ns/net")
	if err != nil {
		return nil, fmt.Errorf("open self netns: %w", err)
	}
	defer selfNS.Close()

	targetNS, err := os.Open(fmt.Sprintf("/proc/%d/ns/net", pid))
	if err != nil {
		return nil, fmt.Errorf("open target netns: %w", err)
	}
	defer targetNS.Close()

	runtime.LockOSThread()
	restored := false
	defer func() {
		if restored {
			runtime.UnlockOSThread()
		}
	}()

	if err := unix.Setns(int(targetNS.Fd()), unix.CLONE_NEWNET); err != nil {
		restored = true
		return nil, fmt.Errorf("setns to target: %w", err)
	}

	dialer := net.Dialer{Timeout: timeout}
	conn, err := dialer.DialContext(ctx, "tcp", addr)

	restoreErr := unix.Setns(int(selfNS.Fd()), unix.CLONE_NEWNET)
	if restoreErr != nil {
		if conn != nil {
			_ = conn.Close()
		}
		return nil, fmt.Errorf("restore netns: %w", restoreErr)
	}
	restored = true
	if err != nil {
		return nil, err
	}
	return conn, nil
}

// invokeInjector loads memray _inject*.so into target via gdb and schedules memray client on the main thread.
// It returns the combined gdb output for diagnostics.
func invokeInjector(
	ctx context.Context,
	identity *memrayProcessIdentity,
	hostPythonDir string,
	injectorPath string,
	ctrlPort int,
) (string, string, error) {
	if err := identity.validate(); err != nil {
		return "", "", err
	}
	pid := identity.pid
	targetInjector := injectorPath
	scriptPath := filepath.Join(hostPythonDir, "memray", "commands", "_attach.gdb")
	useScheduleDirect := false
	if version, ok, err := pythonruntime.DetectPythonVersion(pid); err != nil {
		return "", "", fmt.Errorf("detect target python version: %w", err)
	} else if !ok || (version.Major == 3 && version.Minor <= 6) {
		useScheduleDirect = true
	}
	scheduleSymbol := "memray_spawn_client"
	if useScheduleDirect {
		scheduleSymbol = "memray_schedule_client_direct"
	}

	origContent, err := os.ReadFile(scriptPath)
	if err != nil {
		return "", scheduleSymbol, fmt.Errorf("read gdb script: %w", err)
	}
	adapted := adaptMemrayInjectorScript(string(origContent), scheduleSymbol)

	tmpScript, err := os.CreateTemp("", "memray_attach_schedule_*.gdb")
	if err != nil {
		return "", scheduleSymbol, fmt.Errorf("create temp gdb script: %w", err)
	}
	defer os.Remove(tmpScript.Name())
	if _, err := tmpScript.WriteString(adapted); err != nil {
		tmpScript.Close()
		return "", scheduleSymbol, fmt.Errorf("write temp gdb script: %w", err)
	}
	tmpScript.Close()
	scriptPath = tmpScript.Name()

	args := []string{
		"-batch",
		"-p", strconv.Itoa(pid),
		"-nx",
		"-nw",
		"-iex=set auto-solib-add off",
		fmt.Sprintf("-ex=set $rtld_now=(int)%d", gdbRTLDNow),
		fmt.Sprintf("-ex=set $target_libpath=%q", targetInjector),
		fmt.Sprintf("-ex=set $port=%d", ctrlPort),
		fmt.Sprintf("-x=%s", scriptPath),
	}

	if err := identity.validate(); err != nil {
		return "", scheduleSymbol, err
	}
	res, runErr := executil.Run(ctx, executil.Spec{Path: "gdb", Args: args})
	output := string(res.Stdout) + string(res.Stderr)
	if runErr != nil {
		if errors.Is(runErr, executil.ErrRunCanceled) {
			return output, scheduleSymbol, ctx.Err()
		}
		// Include diagnostics in the error: API jobs need them even when the
		// child profiler's debug log is not forwarded to the node agent.
		return output, scheduleSymbol, fmt.Errorf("run GDB injector: %w; output tail: %q", runErr, tailLines(output, 40))
	}

	// The gdb script prints either "SUCCESS" or "FAILURE" when it reaches the injection breakpoint.
	// If neither appears, we likely never hit the breakpoint (idle target) or the script aborted early.
	if !strings.Contains(output, "MEMRAY: Attached to process.") {
		return output, scheduleSymbol, fmt.Errorf("gdb injector missing attach banner; output tail: %q", tailLines(output, 40))
	}
	if !strings.Contains(output, "SUCCESS") && !strings.Contains(output, "FAILURE") {
		return output, scheduleSymbol, fmt.Errorf("gdb injector did not reach injection breakpoint; output tail: %q", tailLines(output, 60))
	}
	if strings.Contains(output, "FAILURE") {
		return output, scheduleSymbol, fmt.Errorf("gdb injector reported failure; output tail: %q", tailLines(output, 60))
	}

	// Defer to live socket connection to confirm memray started and bound its live socket.
	return output, scheduleSymbol, nil
}

func adaptMemrayInjectorScript(original, scheduleSymbol string) string {
	adapted := original
	// In container scenarios gdb may fail to read symbols from the injected .so (mount namespaces),
	// so avoid relying on `sharedlibrary <path>` + direct symbol calls. Use dlsym() on the dlopen()
	// handle to resolve the injection function inside the target process.
	adapted = strings.ReplaceAll(adapted, "call (void*)dlopen($libpath, $rtld_now)", "set $handle = (void*)dlopen($target_libpath, $rtld_now)")
	adapted = strings.ReplaceAll(adapted, "eval \"sharedlibrary %s\", $libpath", "")
	adapted = strings.ReplaceAll(
		adapted,
		`p (int)memray_spawn_client($port) ? "FAILURE" : "SUCCESS"`,
		fmt.Sprintf(
			`set $fn = (void*)dlsym($handle, "%s")
    p (char*)dlerror()
    if $fn == 0
        p "FAILURE"
    else
        p ((int (*)(int))$fn)($port) ? "FAILURE" : "SUCCESS"
    end`,
			scheduleSymbol,
		),
	)
	return adapted
}

func tailLines(s string, n int) string {
	if n <= 0 || s == "" {
		return ""
	}
	// A line limit alone does not bound a long debugger line in API errors.
	const maxBytes = 8 << 10
	if len(s) > maxBytes {
		s = s[len(s)-maxBytes:]
	}
	lines := strings.Split(s, "\n")
	if len(lines) <= n {
		return s
	}
	return strings.Join(lines[len(lines)-n:], "\n")
}

func pythonMemoryEntry(pid int) string {
	const fallback = "python"
	exe, err := os.Readlink(fmt.Sprintf("/proc/%d/exe", pid))
	if err != nil {
		return fallback
	}
	base := filepath.Base(exe)
	if !hasExecutablePrefix(base, "python") {
		return fallback
	}

	cmdline, err := os.ReadFile(fmt.Sprintf("/proc/%d/cmdline", pid))
	if err != nil || len(cmdline) == 0 {
		return fallback
	}
	// Preserve empty option values rather than shifting later arguments forward.
	parts := strings.Split(string(cmdline), "\x00")
	if len(parts) < 2 {
		return fallback
	}
	return pythonMemoryEntryFromArgs(parts[1:])
}

func pythonMemoryEntryFromArgs(args []string) string {
	const fallback = "python"
	for i := 0; i < len(args); i++ {
		arg := args[i]
		switch arg {
		case "-B", "-E", "-I", "-O", "-OO", "-s", "-S", "-u", "-v":
			continue
		case "-m":
			if i+1 >= len(args) || args[i+1] == "" {
				return fallback
			}
			module := args[i+1]
			for _, part := range strings.Split(module, ".") {
				if part == "" {
					return fallback
				}
				for j, c := range part {
					if c != '_' && !(c >= 'a' && c <= 'z') && !(c >= 'A' && c <= 'Z') &&
						!(j > 0 && c >= '0' && c <= '9') {
						return fallback
					}
				}
			}
			return module
		case "--":
			i++
			if i >= len(args) {
				return fallback
			}
			arg = args[i]
		default:
			// -c code and unknown options/values are not telemetry identifiers.
			if arg == "" || strings.HasPrefix(arg, "-") {
				return fallback
			}
		}
		name := filepath.Base(arg)
		switch filepath.Ext(name) {
		case ".py", ".pyw", ".pyz":
		default:
			return fallback
		}
		for _, c := range name {
			if c != '_' && c != '-' && c != '.' && !(c >= 'a' && c <= 'z') &&
				!(c >= 'A' && c <= 'Z') && !(c >= '0' && c <= '9') {
				return fallback
			}
		}
		return name
	}
	return fallback
}

func createMemraySessionFile(tmp *os.Root, name string) error {
	file, err := tmp.OpenFile(name, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return err
	}
	if err := file.Close(); err != nil {
		return errors.Join(err, tmp.Remove(name))
	}
	return nil
}

// runMemraySession starts memray attach (socket destination), reads the stream,
// and emits per-interval deltas to recordFn.
func (p *pythonMemoryProfiler) runMemraySession(
	identity *memrayProcessIdentity,
	ctx context.Context,
	hostPythonDir string,
	injectorPath string,
	pythonPath string,
	metric string,
	recordFn func([]memray.StackDelta) error,
) error {
	if err := identity.validate(); err != nil {
		return err
	}
	pid := identity.pid
	root, err := os.OpenRoot(fmt.Sprintf("/proc/%d/root", pid))
	if err != nil {
		return fmt.Errorf("open target PID %d root for Memray session: %w", pid, err)
	}
	tmp, err := root.OpenRoot("tmp")
	_ = root.Close()
	if err != nil {
		return fmt.Errorf("open target PID %d /tmp for Memray session: %w", pid, err)
	}
	defer tmp.Close()
	if err := identity.validate(); err != nil {
		return err
	}
	sessionFile := fmt.Sprintf(".huatuo-memray-session-%d-%d", pid, time.Now().UnixNano())
	if err := createMemraySessionFile(tmp, sessionFile); err != nil {
		return fmt.Errorf("Memray needs writable /tmp in target PID %d to manage tracking: %w", pid, err)
	}
	// Remove through the original directory even if the target exits. A late
	// payload cannot start after removal, and the target need not unlink it.
	removeSessionFile := func() {
		if err := tmp.Remove(sessionFile); err != nil && !errors.Is(err, os.ErrNotExist) {
			log.Warnf("remove Memray session file %q for PID %d: %v", sessionFile, pid, err)
		}
	}
	defer removeSessionFile()

	inTargetNetNS, err := targetHasDifferentNetNamespace(pid)
	if err != nil {
		return err
	}

	// Prepare control server for memray injector side channel.
	var ctrlLn net.Listener
	if inTargetNetNS {
		if err := identity.validate(); err != nil {
			return err
		}
		ctrlLn, err = listenInNetNS(pid, "127.0.0.1:0")
	} else {
		ctrlLn, err = net.Listen("tcp", "127.0.0.1:0")
	}
	if err != nil {
		return fmt.Errorf("listen control channel: %w", err)
	}
	defer ctrlLn.Close()

	ctrlPort := ctrlLn.Addr().(*net.TCPAddr).Port
	if ctrlPort == 0 {
		return fmt.Errorf("listen control channel: invalid port")
	}

	// Find a free port for SocketDestination (using helper).
	var livePort int
	if inTargetNetNS {
		if err := identity.validate(); err != nil {
			return err
		}
		livePort, err = pickFreePortInNetNS(pid)
	} else {
		var liveLn net.Listener
		liveLn, err = net.Listen("tcp", "127.0.0.1:0")
		if err == nil {
			livePort = liveLn.Addr().(*net.TCPAddr).Port
			liveLn.Close() // memray will bind; we only used it to pick the port.
		}
	}
	if err != nil {
		return fmt.Errorf("listen data channel: %w", err)
	}
	if livePort == 0 {
		return fmt.Errorf("listen data channel: invalid port")
	}

	log.Debugf(
		"memray attach pid=%d ctrlPort=%d livePort=%d differentNetNS=%v",
		pid,
		ctrlPort,
		livePort,
		inTargetNetNS,
	)

	// Build payload for the target process: Tracker with SocketDestination.
	stackMode := p.stackMode
	nativeTraces := stackMode != memray.StackModePython
	trackerCall := fmt.Sprintf(
		"memray.Tracker(destination=memray.SocketDestination(server_port=%d), native_traces=%v, follow_fork=%v, trace_python_allocators=%v)",
		livePort,
		pyBoolLiteral(nativeTraces),
		pyBoolLiteral(false),
		pyBoolLiteral(false),
	)

	if pythonPath == "" {
		return fmt.Errorf("empty memray python path")
	}
	if p.config.Duration < 0 {
		return fmt.Errorf("invalid duration: %s", p.config.Duration)
	}

	payload := buildAttachPayload(
		trackerCall, int(p.config.Duration/time.Second), pythonPath, "/tmp/"+sessionFile, livePort,
	)

	// Spawn goroutine to accept control channel and deliver payload.
	// Closing ctrlDoneCh publishes the control result to every startup check,
	// even when the reply arrives before the data connection.
	var ctrlErr error
	ctrlDoneCh := make(chan struct{})
	var ctrlConnMu sync.Mutex
	var ctrlConn net.Conn
	ctrlClosing := false
	closeControlChannel := func() {
		ctrlConnMu.Lock()
		ctrlClosing = true
		conn := ctrlConn
		ctrlConnMu.Unlock()

		_ = ctrlLn.Close()
		if conn != nil {
			_ = conn.Close()
		}
	}
	defer func() {
		closeControlChannel()
		<-ctrlDoneCh
	}()
	go func() {
		defer close(ctrlDoneCh)
		conn, err := identity.acceptControlConnection(ctrlLn)
		if err != nil {
			ctrlErr = err
			return
		}
		ctrlConnMu.Lock()
		if ctrlClosing {
			ctrlConnMu.Unlock()
			_ = conn.Close()
			ctrlErr = net.ErrClosed
			return
		}
		ctrlConn = conn
		ctrlConnMu.Unlock()
		defer func() {
			_ = conn.Close()
			ctrlConnMu.Lock()
			if ctrlConn == conn {
				ctrlConn = nil
			}
			ctrlConnMu.Unlock()
		}()
		if err := conn.SetDeadline(time.Now().Add(memrayControlResponseTimeout)); err != nil {
			ctrlErr = err
			return
		}
		log.Debugf("memray control channel connected pid=%d", pid)
		if _, err := conn.Write([]byte(payload)); err != nil {
			ctrlErr = err
			return
		}
		if err := conn.(*net.TCPConn).CloseWrite(); err != nil {
			ctrlErr = err
			return
		}
		log.Debugf("memray control payload sent pid=%d", pid)
		limited := &io.LimitedReader{R: conn, N: maxMemrayControlResponseSizeBytes + 1}
		resp, err := io.ReadAll(limited)
		if err != nil {
			ctrlErr = err
			return
		}
		if len(resp) > maxMemrayControlResponseSizeBytes {
			ctrlErr = fmt.Errorf(
				"memray control response exceeds %d bytes",
				maxMemrayControlResponseSizeBytes,
			)
			return
		}
		if len(resp) > 0 {
			ctrlErr = fmt.Errorf("memray control response: %s", resp)
		}
	}()

	// Kick off injector via memray _inject*.so using gdb attach (async).
	gdbOutput, scheduleSymbol, err := invokeInjector(ctx, identity, hostPythonDir, injectorPath, ctrlPort)
	if err != nil {
		return err
	}
	log.Debugf("memray gdb injector result pid=%d schedule=%s", pid, scheduleSymbol)
	log.Debugf("memray gdb injector output (tail):\n%s", tailLines(gdbOutput, 20))

	select {
	case <-ctrlDoneCh:
		if ctrlErr != nil {
			return fmt.Errorf("control channel error: %w", ctrlErr)
		}
	default:
	}

	// Connect to live data socket and decode memray stream.
	var dataConn net.Conn
	liveAddress := &net.TCPAddr{IP: net.IPv4(127, 0, 0, 1), Port: livePort}
	for i := 0; i < 30; i++ {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-ctrlDoneCh:
			if ctrlErr != nil {
				return fmt.Errorf("control channel error: %w", ctrlErr)
			}
		default:
		}
		if err := identity.validate(); err != nil {
			return err
		}
		owned, ownershipErr := identity.ownsSocket(liveAddress, nil)
		if ownershipErr != nil {
			return ownershipErr
		}
		err = fmt.Errorf("no Memray listener at %s owned by target PID %d", liveAddress, pid)
		if owned {
			dataConn, err = dialLivePort(ctx, pid, livePort, 2*time.Second)
			if err == nil {
				break
			}
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(200 * time.Millisecond):
		}
	}
	if err != nil {
		return fmt.Errorf("dial live port: %w; gdb output tail: %q", err, tailLines(gdbOutput, 60))
	}
	log.Debugf("memray live socket connected pid=%d port=%d", pid, livePort)
	defer dataConn.Close()
	if err := identity.validateDataConnection(ctx, dataConn); err != nil {
		return err
	}

	reader := bufio.NewReader(dataConn)
	interval := p.config.AggregationInterval
	if interval <= 0 {
		interval = 10 * time.Second
	}
	if err := setMemrayHeaderReadDeadline(ctx, dataConn); err != nil {
		return fmt.Errorf("set Memray header read deadline: %w", err)
	}
	// Arm cancellation after the initial deadline so it cannot be overwritten.
	stopHeaderReadInterrupt := interruptMemrayHeaderReadOnContextDone(ctx, dataConn)
	defer stopHeaderReadInterrupt()

	dec, header, err := memray.NewStreamDecoder(reader, memray.Options{
		MergeThreads:    p.mergeThreads,
		Metric:          metric,
		StackMode:       stackMode,
		NativeSymbolPID: int32(pid),
	})
	if err != nil {
		if ctxErr := ctx.Err(); ctxErr != nil {
			return ctxErr
		}
		return fmt.Errorf("decode memray stream: %w", err)
	}
	if err := identity.validateStreamHeader(header); err != nil {
		return err
	}
	// Join any header cancellation callback before clearing its read deadline.
	// The stream watchdog then owns closing the socket after the drain grace.
	stopHeaderReadInterrupt()
	if err := dataConn.SetReadDeadline(time.Time{}); err != nil {
		return fmt.Errorf("clear Memray stream read deadline: %w", err)
	}
	stopStreamContextClose := closeMemrayStreamOnContextDone(ctx, dataConn, memrayShutdownGracePeriod)
	defer stopStreamContextClose()
	log.Debugf(
		"memray stream header pid=%d fileFormat=%d nativeTraces=%v tracePyAlloc=%v mainTid=%d skipFrames=%d pyver=%d",
		header.Pid,
		header.FileFormat,
		header.NativeTraces,
		header.TracePyAlloc,
		header.MainTid,
		header.SkipFrames,
		header.PythonVersion,
	)
	if stackMode != memray.StackModePython && !header.NativeTraces {
		return errors.New("native/hybrid stacks requested but the stream has native traces disabled")
	}

	errCh := make(chan error, 1)
	readerDone := make(chan struct{})
	defer func() {
		_ = dataConn.Close()
		<-readerDone
	}()
	go func() {
		defer close(readerDone)
		for {
			ok, err := dec.NextRecord()
			if err != nil {
				errCh <- err
				return
			}
			if !ok {
				// Keep successful completion distinct from every decoder error.
				errCh <- nil
				return
			}
		}
	}()

	ticker := time.NewTicker(interval)
	defer ticker.Stop()

	flush := func() error {
		deltas := dec.FlushDelta("")
		if len(deltas) != 0 {
			if err := recordFn(deltas); err != nil {
				return err
			}
		}
		log.Debugf("memray deltas flushed pid=%d stacks=%d", pid, len(deltas))
		return nil
	}

	ctxDone := ctx.Done()
	// The payload can fail after opening the data socket and writing a trailer.
	// A retained profile is complete only after both channels succeed.
	controlDone := ctrlDoneCh
	streamResult := errCh
	var controlWait <-chan time.Time
	for controlDone != nil || streamResult != nil {
		if controlDone != nil && controlWait == nil && (streamResult == nil || ctx.Err() != nil) {
			// After the trailer or cancellation, do not wait out the full
			// startup deadline for the peer's final control response.
			controlWait = time.After(memrayShutdownGracePeriod)
		}
		select {
		case <-controlDone:
			if ctrlErr != nil {
				return fmt.Errorf("control channel error: %w", ctrlErr)
			}
			controlDone = nil
			controlWait = nil
		case <-controlWait:
			return errors.New("timed out waiting for Memray control response")
		case <-ticker.C:
			if streamResult == nil {
				continue
			}
			if err := flush(); err != nil {
				return err
			}
		case err := <-streamResult:
			// The trailer confirms that pending frees were drained. A watchdog
			// close bounds shutdown, but cannot certify a retained-memory result.
			if err != nil {
				return fmt.Errorf("incomplete Memray capture before trailer: %w", err)
			}
			streamResult = nil
		case <-ctxDone:
			removeSessionFile()
			// Drain through the same completion path; the independent watchdog
			// closes a stalled stream even if flushing is temporarily blocked.
			ctxDone = nil
		}
	}
	if ctx.Err() != nil && !profile.IsNormalStop(ctx) {
		return ctx.Err()
	}
	if err := flush(); err != nil {
		return err
	}
	ra, rf := dec.SkippedRanged()
	if bad := dec.BadParents(); bad > 0 {
		log.Debugf("memray malformed parent frames=%d pid=%d", bad, pid)
	}
	if ra > 0 || rf > 0 {
		log.Debugf("memray skipped ranged allocs=%d frees=%d pid=%d", ra, rf, pid)
	}
	return nil
}

// buildAttachPayload renders the Python payload executed inside the target.
func buildAttachPayload(
	trackerCall string,
	duration int,
	pythonPath string,
	sessionPath string,
	livePort int,
) string {
	dur := "0"
	if duration > 0 {
		dur = strconv.Itoa(duration)
	}
	return fmt.Sprintf(
		attachPayloadTemplate,
		pythonStringLiteral(pythonPath),
		pythonStringLiteral(sessionPath),
		livePort,
		trackerCall,
		dur,
	)
}

func pythonStringLiteral(value string) string {
	encoded, _ := json.Marshal(value)
	return string(encoded)
}

// Use RTLD_NOW | RTLD_GLOBAL to satisfy glibc; plain RTLD_NOW hit EINVAL in some environments.
const gdbRTLDNow = 0x102

// Each injection owns its tracker and timers. The target-side guard also covers
// profilers in different network namespaces, which do not share socket locks.
const attachPayloadTemplate = `
import atexit
import os
import socket
import sys
import threading
import time
from contextlib import suppress
from importlib.machinery import EXTENSION_SUFFIXES
MEMRAY_PYTHON_PATH = %s
SESSION_PATH = %s
LIVE_PORT = %d
CONNECTION_TIMEOUT = 10

class BareExceptionMessage(Exception):
    def __repr__(self):
        return self.args[0]

def require_memray_origin(name, expected_file):
    module = sys.modules.get(name)
    origin = getattr(getattr(module, "__spec__", None), "origin", None)
    filename = getattr(module, "__file__", None)
    if isinstance(origin, str) and isinstance(filename, str):
        with suppress(OSError, ValueError):
            if os.path.samefile(origin, expected_file) and os.path.samefile(filename, expected_file):
                return module
    raise BareExceptionMessage(
        "Memray module " + name + " is not from the selected runtime at " + MEMRAY_PYTHON_PATH
    )

def import_memray():
    package_path = os.path.join(MEMRAY_PYTHON_PATH, "memray")
    package_file = os.path.join(package_path, "__init__.py")
    if not os.path.isfile(package_file):
        raise BareExceptionMessage("Missing selected Memray package at " + package_file)
    for suffix in EXTENSION_SUFFIXES:
        native_file = os.path.join(package_path, "_memray" + suffix)
        if os.path.isfile(native_file):
            break
    else:
        raise BareExceptionMessage("Missing compatible Memray extension under " + package_path)

    # Import caching ignores sys.path. Never reload or replace modules the
    # application may be using, especially a loaded native extension.
    if "memray" in sys.modules:
        module = require_memray_origin("memray", package_file)
        require_memray_origin("memray._memray", native_file)
        return module
    if "memray._memray" in sys.modules:
        require_memray_origin("memray._memray", native_file)

    inserted_path = None
    if not sys.path or sys.path[0] != MEMRAY_PYTHON_PATH:
        inserted_path = MEMRAY_PYTHON_PATH
        sys.path.insert(0, inserted_path)
    try:
        import memray
        require_memray_origin("memray", package_file)
        require_memray_origin("memray._memray", native_file)
        return memray
    finally:
        # Package imports retain __path__; the application must not retain our
        # temporary import precedence, even if loading Memray failed.
        if inserted_path is not None:
            for index, path in enumerate(sys.path):
                # Preserve equal-valued entries added by application imports.
                if path is inserted_path:
                    del sys.path[index]
                    break

memray = import_memray()

class RepeatingTimer(threading.Thread):
    def __init__(self, interval, function):
        self._interval = interval
        self._function = function
        self._canceled = threading.Event()
        super().__init__()

    def cancel(self):
        self._canceled.set()

    def run(self):
        while not self._canceled.wait(self._interval):
            if self._function():
                break

class AttachSession:
    def __init__(self):
        self.lock = memray.__dict__.setdefault("_huatuo_attach_lock", threading.RLock())
        self.session_path = SESSION_PATH
        self.tracker = None
        self.threads = []

    def deactivate(self):
        with self.lock:
            if getattr(memray, "_huatuo_attach_owner", None) is not self:
                return
            try:
                print("memray: Deactivating tracking", file=sys.stderr)
            except Exception:
                pass
            try:
                self.tracker.__exit__(None, None, None)
            finally:
                memray._last_tracker = None
                memray._huatuo_attach_owner = None
                self.tracker = None
                for thread in self.threads:
                    thread.cancel()
                self.threads = []
                atexit.unregister(self.deactivate)

    def cancel_if_requested(self):
        if os.path.exists(self.session_path):
            return False
        self.deactivate()
        return True

    def activate(self, duration):
        if not self.lock.acquire(blocking=False):
            raise BareExceptionMessage("Memray session already active for this process")
        try:
            if (getattr(memray, "_last_tracker", None) is not None or
                    getattr(memray, "_huatuo_attach_owner", None) is not None):
                raise BareExceptionMessage("Memray session already active for this process")
            # A previous profiler may have exited before its payload ran.
            if not os.path.exists(self.session_path):
                raise BareExceptionMessage("Memray session canceled before activation")
            memray._huatuo_attach_owner = self
            startup_done = threading.Event()
            startup_aborted = threading.Event()
            deadline = time.monotonic() + CONNECTION_TIMEOUT

            def cancel_pending_connection():
                while not startup_done.wait(0.05):
                    if (not startup_aborted.is_set() and
                            os.path.exists(self.session_path) and
                            time.monotonic() < deadline):
                        continue
                    startup_aborted.set()
                    # SocketDestination blocks in accept() before __enter__.
                    # Wake it without acquiring the activation lock. Retry
                    # until construction finishes, including late listeners.
                    with suppress(OSError):
                        with socket.create_connection(("127.0.0.1", LIVE_PORT), timeout=0.2):
                            pass

            startup_watcher = threading.Thread(target=cancel_pending_connection, daemon=True)
            startup_watcher.start()
            try:
                tracker = %s
            finally:
                startup_done.set()
                startup_watcher.join()
            if startup_aborted.is_set() or not os.path.exists(self.session_path):
                # Never install allocator hooks for the cleanup connection.
                del tracker
                raise BareExceptionMessage("Memray connection canceled or timed out before activation")
            tracker.__enter__()
            self.tracker = tracker
            memray._last_tracker = tracker
            memray._huatuo_attach_owner = self
            try:
                atexit.register(self.deactivate)
                if duration > 0:
                    timer = threading.Timer(duration, self.deactivate)
                    timer.daemon = True
                    self.threads.append(timer)
                watcher = RepeatingTimer(0.2, self.cancel_if_requested)
                watcher.daemon = True
                self.threads.append(watcher)
                for thread in self.threads:
                    thread.start()
            except Exception:
                self.deactivate()
                raise
            try:
                print("memray: Tracking started", file=sys.stderr)
            except Exception:
                pass
        finally:
            if self.tracker is None and getattr(memray, "_huatuo_attach_owner", None) is self:
                memray._huatuo_attach_owner = None
            self.lock.release()

session = AttachSession()
session.activate(%s)
`

func (p *pythonMemoryProfiler) closeProcessIdentities() {
	for _, target := range p.targets {
		target.identity.close()
	}
	p.targets = nil
}

func (p *pythonMemoryProfiler) runMemrayProcess(
	ctx context.Context,
	target pythonMemoryProcess,
	recordFn func([]memray.StackDelta) error,
) error {
	if err := target.identity.validate(); err != nil {
		return err
	}
	ownership, err := target.identity.lockSession()
	if err != nil {
		return err
	}
	defer ownership.Close()
	hostPythonDir, version, known, err := pythonruntime.ResolveMemrayPythonPath(
		target.pid,
		target.bundlePath,
	)
	if err != nil {
		return fmt.Errorf("resolve Memray runtime: %w", err)
	}

	injectorName, err := pythonruntime.SelectMemrayInjector(
		hostPythonDir,
		version,
		known,
	)
	if err != nil {
		return fmt.Errorf("select Memray injector: %w", err)
	}
	if err := target.identity.validate(); err != nil {
		return err
	}
	containerPythonDir, err := pythonruntime.EnsureMemrayPython(
		ctx,
		target.pid,
		hostPythonDir,
		"",
		injectorName,
		version,
		known,
	)
	if err != nil {
		return fmt.Errorf("prepare Memray runtime: %w", err)
	}

	if err := p.runMemraySession(
		target.identity,
		ctx,
		hostPythonDir,
		filepath.Join(containerPythonDir, "memray", injectorName),
		containerPythonDir,
		"bytes",
		recordFn,
	); err != nil {
		// An interrupted startup has no complete capture, even on a normal stop.
		return fmt.Errorf("collect Memray session: %w", err)
	}
	return nil
}

func (p *pythonMemoryProfiler) Start(ctx context.Context) error {
	if _, err := exec.LookPath("gdb"); err != nil {
		return fmt.Errorf("Python memory profiling requires gdb in PATH: %w", err)
	}
	if p.config.Duration <= 0 || p.config.Duration%time.Second != 0 {
		return fmt.Errorf("Python memory profiling duration must be positive whole seconds: %s", p.config.Duration)
	}
	p.closeProcessIdentities()
	p.mergeThreads = p.config.PythonMemoryMergeThreads
	stackMode, err := parsePythonMemoryStackMode(p.config.PythonMemoryStackMode)
	if err != nil {
		return err
	}
	p.stackMode = stackMode
	bundlePath, err := pythonruntime.ResolveMemrayBundlePath(p.config.ToolDir)
	if err != nil {
		return err
	}
	pids, err := resolvePythonMemoryPIDs(&p.config)
	if err != nil {
		return err
	}
	if err := validateResolvedPIDs("Python", pids); err != nil {
		return err
	}
	// Every target holds a slot for the shared collection window. Queueing
	// extra targets could omit them entirely while reporting a successful job.
	if err := validateMaxProfilerProcesses("Python", pids, p.config.MaxProfilerProcesses); err != nil {
		return err
	}
	if len(p.config.PIDs) > 0 {
		if err := validateProcessExecutables("Python", "python", pids); err != nil {
			return err
		}
		if err := validateExpectedExecPath(pids, p.config.ExecPath); err != nil {
			return err
		}
	}
	if err := pythonruntime.ValidateMemrayBundle(bundlePath); err != nil {
		return fmt.Errorf("validate Memray bundle: %w", err)
	}
	for _, pid := range pids {
		if err := ctx.Err(); err != nil {
			p.closeProcessIdentities()
			return err
		}
		identity, err := openMemrayProcessIdentity(pid)
		if err != nil {
			p.closeProcessIdentities()
			return err
		}
		labels, err := readProcessLabels(pid)
		if err == nil {
			labels = append(labels, types.ProfileStringLabel("python_entry", pythonMemoryEntry(pid)))
			labels, err = types.NormalizeLabels(labels)
		}
		if err != nil {
			identity.close()
			p.closeProcessIdentities()
			return fmt.Errorf("read Python memory process %d metadata: %w", pid, err)
		}
		p.targets = append(p.targets, pythonMemoryProcess{
			pid:        pid,
			bundlePath: bundlePath,
			identity:   identity,
			labels:     labels,
		})
	}
	return nil
}

func (p *pythonMemoryProfiler) ReadDataLoop(
	ctx context.Context,
	enqueue func(*pipeline.SampleBatch) error,
) error {
	if len(p.targets) == 0 {
		return errors.New("read Python memory profile: profiler is not started")
	}
	defer p.closeProcessIdentities()
	return collectMemrayProcesses(ctx, p.targets, func(ctx context.Context, process pythonMemoryProcess) error {
		return p.runMemrayProcess(ctx, process, func(deltas []memray.StackDelta) error {
			return enqueueMemrayDeltas(deltas, process.labels, enqueue)
		})
	})
}

// Start already enforces the PID limit. Every admitted process shares the
// collection window, and all must finish before the final result can publish.
func collectMemrayProcesses(ctx context.Context, processes []pythonMemoryProcess, collect func(context.Context, pythonMemoryProcess) error) error {
	collectionCtx, cancel := context.WithCancelCause(ctx)
	defer cancel(nil)
	var firstFailure error
	var failOnce sync.Once
	fail := func(pid int, err error) {
		failOnce.Do(func() {
			firstFailure = fmt.Errorf("PID %d: %w", pid, err)
			cancel(firstFailure)
		})
	}

	var sessions sync.WaitGroup
	for _, process := range processes {
		sessions.Go(func() {
			if err := collectionCtx.Err(); err != nil {
				fail(process.pid, fmt.Errorf("incomplete Memray capture: session did not start: %w", err))
				return
			}
			if err := collect(collectionCtx, process); err != nil {
				fail(process.pid, err)
			}
		})
	}
	sessions.Wait()
	if ctx.Err() != nil && !profile.IsNormalStop(ctx) {
		return errors.Join(firstFailure, context.Cause(ctx))
	}
	return firstFailure
}

func (*pythonMemoryProfiler) Finalize(ctx context.Context, _ func(*pipeline.SampleBatch) error) error {
	// ReadDataLoop stops each tracker and drains its trailer before returning.
	return ctx.Err()
}

func (p *pythonMemoryProfiler) Stop() error {
	p.closeProcessIdentities()
	return nil
}

func resolvePythonMemoryPIDs(cfg *Config) ([]int, error) {
	if len(cfg.PIDs) > 0 {
		return cfg.PIDs, nil
	}
	cgroupPath, err := pod.ContainerCgroupPathByID(cfg.ContainerID)
	if err != nil {
		return nil, err
	}
	groups, err := findProcessesInCgroups(cgroupPath, executableFilter{
		ExecutablePrefix: "python",
		ExecutablePath:   cfg.ExecPath,
	})
	if err != nil {
		return nil, err
	}
	// Memray does not follow child processes, so attach to every matching PID.
	var pids []int
	for _, members := range groups {
		pids = append(pids, members...)
	}
	slices.Sort(pids)
	if len(pids) == 0 {
		return nil, fmt.Errorf("no Python processes found in container %q", cfg.ContainerID)
	}
	return pids, nil
}

func parsePythonMemoryStackMode(value string) (memray.StackMode, error) {
	switch value {
	case "", "python":
		return memray.StackModePython, nil
	case "native":
		return memray.StackModeNative, nil
	case "hybrid":
		return memray.StackModeHybrid, nil
	default:
		return memray.StackModePython, fmt.Errorf(
			"invalid Python memory stack mode %q",
			value,
		)
	}
}
