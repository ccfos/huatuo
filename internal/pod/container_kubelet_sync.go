// Copyright 2025, 2026 The HuaTuo Authors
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
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"os"
	"strings"
	"sync/atomic"
	"time"

	"github.com/ccfos/huatuo/internal/log"

	"golang.org/x/time/rate"
	corev1 "k8s.io/api/core/v1"
	"sigs.k8s.io/yaml"
)

const (
	kubeletReqTimeout                       = 5 * time.Second
	kubeletOversizedResponseWarningInterval = 30 * time.Minute
	maxKubeletResponseBodyBytes             = 128 << 20
	maxKubeletErrorBodyBytes                = 8 << 10
	defaultKubeletCgroupDriver              = "cgroupfs"
	defaultKubeletRuntimeEndpoint           = "unix:///run/containerd/containerd.sock"
)

var (
	kubeletPodListRunningEnabled    atomic.Bool
	kubeletPodCgroupDriver          = defaultKubeletCgroupDriver
	kubeletRuntimeEndpoint          = defaultKubeletRuntimeEndpoint
	kubeletOversizedResponseWarning = &rate.Sometimes{
		Interval: kubeletOversizedResponseWarningInterval,
	}
	kubeletDefaultConfigPath = []string{
		"/var/lib/kubelet/config.yaml",
		"/var/lib/kubelet/ack-managed-config.yaml",
		"/etc/kubernetes/kubelet/config.json",
		"/host/etc/kubernetes/kubelet/config.json",
	}
)

type kubeletConfiguration struct {
	// cgroupDriver is the driver kubelet uses to manipulate CGroups on the host (cgroupfs
	// or systemd).
	// Default: "cgroupfs"
	// +optional
	CgroupDriver string `json:"cgroupDriver,omitempty"`
	// ContainerRuntimeEndpoint is the endpoint of container runtime.
	// Unix Domain Sockets are supported on Linux, while npipe and tcp endpoints are supported on Windows.
	// Examples:'unix:///path/to/runtime.sock', 'npipe:////./pipe/runtime'
	ContainerRuntimeEndpoint string `json:"containerRuntimeEndpoint"`
}

type kubeletConfigz struct {
	KubeletConfig *kubeletConfiguration `json:"kubeletconfig"`
}

type kubeletSyncClient struct {
	mode           KubeletSyncMode
	baseURL        string
	credentialFile string
	client         *http.Client
}

var (
	// #nosec G101 -- well-known Kubernetes ServiceAccount token mount path
	serviceAccountTokenPath  = "/var/run/secrets/kubernetes.io/serviceaccount/token"
	serviceAccountCACertPath = "/var/run/secrets/kubernetes.io/serviceaccount/ca.crt"
)

// kubeletTokenTransport re-reads the rotated ServiceAccount token on each request.
type kubeletTokenTransport struct {
	*http.Transport
	path string
}

func (t *kubeletTokenTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	token, err := readServiceAccountToken(t.path)
	if err != nil {
		return nil, err
	}
	req = req.Clone(req.Context())
	req.Header.Set("Authorization", "Bearer "+token)
	return t.Transport.RoundTrip(req)
}

func readServiceAccountToken(path string) (string, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return "", fmt.Errorf("read service account token: %w", err)
	}
	token := strings.TrimSpace(string(raw))
	if token == "" {
		return "", fmt.Errorf("service account token %s is empty", path)
	}
	return token, nil
}

func loadKubeletCAPool(path string) (*x509.CertPool, error) {
	pemData, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("read kubelet CA certificate: %w", err)
	}
	pool := x509.NewCertPool()
	if !pool.AppendCertsFromPEM(pemData) {
		return nil, fmt.Errorf("parse kubelet CA certificate %s: no valid PEM certificates", path)
	}
	return pool, nil
}

func newKubeletSyncClient(config KubeletSyncConfig) (*kubeletSyncClient, error) {
	address, err := config.resolveAddress()
	if err != nil {
		return nil, err
	}

	var scheme string
	switch config.Mode {
	case KubeletSyncReadOnly:
		scheme = "http://"
	case KubeletSyncClientCertificate, KubeletSyncServiceAccount:
		scheme = "https://"
	default:
		return nil, fmt.Errorf("cannot open kubelet connection in mode %q", config.Mode)
	}

	return &kubeletSyncClient{
		mode:           config.Mode,
		baseURL:        scheme + address,
		credentialFile: config.CredentialFile,
	}, nil
}

