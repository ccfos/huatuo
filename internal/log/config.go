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

package log

import (
	"fmt"
	"math"
	"strings"
)

const (
	DefaultLevel           = "info"
	DefaultRotationSizeMiB = 100
)

// Config holds the process log settings shared by both services.
type Config struct {
	Level           string
	File            string
	RotationSizeMiB int
}

func DefaultConfig() Config {
	return Config{Level: DefaultLevel, RotationSizeMiB: DefaultRotationSizeMiB}
}

// Validate accepts the existing case-insensitive TOML level vocabulary.
func (c Config) Validate() error {
	switch strings.ToLower(c.Level) {
	case "debug", "info", "warn", "error", "panic":
	default:
		return fmt.Errorf("unsupported log level %q", c.Level)
	}
	return ValidateRotationSize(c.RotationSizeMiB)
}

// ValidateRotationSize checks that the byte threshold fits the file writer.
func ValidateRotationSize(size int) error {
	if size < 0 || int64(size) > math.MaxInt64>>20 {
		return fmt.Errorf("rotation size %d MiB is outside [0, %d]", size, int64(math.MaxInt64)>>20)
	}
	return nil
}
