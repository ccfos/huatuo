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

package pod

import (
	"bytes"
	"compress/gzip"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"math/big"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"testing/iotest"
	"time"

	"golang.org/x/time/rate"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/ccfos/huatuo/internal/log"
)

// TestHTTPRequestContextPropagatesBodyReadError reproduces issue #258: when a kubelet
// response body fails to read, the error must be surfaced to the caller rather
// than being swallowed and replaced with an empty body.
func TestHTTPRequestContextPropagatesBodyReadError(t *testing.T) {
	wantReadErr := errors.New("simulated mid-stream read failure")
	client := &http.Client{
		Transport: bodyReadErrorTransport{readErr: wantReadErr},
	}
	requestURL := "http://test.kubelet.invalid/pods"

	_, err := httpRequestContext(t.Context(), client, requestURL)
	if err == nil {
		t.Fatal("httpRequestContext() error = nil, want non-nil")
	}
	if !errors.Is(err, wantReadErr) {
		t.Errorf("errors.Is(httpRequestContext(%q) error, wantReadErr) = false, want true; error = %v", requestURL, err)
	}
	wantError := fmt.Sprintf("http: %s, read body: %v", requestURL, wantReadErr)
	if err.Error() != wantError {
		t.Errorf("httpRequestContext(%q) error = %q, want %q", requestURL, err, wantError)
	}
}

// TestHTTPRequestContextReturnsBodyOnSuccess confirms the happy path still works
// after the fix, guarding against regressions that drop the body.
func TestHTTPRequestContextReturnsBodyOnSuccess(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		_, _ = io.WriteString(w, `{"ok":true}`)
	}))
	t.Cleanup(srv.Close)

	requestURL := srv.URL + "/pods"
	body, err := httpRequestContext(t.Context(), srv.Client(), requestURL)
	if err != nil {
		t.Fatalf("httpRequestContext() error = %v, want nil", err)
	}
	wantBody := `{"ok":true}`
	if string(body) != wantBody {
		t.Errorf("httpRequestContext(%q) body = %q, want %q", requestURL, body, wantBody)
	}
}

// TestHTTPRequestContextReportsNonOKStatusAndBody makes sure the existing
// non-200 error path is unaffected by the read-error fix.
func TestHTTPRequestContextReportsNonOKStatusAndBody(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusInternalServerError)
		_, _ = io.WriteString(w, `boom`)
	}))
	t.Cleanup(srv.Close)

	requestURL := srv.URL + "/pods"
	_, err := httpRequestContext(t.Context(), srv.Client(), requestURL)
	if err == nil {
		t.Fatal("httpRequestContext() error = nil, want non-nil")
	}
	wantError := fmt.Sprintf("http: %s, status: %d, body: boom", requestURL, http.StatusInternalServerError)
	if err.Error() != wantError {
		t.Errorf("httpRequestContext(%q) error = %q, want %q", requestURL, err, wantError)
	}
}

// bodyReadErrorTransport returns a response whose body read fails after a
// partial payload.
type bodyReadErrorTransport struct {
	readErr error
}

type kubeletRoundTripFunc func(*http.Request) (*http.Response, error)

func (f kubeletRoundTripFunc) RoundTrip(req *http.Request) (*http.Response, error) {
	return f(req)
}

type trackingReadCloser struct {
	reader io.Reader
	read   int
	closed bool
}

func (r *trackingReadCloser) Read(p []byte) (int, error) {
	n, err := r.reader.Read(p)
	r.read += n
	return n, err
}

func (r *trackingReadCloser) Close() error {
	r.closed = true
	return nil
}

func TestHTTPRequestContextRejectsDeclaredOversizedBodyWithoutReading(t *testing.T) {
	body := &trackingReadCloser{reader: strings.NewReader(strings.Repeat("x", 65))}
	client := &http.Client{Transport: kubeletRoundTripFunc(func(*http.Request) (*http.Response, error) {
		return &http.Response{
			StatusCode:    http.StatusOK,
			ContentLength: maxKubeletResponseBodyBytes + 1,
			Header:        make(http.Header),
			Body:          body,
		}, nil
	})}

	_, err := httpRequestContext(t.Context(), client, "http://test.kubelet.invalid/pods")
	if err == nil || !strings.Contains(err.Error(), "declares 134217729 bytes, limit is 134217728 bytes") {
		t.Fatalf("httpRequestContext() error=%v, want declared-size rejection", err)
	}
	if body.read != 0 {
		t.Fatalf("body bytes read=%d, want 0", body.read)
	}
	if !body.closed {
		t.Fatal("response body was not closed after declared-size rejection")
	}
}

func TestHTTPRequestContextBoundsUnknownLengthBody(t *testing.T) {
	const limit = int64(64)
	body := &trackingReadCloser{reader: strings.NewReader(strings.Repeat("x", 128))}
	data, truncated, err := requestLimitedBody(body, limit)
	if err != nil || !truncated {
		t.Fatalf("requestLimitedBody() err=%v truncated=%v, want overflow", err, truncated)
	}
	if body.read != int(limit+1) {
		t.Fatalf("body bytes read=%d, want %d", body.read, limit+1)
	}
	if len(data) != int(limit+1) {
		t.Fatalf("returned body length=%d, want %d", len(data), limit+1)
	}
}

