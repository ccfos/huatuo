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

package python

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/prometheus/procfs"
	"golang.org/x/sys/unix"
)

const (
	defaultMemrayBundleDir = "/tmp/memray"
	maxMemrayCacheBytes    = int64(1 << 30)
	maxMemrayInventorySize = 1 << 20
	memrayRuntimeDirMode   = 0o755
	memrayRuntimeFileMode  = 0o644
	memrayCacheLockTimeout = 10 * time.Second
	memrayCacheRetryDelay  = 25 * time.Millisecond
	memrayCacheDirTimeout  = 250 * time.Millisecond
	memrayFilesystemUID    = 3 // Fourth Uid field in /proc/<pid>/status.
)

var (
	libpythonVersionRe        = regexp.MustCompile(`libpython(\d+)\.(\d+)`)
	pythonExecutableVersionRe = regexp.MustCompile(`^python(\d+)\.(\d+)(?:[a-z].*)?$`)
)

type PythonVersion struct {
	Major int
	Minor int
}

func (v PythonVersion) String() string {
	return fmt.Sprintf("%d.%d", v.Major, v.Minor)
}

func (v PythonVersion) RuntimeKey() string {
	return fmt.Sprintf("py%d.%d", v.Major, v.Minor)
}

// ResolveMemrayBundlePath returns the host-visible memray bundle directory.
// When the caller does not provide --tool-path, profiler falls back to the
// bundle that is laid out next to the built binary under _output/tools.
func ResolveMemrayBundlePath(hostBundlePath string) (string, error) {
	if hostBundlePath != "" {
		path, err := filepath.Abs(hostBundlePath)
		if err != nil {
			return "", fmt.Errorf("resolve memray bundle path: %w", err)
		}
		return path, nil
	}

	exePath, err := os.Executable()
	if err != nil {
		return "", fmt.Errorf("resolve profiler executable: %w", err)
	}

	return filepath.Clean(filepath.Join(filepath.Dir(exePath), "..", "tools", "memray")), nil
}

func pythonVersionFromMatch(match []string) (PythonVersion, bool, error) {
	if len(match) != 3 {
		return PythonVersion{}, false, nil
	}
	major, err := strconv.Atoi(match[1])
	if err != nil {
		return PythonVersion{}, false, err
	}
	minor, err := strconv.Atoi(match[2])
	if err != nil {
		return PythonVersion{}, false, err
	}
	return PythonVersion{Major: major, Minor: minor}, true, nil
}

func DetectPythonVersion(pid int) (PythonVersion, bool, error) {
	maps, err := os.ReadFile(fmt.Sprintf("/proc/%d/maps", pid))
	if err != nil {
		return PythonVersion{}, false, err
	}
	if match := libpythonVersionRe.FindStringSubmatch(string(maps)); len(match) == 3 {
		return pythonVersionFromMatch(match)
	}

	exe, err := os.Readlink(fmt.Sprintf("/proc/%d/exe", pid))
	if err != nil {
		return PythonVersion{}, false, nil
	}
	return pythonVersionFromMatch(
		pythonExecutableVersionRe.FindStringSubmatch(filepath.Base(exe)),
	)
}

func listMemrayRuntimePaths(hostBundlePath string) (map[string]string, error) {
	runtimesDir := filepath.Join(hostBundlePath, "runtimes")
	entries, err := os.ReadDir(runtimesDir)
	if os.IsNotExist(err) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}

	ret := make(map[string]string, len(entries))
	for _, entry := range entries {
		if !entry.IsDir() {
			continue
		}
		runtimeKey := entry.Name()
		hostPythonPath := filepath.Join(runtimesDir, runtimeKey, "python")
		info, err := os.Stat(filepath.Join(hostPythonPath, "memray"))
		if os.IsNotExist(err) {
			continue
		}
		if err != nil {
			return nil, err
		}
		if info.IsDir() {
			ret[runtimeKey] = hostPythonPath
		}
	}

	return ret, nil
}

