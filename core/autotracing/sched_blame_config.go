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

package autotracing

import (
	"fmt"
	"strings"

	"github.com/ccfos/huatuo/core/schedblame"
	"github.com/ccfos/huatuo/internal/matcher"
	"github.com/ccfos/huatuo/pkg/observation"
)

// SchedBlameConfig controls scheduler contention attribution.
type SchedBlameConfig struct {
	schedblame.Config
	Filter            *matcher.ContainerFilter `toml:"Filter,omitempty"`
	PriorityContainer string
}

type schedBlameRuntimeConfig struct {
	filter            *matcher.ContainerMatcher
	normalOnly        bool
	priorityContainer string
}

func (c *SchedBlameConfig) Validate() error {
	if _, err := c.selectionConfig(); err != nil {
		return err
	}
	return c.Config.Validate()
}

func (c *SchedBlameConfig) selectionConfig() (schedBlameRuntimeConfig, error) {
	filter, err := c.Filter.Build()
	if err != nil {
		return schedBlameRuntimeConfig{}, fmt.Errorf("SchedBlame.Filter: %w", err)
	}

	return schedBlameRuntimeConfig{
		filter:            filter,
		normalOnly:        !c.Filter.UsesField(observation.FieldContainerType),
		priorityContainer: strings.TrimSpace(c.PriorityContainer),
	}, nil
}

func (c *SchedBlameConfig) clone() SchedBlameConfig {
	dst := *c
	dst.Filter = c.Filter.Clone()
	return dst
}