func TestHTTPRequestContextAcceptsExactLimit(t *testing.T) {
	const limit = int64(64)
	want := strings.Repeat("x", int(limit))
	got, truncated, err := requestLimitedBody(strings.NewReader(want), limit)
	if err != nil {
		t.Fatalf("requestLimitedBody() error=%v", err)
	}
	if truncated {
		t.Fatal("requestLimitedBody() reported truncation at exact limit")
	}
	if string(got) != want {
		t.Fatalf("body length=%d, want %d", len(got), len(want))
	}
}

func TestHTTPRequestContextBoundsChunkedBody(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
		if flusher, ok := w.(http.Flusher); ok {
			flusher.Flush()
		}
		_, _ = io.WriteString(w, strings.Repeat("x", 65))
	}))
	t.Cleanup(srv.Close)

	_, truncated, err := requestLimitedBody(strings.NewReader(strings.Repeat("x", 65)), 64)
	if err != nil || !truncated {
		t.Fatalf("requestLimitedBody() err=%v truncated=%v, want overflow", err, truncated)
	}
}

func TestHTTPRequestContextBoundsDecompressedBody(t *testing.T) {
	var compressed bytes.Buffer
	zw := gzip.NewWriter(&compressed)
	if _, err := zw.Write([]byte(strings.Repeat("x", 128))); err != nil {
		t.Fatalf("gzip.Write() error=%v", err)
	}
	if err := zw.Close(); err != nil {
		t.Fatalf("gzip.Close() error=%v", err)
	}
	if compressed.Len() >= 64 {
		t.Fatalf("compressed body=%d bytes, want below test limit", compressed.Len())
	}

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Encoding", "gzip")
		w.Header().Set("Content-Length", fmt.Sprint(compressed.Len()))
		_, _ = w.Write(compressed.Bytes())
	}))
	t.Cleanup(srv.Close)

	reader, err := gzip.NewReader(bytes.NewReader(compressed.Bytes()))
	if err != nil {
		t.Fatalf("gzip.NewReader() error=%v", err)
	}
	_, truncated, err := requestLimitedBody(reader, 64)
	if err != nil || !truncated {
		t.Fatalf("requestLimitedBody() err=%v truncated=%v, want overflow", err, truncated)
	}
}

func TestHTTPRequestContextTruncatesNonOKBody(t *testing.T) {
	body := &trackingReadCloser{
		reader: strings.NewReader(strings.Repeat("x", maxKubeletErrorBodyBytes*2)),
	}
	client := &http.Client{Transport: kubeletRoundTripFunc(func(*http.Request) (*http.Response, error) {
		return &http.Response{
			StatusCode:    http.StatusInternalServerError,
			ContentLength: -1,
			Header:        make(http.Header),
			Body:          body,
		}, nil
	})}

	_, err := httpRequestContext(t.Context(), client, "http://test.kubelet.invalid/pods")
	if err == nil {
		t.Fatal("httpRequestContext() error=nil, want non-OK response")
	}
	if count := strings.Count(err.Error(), "[truncated after 8192 bytes]"); count != 1 {
		t.Fatalf("httpRequestContext() truncation markers=%d, want 1: %q", count, err)
	}
	if body.read != maxKubeletErrorBodyBytes+1 {
		t.Fatalf("body bytes read=%d, want %d", body.read, maxKubeletErrorBodyBytes+1)
	}
	if len(err.Error()) > maxKubeletErrorBodyBytes+256 {
		t.Fatalf("error length=%d, want bounded diagnostic", len(err.Error()))
	}
}

func TestKubeletDecodersBoundMalformedBodyDiagnostics(t *testing.T) {
	malformed := "[" + strings.Repeat("x", maxKubeletErrorBodyBytes+1024)
	client := &http.Client{Transport: kubeletRoundTripFunc(func(*http.Request) (*http.Response, error) {
		return &http.Response{
			StatusCode:    http.StatusOK,
			ContentLength: int64(len(malformed)),
			Header:        make(http.Header),
			Body:          io.NopCloser(strings.NewReader(malformed)),
		}, nil
	})}

	_, podErr := kubeletFetchPodList(t.Context(), client, "http://test.kubelet.invalid/pods")
	if podErr == nil || !strings.Contains(podErr.Error(), "[truncated after 8192 bytes]") {
		t.Fatalf("kubeletFetchPodList() error=%v, want bounded diagnostic", podErr)
	}
	_, configErr := fetchKubeletConfiguration(t.Context(), client, "http://test.kubelet.invalid/configz")
	if configErr == nil || !strings.Contains(configErr.Error(), "[truncated after 8192 bytes]") {
		t.Fatalf("fetchKubeletConfiguration() error=%v, want bounded diagnostic", configErr)
	}
	for name, err := range map[string]error{"pods": podErr, "configz": configErr} {
		if len(err.Error()) > maxKubeletErrorBodyBytes+512 {
			t.Errorf("%s error length=%d, want bounded diagnostic", name, len(err.Error()))
		}
	}
}

