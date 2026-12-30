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

package localfile

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/ccfos/huatuo/internal/storage/driver"
)

// TestBackendSave covers the localfile backend save behavior: verifies that fields.tracer_name is used as the filename and JSON content is pretty-printed before writing.
func TestBackendSave(t *testing.T) {
	dir := t.TempDir()
	backend := NewBackend(dir, 1024, 3)

	err := backend.Save(t.Context(), driver.Record{
		ID:   "trace-20260424",
		Data: []byte("{\"tracer_name\":\"kernel_sched_tick\"}\n"),
		Fields: map[string]any{
			"tracer_name": "kernel_sched_tick",
		},
	}, driver.SaveOptions{})
	if err != nil {
		t.Errorf("Backend.Save() returned error: %v", err)
		return
	}

	data, err := os.ReadFile(filepath.Join(dir, "kernel_sched_tick"))
	if err != nil {
		t.Errorf("os.ReadFile() returned error: %v", err)
		return
	}

	want := "{\n\t\"tracer_name\": \"kernel_sched_tick\"\n}\n"
	if string(data) != want {
		t.Errorf("saved content = %q, want %q", string(data), want)
	}
}

// TestBackendSaveMkdirAllError verifies that Save returns an error when
// the storage directory cannot be created (e.g., permission denied).
// Before the fix, os.MkdirAll errors were silently discarded.
func TestBackendSaveMkdirAllError(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("permission-based test not reliable on Windows")
	}
	if os.Geteuid() == 0 {
		// root bypasses Unix permission checks, so a 0o555 parent still
		// allows MkdirAll and the test's premise no longer holds.
		t.Skip("permission-based test not reliable when running as root")
	}

	// Create a read-only parent directory so MkdirAll inside it will fail.
	parent := t.TempDir()
	readOnlyDir := filepath.Join(parent, "readonly")
	if err := os.MkdirAll(readOnlyDir, 0o555); err != nil {
		t.Fatalf("MkdirAll: %v", err)
	}
	// Ensure cleanup can remove it even though it's read-only.
	t.Cleanup(func() { _ = os.Chmod(readOnlyDir, 0o755) })

	// Use a subdirectory under the read-only dir that doesn't exist.
	// MkdirAll will fail because the parent is read-only.
	backend := NewBackend(filepath.Join(readOnlyDir, "nested", "data"), 1024, 3)

	err := backend.Save(t.Context(), driver.Record{
		ID:   "trace-permtest",
		Data: []byte("{\"test\": true}"),
		Fields: map[string]any{
			"tracer_name": "permtest",
		},
	}, driver.SaveOptions{})
	if err == nil {
		t.Errorf("Save() error=nil, want permission denied error")
	}
}

// TestBackendSaveInvalidJSONFallback verifies that when JSON formatting
// fails, Save falls back to writing raw data and logs a warning.
func TestBackendSaveInvalidJSONFallback(t *testing.T) {
	dir := t.TempDir()
	backend := NewBackend(dir, 1024, 3)

	const tracerName = "badjson_test"
	want := []byte("not valid json {")

	err := backend.Save(t.Context(), driver.Record{
		ID:   "trace-badjson",
		Data: want,
		Fields: map[string]any{
			"tracer_name": tracerName,
		},
	}, driver.SaveOptions{})
	if err != nil {
		t.Fatalf("Save() = %v, want nil", err)
	}

	got, err := os.ReadFile(filepath.Join(dir, tracerName))
	if err != nil {
		t.Fatalf("ReadFile(%q) = %v, want nil", tracerName, err)
	}

	if !bytes.Equal(got, want) {
		t.Errorf("saved content = %q, want %q", got, want)
	}
}

