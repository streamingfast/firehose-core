// Copyright 2019 dfuse Platform Inc.
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//      http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

package node_reader_stdin

import (
	"fmt"
	"io"
	"os"
	"time"

	"github.com/streamingfast/bstream/blockstream"
	pbbstream "github.com/streamingfast/bstream/pb/sf/bstream/v1"
	"github.com/streamingfast/dauth"
	dauthgrpc "github.com/streamingfast/dauth/middleware/grpc"
	dgrpcserver "github.com/streamingfast/dgrpc/server"
	dgrpcfactory "github.com/streamingfast/dgrpc/server/factory"
	nodeManager "github.com/streamingfast/firehose-core/node-manager"
	"github.com/streamingfast/firehose-core/node-manager/consoleline"
	logplugin "github.com/streamingfast/firehose-core/node-manager/log_plugin"
	"github.com/streamingfast/firehose-core/node-manager/metrics"
	"github.com/streamingfast/firehose-core/node-manager/mindreader"
	"github.com/streamingfast/logging"
	"github.com/streamingfast/logging/zapx"
	pbheadinfo "github.com/streamingfast/pbgo/sf/headinfo/v1"
	"github.com/streamingfast/shutter"
	"go.uber.org/zap"
	"google.golang.org/grpc"
)

type Config struct {
	GRPCAddr                   string
	OneBlocksStoreURL          string
	OneBlockSuffix             string
	MindReadBlocksChanCapacity int
	StartBlockNum              uint64
	StartBlockTimestamp        *time.Time
	StopBlockNum               uint64
	WorkingDir                 string
	LogToZap                   bool
	DebugDeepMind              bool

	// LineBufferSizeInBytes is the normal size of the buffer reading lines, see
	// [consoleline.NewSplitter]. If left unspecified or 0, [consoleline.DefaultBufferSize]
	// is used.
	LineBufferSizeInBytes int64

	// GRPCSecretKey, when non-empty, requires every incoming gRPC call to present
	// the key as a Bearer token in the "authorization" metadata header.
	// The value supports ${ENV_VAR} interpolation (resolved before this struct is
	// populated by the caller).
	GRPCSecretKey string `redact:"secret"`

	// NoStdin, when true, does not read standard input at all. Blocks then come only
	// from the chain's console reader, which produces them itself (for example by
	// reading files a node writes) instead of parsing lines.
	NoStdin bool
}

type Modules struct {
	ConsoleReaderFactory       mindreader.ConsolerReaderFactory
	MetricsAndReadinessManager *nodeManager.MetricsAndReadinessManager
	RegisterGRPCService        func(server grpc.ServiceRegistrar) error
}

type App struct {
	*shutter.Shutter
	Config             *Config
	testModeComparator *mindreader.TestModeComparator
	ReadyFunc          func()
	modules            *Modules
	zlogger            *zap.Logger
	tracer             logging.Tracer
}

func New(c *Config, modules *Modules, testModeComparator *mindreader.TestModeComparator, zlogger *zap.Logger, tracer logging.Tracer) *App {
	n := &App{
		Shutter:            shutter.New(),
		Config:             c,
		testModeComparator: testModeComparator,
		ReadyFunc:          func() {},
		modules:            modules,
		zlogger:            zlogger,
		tracer:             tracer,
	}
	return n
}

