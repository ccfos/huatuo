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

import "github.com/ccfos/huatuo/internal/symbol"

// IOTracingConfig holds disk I/O autotracing settings.
type IOTracingConfig struct {
	KernelLineMode        symbol.KernelLineMode `default:"0"`
	RbpsThreshold         uint64                `default:"2000"`
	WbpsThreshold         uint64                `default:"1500"`
	UtilThreshold         uint64                `default:"90"`
	AwaitThreshold        uint64                `default:"100"`
	RunTracingToolTimeout uint64                `default:"10"`
	MaxProcDump           int                   `default:"10"`
	MaxFilesPerProcDump   int                   `default:"5"`
}