func TestKubeletConfigzFallsBackWhenConfigurationMissing(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.yaml")
	if err := os.WriteFile(path, []byte("cgroupDriver: systemd\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	paths := kubeletDefaultConfigPath
	kubeletDefaultConfigPath = []string{path}
	t.Cleanup(func() { kubeletDefaultConfigPath = paths })

	for _, tc := range []struct {
		name         string
		body         string
		wantDriver   string
		wantNodeFile bool
	}{
		{
			name:         "missing configuration",
			body:         `{}`,
			wantDriver:   "systemd",
			wantNodeFile: true,
		},
		{
			name:         "null configuration",
			body:         `{"kubeletconfig":null}`,
			wantDriver:   "systemd",
			wantNodeFile: true,
		},
		{
			name: "empty configuration",
			body: `{"kubeletconfig":{}}`,
		},
		{
			name:       "remote configuration",
			body:       `{"kubeletconfig":{"cgroupDriver":"cgroupfs"}}`,
			wantDriver: "cgroupfs",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				_, _ = w.Write([]byte(tc.body))
			}))
			defer server.Close()

			syncer := kubeletSyncClient{
				mode:    KubeletSyncClientCertificate,
				baseURL: server.URL,
				client:  server.Client(),
			}
			config, fromNodeFile, err := syncer.loadConfiguration(t.Context())
			if err != nil || config.CgroupDriver != tc.wantDriver || fromNodeFile != tc.wantNodeFile {
				t.Fatalf("load configuration = %+v, node file=%t, err=%v; want cgroup driver %q, node file=%t",
					config, fromNodeFile, err, tc.wantDriver, tc.wantNodeFile)
			}
		})
	}
}

func TestHTTPRequestContextWarnsWhenResponseExceedsLimit(t *testing.T) {
	var logs bytes.Buffer
	log.SetOutput(&logs)
	t.Cleanup(func() { log.SetOutput(os.Stdout) })
	previousWarning := kubeletOversizedResponseWarning
	kubeletOversizedResponseWarning = &rate.Sometimes{
		Interval: kubeletOversizedResponseWarningInterval,
	}
	t.Cleanup(func() { kubeletOversizedResponseWarning = previousWarning })
	body := &trackingReadCloser{reader: strings.NewReader("unused")}
	client := &http.Client{Transport: kubeletRoundTripFunc(func(*http.Request) (*http.Response, error) {
		return &http.Response{
			StatusCode:    http.StatusOK,
			ContentLength: maxKubeletResponseBodyBytes + 1,
			Header:        make(http.Header),
			Body:          body,
		}, nil
	})}
	requestURL := "http://test.kubelet.invalid/pods"
	for attempt := range 2 {
		_, err := httpRequestContext(t.Context(), client, requestURL)
		if err == nil {
			t.Fatalf("httpRequestContext() attempt %d error=nil, want size rejection", attempt+1)
		}
	}
	output := logs.String()
	for _, want := range []string{
		"level=\"warning\"",
		"rejecting oversized kubelet response",
		"url=\"" + requestURL + "\"",
		"limit_bytes=\"134217728\"",
		"declared_size_bytes=\"134217729\"",
	} {
		if !strings.Contains(output, want) {
			t.Errorf("warning log=%q, want field %q", output, want)
		}
	}
	if count := strings.Count(output, "rejecting oversized kubelet response"); count != 1 {
		t.Errorf("warning count=%d, want 1; output=%q", count, output)
	}
}

func TestKubeletResponseLimitCoversDenseNodeStressProfiles(t *testing.T) {
	const podsPerNode = 400
	tests := []struct {
		name string
		pod  corev1.Pod
	}{
		{
			name: "annotation-heavy workload",
			pod: denseNodeProofPod(
				4,
				1,
				12,
				8,
				12,
				1024,
				256<<10,
			),
		},
		{
			name: "spec-and-status-heavy workload",
			pod: denseNodeProofPod(
				16,
				4,
				32,
				32,
				32,
				4096,
				16<<10,
			),
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			responseBytes := repeatedPodListJSONSize(t, &test.pod, podsPerNode)
			t.Logf(
				"400-pod response=%d bytes, headroom=%d bytes",
				responseBytes,
				maxKubeletResponseBodyBytes-responseBytes,
			)
			if responseBytes > maxKubeletResponseBodyBytes {
				t.Errorf(
					"400-pod response=%d bytes, limit=%d bytes",
					responseBytes,
					maxKubeletResponseBodyBytes,
				)
			}
		})
	}
}

