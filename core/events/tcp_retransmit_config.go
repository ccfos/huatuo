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

package events

import (
	"fmt"
	"strings"

	"github.com/ccfos/huatuo/internal/pcapfilter"
)

// TCPRetransmitConfig holds TCP retransmission tracing settings.
type TCPRetransmitConfig struct {
	Filter             string `default:""`
	EnableTLP          bool   `default:"false"`
	EnableDropwatch    bool   `default:"false"`
	MaxEventsPerSecond uint64 `default:"100"`
}

func (c TCPRetransmitConfig) effectiveFilter() string {
	filter := strings.TrimSpace(c.Filter)
	if filter == "" && c.EnableDropwatch {
		return "tcp"
	}
	return filter
}

func (c TCPRetransmitConfig) validateLocalCorrelationFilter() error {
	if !c.EnableDropwatch {
		return nil
	}
	if err := pcapfilter.ValidateL3Compatible(c.effectiveFilter()); err != nil {
		return fmt.Errorf(
			"EventTracing.TCPRetransmit.Filter is incompatible with local correlation: %w",
			err,
		)
	}
	return nil
}