// TestBackendUnsupportedOperations covers operations not supported by the localfile backend: Get, Delete, DeleteByQuery, Query, Count, and Terms all return ErrUnsupported.
func TestBackendUnsupportedOperations(t *testing.T) {
	dir := t.TempDir()
	backend := NewBackend(dir, 1024, 3)

	if _, err := backend.Get(t.Context(), "trace-20260424"); !errors.Is(err, driver.ErrUnsupported) {
		t.Errorf("Backend.Get() error = %v, want ErrUnsupported", err)
	}
	if err := backend.Delete(t.Context(), "trace-20260424"); !errors.Is(err, driver.ErrUnsupported) {
		t.Errorf("Backend.Delete() error = %v, want ErrUnsupported", err)
	}
	if _, err := backend.DeleteByQuery(t.Context(), driver.DeleteQuery{}); !errors.Is(err, driver.ErrUnsupported) {
		t.Errorf("Backend.DeleteByQuery() error = %v, want ErrUnsupported", err)
	}
	if err := backend.Query(t.Context(), driver.Query{Limit: 1}, func([]driver.Record) error { return nil }); !errors.Is(err, driver.ErrUnsupported) {
		t.Errorf("Backend.Query() error = %v, want ErrUnsupported", err)
	}
	if _, err := backend.Count(t.Context(), driver.Query{}); !errors.Is(err, driver.ErrUnsupported) {
		t.Errorf("Backend.Count() error = %v, want ErrUnsupported", err)
	}
	if _, err := backend.Values(t.Context(), "tracer_name", driver.Query{}, 10); !errors.Is(err, driver.ErrUnsupported) {
		t.Errorf("Backend.Terms() error = %v, want ErrUnsupported", err)
	}
}

// tracerRecord builds the minimal record the localfile backend needs: the
// tracer_name field selects the output file and the data is written verbatim.
func tracerRecord(name, id string) driver.Record {
	return driver.Record{
		ID:     id,
		Data:   []byte(fmt.Sprintf("{\"tracer_name\":%q}", name)),
		Fields: map[string]any{"tracer_name": name},
	}
}

// TestBackendSaveConcurrentTracers saves from many goroutines at once, each
// using its own tracer name, and checks that every name ends up in exactly one
// file holding all of its records.
//
// Regression test: writerByName used to read the writer map without holding
// the lock while the miss path inserted into that same map under the lock, so
// two concurrent Saves could abort the whole process with "concurrent map read
// and map write". Run with -race to catch a regression deterministically.
func TestBackendSaveConcurrentTracers(t *testing.T) {
	const (
		workers    = 16
		iterations = 4
	)

	dir := t.TempDir()
	backend := NewBackend(dir, 1024, 3)
	t.Cleanup(func() { _ = backend.Close(t.Context()) })

	// Release every worker at the same instant so the first Save of each
	// tracer name reaches the cache-miss path concurrently.
	var (
		ready sync.WaitGroup
		done  sync.WaitGroup
	)
	start := make(chan struct{})
	ready.Add(workers)
	done.Add(workers)

	for i := 0; i < workers; i++ {
		go func() {
			defer done.Done()
			name := fmt.Sprintf("tracer-%d", i)
			ready.Done()
			<-start
			for j := 0; j < iterations; j++ {
				err := backend.Save(
					t.Context(),
					tracerRecord(name, fmt.Sprintf("%s-%d", name, j)),
					driver.SaveOptions{},
				)
				if err != nil {
					t.Errorf("Save(%q) = %v, want nil", name, err)
					return
				}
			}
		}()
	}

	ready.Wait()
	close(start)
	done.Wait()

	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatalf("ReadDir(%q) = %v, want nil", dir, err)
	}
	if len(entries) != workers {
		t.Errorf("files in %q = %d, want %d", dir, len(entries), workers)
	}

	for i := 0; i < workers; i++ {
		name := fmt.Sprintf("tracer-%d", i)
		got, readErr := os.ReadFile(filepath.Join(dir, name))
		if readErr != nil {
			t.Errorf("ReadFile(%q) = %v, want nil", name, readErr)
			continue
		}
		want := strings.Repeat(fmt.Sprintf("{\n\t\"tracer_name\": %q\n}", name), iterations)
		if string(got) != want {
			t.Errorf("content of %q = %q, want %q", name, string(got), want)
		}
	}
}