func denseNodeProofPod(
	containers int,
	initContainers int,
	envPerContainer int,
	volumes int,
	labels int,
	statusMessageBytes int,
	annotationBytes int,
) corev1.Pod {
	annotationKey := "example.com/payload"
	pod := corev1.Pod{
		TypeMeta: metav1.TypeMeta{APIVersion: "v1", Kind: "Pod"},
		ObjectMeta: metav1.ObjectMeta{
			Name:      "dense-node-pod-0000",
			Namespace: "default",
			UID:       "12345678-1234-1234-1234-123456789012",
			Labels:    make(map[string]string, labels),
			Annotations: map[string]string{
				annotationKey: strings.Repeat(
					"a",
					annotationBytes-len(annotationKey),
				),
			},
		},
		Spec: corev1.PodSpec{
			NodeName:       "dense-node",
			Containers:     make([]corev1.Container, containers),
			InitContainers: make([]corev1.Container, initContainers),
			Volumes:        make([]corev1.Volume, volumes),
		},
		Status: corev1.PodStatus{
			Phase:             corev1.PodRunning,
			PodIP:             "10.0.0.1",
			ContainerStatuses: make([]corev1.ContainerStatus, containers),
		},
	}
	for index := 0; index < labels; index++ {
		pod.Labels[fmt.Sprintf("example.com/label-%02d", index)] = strings.Repeat("l", 48)
	}

	for container := range pod.Spec.Containers {
		env := make([]corev1.EnvVar, envPerContainer)
		mounts := make([]corev1.VolumeMount, volumes)
		for index := range env {
			env[index] = corev1.EnvVar{
				Name:  fmt.Sprintf("CONFIG_%03d", index),
				Value: strings.Repeat("v", 128),
			}
		}
		for index := range mounts {
			mounts[index] = corev1.VolumeMount{
				Name:      fmt.Sprintf("volume-%02d", index),
				MountPath: fmt.Sprintf("/var/lib/app/%02d", index),
			}
		}

		name := fmt.Sprintf("container-%02d", container)
		pod.Spec.Containers[container] = corev1.Container{
			Name: name,
			Image: "registry.example.com/team/application@sha256:" +
				strings.Repeat("a", 64),
			Command:      []string{"/bin/application", "--config=/etc/application/config.yaml"},
			Args:         []string{"--log-format=json", "--metrics=:9090"},
			Env:          env,
			VolumeMounts: mounts,
		}
		pod.Status.ContainerStatuses[container] = corev1.ContainerStatus{
			Name:         name,
			Ready:        true,
			RestartCount: 3,
			Image:        pod.Spec.Containers[container].Image,
			ImageID:      "containerd://sha256:" + strings.Repeat("b", 64),
			ContainerID:  "containerd://" + strings.Repeat("c", 64),
			State: corev1.ContainerState{
				Running: &corev1.ContainerStateRunning{},
			},
			LastTerminationState: corev1.ContainerState{
				Terminated: &corev1.ContainerStateTerminated{
					ExitCode: 1,
					Reason:   "Error",
					Message:  strings.Repeat("m", statusMessageBytes),
				},
			},
		}
	}
	for index := range pod.Spec.InitContainers {
		pod.Spec.InitContainers[index] = pod.Spec.Containers[index%containers]
	}
	for index := range pod.Spec.Volumes {
		pod.Spec.Volumes[index] = corev1.Volume{
			Name: fmt.Sprintf("volume-%02d", index),
			VolumeSource: corev1.VolumeSource{
				EmptyDir: &corev1.EmptyDirVolumeSource{},
			},
		}
	}

	return pod
}

func repeatedPodListJSONSize(t *testing.T, pod *corev1.Pod, count int) int64 {
	t.Helper()
	podJSON, err := json.Marshal(pod)
	if err != nil {
		t.Fatalf("json.Marshal(pod) error=%v", err)
	}
	onePodListJSON, err := json.Marshal(corev1.PodList{Items: []corev1.Pod{*pod}})
	if err != nil {
		t.Fatalf("json.Marshal(pod list) error=%v", err)
	}

	return int64(len(onePodListJSON) + (count-1)*(len(podJSON)+1))
}

func (t bodyReadErrorTransport) RoundTrip(_ *http.Request) (*http.Response, error) {
	return &http.Response{
		StatusCode: http.StatusOK,
		Header:     http.Header{"Content-Type": []string{"application/json"}},
		Body: io.NopCloser(io.MultiReader(
			strings.NewReader(`{"partial":`),
			iotest.ErrReader(t.readErr),
		)),
	}, nil
}