func sortedRuntimeKeys(runtimes map[string]string) []string {
	keys := make([]string, 0, len(runtimes))
	for key := range runtimes {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	return keys
}

// ValidateMemrayBundle checks required import and attach files plus the installed
// inventory, when present. It does not execute Python or check target ABI compatibility.
func ValidateMemrayBundle(hostBundlePath string) error {
	root, err := os.OpenRoot(hostBundlePath)
	if err != nil {
		return err
	}
	defer root.Close()
	runtimes, err := listMemrayRuntimePaths(hostBundlePath)
	if err != nil {
		return err
	}
	if len(runtimes) == 0 {
		runtimes = map[string]string{"legacy": filepath.Join(hostBundlePath, "python")}
	}
	for _, key := range sortedRuntimeKeys(runtimes) {
		packagePath := filepath.Join(runtimes[key], "memray")
		files := []string{
			filepath.Join(packagePath, "__init__.py"),
			filepath.Join(packagePath, "_ipython", "__init__.py"),
			filepath.Join(packagePath, "_metadata.py"),
			filepath.Join(packagePath, "_version.py"),
			filepath.Join(packagePath, "commands", "_attach.gdb"),
		}
		for _, pattern := range []string{"_memray*.so", "_inject*.so"} {
			matches, err := filepath.Glob(filepath.Join(packagePath, pattern))
			if err != nil {
				return err
			}
			if len(matches) == 0 {
				return fmt.Errorf("memray runtime missing %s under %s", pattern, packagePath)
			}
			files = append(files, matches...)
		}
		for _, path := range files {
			relativePath, err := filepath.Rel(hostBundlePath, path)
			if err != nil {
				return err
			}
			file, err := openMemrayBundleFile(root, relativePath, true)
			if err != nil {
				return err
			}
			if err := file.Close(); err != nil {
				return err
			}
		}
	}
	return validateMemrayBundleInventory(root)
}

func openMemrayBundleFile(root *os.Root, path string, nonempty bool) (*os.File, error) {
	info, err := root.Lstat(path)
	if err != nil {
		return nil, err
	}
	if !info.Mode().IsRegular() || (nonempty && info.Size() == 0) {
		return nil, fmt.Errorf("invalid Memray bundle file %q: expected a regular file with required contents", path)
	}
	// Do not follow a replacement symlink or block on a replacement FIFO.
	return root.OpenFile(path, os.O_RDONLY|unix.O_NOFOLLOW|unix.O_NONBLOCK, 0)
}

func validateMemrayBundleInventory(root *os.Root) error {
	inventory, err := openMemrayBundleFile(root, ".bundle-files", true)
	if errors.Is(err, os.ErrNotExist) {
		// A manually assembled legacy bundle may not have install metadata.
		return nil
	}
	if err != nil {
		return fmt.Errorf("open Memray bundle inventory: %w", err)
	}
	defer inventory.Close()
	entries, err := io.ReadAll(io.LimitReader(inventory, maxMemrayInventorySize+1))
	if err != nil {
		return fmt.Errorf("read Memray bundle inventory: %w", err)
	}
	if len(entries) > maxMemrayInventorySize {
		return fmt.Errorf("Memray bundle inventory exceeds %d bytes", maxMemrayInventorySize)
	}
	if len(entries) == 0 {
		return errors.New("empty Memray bundle inventory")
	}
	for len(entries) != 0 {
		entry, rest, ok := bytes.Cut(entries, []byte{0})
		path := strings.TrimPrefix(string(entry), "./")
		if !ok || path == "." || !fs.ValidPath(path) {
			return fmt.Errorf("invalid path in Memray bundle inventory: %q", path)
		}
		file, err := openMemrayBundleFile(root, path, false)
		if err != nil {
			return fmt.Errorf("check Memray bundle inventory: %w", err)
		}
		if err := file.Close(); err != nil {
			return err
		}
		entries = rest
	}
	return nil
}

// ResolveMemrayPythonPath returns the host-side memray python site-packages
// directory that matches the target process. It supports both the legacy single
// runtime bundle layout and the newer versioned runtime layout, but never
// infers the target's Python ABI from the installed bundle.
func ResolveMemrayPythonPath(pid int, hostBundlePath string) (string, PythonVersion, bool, error) {
	hostBundlePath, err := filepath.Abs(hostBundlePath)
	if err != nil {
		return "", PythonVersion{}, false, fmt.Errorf("resolve memray bundle path: %w", err)
	}
	version, known, err := DetectPythonVersion(pid)
	if err != nil {
		return "", PythonVersion{}, false, err
	}
	if !known {
		return "", PythonVersion{}, false, fmt.Errorf(
			"cannot detect target Python version for PID %d from mapped libpython or a versioned executable name; refusing Memray attachment without a matching runtime", pid)
	}
	runtimes, err := listMemrayRuntimePaths(hostBundlePath)
	if err != nil {
		return "", PythonVersion{}, false, err
	}
	if len(runtimes) != 0 {
		if hostPythonPath, found := runtimes[version.RuntimeKey()]; found {
			return hostPythonPath, version, true, nil
		}
		return "", version, true, fmt.Errorf(
			"no memray runtime for python %s under %s (available: %s)",
			version.String(),
			hostBundlePath,
			strings.Join(sortedRuntimeKeys(runtimes), ", "),
		)
	}

	hostPythonPath := filepath.Join(hostBundlePath, "python")
	if _, err := os.Stat(filepath.Join(hostPythonPath, "memray")); err != nil {
		return "", PythonVersion{}, false, fmt.Errorf("memray python directory missing at %s: %w", hostPythonPath, err)
	}

	return hostPythonPath, version, true, nil
}

func memrayRuntimeKey(hostPythonPath string, version PythonVersion, versionKnown bool) string {
	if versionKnown {
		return version.RuntimeKey()
	}

	cleanPath := filepath.Clean(hostPythonPath)
	runtimeDir := filepath.Dir(cleanPath)
	if filepath.Base(cleanPath) == "python" &&
		filepath.Base(filepath.Dir(runtimeDir)) == "runtimes" {
		return filepath.Base(runtimeDir)
	}
	return "legacy"
}

func openMemrayRuntime(path string) (*os.File, error) {
	fd, err := unix.Open(path, unix.O_PATH|unix.O_DIRECTORY|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)
	if err != nil {
		return nil, &os.PathError{Op: "open Memray runtime", Path: path, Err: err}
	}
	return os.NewFile(uintptr(fd), path), nil
}

func memrayDescriptorPath(file *os.File) string {
	return fmt.Sprintf("/proc/self/fd/%d", file.Fd())
}

// Pin the inode without opening a replacement device or FIFO for I/O.
// O_NOFOLLOW pins a symlink itself, so the descriptor type check rejects it.
func openMemrayRuntimeEntry(parent *os.File, entry fs.DirEntry) (*os.File, fs.FileInfo, error) {
	name := entry.Name()
	if !entry.IsDir() && !entry.Type().IsRegular() {
		return nil, nil, fmt.Errorf("unsupported file in memray runtime: %s", name)
	}
	fd, err := unix.Openat(int(parent.Fd()), name, unix.O_PATH|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)
	if err != nil {
		return nil, nil, err
	}
	pinned := os.NewFile(uintptr(fd), name)
	info, err := pinned.Stat()
	if err != nil {
		_ = pinned.Close()
		return nil, nil, err
	}
	if entry.IsDir() && info.IsDir() {
		return pinned, info, nil
	}
	defer pinned.Close()
	if entry.IsDir() || !info.Mode().IsRegular() {
		return nil, nil, fmt.Errorf("memray runtime entry changed type: %s", name)
	}
	// Reopen the checked inode, not the source name that led to it.
	file, err := os.Open(memrayDescriptorPath(pinned))
	return file, info, err
}

func walkMemrayRuntimeDir(directory *os.File, path string, visit func(string, *os.File, fs.FileInfo) error) error {
	// ReadDir opens its own descriptor into the pinned directory and sorts
	// names, keeping the fingerprint order stable across passes.
	entries, err := os.ReadDir(memrayDescriptorPath(directory))
	if err != nil {
		return fmt.Errorf("list Memray runtime directory %s: %w", path, err)
	}
	for _, entry := range entries {
		// Python regenerates bytecode caches; the fingerprint does not cover them.
		if entry.IsDir() && entry.Name() == "__pycache__" {
			continue
		}
		entryPath := filepath.Join(path, entry.Name())
		err := func() error {
			file, info, err := openMemrayRuntimeEntry(directory, entry)
			if err != nil {
				return fmt.Errorf("open Memray runtime entry %s: %w", entryPath, err)
			}
			defer file.Close()
			if err := visit(entryPath, file, info); err != nil {
				return err
			}
			if info.IsDir() {
				return walkMemrayRuntimeDir(file, entryPath, visit)
			}
			return nil
		}()
		if err != nil {
			return err
		}
	}
	return nil
}

func memrayRuntimeContentID(root *os.File, checkTargetAccess bool) (string, error) {
	if checkTargetAccess {
		info, err := root.Stat()
		if err != nil {
			return "", err
		}
		if info.Mode().Perm()&0o005 != 0o005 {
			return "", errors.New("staged Memray runtime directory is not readable and searchable by other UIDs")
		}
	}
	digest := sha256.New()
	err := walkMemrayRuntimeDir(root, ".", func(path string, file *os.File, info fs.FileInfo) error {
		if info.IsDir() {
			if checkTargetAccess && info.Mode().Perm()&0o005 != 0o005 {
				return fmt.Errorf("staged Memray runtime directory %s is not readable and searchable by other UIDs", path)
			}
			return nil
		}
		if checkTargetAccess && info.Mode().Perm()&0o004 == 0 {
			return fmt.Errorf("staged Memray runtime file %s is not readable by other UIDs", path)
		}
		_, _ = io.WriteString(digest, path)
		_, _ = digest.Write([]byte{0})
		// Frame binary contents so embedded NULs cannot mimic another file.
		var size [8]byte
		binary.LittleEndian.PutUint64(size[:], uint64(info.Size()))
		_, _ = digest.Write(size[:])
		// Do not keep reading if a target appends data while being inspected.
		if _, err := io.CopyN(digest, file, info.Size()); err != nil {
			return err
		}
		_, _ = digest.Write([]byte{0})
		return nil
	})
	if err != nil {
		return "", err
	}
	return hex.EncodeToString(digest.Sum(nil)), nil
}

// Revalidate cached contents and access, not just the content-addressed name.
// This detects stale copies but cannot make target-writable files immutable.
func stagedMemrayRuntimeValid(root *os.Root, pythonPath, injectorName, expectedContentID string) bool {
	runtimeRoot, err := root.OpenRoot(pythonPath)
	if err != nil {
		return false
	}
	defer runtimeRoot.Close()
	directory, err := runtimeRoot.Open(".")
	if err != nil {
		return false
	}
	defer directory.Close()
	contentID, err := memrayRuntimeContentID(directory, true)
	if err != nil || contentID != expectedContentID {
		return false
	}
	file, err := runtimeRoot.OpenFile(filepath.Join("memray", injectorName), os.O_RDONLY|unix.O_NONBLOCK, 0)
	if err != nil {
		return false
	}
	defer file.Close()
	info, err := file.Stat()
	if err != nil || !info.Mode().IsRegular() {
		return false
	}
	data, err := io.ReadAll(file)
	if err != nil || !bytes.Contains(data, []byte("memray_schedule_client_direct")) {
		return false
	}
	extensions, err := fs.Glob(runtimeRoot.FS(), filepath.Join("memray", "_memray*.so"))
	return err == nil && len(extensions) != 0
}

// Set public permissions only on a newly created runtime directory, through a
// pinned descriptor. In particular, never change the mode of an existing /tmp.
func mkdirMemrayRuntimeDir(root *os.Root, path string) error {
	parent, err := root.Open(filepath.Dir(path))
	if err != nil {
		return err
	}
	defer parent.Close()
	name := filepath.Base(path)
	if err := unix.Mkdirat(int(parent.Fd()), name, 0o700); err != nil {
		return &os.PathError{Op: "mkdir", Path: path, Err: err}
	}
	fd, err := unix.Openat(int(parent.Fd()), name, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)
	if err != nil {
		return fmt.Errorf("open new Memray runtime directory %s: %w", path, err)
	}
	directory := os.NewFile(uintptr(fd), path)
	defer directory.Close()
	var stat unix.Stat_t
	if err := unix.Fstat(fd, &stat); err != nil {
		return fmt.Errorf("stat new Memray runtime directory %s: %w", path, err)
	}
	if int(stat.Uid) != os.Geteuid() || stat.Mode&0o077 != 0 {
		return fmt.Errorf("new Memray runtime directory %s changed before setting permissions", path)
	}
	return directory.Chmod(memrayRuntimeDirMode) // #nosec G302 -- other target UIDs must traverse runtime directories.
}

// Ancestors need search permission. Check existing modes without changing
// them; relative symlinks still resolve within the target's opened root.
func ensureMemrayPath(ctx context.Context, root *os.Root, path string, createMissing bool) error {
	dir := ""
	for _, component := range strings.Split(filepath.Clean(path), string(filepath.Separator)) {
		dir = filepath.Join(dir, component)
		if createMissing {
			if err := mkdirMemrayRuntimeDir(root, dir); err != nil && !os.IsExist(err) {
				return err
			}
		}
		info, err := root.Stat(dir)
		if err != nil {
			return err
		}
		if !info.IsDir() {
			return fmt.Errorf("Memray cache path %s is not a directory", dir)
		}
		if createMissing && info.Mode().Perm()&0o001 == 0 {
			// Another session can observe mkdir before the creator sets the
			// published mode. Do not modify its directory or fail that race.
			info, err = waitForMemrayCacheDirectory(ctx, root, dir)
			if err != nil {
				return err
			}
		}
		if info.Mode().Perm()&0o001 == 0 {
			return fmt.Errorf("Memray cache directory %s is not searchable by other UIDs; check its permissions", dir)
		}
	}
	return nil
}

func waitForMemrayCacheDirectory(ctx context.Context, root *os.Root, path string) (fs.FileInfo, error) {
	ctx, cancel := context.WithTimeout(ctx, memrayCacheDirTimeout)
	defer cancel()
	ticker := time.NewTicker(memrayCacheRetryDelay)
	defer ticker.Stop()
	for {
		info, err := root.Stat(path)
		if err != nil {
			return nil, err
		}
		if !info.IsDir() {
			return nil, fmt.Errorf("Memray cache path %s is not a directory", path)
		}
		if info.Mode().Perm()&0o001 != 0 {
			return info, nil
		}
		select {
		case <-ctx.Done():
			return nil, fmt.Errorf("Memray cache directory %s is not searchable by other UIDs: %w", path, ctx.Err())
		case <-ticker.C:
		}
	}
}

func copyMemrayRuntime(source *os.File, destination *os.Root, remainingBytes int64) error {
	if err := mkdirMemrayRuntimeDir(destination, "python"); err != nil {
		return err
	}
	return walkMemrayRuntimeDir(source, ".", func(path string, input *os.File, info fs.FileInfo) error {
		target := filepath.Join("python", path)
		if info.IsDir() {
			return mkdirMemrayRuntimeDir(destination, target)
		}
		if info.Size() > remainingBytes {
			return fmt.Errorf("memray runtime cache would exceed its 1 GiB file-content limit while copying %s", path)
		}
		remainingBytes -= info.Size()
		output, err := destination.OpenFile(target, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
		if err != nil {
			return err
		}
		// Bound writes even if the pinned source grows after it was opened.
		_, copyErr := io.CopyN(output, input, info.Size())
		modeErr := output.Chmod(memrayRuntimeFileMode | info.Mode().Perm()&0o111) // #nosec G302 -- other target UIDs must read runtime files.
		closeErr := output.Close()
		return errors.Join(copyErr, modeErr, closeErr)
	})
}

func memrayTreeBytes(tree fs.FS, limit int64) (int64, error) {
	var size int64
	err := fs.WalkDir(tree, ".", func(path string, entry fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if entry.IsDir() {
			return nil
		}
		if !entry.Type().IsRegular() {
			return fmt.Errorf("unsupported file in memray cache: %s", path)
		}
		// Root.FS directory-entry Info may resolve its stored relative name
		// outside the root on older Go versions. Stat through the filesystem.
		info, err := fs.Stat(tree, path)
		if err != nil {
			return err
		}
		if !info.Mode().IsRegular() {
			return fmt.Errorf("unsupported file in memray cache: %s", path)
		}
		if info.Size() > limit-size {
			return fmt.Errorf("memray runtime cache would exceed its 1 GiB file-content limit; stop all Python processes using this cache and remove unused runtimes before retrying")
		}
		size += info.Size()
		return nil
	})
	return size, err
}

func lockMemrayCache(ctx context.Context, directory *os.File) error {
	ctx, cancel := context.WithTimeout(ctx, memrayCacheLockTimeout)
	defer cancel()
	ticker := time.NewTicker(memrayCacheRetryDelay)
	defer ticker.Stop()
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		err := unix.Flock(int(directory.Fd()), unix.LOCK_EX|unix.LOCK_NB)
		if !errors.Is(err, unix.EWOULDBLOCK) && !errors.Is(err, unix.EINTR) {
			return err
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-ticker.C:
		}
	}
}

func stageMemrayRuntime(ctx context.Context, source *os.File, targetRoot *os.Root, cachePath, targetPython, injectorName, expectedContentID string) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	parentPath := filepath.Dir(targetPython)
	if stagedMemrayRuntimeValid(targetRoot, targetPython, injectorName, expectedContentID) {
		return ensureMemrayPath(ctx, targetRoot, parentPath, false)
	}
	if err := ensureMemrayPath(ctx, targetRoot, cachePath, true); err != nil {
		return err
	}
	cache, err := targetRoot.OpenRoot(cachePath)
	if err != nil {
		return err
	}
	defer cache.Close()
	cacheDir, err := cache.Open(".")
	if err != nil {
		return err
	}
	defer cacheDir.Close()
	// Serialize the budget check and publication across profiler processes and
	// Python versions sharing this cache. A sibling can publish our runtime
	// while we wait; recheck it before charging the budget or starting a copy.
	if err := lockMemrayCache(ctx, cacheDir); err != nil {
		return fmt.Errorf("lock Memray runtime cache %s: %w", cachePath, err)
	}
	defer func() { _ = unix.Flock(int(cacheDir.Fd()), unix.LOCK_UN) }()
	if stagedMemrayRuntimeValid(targetRoot, targetPython, injectorName, expectedContentID) {
		return ensureMemrayPath(ctx, targetRoot, parentPath, false)
	}
	if _, err := targetRoot.Stat(targetPython); err == nil {
		return fmt.Errorf("staged memray runtime differs from the source bundle or is not readable by the target; remove the stale cache before retrying: %s", targetPython)
	} else if !os.IsNotExist(err) {
		return err
	}
	// Session completion cannot release imported Python modules or dlopen
	// handles. Retain published runtimes; bound new copies instead of guessing
	// whether another process in this mount namespace still uses an old hash.
	usedBytes, err := memrayTreeBytes(cache.FS(), maxMemrayCacheBytes)
	if err != nil {
		return fmt.Errorf("inspect memray cache %s: %w", cachePath, err)
	}
	remainingBytes := maxMemrayCacheBytes - usedBytes

	if err := ensureMemrayPath(ctx, targetRoot, parentPath, true); err != nil {
		return err
	}
	parent, err := targetRoot.OpenRoot(parentPath)
	if err != nil {
		return err
	}
	defer parent.Close()
	stagingName := ".memray-stage-" + rand.Text()
	if err := parent.Mkdir(stagingName, 0o700); err != nil {
		return err
	}
	staging, err := parent.OpenRoot(stagingName)
	if err != nil {
		return err
	}
	defer staging.Close()
	defer func() {
		// Remove only this private staging tree, using the same pinned root.
		var paths []string
		_ = fs.WalkDir(staging.FS(), ".", func(path string, _ fs.DirEntry, err error) error {
			if err == nil && path != "." {
				paths = append(paths, path)
			}
			return err
		})
		for i := len(paths) - 1; i >= 0; i-- {
			_ = staging.Remove(paths[i])
		}
		_ = parent.Remove(stagingName)
	}()
	if err := copyMemrayRuntime(source, staging, remainingBytes); err != nil {
		return err
	}
	if !stagedMemrayRuntimeValid(staging, "python", injectorName, expectedContentID) {
		return fmt.Errorf("copied memray runtime is incomplete")
	}

	// Publish without re-resolving a target-controlled absolute pathname or
	// replacing another profiler's completed runtime.
	parentDir, err := parent.Open(".")
	if err != nil {
		return err
	}
	defer parentDir.Close()
	stagingDir, err := staging.Open(".")
	if err != nil {
		return err
	}
	defer stagingDir.Close()
	if err := unix.Renameat(int(stagingDir.Fd()), "python", int(parentDir.Fd()),
		filepath.Base(targetPython)); err != nil {
		if !stagedMemrayRuntimeValid(targetRoot, targetPython, injectorName, expectedContentID) {
			return err
		}
	}
	if !stagedMemrayRuntimeValid(targetRoot, targetPython, injectorName, expectedContentID) {
		return fmt.Errorf("staged Memray runtime changed while copying: %s", targetPython)
	}
	// A directory could have been renamed while copying. Do not report a
	// target-visible path unless it still reaches the pinned parent.
	actualParent, err := targetRoot.Stat(parentPath)
	if err != nil {
		return err
	}
	pinnedParent, err := parentDir.Stat()
	if err != nil {
		return err
	}
	if !os.SameFile(actualParent, pinnedParent) {
		return fmt.Errorf("Memray staging directory changed while copying: %s", parentPath)
	}
	return ensureMemrayPath(ctx, targetRoot, parentPath, false)
}

