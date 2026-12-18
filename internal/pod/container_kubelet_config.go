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
	"errors"
	"fmt"
	"net"
	"os"
	"strconv"
	"strings"
)

// KubeletSyncMode selects the kubelet transport and authentication.
type KubeletSyncMode string

const (
	KubeletSyncReadOnly          KubeletSyncMode = "ReadOnly"
	KubeletSyncClientCertificate KubeletSyncMode = "ClientCertificate"
	KubeletSyncServiceAccount    KubeletSyncMode = "ServiceAccount"
	KubeletSyncDisabled          KubeletSyncMode = "Disabled"
)

const (
	defaultKubeletHost         = "127.0.0.1"
	defaultKubeletReadOnlyPort = "10255"
	defaultKubeletHTTPSPort    = "10250"
)

// Config controls Pod synchronization and container runtime access.
type Config struct {
	KubeletSync      KubeletSyncConfig
	DockerAPIVersion string `default:"1.24"`
}

// KubeletSyncConfig configures a single kubelet connection.
type KubeletSyncConfig struct {
	Mode           KubeletSyncMode `default:"Disabled"`
	KubeletAddress string
	CredentialFile string
}

// Validate checks the kubelet synchronization settings without reading files.
func (c KubeletSyncConfig) Validate() error {
	switch c.Mode {
	case KubeletSyncReadOnly, KubeletSyncDisabled:
		if strings.TrimSpace(c.CredentialFile) != "" {
			return fmt.Errorf("kubelet sync mode %s does not use CredentialFile", c.Mode)
		}
	case KubeletSyncClientCertificate:
		_, _, err := clientCertificateFiles(c.CredentialFile)
		if err != nil {
			return err
		}
	case KubeletSyncServiceAccount:
	default:
		return fmt.Errorf("invalid kubelet sync mode %q, choose ReadOnly, ClientCertificate, ServiceAccount, or Disabled", c.Mode)
	}

	if address := strings.TrimSpace(c.KubeletAddress); address != "" {
		return validateKubeletAddress(address)
	}

	return nil
}

func (c KubeletSyncConfig) resolveAddress() (string, error) {
	if address := strings.TrimSpace(c.KubeletAddress); address != "" {
		return address, nil
	}

	host, port := defaultKubeletHost, defaultKubeletHTTPSPort
	switch c.Mode {
	case KubeletSyncReadOnly:
		port = defaultKubeletReadOnlyPort
	case KubeletSyncServiceAccount:
		if value := strings.TrimSpace(os.Getenv("KUBELET_HOST")); value != "" {
			if !validKubeletHost(value) {
				return "", fmt.Errorf("invalid KUBELET_HOST %q, use a hostname or IP address", value)
			}
			host = value
		}
	}

	return net.JoinHostPort(host, port), nil
}

func validateKubeletAddress(address string) error {
	host, port, err := net.SplitHostPort(address)
	if err != nil || !validKubeletHost(host) || (strings.HasPrefix(address, "[") && !strings.Contains(host, ":")) {
		return fmt.Errorf("invalid KubeletAddress %q, use host:port or [IPv6]:port", address)
	}

	if number, err := strconv.ParseUint(port, 10, 16); err != nil || number == 0 {
		return fmt.Errorf("invalid KubeletAddress port %q, use a number from 1 to 65535", port)
	}

	return nil
}

func validKubeletHost(host string) bool {
	if net.ParseIP(host) != nil {
		return true
	}

	host = strings.TrimSuffix(host, ".")
	if host == "" || len(host) > 253 {
		return false
	}

	for _, label := range strings.Split(host, ".") {
		if label == "" || len(label) > 63 || label[0] == '-' || label[len(label)-1] == '-' {
			return false
		}

		for i := range len(label) {
			c := label[i]
			if (c < 'a' || c > 'z') && (c < 'A' || c > 'Z') && (c < '0' || c > '9') && c != '-' {
				return false
			}
		}
	}

	return true
}

func clientCertificateFiles(value string) (string, string, error) {
	cert, key, separate := strings.Cut(value, ",")
	cert = strings.TrimSpace(cert)
	key = strings.TrimSpace(key)
	if !separate {
		key = cert
	}

	if cert == "" || key == "" || strings.Contains(key, ",") {
		return "", "", errors.New("CredentialFile requires one PEM path or certificate,key paths")
	}

	return cert, key, nil
}
