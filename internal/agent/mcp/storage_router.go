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
	"regexp"

	mcpstorage "github.com/ccfos/huatuo/internal/agent/mcp/storage"
)

type StorageKind string

const (
	StorageKindUnknown       StorageKind = ""
	StorageKindPrometheus    StorageKind = "prometheus"
	StorageKindElasticsearch StorageKind = "elasticsearch"
)

type StorageRoute struct {
	Kind          StorageKind
	Region        string
	Prometheus    *mcpstorage.PrometheusConfig
	Elasticsearch *mcpstorage.ElasticsearchConfig
}

type storageRule struct {
	regionPattern *regexp.Regexp
	prometheus    *mcpstorage.PrometheusConfig
	elasticsearch *mcpstorage.ElasticsearchConfig
}

// StorageRouter owns an immutable configuration snapshot.
type StorageRouter struct{ rules map[StorageKind][]storageRule }

func NewStorageRouter(config StorageConfig) (*StorageRouter, error) {
	if err := config.Validate(); err != nil {
		return nil, err
	}
	config.Prometheus = append([]mcpstorage.PrometheusConfig(nil), config.Prometheus...)
	config.Elasticsearch = append([]mcpstorage.ElasticsearchConfig(nil), config.Elasticsearch...)
	r := &StorageRouter{rules: make(map[StorageKind][]storageRule)}
	for i := range config.Prometheus {
		source := &config.Prometheus[i]
		r.rules[StorageKindPrometheus] = append(r.rules[StorageKindPrometheus], storageRule{
			regionPattern: regexp.MustCompile("^(?:" + source.RegionPattern + ")$"),
			prometheus:    source,
		})
	}
	for i := range config.Elasticsearch {
		source := &config.Elasticsearch[i]
		r.rules[StorageKindElasticsearch] = append(r.rules[StorageKindElasticsearch], storageRule{
			regionPattern: regexp.MustCompile("^(?:" + source.RegionPattern + ")$"),
			elasticsearch: source,
		})
	}
	return r, nil
}

func (r *StorageRouter) Resolve(kind StorageKind, region string) (StorageRoute, error) {
	if region == "" {
		return StorageRoute{}, invalid("a concrete region is required")
	}
	rules := r.rules[kind]
	if len(rules) == 0 {
		return StorageRoute{}, unsupported("%s storage is not configured", kind)
	}
	for i := range rules {
		rule := &rules[i]
		if rule.regionPattern.MatchString(region) {
			return StorageRoute{
				Kind:          kind,
				Region:        region,
				Prometheus:    rule.prometheus,
				Elasticsearch: rule.elasticsearch,
			}, nil
		}
	}
	return StorageRoute{}, invalid("no %s storage route matches region %q", kind, region)
}
