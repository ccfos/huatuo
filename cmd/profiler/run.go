// Copyright 2025, 2026 The HuaTuo Authors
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

package main

import (
	"bytes"
	"fmt"
	"os"

	"github.com/urfave/cli/v2"

	"github.com/ccfos/huatuo/cmd/profiler/provider"
	serverpprof "github.com/ccfos/huatuo/internal/httpserver/pprof"
	"github.com/ccfos/huatuo/internal/log"
	profile "github.com/ccfos/huatuo/internal/profiling/profile"
	"github.com/ccfos/huatuo/internal/toolcli"
	"github.com/ccfos/huatuo/pkg/profiling"
	"github.com/ccfos/huatuo/pkg/types"
)

func runAction(cliCtx *cli.Context, signalLog *bytes.Buffer, out toolcli.OutputOptions) error {
	tracerStartedUnixNano, err := toolcli.ResolveTracerStartedUnixNano(cliCtx, types.TracerRunTypeProfiling)
	if err != nil {
		return err
	}
	cfg, err := loadConfig(cliCtx, out)
	if err != nil {
		return err
	}
	implementation, ok := profiling.ImplementationFor(cfg.Language, cfg.Provider.Type)
	if !ok {
		return fmt.Errorf("no profiling implementation for language %q", cfg.Language)
	}
	meta, err := provider.New(implementation, &cfg.Provider)
	if err != nil {
		return err
	}
	ctx, signals, stopSignals := profile.SubscribeRunSignals(cliCtx.Context, func(sig os.Signal) {
		fmt.Fprintf(signalLog, "[signal] caught signal: %s\n", sig)
	})
	defer stopSignals()

	if implementation == profiling.ImplementationNative {
		cleanup, err := initBpfManager(cfg.Provider.Duration)
		if err != nil {
			return err
		}
		defer cleanup()
	}

	if cliCtx.Bool("enable-pprof") {
		server, err := serverpprof.StartDefault(ctx)
		if err != nil {
			return err
		}
		defer func() {
			if err := server.Close(); err != nil {
				log.Errorf("close pprof server on 127.0.0.1:6000: %v", err)
			}
		}()

		log.Info("pprof server started on 127.0.0.1:6000")
	}

	log.Infof("using profiler: %s-%s (%s)", meta.Implementation, meta.Type, meta.Description)

	logOutput, _ := cliCtx.App.Metadata[loggingCloserKey].(profilerLog)
	return profile.Run(ctx, &profile.RunConfig{
		CheckOutputFile:       logOutput.checkOutput,
		TracerStartedUnixNano: tracerStartedUnixNano,
		ID:                    cfg.TracerTaskID,
		Duration:              cfg.Provider.Duration,
		AggregationInterval:   cfg.Provider.AggregationInterval,
		OutputFormat:          cfg.Output.Format,
		OutputDestination:     cfg.Output.Destination,
		Signals:               signals,
	}, meta)
}