func setupServiceAccountFilesForTest(t *testing.T, token string, caCert *x509.Certificate) (string, string) {
	t.Helper()
	dir := t.TempDir()
	tokenPath := filepath.Join(dir, "token")
	caPath := filepath.Join(dir, "ca.crt")
	if token != "" {
		if err := os.WriteFile(tokenPath, []byte(token), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	if caCert != nil {
		pemBytes := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: caCert.Raw})
		if err := os.WriteFile(caPath, pemBytes, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	oldToken, oldCA := serviceAccountTokenPath, serviceAccountCACertPath
	serviceAccountTokenPath, serviceAccountCACertPath = tokenPath, caPath
	t.Cleanup(func() {
		serviceAccountTokenPath = oldToken
		serviceAccountCACertPath = oldCA
	})
	return tokenPath, caPath
}

func TestKubeletTokenClientReReadsRotatedToken(t *testing.T) {
	var seen []string
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		seen = append(seen, r.Header.Get("Authorization"))
		_, _ = w.Write([]byte(`{"items":[]}`))
	}))
	defer srv.Close()

	tokenPath, _ := setupServiceAccountFilesForTest(t, "", srv.Certificate())
	syncer, err := newKubeletSyncClient(KubeletSyncConfig{
		Mode:           KubeletSyncServiceAccount,
		KubeletAddress: srv.Listener.Addr().String(),
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(syncer.close)
	if _, err := syncer.fetchPods(t.Context()); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("request without token error = %v, want missing token file", err)
	}
	if err := os.WriteFile(tokenPath, []byte("first\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := syncer.fetchPods(t.Context()); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(tokenPath, []byte("second"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := syncer.fetchPods(t.Context()); err != nil {
		t.Fatal(err)
	}
	if len(seen) != 2 || seen[0] != "Bearer first" || seen[1] != "Bearer second" {
		t.Fatalf("authorization headers = %q", seen)
	}
}

func TestKubeletTokenClientRejectsUntrustedServerCert(t *testing.T) {
	otherCA, _ := newTestKubeletCA(t)

	var rogueHits atomic.Int32
	rogue := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		rogueHits.Add(1)
		_, _ = w.Write([]byte(`{"items":[]}`))
	}))
	defer rogue.Close()

	setupServiceAccountFilesForTest(t, "secret-token\n", otherCA)
	syncer, err := newKubeletSyncClient(KubeletSyncConfig{
		Mode:           KubeletSyncServiceAccount,
		KubeletAddress: rogue.Listener.Addr().String(),
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(syncer.close)
	if _, err := syncer.fetchPods(t.Context()); err == nil {
		t.Fatal("sent service account token to an untrusted TLS endpoint")
	}
	if got := rogueHits.Load(); got != 0 {
		t.Fatalf("untrusted server received %d request(s), want 0", got)
	}
}

func TestKubeletTokenClientDoesNotFollowRedirects(t *testing.T) {
	for _, tc := range []struct {
		name      string
		newTarget func(http.Handler) *httptest.Server
	}{
		{name: "https_to_http", newTarget: httptest.NewServer},
		{name: "https_to_https", newTarget: httptest.NewTLSServer},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var hits atomic.Int32
			target := tc.newTarget(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				hits.Add(1)
				w.WriteHeader(http.StatusOK)
			}))
			defer target.Close()

			src := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				http.Redirect(w, r, target.URL+"/leak", http.StatusFound)
			}))
			defer src.Close()

			setupServiceAccountFilesForTest(t, "test-secret\n", src.Certificate())
			syncer, err := newKubeletSyncClient(KubeletSyncConfig{
				Mode:           KubeletSyncServiceAccount,
				KubeletAddress: src.Listener.Addr().String(),
			})
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(syncer.close)
			_, err = syncer.fetchPods(t.Context())
			if err == nil || !strings.Contains(err.Error(), "status: 302") {
				t.Fatalf("err = %v, want HTTP 302 error", err)
			}
			if got := hits.Load(); got != 0 {
				t.Fatalf("redirect target received %d request(s), want 0", got)
			}
		})
	}
}

func TestKubeletSyncAddress(t *testing.T) {
	for _, test := range []struct {
		name    string
		mode    KubeletSyncMode
		envHost string
		address string
		want    string
	}{
		{
			name:    "read only ignores node IP",
			mode:    KubeletSyncReadOnly,
			envHost: "fd00::1",
			want:    "127.0.0.1:10255",
		},
		{
			name:    "client certificate ignores node IP",
			mode:    KubeletSyncClientCertificate,
			envHost: "fd00::1",
			want:    "127.0.0.1:10250",
		},
		{
			name:    "service account node IP",
			mode:    KubeletSyncServiceAccount,
			envHost: "fd00::1",
			want:    "[fd00::1]:10250",
		},
		{
			name: "service account loopback",
			mode: KubeletSyncServiceAccount,
			want: "127.0.0.1:10250",
		},
		{
			name:    "explicit address",
			mode:    KubeletSyncServiceAccount,
			envHost: "https://node",
			address: "worker-1.cluster.local:10251",
			want:    "worker-1.cluster.local:10251",
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			t.Setenv("KUBELET_HOST", test.envHost)
			config := KubeletSyncConfig{
				Mode:           test.mode,
				KubeletAddress: test.address,
			}
			if got, err := config.resolveAddress(); err != nil || got != test.want {
				t.Fatalf("kubelet address = %q, %v, want %q", got, err, test.want)
			}
		})
	}

	t.Setenv("KUBELET_HOST", "node:10250")
	if _, err := (KubeletSyncConfig{Mode: KubeletSyncServiceAccount}).resolveAddress(); err == nil {
		t.Error("accepted KUBELET_HOST containing a port")
	}

	for _, address := range []string{"https://10.0.0.1:10250", "node:0", "node:65536", "node:10250/pods", "node", ":10250", "[node]:10250", "user@node:10250", "fd00::1:10250"} {
		if err := validateKubeletAddress(address); err == nil {
			t.Errorf("accepted invalid address %q", address)
		}
	}
}