func (a *App) Run() error {
	source := "reading from stdin"
	if a.Config.NoStdin {
		source = "blocks from the chain's console reader"
	}

	a.zlogger.Info("launching reader-node app ("+source+")",
		zapx.ReflectRedacted("config", a.Config),
		zap.Object("test_mode", a.testModeComparator),
	)

	serverOpts := []dgrpcserver.Option{dgrpcserver.WithLogger(a.zlogger)}

	if a.Config.GRPCSecretKey != "" {
		a.zlogger.Info("blockstream gRPC server secret key authentication enabled")

		auth, err := dauth.New("secret://"+a.Config.GRPCSecretKey, a.zlogger)
		if err != nil {
			return fmt.Errorf("creating blockstream authenticator: %w", err)
		}

		serverOpts = append(serverOpts,
			dgrpcserver.WithPostUnaryInterceptor(dauthgrpc.UnaryAuthChecker(auth, a.zlogger)),
			dgrpcserver.WithPostStreamInterceptor(dauthgrpc.StreamAuthChecker(auth, a.zlogger)),
		)
	}

	gs := dgrpcfactory.ServerFromOptions(serverOpts...)

	blockStreamServer := blockstream.NewUnmanagedServer(
		blockstream.ServerOptionWithLogger(a.zlogger),
		blockstream.ServerOptionWithBuffer(1),
		// Blocks that pile up in the reader's blocks channel are sent to
		// subscribers in one burst, so a subscriber must be able to hold as many.
		blockstream.ServerOptionWithSubscriptionChannelSize(max(blockstream.DefaultSubscriptionChannelSize, a.Config.MindReadBlocksChanCapacity)),
	)

	a.zlogger.Info("launching reader log plugin")
	mindreaderLogPlugin, err := mindreader.NewMindReaderPlugin(
		a.Config.OneBlocksStoreURL,
		a.Config.WorkingDir,
		a.modules.ConsoleReaderFactory,
		a.Config.StartBlockNum,
		a.Config.StartBlockTimestamp,
		a.Config.StopBlockNum,
		a.Config.MindReadBlocksChanCapacity,
		a.modules.MetricsAndReadinessManager.UpdateHeadBlock,
		func(_ error) {},
		a.Config.OneBlockSuffix,
		blockStreamServer,
		a.testModeComparator,
		a.zlogger,
		a.tracer,
	)
	if err != nil {
		return err
	}

	a.zlogger.Debug("configuring shutter")
	mindreaderLogPlugin.OnTerminated(a.Shutdown)
	a.OnTerminating(mindreaderLogPlugin.Shutdown)

	serviceRegistrar := gs.ServiceRegistrar()
	pbheadinfo.RegisterHeadInfoServer(serviceRegistrar, blockStreamServer)
	pbbstream.RegisterBlockStreamServer(serviceRegistrar, blockStreamServer)

	if a.modules.RegisterGRPCService != nil {
		err := a.modules.RegisterGRPCService(gs.ServiceRegistrar())
		if err != nil {
			return fmt.Errorf("register extra grpc service: %w", err)
		}
	}
	gs.OnTerminated(a.Shutdown)
	go gs.Launch(a.Config.GRPCAddr)

	a.zlogger.Debug("running reader log plugin")
	mindreaderLogPlugin.Launch()
	go a.modules.MetricsAndReadinessManager.Launch()

	if a.Config.NoStdin {
		return nil
	}

	var logPlugin *logplugin.ToZapLogPlugin
	if a.Config.LogToZap {
		logPlugin = logplugin.NewToZapLogPlugin(a.Config.DebugDeepMind, a.zlogger)
	}

	lineBufferSize := a.Config.LineBufferSizeInBytes
	if lineBufferSize == 0 {
		lineBufferSize = consoleline.DefaultBufferSize
	}
	metrics.RegisterLineReaderMetrics(uint64(lineBufferSize))

	onLine := func(line string) {
		if logPlugin != nil {
			logPlugin.LogLine(line)
		}

		mindreaderLogPlugin.LogLine(line)
	}

	var onBlock func(block *consoleline.Block)
	if mindreaderLogPlugin.ReadsBlockLines() {
		onBlock = func(block *consoleline.Block) {
			if logPlugin != nil {
				logPlugin.LogLine(block.Summary())
			}

			mindreaderLogPlugin.LogBlockLine(block)
		}
	}

	go func() {
		a.zlogger.Info("starting stdin consumption loop")
		splitter := consoleline.NewSplitter(int(lineBufferSize), onLine, onBlock)

		_, err := io.Copy(splitter, os.Stdin)
		if err == nil {
			err = splitter.Close()
		}

		if err != nil {
			a.zlogger.Error("got an error from while trying to read a line", zap.Error(err))
			mindreaderLogPlugin.Shutdown(err)
			return
		}

		a.zlogger.Info("done reading from stdin")
		mindreaderLogPlugin.Shutdown(nil)
	}()

	return nil
}

func (a *App) OnReady(f func()) {
	a.ReadyFunc = f
}

func (a *App) IsReady() bool {
	return true
}