func memrayTargetHasMode(info fs.FileInfo, targetUID uint64, want fs.FileMode) bool {
	mode := info.Mode().Perm()
	if stat, ok := info.Sys().(*syscall.Stat_t); ok && uint64(stat.Uid) == targetUID {
		return (mode>>6)&want == want
	}
	// Without relying on group membership, both group and other bits must
	// allow access. Inconclusive checks use a target-side staged copy.
	return mode&(mode>>3)&want == want
}

func memrayRuntimeVisible(hostPythonPath string, targetRoot *os.Root, targetUID uint64) (bool, error) {
	relativePath := strings.TrimPrefix(hostPythonPath, "/")
	// Check every ancestor as well as the runtime itself. Do not infer
	// access through symlinks or from the profiler's own ability to stat it.
	for path := filepath.Dir(relativePath); ; path = filepath.Dir(path) {
		info, err := targetRoot.Lstat(path)
		if err != nil || !info.IsDir() || !memrayTargetHasMode(info, targetUID, 0o001) {
			return false, nil
		}
		if path == "." {
			break
		}
	}

	visible := true
	err := filepath.Walk(hostPythonPath, func(path string, info os.FileInfo, err error) error {
		if err != nil {
			return err
		}
		if !info.IsDir() && !info.Mode().IsRegular() {
			return fmt.Errorf("unsupported file in memray runtime: %s", path)
		}
		// Namespace identity alone misses chroot and per-path mount overrides.
		// Every source entry must resolve to the same object from the target root.
		targetInfo, err := targetRoot.Lstat(strings.TrimPrefix(path, "/"))
		if err != nil || !os.SameFile(info, targetInfo) {
			visible = false
			return nil
		}
		want := fs.FileMode(0o004)
		if info.IsDir() {
			want = 0o005
		}
		if !memrayTargetHasMode(targetInfo, targetUID, want) {
			visible = false
		}
		return nil
	})
	return visible, err
}