func TestKubeletSyncCredentialFiles(t *testing.T) {
	for _, value := range []string{"", ",", "cert,", ",key", "cert,key,ca"} {
		if _, _, err := clientCertificateFiles(value); err == nil {
			t.Errorf("accepted invalid credential files %q", value)
		}
	}

	for value, expectedKey := range map[string]string{"cert.pem": "cert.pem", "cert.pem, key.pem": "key.pem"} {
		cert, key, err := clientCertificateFiles(value)
		if cert != "cert.pem" || key != expectedKey || err != nil {
			t.Errorf("credential files %q = %q, %q, %v", value, cert, key, err)
		}
	}
}

func TestKubeletDefaultConfigPathsIncludesEtcAndHostEtc(t *testing.T) {
	// Verify default paths include both /etc and /host/etc variants.
	// This addresses issue #75 where AWS EKS users had kubelet config at
	// /etc/kubernetes/kubelet/config.json which was not in the search path.
	foundEtc := false
	foundHostEtc := false
	for _, p := range kubeletDefaultConfigPath {
		if p == "/etc/kubernetes/kubelet/config.json" {
			foundEtc = true
		}
		if p == "/host/etc/kubernetes/kubelet/config.json" {
			foundHostEtc = true
		}
	}
	if !foundEtc {
		t.Error("kubeletDefaultConfigPath should include /etc/kubernetes/kubelet/config.json")
	}
	if !foundHostEtc {
		t.Error("kubeletDefaultConfigPath should include /host/etc/kubernetes/kubelet/config.json")
	}
}

func TestMissingKubeletClientCertificateDoesNotStopManager(t *testing.T) {
	err := InitManager(Config{
		KubeletSync: KubeletSyncConfig{
			Mode:           KubeletSyncClientCertificate,
			CredentialFile: filepath.Join(t.TempDir(), "client.pem"),
		},
	})
	if err != nil {
		t.Fatalf("init manager with temporarily missing credentials: %v", err)
	}
	t.Cleanup(ReleaseManager)
}

func TestKubeletClientCertificateRecoversBeforeFirstSync(t *testing.T) {
	acceptedCert, acceptedKey := newTestKubeletCA(t)
	rejectedCert, rejectedKey := newTestKubeletCA(t)
	var requests atomic.Int32
	server := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		requests.Add(1)
		_, _ = w.Write([]byte(`{"items":[]}`))
	}))
	server.TLS = &tls.Config{
		ClientAuth: tls.RequireAnyClientCert,
		MinVersion: tls.VersionTLS12,
		VerifyPeerCertificate: func(certs [][]byte, _ [][]*x509.Certificate) error {
			if len(certs) == 1 && bytes.Equal(certs[0], acceptedCert.Raw) {
				return nil
			}
			return errors.New("unexpected client certificate")
		},
	}
	server.StartTLS()
	t.Cleanup(server.Close)

	path := filepath.Join(t.TempDir(), "client.pem")
	syncer, err := newKubeletSyncClient(KubeletSyncConfig{
		Mode:           KubeletSyncClientCertificate,
		KubeletAddress: server.Listener.Addr().String(),
		CredentialFile: path,
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(syncer.close)

	controller := newContainerController(newTestContainerStore(), syncer)
	initializations := 0
	controller.initialize = func(context.Context) error {
		initializations++
		return nil
	}
	if _, err, retry := controller.refresh(t.Context(), nil, true); !errors.Is(err, os.ErrNotExist) || !retry {
		t.Fatalf("refresh before credential mount: error = %v, retry = %t", err, retry)
	}

	writeCredential := func(cert *x509.Certificate, key *ecdsa.PrivateKey) {
		keyDER, err := x509.MarshalPKCS8PrivateKey(key)
		if err != nil {
			t.Fatal(err)
		}
		certPEM := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: cert.Raw})
		keyPEM := pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: keyDER})
		if err := os.WriteFile(path, append(certPEM, keyPEM...), 0o600); err != nil {
			t.Fatal(err)
		}
	}

	writeCredential(rejectedCert, rejectedKey)
	if _, err, retry := controller.refresh(t.Context(), nil, true); err == nil || !retry {
		t.Fatalf("refresh with rejected credentials: error = %v, retry = %t", err, retry)
	}
	writeCredential(acceptedCert, acceptedKey)

	snapshot, err, retry := controller.refresh(t.Context(), nil, true)
	if err != nil || retry || !snapshot.isComplete || initializations != 1 || requests.Load() != 1 {
		t.Fatalf("refresh after mount: complete = %t, error = %v, retry = %t, initializations = %d, requests = %d",
			snapshot.isComplete, err, retry, initializations, requests.Load())
	}
}

