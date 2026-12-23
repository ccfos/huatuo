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
	"encoding/base64"
	"encoding/json"

	"github.com/ccfos/huatuo/pkg/observation"
)

const (
	ObjectKindNode     ObjectKind = "node"
	ObjectKindInstance ObjectKind = "instance"
)

type nodeIdentity struct {
	Region   string `json:"region"`
	Hostname string `json:"hostname"`
}

func nodeRef(region, hostname string) ObjectRef {
	data, _ := json.Marshal(nodeIdentity{
		Region:   region,
		Hostname: hostname,
	})
	return ObjectRef{
		Kind: ObjectKindNode,
		ID:   base64.RawURLEncoding.EncodeToString(data),
	}
}

// Node references identify an observed host within a region. They do not
// assert Kubernetes Node UID, machine boot identity, or historical lifetime.
func resolveNode(object ObjectRef, regions []string) (nodeIdentity, error) {
	if object.Kind != ObjectKindNode {
		return nodeIdentity{}, unsupported("object kind %q is not supported; Pod identity requires a cluster and Pod UID source", object.Kind)
	}
	data, err := base64.RawURLEncoding.DecodeString(object.ID)
	if err != nil {
		return nodeIdentity{}, invalid("invalid node reference; use search_objects to obtain a reference")
	}
	var identity nodeIdentity
	if err := json.Unmarshal(data, &identity); err != nil || identity.Region == "" || identity.Hostname == "" {
		return nodeIdentity{}, invalid("invalid node reference; region and hostname are required")
	}
	if _, err := requireSingleRegion(append(append([]string(nil), regions...), identity.Region)); err != nil {
		return nodeIdentity{}, err
	}
	return identity, nil
}

func metadataObjects(metadata *observation.Metadata) []ObjectAssociation {
	return []ObjectAssociation{{
		Object: nodeRef(metadata.Region, metadata.Hostname),
		Role:   "node",
	}}
}