// TestBackendSaveSameTracerConcurrently hammers one tracer name from many
// goroutines. It covers the cache-miss path where every goroutine contends for
// the cache and only one rotator receives writes, and it checks that no
// record is lost while they all append to the shared file.
func TestBackendSaveSameTracerConcurrently(t *testing.T) {
	const (
		workers    = 8
		iterations = 16
	)

	dir := t.TempDir()
	backend := NewBackend(dir, 1024, 3)
	t.Cleanup(func() { _ = backend.Close(t.Context()) })

	const name = "shared_tracer"

	var wg sync.WaitGroup
	wg.Add(workers)
	for i := 0; i < workers; i++ {
		go func() {
			defer wg.Done()
			for j := 0; j < iterations; j++ {
				err := backend.Save(
					t.Context(),
					tracerRecord(name, fmt.Sprintf("%d-%d", i, j)),
					driver.SaveOptions{},
				)
				if err != nil {
					t.Errorf("Save(%q) = %v, want nil", name, err)
					return
				}
			}
		}()
	}
	wg.Wait()

	got, err := os.ReadFile(filepath.Join(dir, name))
	if err != nil {
		t.Fatalf("ReadFile(%q) = %v, want nil", name, err)
	}
	if count := strings.Count(string(got), "\"tracer_name\""); count != workers*iterations {
		t.Errorf("records in %q = %d, want %d", name, count, workers*iterations)
	}
}

// TestBackendSaveReusesRotator verifies that repeated Saves for one tracer name
// reuse the cached rotator and append to the same file instead of truncating
// it or opening a second descriptor.
func TestBackendSaveReusesRotator(t *testing.T) {
	dir := t.TempDir()
	backend := NewBackend(dir, 1024, 3)
	t.Cleanup(func() { _ = backend.Close(t.Context()) })

	const name = "reuse_tracer"

	const saves = 3
	for i := 0; i < saves; i++ {
		err := backend.Save(t.Context(), tracerRecord(name, fmt.Sprintf("%s-%d", name, i)), driver.SaveOptions{})
		if err != nil {
			t.Fatalf("Save(%q) = %v, want nil", name, err)
		}
	}

	got, err := os.ReadFile(filepath.Join(dir, name))
	if err != nil {
		t.Fatalf("ReadFile(%q) = %v, want nil", name, err)
	}
	want := strings.Repeat(fmt.Sprintf("{\n\t\"tracer_name\": %q\n}", name), saves)
	if string(got) != want {
		t.Errorf("content of %q = %q, want %q", name, string(got), want)
	}
}

// TestBackendSaveMissingTracerName covers the empty/missing-field path: without
// a tracer_name field no output file can be selected, so Save must report
// ErrInvalidField and must not create anything on disk.
func TestBackendSaveMissingTracerName(t *testing.T) {
	dir := t.TempDir()
	backend := NewBackend(dir, 1024, 3)
	t.Cleanup(func() { _ = backend.Close(t.Context()) })

	err := backend.Save(t.Context(), driver.Record{
		ID:   "missing-name",
		Data: []byte("{\"tracer_name\":\"\"}"),
	}, driver.SaveOptions{})
	if !errors.Is(err, driver.ErrInvalidField) {
		t.Errorf("Save() error = %v, want ErrInvalidField", err)
	}

	entries, readErr := os.ReadDir(dir)
	if readErr != nil {
		t.Fatalf("ReadDir(%q) = %v, want nil", dir, readErr)
	}
	if len(entries) != 0 {
		t.Errorf("files in %q = %d, want 0", dir, len(entries))
	}
}

func TestCreateOutputFileUsesUniqueNames(t *testing.T) {
	dir := t.TempDir()

	first, err := createOutputFile(dir, "perf", ".folded")
	if err != nil {
		t.Fatalf("create first output file: %v", err)
	}
	firstName := first.Name()
	if _, err := first.WriteString("first profile"); err != nil {
		t.Fatalf("write first output file: %v", err)
	}
	if err := first.Close(); err != nil {
		t.Fatalf("close first output file: %v", err)
	}

	second, err := createOutputFile(dir, "perf", ".folded")
	if err != nil {
		t.Fatalf("create second output file: %v", err)
	}
	secondName := second.Name()
	if err := second.Close(); err != nil {
		t.Fatalf("close second output file: %v", err)
	}

	if firstName == secondName {
		t.Fatalf("createOutputFile reused %q", firstName)
	}
	for _, name := range []string{firstName, secondName} {
		base := filepath.Base(name)
		if !strings.HasPrefix(base, "perf_") || !strings.HasSuffix(base, ".folded") {
			t.Errorf("output filename %q does not preserve prefix and extension", base)
		}
	}

	data, err := os.ReadFile(firstName)
	if err != nil {
		t.Fatalf("read first output file: %v", err)
	}
	if got, want := string(data), "first profile"; got != want {
		t.Errorf("first output content = %q, want %q", got, want)
	}
}

