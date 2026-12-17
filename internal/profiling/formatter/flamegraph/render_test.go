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

package flamegraph

import (
	"bytes"
	"strings"
	"testing"

	"github.com/ccfos/huatuo/pkg/types"
)

func TestRenderKeepsSymbolsOutOfJavaScript(t *testing.T) {
	symbol := `');alert(1);//<script>alert(2)</script>`
	var proc processor
	proc.Process([]frameKey{
		{ProfileFrame: types.ProfileFrame{Name: "root"}},
		{ProfileFrame: types.ProfileFrame{Name: symbol}},
	}, 1)

	var output bytes.Buffer
	if err := proc.render(&output, DefaultStyle); err != nil {
		t.Fatalf("render flame graph: %v", err)
	}

	content := output.String()
	if strings.Contains(content, `onmouseover="s('`) ||
		strings.Contains(content, "<script>alert(2)</script>") {
		t.Fatalf("SVG embeds an untrusted symbol as executable markup: %s", content)
	}

	if !strings.Contains(content, `data-title="`) ||
		!strings.Contains(content, "&lt;script&gt;alert(2)&lt;/script&gt;") {
		t.Fatalf("SVG does not preserve the escaped symbol as data: %s", content)
	}
}

func TestSourceFrameWeights(t *testing.T) {
	var tree processor
	for _, tc := range []struct {
		name, file   string
		line, weight int64
	}{
		{"foo", "a b.c", 8, 2},
		{"foo a", "b.c", 8, 3},
		{"foo", "", 0, 5},
		{"foo", "a b.c", 9, 7},
		{"foo", "a b.c", 8, 11},
	} {
		tree.Process([]frameKey{{ProfileFrame: types.ProfileFrame{Name: tc.name, File: tc.file, Line: tc.line}}}, tc.weight)
	}
	for _, name := range []string{"schedule/+1 [kernel]", "schedule/+2 [kernel]"} {
		tree.Process([]frameKey{{ProfileFrame: types.ProfileFrame{Name: name, File: "core.c", Line: 100}, kernel: true}}, 2)
	}

	var out bytes.Buffer
	if err := tree.render(&out, DefaultStyle); err != nil {
		t.Fatal(err)
	}
	for _, title := range []string{
		"foo &#34;a b.c&#34;:8 (13 samples, ",
		"foo a b.c:8 (3 samples, ",
		"foo (5 samples, ",
		"foo &#34;a b.c&#34;:9 (7 samples, ",
		"schedule core.c:100_[k] (4 samples, ",
	} {
		if strings.Count(out.String(), "<title>"+title) != 1 {
			t.Errorf("expected one SVG frame starting with %q", title)
		}
	}
}
