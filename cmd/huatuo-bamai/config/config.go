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

package config

import (
	"errors"
	"fmt"
	"net"
	"slices"
	"strings"
	"sync"
	"sync/atomic"

	"github.com/ccfos/huatuo/core/autotracing"
	"github.com/ccfos/huatuo/core/events"
	collector "github.com/ccfos/huatuo/core/metrics"
	"github.com/ccfos/huatuo/core/schedblame"
	internalconfig "github.com/ccfos/huatuo/internal/config"
	nodetracing "github.com/ccfos/huatuo/internal/nodeagent/tracing"
	"github.com/ccfos/huatuo/internal/pod"
	"github.com/ccfos/huatuo/internal/strutil"
	"github.com/ccfos/huatuo/internal/tracing"
	profilingstore "github.com/ccfos/huatuo/pkg/profiling/store"
)

// LogConfig controls process logging.
type LogConfig struct {
	Level string `default:"Info"`
	File  string
}

// RuntimeConfig controls process resource limits.
type RuntimeConfig struct {
	StartupCPULimitCores float64 `default:"0.5"`
	CPULimitCores        float64 `default:"2.0"`
	MemoryLimitMiB       int64   `default:"2048"`
}

// HTTPServerAuthConfig controls service authentication at the Node API boundary.
type HTTPServerAuthConfig struct {
	BearerToken string
}

// HTTPServerConfig controls the Agent HTTP server.
type HTTPServerConfig struct {
	ListenAddress                       string `default:":19704"`
	MaxEventStreamClients               int    `default:"100"`
	EventStreamKeepAliveIntervalSeconds int    `default:"30"`
	Auth                                HTTPServerAuthConfig
}

// LocalFileConfig controls local tracing data retention.
type LocalFileConfig struct {
	Path            string `default:"huatuo-local"`
	RotationSizeMiB int    `default:"100"`
	MaxRotatedFiles int    `default:"10"`
}

// StorageConfig controls tracing data storage.
type StorageConfig struct {
	Elasticsearch internalconfig.ElasticsearchConfig
	LocalFile     LocalFileConfig
}

// OperationsConfig controls the shared Node operation lifecycle.
type OperationsConfig struct {
	MaxConcurrent                  int `default:"10"`
	LaunchTimeoutSeconds           int `default:"10"`
	StopGracePeriodSeconds         int `default:"5"`
	FinalizationTimeoutSeconds     int `default:"30"`
	TerminalRetentionPeriodSeconds int `default:"600"`
}

// ProfilingConfig controls Node-local profiler execution.
type ProfilingConfig struct {
	AggregationIntervalSeconds int `default:"10"`
	MaxConcurrentProcesses     int `default:"10"`
	CommandOutputLimitBytes    int `default:"65536"`
	// ToolDir is the shared root of external profiling tools.
	ToolDir string
}

// Config is the global huatuo-bamai configuration.
type Config struct {
	EnabledModules []string
	BlackList      []string

	Log        LogConfig
	Runtime    RuntimeConfig
	HTTPServer HTTPServerConfig
	Storage    StorageConfig
	Operations OperationsConfig
	Profiling  ProfilingConfig
	Tracing    nodetracing.Policy

	Pod pod.Config

	AutoTracing     autotracing.Config
	EventTracing    events.Config
	MetricCollector collector.Config

	// Profiling storage is selected once for the lifetime of Toolstream.
	profilingStorage internalconfig.ElasticsearchConfig
}

var (
	// ErrInvalidUpdate identifies a config update rejected before publication.
	ErrInvalidUpdate = errors.New("config: invalid update")

	configState = struct {
		writerMu sync.Mutex
		current  atomic.Pointer[Config]
		path     string
	}{}

	Region string
)

func init() {
	configState.current.Store(&Config{})
}

// Options holds command-line settings used when loading configuration.
type Options struct {
	DisableStorage bool
}

// Load loads the config file and updates module level configs.
func Load(path string, startup Options) error {
	loaded := &Config{}
	loaded.AutoTracing.SchedBlame.Config = schedblame.DefaultConfig()
	if err := internalconfig.Load(path, loaded); err != nil {
		return fmt.Errorf("loading config: %w", err)
	}
	loaded.normalizeBlacklist()
	if err := loaded.Validate(); err != nil {
		return err
	}
	if !startup.DisableStorage && loaded.Storage.Elasticsearch.Enabled() {
		loaded.profilingStorage = loaded.Storage.Elasticsearch
	}

	configState.writerMu.Lock()
	defer configState.writerMu.Unlock()

	configState.path = path
	publishConfig(loaded.Clone())
	return nil
}

