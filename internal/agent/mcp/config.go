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

package mcp

import (
	"fmt"
	"time"

	mcpstorage "github.com/ccfos/huatuo/internal/agent/mcp/storage"
	internalconfig "github.com/ccfos/huatuo/internal/config"
)

// MCPConfig bounds all calls to a shared Queries instance.
type MCPConfig struct {
	MaxQueryTimeRange  internalconfig.Duration
	MaxRegionsPerQuery int
	MaxOutputPerQuery  int64
	ToolTimeout        internalconfig.Duration
	Storage            StorageConfig
}

// DefaultConfig returns process query limits; storage is opt-in.
func DefaultConfig() MCPConfig {
	return MCPConfig{
		MaxQueryTimeRange:  internalconfig.Duration(MaxQueryTimeRange),
		MaxRegionsPerQuery: MaxRegionsPerQuery,
		MaxOutputPerQuery:  1 << 20,
		ToolTimeout:        internalconfig.Duration(30 * time.Second),
	}
}

// Validate rejects unbounded execution and invalid storage routes.
func (c *MCPConfig) Validate() error {
	if c.MaxQueryTimeRange <= 0 || time.Duration(c.MaxQueryTimeRange) > MaxQueryTimeRange {
		return fmt.Errorf("MCP.MaxQueryTimeRange=%s must be positive and at most %s", time.Duration(c.MaxQueryTimeRange), MaxQueryTimeRange)
	}
	if err := CheckLimit("MCP.MaxRegionsPerQuery", c.MaxRegionsPerQuery, MaxRegionsPerQuery); err != nil {
		return err
	}
	if c.MaxOutputPerQuery < 4096 {
		return fmt.Errorf("MCP.MaxOutputPerQuery=%d must be at least 4096 bytes", c.MaxOutputPerQuery)
	}
	if c.ToolTimeout <= 0 {
		return fmt.Errorf("MCP.ToolTimeout=%s must be positive", time.Duration(c.ToolTimeout))
	}
	return c.Storage.Validate()
}

// StorageConfig is an ordered list of read sources, independent of write storage.
type StorageConfig struct {
	Prometheus    []mcpstorage.PrometheusConfig    `json:"Prometheus"`
	Elasticsearch []mcpstorage.ElasticsearchConfig `json:"Elasticsearch"`
}

// Validate checks each source and rejects duplicate patterns within a kind.
func (c StorageConfig) Validate() error {
	seen := make(map[string]bool)
	for i := range c.Prometheus {
		source := &c.Prometheus[i]
		if err := source.Validate(); err != nil {
			return fmt.Errorf("MCP.Storage.Prometheus[%d]: %w", i, err)
		}
		if seen[source.RegionPattern] {
			return fmt.Errorf("duplicate Prometheus region pattern %q", source.RegionPattern)
		}
		seen[source.RegionPattern] = true
	}
	clear(seen)
	for i := range c.Elasticsearch {
		source := &c.Elasticsearch[i]
		if err := source.Validate(); err != nil {
			return fmt.Errorf("MCP.Storage.Elasticsearch[%d]: %w", i, err)
		}
		if seen[source.RegionPattern] {
			return fmt.Errorf("duplicate Elasticsearch region pattern %q", source.RegionPattern)
		}
		seen[source.RegionPattern] = true
	}
	return nil
}