func (s *kubeletSyncClient) newHTTPClient() (*http.Client, error) {
	transport := &http.Transport{}
	client := &http.Client{
		Timeout:   kubeletReqTimeout,
		Transport: transport,
		CheckRedirect: func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}
	switch s.mode {
	case KubeletSyncReadOnly:
	case KubeletSyncClientCertificate:
		certPath, keyPath, err := clientCertificateFiles(s.credentialFile)
		if err != nil {
			return nil, err
		}

		cert, err := tls.LoadX509KeyPair(certPath, keyPath)
		if err != nil {
			return nil, fmt.Errorf("load kubelet client certificate and key: %w", err)
		}

		transport.TLSClientConfig = &tls.Config{
			Certificates:       []tls.Certificate{cert},
			InsecureSkipVerify: true, // #nosec G402 -- preserve support for self-signed kubelet serving certificates
		}
	case KubeletSyncServiceAccount:
		caPath := strings.TrimSpace(s.credentialFile)
		if caPath == "" {
			caPath = serviceAccountCACertPath
		}

		caPool, err := loadKubeletCAPool(caPath)
		if err != nil {
			return nil, err
		}

		transport.TLSClientConfig = &tls.Config{
			MinVersion: tls.VersionTLS12,
			RootCAs:    caPool,
		}
		client.Transport = &kubeletTokenTransport{
			Transport: transport,
			path:      serviceAccountTokenPath,
		}
	}

	return client, nil
}

func (s *kubeletSyncClient) close() {
	if s.client != nil {
		s.client.CloseIdleConnections()
	}
}

// KubeletPodListRunningEnabled reports whether kubelet discovery has initialized.
// An empty container view does not disable discovery; transient refresh errors
// retain the initialized state until the manager stops.
func KubeletPodListRunningEnabled() bool {
	return kubeletPodListRunningEnabled.Load()
}

func (s *kubeletSyncClient) fetchPods(ctx context.Context) (corev1.PodList, error) {
	client := s.client
	if client == nil {
		var err error
		client, err = s.newHTTPClient()
		if err != nil {
			return corev1.PodList{}, fmt.Errorf("kubelet sync %s: %w", s.mode, err)
		}
	}

	list, err := kubeletFetchPodList(ctx, client, s.baseURL+"/pods")
	if err != nil {
		if s.client == nil {
			client.CloseIdleConnections()
		}
		return list, fmt.Errorf("kubelet sync %s: %w", s.mode, err)
	}

	// A startup retry may need credentials that were mounted or replaced
	// after the first request failed.
	s.client = client
	return list, nil
}

func kubeletFetchPodList(ctx context.Context, client *http.Client, url string) (corev1.PodList, error) {
	body, err := httpRequestContext(ctx, client, url)
	if err != nil {
		return corev1.PodList{}, err
	}

	// A pointer to a nil slice marks an omitted field. Explicit JSON null
	// clears the pointer and is kubelet's valid encoding for a nil Pod slice.
	var items []corev1.Pod
	response := struct {
		corev1.PodList
		Items *[]corev1.Pod `json:"items"`
	}{
		Items: &items,
	}
	if err := json.Unmarshal(body, &response); err != nil {
		return corev1.PodList{}, fmt.Errorf(
			"http: %s, Unmarshal: %w, body: %s",
			url,
			err,
			requestErrorBody(body),
		)
	}
	if response.Items == nil {
		return response.PodList, nil
	}
	if *response.Items == nil {
		return corev1.PodList{}, fmt.Errorf("http: %s, pod list response is missing items", url)
	}
	response.PodList.Items = *response.Items
	// A complete list can delete cached records, so every Pod must have an identity.
	for i := range response.PodList.Items {
		pod := &response.PodList.Items[i]
		if pod.Name == "" || pod.Namespace == "" || pod.UID == "" {
			return corev1.PodList{}, fmt.Errorf("http: %s, pod list items[%d] requires metadata.name, metadata.namespace, and metadata.uid", url, i)
		}
	}

	return response.PodList, nil
}

func fetchKubeletConfiguration(
	ctx context.Context,
	client *http.Client,
	kubeletConfigURL string,
) (kubeletConfiguration, error) {
	empty := kubeletConfiguration{}

	body, err := httpRequestContext(ctx, client, kubeletConfigURL)
	if err != nil {
		return empty, err
	}

	config := kubeletConfigz{}
	if err := json.Unmarshal(body, &config); err != nil {
		return empty, fmt.Errorf(
			"http: %s, Unmarshal: %w, body: %s",
			kubeletConfigURL,
			err,
			requestErrorBody(body),
		)
	}
	if config.KubeletConfig == nil {
		return empty, fmt.Errorf("http: %s, configz response requires a kubeletconfig object", kubeletConfigURL)
	}

	return *config.KubeletConfig, nil
}