// EnsureMemrayPython ensures the selected memray python site-packages directory
// is available to the target process. It returns the target-visible python
// path, which may be the original path when its files are also visible through
// the target's root directory.
func EnsureMemrayPython(
	ctx context.Context,
	pid int,
	hostPythonPath string,
	containerBase string,
	injectorName string,
	version PythonVersion,
	versionKnown bool,
) (string, error) {
	if err := ctx.Err(); err != nil {
		return "", err
	}
	hostPythonPath, err := filepath.Abs(hostPythonPath)
	if err != nil {
		return "", fmt.Errorf("resolve memray python path: %w", err)
	}
	if containerBase == "" {
		containerBase = defaultMemrayBundleDir
	}
	if !filepath.IsAbs(containerBase) {
		return "", fmt.Errorf("memray container staging path must be absolute: %s", containerBase)
	}
	if _, err := os.Stat(filepath.Join(hostPythonPath, "memray")); err != nil {
		return "", fmt.Errorf("memray python directory missing at %s: %w", hostPythonPath, err)
	}

	targetRoot, err := os.OpenRoot(fmt.Sprintf("/proc/%d/root", pid))
	if err != nil {
		return "", err
	}
	defer targetRoot.Close()
	process, err := procfs.NewProc(pid)
	if err != nil {
		return "", fmt.Errorf("read Memray target identity: %w", err)
	}
	status, err := process.NewStatus()
	if err != nil {
		return "", fmt.Errorf("read Memray target credentials: %w", err)
	}
	visible, err := memrayRuntimeVisible(hostPythonPath, targetRoot, status.UIDs[memrayFilesystemUID])
	if err != nil {
		return "", err
	}
	if visible {
		return hostPythonPath, nil
	}

	source, err := openMemrayRuntime(hostPythonPath)
	if err != nil {
		return "", err
	}
	defer source.Close()
	contentID, err := memrayRuntimeContentID(source, false)
	if err != nil {
		return "", fmt.Errorf("fingerprint memray runtime: %w", err)
	}
	containerPython := filepath.Join(
		containerBase,
		memrayRuntimeKey(hostPythonPath, version, versionKnown),
		contentID,
		"python",
	)
	if err := stageMemrayRuntime(ctx, source, targetRoot,
		strings.TrimPrefix(filepath.Clean(containerBase), "/"),
		strings.TrimPrefix(containerPython, "/"), injectorName, contentID); err != nil {
		return "", fmt.Errorf("copy memray runtime to container: %w", err)
	}
	return containerPython, nil
}