// ProfilingStoreConfig resolves the Toolstream storage configuration selected at startup.
func (c *Config) ProfilingStoreConfig() *profilingstore.Config {
	storage := c.profilingStorage
	if !storage.Enabled() {
		return nil
	}

	return &profilingstore.Config{
		Addresses: strutil.SplitCommaList(storage.Address),
		Username:  storage.Username,
		Password:  storage.Password,
		Index:     storage.Index,
	}
}

// Validate rejects invalid operational settings before startup side effects.
func (c *Config) Validate() error {
	if err := tracing.ValidateEnabledModules(c.EnabledModules); err != nil {
		return fmt.Errorf("validating EnabledModules: %w", err)
	}
	if err := c.Log.Validate(); err != nil {
		return fmt.Errorf("validating log config: %w", err)
	}
	if err := c.Runtime.Validate(); err != nil {
		return fmt.Errorf("validating runtime config: %w", err)
	}
	if err := c.HTTPServer.Validate(); err != nil {
		return fmt.Errorf("validating HTTP server config: %w", err)
	}
	if err := c.Operations.Validate(); err != nil {
		return fmt.Errorf("validating operations config: %w", err)
	}
	if err := c.Tracing.Validate(); err != nil {
		return fmt.Errorf("validating tracing config: %w", err)
	}
	if err := c.Profiling.Validate(); err != nil {
		return fmt.Errorf("validating profiling config: %w", err)
	}
	if err := c.Storage.Validate(); err != nil {
		return fmt.Errorf("validating storage config: %w", err)
	}
	if err := c.Pod.KubeletSync.Validate(); err != nil {
		return fmt.Errorf("validating pod config: %w", err)
	}
	if err := c.AutoTracing.Validate(); err != nil {
		return fmt.Errorf("validating autotracing config: %w", err)
	}
	if err := c.AutoTracing.SchedBlame.Validate(); err != nil {
		return fmt.Errorf("validating sched-blame config: %w", err)
	}
	if err := c.EventTracing.Validate(); err != nil {
		return fmt.Errorf("validating event tracing config: %w", err)
	}
	return nil
}

// Validate rejects unsupported log levels.
func (c LogConfig) Validate() error {
	switch strings.ToLower(c.Level) {
	case "debug", "info", "warn", "error", "panic":
		return nil
	default:
		return fmt.Errorf("unsupported log level %q", c.Level)
	}
}

// Validate rejects invalid process resource limits.
func (c RuntimeConfig) Validate() error {
	if c.StartupCPULimitCores <= 0 {
		return errors.New("startup cpu limit must be greater than zero cores")
	}
	if c.CPULimitCores <= 0 {
		return errors.New("cpu limit must be greater than zero cores")
	}
	if c.MemoryLimitMiB <= 0 {
		return errors.New("memory limit must be greater than zero MiB")
	}
	return nil
}

// Validate rejects invalid HTTP server settings.
func (c HTTPServerConfig) Validate() error {
	if _, _, err := net.SplitHostPort(c.ListenAddress); err != nil {
		return fmt.Errorf("invalid listen address %q: %w", c.ListenAddress, err)
	}
	if c.MaxEventStreamClients <= 0 {
		return errors.New("maximum event stream clients must be greater than zero")
	}
	if c.EventStreamKeepAliveIntervalSeconds <= 0 {
		return errors.New("event stream keepalive interval must be greater than zero seconds")
	}
	if strings.TrimSpace(c.Auth.BearerToken) == "" {
		return errors.New("auth bearer token is required")
	}
	if strings.ContainsAny(c.Auth.BearerToken, " \t\r\n") {
		return errors.New("auth bearer token must not contain whitespace")
	}
	return nil
}

// Validate rejects invalid operation lifecycle settings.
func (c OperationsConfig) Validate() error {
	if c.MaxConcurrent <= 0 {
		return errors.New("maximum concurrent operations must be greater than zero")
	}
	values := []struct {
		name  string
		value int
	}{
		{name: "launch timeout", value: c.LaunchTimeoutSeconds},
		{name: "stop grace period", value: c.StopGracePeriodSeconds},
		{name: "finalization timeout", value: c.FinalizationTimeoutSeconds},
		{name: "terminal retention period", value: c.TerminalRetentionPeriodSeconds},
	}
	for _, item := range values {
		if item.value <= 0 {
			return fmt.Errorf("%s must be greater than zero seconds", item.name)
		}
	}
	return nil
}