func httpRequestContext(ctx context.Context, client *http.Client, url string) ([]byte, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, http.NoBody)
	if err != nil {
		return nil, err
	}

	resp, err := client.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		body, _, err := requestLimitedBody(resp.Body, maxKubeletErrorBodyBytes)
		if err != nil {
			return nil, fmt.Errorf("http: %s, read body: %w", url, err)
		}
		return nil, fmt.Errorf(
			"http: %s, status: %d, body: %s", url,
			resp.StatusCode,
			requestErrorBody(body),
		)
	}

	if resp.ContentLength > maxKubeletResponseBodyBytes {
		err := fmt.Errorf(
			"http: %s, response body declares %d bytes, limit is %d bytes",
			url,
			resp.ContentLength,
			maxKubeletResponseBodyBytes,
		)
		kubeletOversizedResponseWarning.Do(func() {
			log.WithError(err).
				WithField("url", url).
				WithField("declared_size_bytes", resp.ContentLength).
				WithField("limit_bytes", maxKubeletResponseBodyBytes).
				Warn("rejecting oversized kubelet response")
		})
		return nil, err
	}

	// ContentLength covers declared-size responses; the stream check below covers
	// unknown, chunked, decompressed, and inaccurate length declarations.
	body, truncated, err := requestLimitedBody(resp.Body, maxKubeletResponseBodyBytes)
	if err != nil {
		return nil, fmt.Errorf("http: %s, read body: %w", url, err)
	}
	if truncated {
		err := fmt.Errorf(
			"http: %s, response body exceeds %d bytes",
			url,
			maxKubeletResponseBodyBytes,
		)
		kubeletOversizedResponseWarning.Do(func() {
			log.WithError(err).
				WithField("url", url).
				WithField("observed_size_bytes", maxKubeletResponseBodyBytes+1).
				WithField("limit_bytes", maxKubeletResponseBodyBytes).
				Warn("rejecting oversized kubelet response")
		})
		return nil, err
	}

	return body, nil
}

func requestLimitedBody(body io.Reader, limit int64) ([]byte, bool, error) {
	if limit <= 0 || limit == math.MaxInt64 {
		return nil, false, fmt.Errorf("invalid response byte limit %d", limit)
	}
	data, err := io.ReadAll(io.LimitReader(body, limit+1))
	if err != nil {
		return nil, false, err
	}
	if int64(len(data)) <= limit {
		return data, false, nil
	}
	// Preserve the probe byte so error formatting can identify truncation without
	// carrying separate state.
	return data, true, nil
}

func requestErrorBody(body []byte) string {
	truncated := len(body) > maxKubeletErrorBodyBytes
	if len(body) > maxKubeletErrorBodyBytes {
		body = body[:maxKubeletErrorBodyBytes]
	}
	message := strings.TrimSpace(string(body))
	if truncated {
		message += fmt.Sprintf("... [truncated after %d bytes]", maxKubeletErrorBodyBytes)
	}
	return message
}

func readKubeletConfigurationFiles() (kubeletConfiguration, error) {
	var fileErrors []error
	for _, name := range kubeletDefaultConfigPath {
		data, err := os.ReadFile(name)
		if err != nil {
			fileErrors = append(fileErrors, err)
			continue
		}

		var config *kubeletConfiguration
		if err := yaml.Unmarshal(data, &config); err != nil {
			fileErrors = append(fileErrors, fmt.Errorf("decode %s: %w", name, err))
			continue
		}
		if config == nil {
			fileErrors = append(fileErrors, fmt.Errorf("%s: expected a kubelet configuration object", name))
			continue
		}

		return *config, nil
	}

	return kubeletConfiguration{}, fmt.Errorf("no usable kubelet configuration: %w", errors.Join(fileErrors...))
}

func (s *kubeletSyncClient) loadConfiguration(ctx context.Context) (config kubeletConfiguration, fromNodeFile bool, err error) {
	var requestErr error
	if s.mode != KubeletSyncReadOnly {
		config, err := fetchKubeletConfiguration(ctx, s.client, s.baseURL+"/configz")
		if err == nil {
			return config, false, nil
		}
		if ctx.Err() != nil {
			return kubeletConfiguration{}, false, ctx.Err()
		}
		requestErr = err
		log.WithError(err).Debug("read kubelet configuration from node files")
	}

	config, err = readKubeletConfigurationFiles()
	if err != nil {
		return config, false, errors.Join(requestErr, err)
	}

	return config, true, nil
}
