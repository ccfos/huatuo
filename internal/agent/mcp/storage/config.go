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

package storage

import (
	"fmt"
	"net/url"
	"regexp"
	"strings"
)

type PrometheusConfig struct {
	RegionPattern string `json:"RegionPattern"`
	Address       string `json:"Address"`
}

type ElasticsearchConfig struct {
	RegionPattern string `json:"RegionPattern"`
	Address       string `json:"Address"`
	Index         string `json:"Index"`
	Username      string `json:"Username"`
	Password      string `json:"Password"`
}

func validateSource(pattern, address string) error {
	if strings.TrimSpace(pattern) == "" {
		return fmt.Errorf("region pattern must not be empty")
	}
	if _, err := regexp.Compile("^(?:" + pattern + ")$"); err != nil {
		return fmt.Errorf("invalid region pattern: %w", err)
	}
	u, err := url.Parse(address)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Hostname() == "" || u.User != nil || u.RawQuery != "" || u.Fragment != "" {
		return fmt.Errorf("address must be an http or https URL with a host and no credentials, query, or fragment")
	}
	return nil
}

func (c PrometheusConfig) Validate() error { return validateSource(c.RegionPattern, c.Address) }
func (c *ElasticsearchConfig) Validate() error {
	if err := validateSource(c.RegionPattern, c.Address); err != nil {
		return err
	}
	if c.Index == "" || c.Username == "" || c.Password == "" {
		return fmt.Errorf("Elasticsearch index, username, and password are required")
	}
	return nil
}
