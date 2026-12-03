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

// Result trees are built once from the capture's joint-valued samples.
package ioprofile

import (
	"slices"
	"sort"
	"strings"

	"github.com/ccfos/huatuo/internal/profiling/formatter"
	"github.com/ccfos/huatuo/internal/profiling/window"
	"github.com/ccfos/huatuo/pkg/observation"
	"github.com/ccfos/huatuo/pkg/types"
)

type stackIdentity struct {
	Frames []types.ProfileFrame
	Labels []types.ProfileLabel
}

func addOutcome(
	group *Group,
	identity *stackIdentity,
	stats Stats,
	outcome string,
) error {
	if outcome == "error" {
		count, err := window.AddValues(group.FailedOperations, stats.Count)
		if err != nil {
			return err
		}
		group.FailedOperations = count
		return nil
	}
	if stats.Bytes == 0 {
		// Retain successful zero-byte calls in the summary without a zero-width frame.
		return group.Root.Stats.add(stats)
	}
	return addStack(group, identity, stats)
}

func addStack(group *Group, identity *stackIdentity, stats Stats) error {
	if err := group.Root.Stats.add(stats); err != nil {
		return err
	}
	node := group.Root
	if name := processName(identity.Labels); name != "" {
		node = childNode(node, types.ProfileFrame{Name: name})
		if err := node.Stats.add(stats); err != nil {
			return err
		}
	}
	if len(identity.Frames) == 0 {
		node = childNode(node, types.ProfileFrame{Name: types.IOProfileUnknownUserStack})
		if err := node.Stats.add(stats); err != nil {
			return err
		}
	}
	for _, frame := range identity.Frames {
		node = childNode(node, frame)
		if err := node.Stats.add(stats); err != nil {
			return err
		}
	}

	return nil
}

func childNode(parent *Node, frame types.ProfileFrame) *Node {
	for _, child := range parent.Children {
		if child.Frame == frame {
			return child
		}
	}
	node := &Node{Frame: frame}
	parent.Children = append(parent.Children, node)

	return node
}

// Match the process row shown by Grafana without changing the stored labels.
func processName(labels []types.ProfileLabel) string {
	var fields [3]types.ProfileLabel
	for _, label := range labels {
		switch label.Name {
		case types.ProfileLabelPID:
			fields[0] = label
		case types.ProfileLabelComm:
			fields[1] = label
		case observation.FieldContainerHostname:
			fields[2] = label
		}
	}
	visible := slices.DeleteFunc(fields[:], func(label types.ProfileLabel) bool {
		return label.StringValue == ""
	})
	return strings.Join(formatter.DisplayLabels(nil, visible), " ")
}

func sortNodes(root *Node) {
	sort.Slice(root.Children, func(i, j int) bool {
		a, b := root.Children[i], root.Children[j]
		if a.Frame.Name != b.Frame.Name {
			return a.Frame.Name < b.Frame.Name
		}
		if a.Frame.File != b.Frame.File {
			return a.Frame.File < b.Frame.File
		}
		return a.Frame.Line < b.Frame.Line
	})
	for _, child := range root.Children {
		sortNodes(child)
	}
}