func TestReadOnlyKubeletLoadsConfigurationFromNodeFile(t *testing.T) {
	var requests atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests.Add(1)
		if r.URL.Path != "/pods" {
			http.NotFound(w, r)
			return
		}
		_, _ = w.Write([]byte(`{"items":[]}`))
	}))
	defer server.Close()

	dir := t.TempDir()
	emptyPath := filepath.Join(dir, "empty.yaml")
	nullPath := filepath.Join(dir, "null.yaml")
	brokenPath := filepath.Join(dir, "broken.yaml")
	path := filepath.Join(dir, "config.yaml")
	for name, body := range map[string]string{
		emptyPath: "", nullPath: "---\n# no configuration\n",
		brokenPath: "cgroupDriver: [", path: "cgroupDriver: systemd\n",
	} {
		if err := os.WriteFile(name, []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	missingPath := filepath.Join(dir, "missing.yaml")
	paths := kubeletDefaultConfigPath
	kubeletDefaultConfigPath = []string{emptyPath, nullPath, brokenPath, missingPath, path}
	t.Cleanup(func() { kubeletDefaultConfigPath = paths })

	syncer, err := newKubeletSyncClient(KubeletSyncConfig{
		Mode:           KubeletSyncReadOnly,
		KubeletAddress: server.Listener.Addr().String(),
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := syncer.fetchPods(t.Context()); err != nil {
		t.Fatal(err)
	}
	config, fromNodeFile, err := syncer.loadConfiguration(t.Context())
	if err != nil || !fromNodeFile || config.CgroupDriver != "systemd" || requests.Load() != 1 {
		t.Fatalf("node config = %+v, err = %v, HTTP requests = %d", config, err, requests.Load())
	}

	if err := os.WriteFile(path, []byte("{}\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	config, _, err = syncer.loadConfiguration(t.Context())
	if err != nil || config != (kubeletConfiguration{}) {
		t.Fatalf("node config without optional fields = %+v, err = %v", config, err)
	}

	kubeletDefaultConfigPath = kubeletDefaultConfigPath[:4]
	_, _, err = syncer.loadConfiguration(t.Context())
	if !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("missing file cause: %v", err)
	}
	for _, name := range kubeletDefaultConfigPath {
		if !strings.Contains(err.Error(), name) {
			t.Errorf("missing path %q in error: %v", name, err)
		}
	}
}

func newTestKubeletCA(t *testing.T) (*x509.Certificate, *ecdsa.PrivateKey) {
	t.Helper()

	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	template := &x509.Certificate{
		SerialNumber:          big.NewInt(1),
		Subject:               pkix.Name{CommonName: "test-kubelet-ca"},
		NotBefore:             time.Now().Add(-time.Hour),
		NotAfter:              time.Now().Add(time.Hour),
		IsCA:                  true,
		BasicConstraintsValid: true,
		KeyUsage:              x509.KeyUsageCertSign,
	}
	der, err := x509.CreateCertificate(rand.Reader, template, template, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	cert, err := x509.ParseCertificate(der)
	if err != nil {
		t.Fatal(err)
	}

	return cert, key
}

func newTestKubeletTLSServer(t *testing.T, ca *x509.Certificate, caKey *ecdsa.PrivateKey, hits *atomic.Int32) *httptest.Server {
	t.Helper()

	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	// Certificates issued to nodes normally omit loopback addresses.
	template := &x509.Certificate{
		SerialNumber: big.NewInt(2),
		Subject:      pkix.Name{CommonName: "worker-1.cluster.local"},
		NotBefore:    time.Now().Add(-time.Hour),
		NotAfter:     time.Now().Add(time.Hour),
		KeyUsage:     x509.KeyUsageDigitalSignature,
		ExtKeyUsage:  []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
		DNSNames:     []string{"worker-1.cluster.local"},
		IPAddresses:  []net.IP{net.ParseIP("10.20.30.40"), net.ParseIP("fd00::1")},
	}
	der, err := x509.CreateCertificate(rand.Reader, template, ca, &key.PublicKey, caKey)
	if err != nil {
		t.Fatal(err)
	}

	server := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		if r.Header.Get("Authorization") != "Bearer fixture-token" {
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		switch r.URL.Path {
		case "/pods":
			_, _ = w.Write([]byte(`{"items":[]}`))
		case "/configz":
			_, _ = w.Write([]byte(`{"kubeletconfig":{"cgroupDriver":"systemd"}}`))
		default:
			http.NotFound(w, r)
		}
	}))
	server.TLS = &tls.Config{
		MinVersion: tls.VersionTLS12,
		Certificates: []tls.Certificate{
			{
				Certificate: [][]byte{der},
				PrivateKey:  key,
			},
		},
	}
	server.StartTLS()
	t.Cleanup(server.Close)

	return server
}

func newTestKubeletSyncClientWithToken(t *testing.T, server *httptest.Server, host, caPath string) *kubeletSyncClient {
	t.Helper()

	port := strconv.Itoa(server.Listener.Addr().(*net.TCPAddr).Port)
	syncer, err := newKubeletSyncClient(KubeletSyncConfig{
		Mode:           KubeletSyncServiceAccount,
		KubeletAddress: net.JoinHostPort(host, port),
		CredentialFile: caPath,
	})
	if err != nil {
		t.Fatal(err)
	}
	client, err := syncer.newHTTPClient()
	if err != nil {
		t.Fatal(err)
	}
	transport := client.Transport.(*kubeletTokenTransport)
	transport.DialContext = func(ctx context.Context, network, _ string) (net.Conn, error) {
		var dialer net.Dialer
		return dialer.DialContext(ctx, network, server.Listener.Addr().String())
	}
	syncer.client = client
	t.Cleanup(syncer.close)

	return syncer
}

func TestKubeletTokenClientVerifiesNodeSANForPodsAndConfigz(t *testing.T) {
	ca, key := newTestKubeletCA(t)
	var hits atomic.Int32
	server := newTestKubeletTLSServer(t, ca, key, &hits)
	setupServiceAccountFilesForTest(t, "fixture-token", ca)

	for _, tc := range []struct {
		name   string
		host   string
		wantOK bool
	}{
		{name: "matching_node_ip_san", host: "10.20.30.40", wantOK: true},
		{name: "matching_node_ipv6_san", host: "fd00::1", wantOK: true},
		{name: "matching_node_dns_san", host: "worker-1.cluster.local", wantOK: true},
		{name: "loopback_not_in_san", host: "127.0.0.1", wantOK: false},
		{name: "wrong_node_ip_same_ca", host: "10.20.30.99", wantOK: false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			hits.Store(0)
			syncer := newTestKubeletSyncClientWithToken(t, server, tc.host, "")
			_, podsErr := syncer.fetchPods(t.Context())
			cfg, configzErr := fetchKubeletConfiguration(t.Context(), syncer.client, syncer.baseURL+"/configz")
			if tc.wantOK {
				if podsErr != nil || configzErr != nil {
					t.Fatalf("podsErr=%v configzErr=%v, want nil", podsErr, configzErr)
				}
				if cfg.CgroupDriver != "systemd" {
					t.Fatalf("cgroupDriver = %q, want systemd", cfg.CgroupDriver)
				}
				if got := hits.Load(); got != 2 {
					t.Fatalf("hits = %d, want 2 (/pods and /configz)", got)
				}
				return
			}
			if podsErr == nil || configzErr == nil {
				t.Fatalf("podsErr=%v configzErr=%v, want TLS hostname errors", podsErr, configzErr)
			}
			if got := hits.Load(); got != 0 {
				t.Fatalf("mismatched host sent %d request(s) with token, want 0", got)
			}
		})
	}
}

func TestKubeletTokenClientUsesCustomKubeletCA(t *testing.T) {
	apiServerCA, _ := newTestKubeletCA(t)
	kubeletCA, key := newTestKubeletCA(t)
	var hits atomic.Int32
	server := newTestKubeletTLSServer(t, kubeletCA, key, &hits)
	setupServiceAccountFilesForTest(t, "fixture-token", apiServerCA)
	caPath := filepath.Join(t.TempDir(), "kubelet-ca.crt")
	if err := os.WriteFile(caPath, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: kubeletCA.Raw}), 0o600); err != nil {
		t.Fatal(err)
	}

	t.Run("default_sa_ca_rejects_separate_kubelet_ca", func(t *testing.T) {
		hits.Store(0)
		syncer := newTestKubeletSyncClientWithToken(t, server, "10.20.30.40", "")
		if _, err := syncer.fetchPods(t.Context()); err == nil {
			t.Fatal("expected TLS failure when kubelet cert is signed by a CA different from serviceaccount/ca.crt")
		}
		if _, err := fetchKubeletConfiguration(t.Context(), syncer.client, syncer.baseURL+"/configz"); err == nil {
			t.Fatal("expected TLS failure on /configz when kubelet cert is signed by a CA different from serviceaccount/ca.crt")
		}
		if got := hits.Load(); got != 0 {
			t.Fatalf("separate-CA server received %d request(s), want 0", got)
		}
	})

	t.Run("custom_kubelet_ca_accepts_separate_kubelet_ca", func(t *testing.T) {
		hits.Store(0)
		syncer := newTestKubeletSyncClientWithToken(t, server, "10.20.30.40", caPath)
		if _, err := syncer.fetchPods(t.Context()); err != nil {
			t.Fatalf("kubeletFetchPodList error = %v", err)
		}
		cfg, err := fetchKubeletConfiguration(t.Context(), syncer.client, syncer.baseURL+"/configz")
		if err != nil {
			t.Fatalf("fetchKubeletConfiguration error = %v", err)
		}
		if cfg.CgroupDriver != "systemd" {
			t.Fatalf("cgroupDriver = %q, want systemd", cfg.CgroupDriver)
		}
		if got := hits.Load(); got != 2 {
			t.Fatalf("hits = %d, want 2 (/pods and /configz)", got)
		}
	})

	t.Run("missing_custom_kubelet_ca_fails_fetch", func(t *testing.T) {
		syncer, err := newKubeletSyncClient(KubeletSyncConfig{
			Mode:           KubeletSyncServiceAccount,
			CredentialFile: filepath.Join(t.TempDir(), "missing.crt"),
		})
		if err != nil {
			t.Fatal(err)
		}
		_, err = syncer.fetchPods(t.Context())
		if !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("missing kubelet CA error = %v, want os.ErrNotExist", err)
		}
	})
}