func TestAppendLinesLockContention(t *testing.T) {
	path := filepath.Join(t.TempDir(), "events.jsonl")
	original := []byte(`{"id":1}`)
	if err := os.WriteFile(path, original, 0o600); err != nil {
		t.Fatal(err)
	}
	owner, err := os.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer owner.Close()
	if err := syscall.Flock(int(owner.Fd()), syscall.LOCK_EX); err != nil {
		t.Fatal(err)
	}
	appendLine := func() error {
		w, err := Open(path, AppendLines, nil)
		if err != nil {
			return err
		}
		_, err = io.WriteString(w, "{\"id\":2}\n")
		return errors.Join(err, w.Close())
	}
	done := make(chan error, 1)
	go func() { done <- appendLine() }()
	select {
	case err := <-done:
		if !errors.Is(err, syscall.EWOULDBLOCK) || !strings.Contains(err.Error(), path) {
			t.Fatalf("append to locked file: %v", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("append waited for the lock")
	}
	if data, err := os.ReadFile(path); err != nil || !bytes.Equal(data, original) {
		t.Fatalf("locked file = %q, err = %v", data, err)
	}
	if err := syscall.Flock(int(owner.Fd()), syscall.LOCK_UN); err != nil {
		t.Fatal(err)
	}
	if err := appendLine(); err != nil {
		t.Fatal(err)
	}
	if data, err := os.ReadFile(path); err != nil || string(data) != "{\"id\":1}\n{\"id\":2}\n" {
		t.Fatalf("unlocked file = %q, err = %v", data, err)
	}
}

func TestAppendLinesToWriteOnlyFile(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root can read write-only files")
	}
	path := filepath.Join(t.TempDir(), "events")
	if err := os.WriteFile(path, nil, 0o200); err != nil {
		t.Fatal(err)
	}
	w, err := Open(path, AppendLines, nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := w.Write([]byte("{}\n")); err != nil {
		t.Fatal(err)
	}
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
	if _, err := Open(path, AppendLines, nil); !errors.Is(err, os.ErrPermission) {
		t.Fatalf("append to a nonempty write-only file: got %v, want permission error", err)
	}
}

func TestOpenReportsRegularFileParent(t *testing.T) {
	parent := filepath.Join(t.TempDir(), "events")
	if err := os.WriteFile(parent, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	_, err := Open(filepath.Join(parent, "memburst"), Append, &Rotation{SizeMiB: 1})
	if !errors.Is(err, syscall.ENOTDIR) {
		t.Fatalf("expected a non-directory parent error, got %v", err)
	}
}

func TestDestinationFollowsSymlinkBeforeParent(t *testing.T) {
	dir := t.TempDir()
	if err := os.MkdirAll(filepath.Join(dir, "real", "child"), 0o750); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("real/child", filepath.Join(dir, "link")); err != nil {
		t.Fatal(err)
	}
	for _, path := range []string{"named/result", "generated/"} {
		d, err := NewDestination(dir+"/link/../"+path, "event", ".txt", Replace, nil)
		if err != nil {
			t.Fatal(err)
		}
		if err := d.WriteAndClose(func(w io.Writer) error {
			_, err := io.WriteString(w, "sample")
			return err
		}); err != nil {
			t.Fatal(err)
		}
	}
	for _, pattern := range []string{"named/result", "generated/event_*.txt"} {
		files, err := filepath.Glob(filepath.Join(dir, "real", pattern))
		if err != nil || len(files) != 1 {
			t.Fatalf("result under resolved directory %q: files %v, err %v", pattern, files, err)
		}
	}
}

func TestWriteAndClosePropagatesOutputFailures(t *testing.T) {
	writeFailure := errors.New("write failed")
	closeFailure := errors.New("close failed")
	for _, tc := range []struct {
		name               string
		writeErr, closeErr error
	}{
		{name: "success"},
		{name: "write", writeErr: writeFailure},
		{name: "close", closeErr: closeFailure},
		{name: "both", writeErr: writeFailure, closeErr: closeFailure},
	} {
		t.Run(tc.name, func(t *testing.T) {
			file := &failingOutputFile{closeErr: tc.closeErr}
			err := writeAndClose(file, func(io.Writer) error { return tc.writeErr })
			if file.closes != 1 {
				t.Fatalf("Close called %d times", file.closes)
			}
			for _, failure := range []error{tc.writeErr, tc.closeErr} {
				if failure != nil && !errors.Is(err, failure) {
					t.Fatalf("output error %v does not include %v", err, failure)
				}
			}
			//nolint:errorlint // Successful cleanup preserves the write error unchanged.
			if tc.closeErr == nil && err != tc.writeErr {
				t.Fatalf("write error was wrapped: %v", err)
			}
		})
	}
}

type failingOutputFile struct {
	closeErr error
	closes   int
}

func (*failingOutputFile) Write(p []byte) (int, error) { return len(p), nil }
func (f *failingOutputFile) Close() error {
	f.closes++
	return f.closeErr
}

func TestBackendCloseReleasesWriters(t *testing.T) {
	b := NewBackend(t.TempDir(), 1, 1)
	failure := errors.New("close failed")
	writer := &failingOutputFile{closeErr: failure}
	b.writers["events"] = writer
	if err := b.Close(t.Context()); !errors.Is(err, failure) || writer.closes != 1 {
		t.Fatalf("Close = %v, closes = %d", err, writer.closes)
	}
	if err := b.Save(t.Context(), tracerRecord("events", "id"), driver.SaveOptions{}); !errors.Is(err, os.ErrClosed) {
		t.Fatalf("Save after Close = %v", err)
	}
	if err := b.Close(t.Context()); err != nil {
		t.Fatal(err)
	}
}

func TestNamedOutputRotatesBetweenRecords(t *testing.T) {
	path := filepath.Join(t.TempDir(), "events.txt")
	writer, err := Open(path, Append, &Rotation{SizeMiB: 1, MaxFiles: 1})
	if err != nil {
		t.Fatal(err)
	}
	record := strings.Repeat("frame\n", 100000)
	for _, header := range []string{"first\n", "second\n"} {
		if _, err := io.WriteString(writer, header+record); err != nil {
			t.Fatal(err)
		}
	}
	if err := writer.Close(); err != nil {
		t.Fatal(err)
	}
	files, err := filepath.Glob(filepath.Join(filepath.Dir(path), "events*.txt"))
	if err != nil || len(files) != 2 {
		t.Fatalf("rotated files: %v, %v", files, err)
	}
	for _, p := range files {
		want := "first\n" + record
		if p == path {
			want = "second\n" + record
		}
		got, err := os.ReadFile(p)
		if err != nil || string(got) != want {
			t.Fatalf("incomplete record in %s, bytes=%d, err=%v", p, len(got), err)
		}
	}
}

type blockedWriter struct {
	started chan struct{}
	release chan struct{}
}

func (w blockedWriter) Write(p []byte) (int, error) {
	close(w.started)
	<-w.release
	return len(p), nil
}
func (w blockedWriter) Close() error { return nil }

func TestSlowTracerDoesNotBlockOtherSaves(t *testing.T) {
	b := NewBackend(t.TempDir(), 1, 1)
	slow := blockedWriter{started: make(chan struct{}), release: make(chan struct{})}
	b.writers["slow"] = slow
	b.writers["cached"] = &failingOutputFile{}
	release := sync.OnceFunc(func() { close(slow.release) })
	defer func() { release(); _ = b.Close(t.Context()) }()
	save := func(name string) <-chan error {
		done := make(chan error, 1)
		go func() { done <- b.Save(t.Context(), tracerRecord(name, name), driver.SaveOptions{}) }()
		return done
	}
	wait := func(name string, done <-chan error) {
		t.Helper()
		select {
		case err := <-done:
			if err != nil {
				t.Fatal(err)
			}
		case <-time.After(3 * time.Second):
			t.Fatalf("%s blocked behind another tracer", name)
		}
	}
	pending := save("slow")
	<-slow.started
	fresh, cached := save("new"), save("cached")
	wait("new", fresh)
	wait("cached", cached)
	closing := make(chan error, 1)
	go func() { closing <- b.Close(t.Context()) }()
	release()
	wait("slow", pending)
	wait("close", closing)
}

func TestMissingAncestorBeforeDirectorySymlink(t *testing.T) {
	for _, method := range []string{"named", "directory", "atomic link", "open"} {
		t.Run(method, func(t *testing.T) {
			dir := t.TempDir()
			if err := os.Mkdir(filepath.Join(dir, "target"), 0o750); err != nil {
				t.Fatal(err)
			}
			if err := os.Symlink("target", filepath.Join(dir, "alias")); err != nil {
				t.Fatal(err)
			}
			path := dir + "/scratch/../alias"
			expected := filepath.Join(dir, "target", "result")
			switch method {
			case "open":
				w, err := Open(path+"/result", Append, nil)
				if err != nil {
					t.Fatal(err)
				}
				if err := w.Close(); err != nil {
					t.Fatal(err)
				}
			case "atomic link":
				if err := os.WriteFile(expected, []byte("old"), 0o600); err != nil {
					t.Fatal(err)
				}
				if err := os.Symlink("result", filepath.Join(dir, "target", "link")); err != nil {
					t.Fatal(err)
				}
				dest, err := NewDestination(path+"/link", "sample", ".txt", Atomic, nil)
				if err != nil {
					t.Fatal(err)
				}
				if _, err = dest.SaveAtomically(t.Context(), func(w io.Writer) error { _, err := io.WriteString(w, "sample"); return err }); err != nil {
					t.Fatal(err)
				}
				if _, err = os.Readlink(filepath.Join(dir, "target", "link")); err != nil {
					t.Fatal(err)
				}
			default:
				if method == "named" {
					path += "/result"
				}
				dest, err := NewDestination(path, "sample", ".txt", Replace, nil)
				if err != nil {
					t.Fatal(err)
				}
				if err := dest.WriteAndClose(func(w io.Writer) error { _, err := io.WriteString(w, "sample"); return err }); err != nil {
					t.Fatal(err)
				}
				if method == "directory" {
					matches, err := filepath.Glob(filepath.Join(dir, "target", "sample_*.txt"))
					if err != nil || len(matches) != 1 {
						t.Fatalf("expected one generated file: %v, %v", matches, err)
					}
					expected = matches[0]
				}
			}
			data, err := os.ReadFile(expected)
			if err != nil {
				t.Fatal(err)
			}
			if method != "open" && string(data) != "sample" {
				t.Fatalf("result = %q", data)
			}
		})
	}
}

func TestDestinationStandardStreams(t *testing.T) {
	t.Chdir(t.TempDir())
	for _, path := range []string{"stdout", "-", "/dev/stdout", "/dev/fd/1", "/proc/self/fd/1"} {
		t.Run(path, func(t *testing.T) {
			var buf bytes.Buffer
			d, err := NewDestination(path, "event", ".txt", Replace, &buf)
			if err != nil {
				t.Fatal(err)
			}
			if err := d.WriteAndClose(func(w io.Writer) error { _, err := io.WriteString(w, "event"); return err }); err != nil {
				t.Fatal(err)
			}
			if buf.String() != "event" {
				t.Fatalf("stdout contains %q", buf.String())
			}
		})
	}
	for _, path := range []string{"stderr", "/dev/stderr", "/dev/fd/2", "/proc/self/fd/2", "", "  "} {
		if _, err := NewDestination(path, "event", ".txt", Replace, io.Discard); err == nil {
			t.Errorf("accepted output path %q", path)
		}
	}
	if _, err := os.Stat("stderr"); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("reserved stderr path: %v", err)
	}
}

func TestDestinationLiteralPaths(t *testing.T) {
	for _, path := range []string{"./stdout", "./stderr", "stdout/", "stderr/", " stdout ", "file", "localfile", "socket"} {
		t.Run(path, func(t *testing.T) {
			t.Chdir(t.TempDir())
			d, err := NewDestination(path, "event", ".txt", Replace, nil)
			if err != nil {
				t.Fatal(err)
			}
			if err := d.WriteAndClose(func(w io.Writer) error { _, err := io.WriteString(w, "sample"); return err }); err != nil {
				t.Fatal(err)
			}
			result := path
			if strings.HasSuffix(path, "/") {
				matches, err := filepath.Glob(filepath.Join(path, "event_*.txt"))
				if err != nil || len(matches) != 1 {
					t.Fatalf("generated results: %v, error %v", matches, err)
				}
				result = matches[0]
			}
			data, err := os.ReadFile(result)
			if err != nil || string(data) != "sample" {
				t.Fatalf("result %q: %q, error %v", result, data, err)
			}
		})
	}
}
