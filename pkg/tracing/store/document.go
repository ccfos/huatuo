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

// Package store defines tracing documents and their persistence behavior.
package store

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"

	"github.com/ccfos/huatuo/pkg/types"
)

// Document is one heterogeneous tracing event persisted by the Node agent.
type Document struct {
	types.Document
	TracerData any `json:"tracer_data,omitempty"`
}

func (d *Document) validate(payload json.RawMessage) error {
	if d == nil {
		return errors.New("tracing document is required")
	}
	if err := d.Document.Validate(); err != nil {
		return err
	}
	payload = bytes.TrimSpace(payload)
	if len(payload) == 0 || bytes.Equal(payload, []byte("null")) {
		return fmt.Errorf("missing tracer_data for %q", d.TracerName)
	}
	return nil
}