// Validate rejects invalid profiler execution settings.
func (c ProfilingConfig) Validate() error {
	if c.AggregationIntervalSeconds <= 0 {
		return errors.New("aggregation interval must be greater than zero seconds")
	}
	if c.MaxConcurrentProcesses < 0 {
		return errors.New("maximum concurrent profiler processes must not be negative")
	}
	if c.CommandOutputLimitBytes <= 0 {
		return errors.New("command output limit must be greater than zero bytes")
	}
	return nil
}

// Validate rejects invalid storage settings.
func (c *StorageConfig) Validate() error {
	if err := c.Elasticsearch.Validate(); err != nil {
		return fmt.Errorf("validating Elasticsearch config: %w", err)
	}
	if c.LocalFile.RotationSizeMiB <= 0 {
		return errors.New("local file rotation size must be greater than zero MiB")
	}
	if c.LocalFile.MaxRotatedFiles <= 0 {
		return errors.New("maximum rotated local files must be greater than zero")
	}
	return nil
}

// Get returns the current immutable bamai configuration snapshot. Callers must
// not modify the returned value or any nested reference.
func Get() *Config {
	return configState.current.Load()
}

// Update atomically updates runtime configuration without persisting it.
func Update(values map[string]any) error {
	return update(values, false)
}

// UpdateAndSync atomically updates runtime and persisted configuration.
func UpdateAndSync(values map[string]any) error {
	return update(values, true)
}

func update(values map[string]any, persist bool) error {
	configState.writerMu.Lock()
	defer configState.writerMu.Unlock()

	next := configState.current.Load().Clone()
	keys := make([]string, 0, len(values))
	for key := range values {
		keys = append(keys, key)
	}
	slices.Sort(keys)

	if err := rejectOverlappingKeys(keys); err != nil {
		return fmt.Errorf("%w: %w", ErrInvalidUpdate, err)
	}
	for _, key := range keys {
		if err := internalconfig.Set(next, key, values[key]); err != nil {
			return fmt.Errorf("%w: setting %q: %w", ErrInvalidUpdate, key, err)
		}
	}
	if err := next.Validate(); err != nil {
		return fmt.Errorf("%w: %w", ErrInvalidUpdate, err)
	}

	// Detach values supplied by the caller before publishing the snapshot.
	next = next.Clone()
	next.normalizeBlacklist()
	if persist {
		if configState.path == "" {
			return errors.New("config path is not initialized")
		}
		if err := internalconfig.Sync(configState.path, next); err != nil {
			return fmt.Errorf("persisting config: %w", err)
		}
	}

	publishConfig(next)
	return nil
}

func rejectOverlappingKeys(keys []string) error {
	for i := range keys {
		for j := i + 1; j < len(keys); j++ {
			if strings.HasPrefix(keys[j], keys[i]+".") {
				return fmt.Errorf("config fields %q and %q overlap", keys[i], keys[j])
			}
		}
	}
	return nil
}

func (c *Config) normalizeBlacklist() {
	// Preserve disablement across block collector renames without runtime aliases.
	for i, name := range c.BlackList {
		switch name {
		case "diskio":
			c.BlackList[i] = "blk_iostat"
		case "iolatency":
			c.BlackList[i] = "blk_iotrace"
		case "io_health":
			c.BlackList[i] = "blk_device_health"
		case "iocost":
			c.BlackList[i] = "blk_iocost"
		}
	}
}

func publishConfig(next *Config) {
	autoTracing := next.AutoTracing
	// Keep the requested setting in the bamai config for later updates and persistence.
	autoTracing.Dload.EnableProfiling = autoTracing.Dload.EnableProfiling && next.profilingStorage.Enabled()
	autotracing.Set(&autoTracing)
	events.Set(&next.EventTracing)
	collector.Set(&next.MetricCollector)
	configState.current.Store(next)
}

// Clone returns a deep copy suitable for immutable publication.
func (c *Config) Clone() *Config {
	if c == nil {
		return &Config{}
	}

	dst := *c
	dst.EnabledModules = slices.Clone(c.EnabledModules)
	dst.BlackList = slices.Clone(c.BlackList)
	dst.Tracing.Tools = slices.Clone(c.Tracing.Tools)
	dst.AutoTracing = *c.AutoTracing.Clone()
	dst.EventTracing = *c.EventTracing.Clone()
	dst.MetricCollector = *c.MetricCollector.Clone()
	return &dst
}