// SelectMemrayInjector returns the injector filename that should be used for memray attach.
func SelectMemrayInjector(hostPythonPath string, version PythonVersion, versionKnown bool) (string, error) {
	// abi3 describes only the injector, not the complete Memray runtime.
	if !versionKnown {
		return "", fmt.Errorf("cannot select Memray injector without a known target Python version")
	}
	glob := filepath.Join(hostPythonPath, "memray", "_inject*.so")
	matches, err := filepath.Glob(glob)
	if err != nil {
		return "", err
	}
	if len(matches) == 0 {
		return "", fmt.Errorf("no injector shared object found under %s", glob)
	}

	prefix := fmt.Sprintf("_inject.cpython-%d%d", version.Major, version.Minor)
	var abi3 string
	names := make([]string, len(matches))
	for i, candidate := range matches {
		base := filepath.Base(candidate)
		names[i] = base
		if strings.HasPrefix(base, prefix+"-") || base == prefix+".so" ||
			(version.Major == 3 && version.Minor < 8 && strings.HasPrefix(base, prefix+"m-")) {
			return base, nil
		}
		if base == "_inject.abi3.so" {
			abi3 = base
		}
	}
	// The pinned injector uses Py_LIMITED_API 0x03070000 (Python 3.7+).
	if abi3 != "" && version.Major == 3 && version.Minor >= 7 {
		return abi3, nil
	}
	return "", fmt.Errorf("no compatible Memray injector for Python %s under %s (available: %s)",
		version.String(), glob, strings.Join(names, ", "))
}
