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

package mindreader

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path"
	"regexp"
	"sync"
	"sync/atomic"
	"time"

	"github.com/streamingfast/bstream"
	"github.com/streamingfast/bstream/blockstream"
	pbbstream "github.com/streamingfast/bstream/pb/sf/bstream/v1"
	"github.com/streamingfast/dstore"
	"github.com/streamingfast/firehose-core/internal/utils"
	fcmetrics "github.com/streamingfast/firehose-core/metrics"
	nodeManager "github.com/streamingfast/firehose-core/node-manager"
	"github.com/streamingfast/firehose-core/node-manager/consoleline"
	"github.com/streamingfast/firehose-core/node-manager/metrics"
	"github.com/streamingfast/logging"
	"github.com/streamingfast/shutter"
	"go.uber.org/zap"
)

// latency observes the block latency metric family for the reader.
var latency = fcmetrics.NewBlockLatency("reader")

var (
	oneblockSuffixRegexp = regexp.MustCompile(`^[\w\-]+$`)
)

type readBlockSample struct {
	at       time.Time
	duration time.Duration
}

type ConsolerReader interface {
	ReadBlock() (obj *pbbstream.Block, err error)
	Done() <-chan interface{}
}

type CloseableConsoleReader interface {
	ConsolerReader

	Close() error
}

// BlockLineConsoleReader is a ConsolerReader that reads "FIRE BLOCK" lines whose payload
// was decoded while it was read out of the node, see [consoleline.Splitter]. Its lines then
// come from the channel given to ReadLines instead of the one given to its factory.
type BlockLineConsoleReader interface {
	ConsolerReader

	ReadLines(lines <-chan consoleline.Line)
}

// EnvelopeConsoleReader is a ConsolerReader that also gives the envelope a protocol 4.0 block
// was decoded from (nil for the other protocol versions), so the block can be stored without
// being marshaled again.
type EnvelopeConsoleReader interface {
	ConsolerReader

	ReadBlockEnvelope() (*pbbstream.Block, *consoleline.Envelope, error)
}

// readBlock is a block going through the read flow.
type readBlock struct {
	block *pbbstream.Block

	// envelope is the envelope the block can be stored from, nil when the block has none or
	// does not match it anymore.
	envelope *consoleline.Envelope

	// receivedAt is when the full block was received (monotonic clock reading).
	receivedAt time.Time
}

type ConsolerReaderFactory func(lines chan string) (ConsolerReader, error)

type MindReaderPlugin struct {
	*shutter.Shutter

	archiver                 *Archiver // transformed blocks are sent to Archiver
	consoleReaderFactory     ConsolerReaderFactory
	stopBlock                uint64 // if set, call shutdownFunc(nil) when we hit this number
	channelCapacity          int    // transformed blocks are buffered in a channel
	forceFinalityAfterBlocks *uint64

	lastSeenBlock     bstream.BlockRef
	lastSeenBlockLock sync.RWMutex

	headBlockUpdater  nodeManager.HeadBlockUpdater
	onBlockWritten    nodeManager.OnBlockWritten
	blockStreamServer *blockstream.Server
	zlogger           *zap.Logger

	lines               chan string
	consoleLines        chan consoleline.Line // replaces lines when the console reader is a BlockLineConsoleReader
	consoleReader       ConsolerReader        // contains the 'reader' part of the pipe
	consumeReadFlowDone chan interface{}

	samplesMu             sync.Mutex
	readBlockSamples      []readBlockSample
	headUpdaterSamples    []readBlockSample
	storeBlockSamples     []readBlockSample
	onBlockWrittenSamples []readBlockSample
	pushBlockSamples      []readBlockSample

	testModeComparator *TestModeComparator
	stopBlockReached   atomic.Bool
}

// NewMindReaderPlugin initiates its own:
// * ConsoleReader (from given Factory)
// * Archiver (from archive store params)
// * Shutter
func NewMindReaderPlugin(
	oneBlocksStoreURL string,
	workingDirectory string,
	consoleReaderFactory ConsolerReaderFactory,
	startBlockNum uint64,
	stopBlockNum uint64,
	channelCapacity int,
	headBlockUpdater nodeManager.HeadBlockUpdater,
	shutdownFunc func(error),
	oneBlockSuffix string,
	blockStreamServer *blockstream.Server,
	testModeComparator *TestModeComparator,
	zlogger *zap.Logger,
	tracer logging.Tracer,
) (*MindReaderPlugin, error) {
	err := validateOneBlockSuffix(oneBlockSuffix)
	if err != nil {
		return nil, err
	}

	testModeEnabled := testModeComparator != nil

	metrics.RegisterBlockReaderMetrics()

	zlogger.Info("creating mindreader plugin",
		zap.String("one_blocks_store_url", oneBlocksStoreURL),
		zap.String("one_block_suffix", oneBlockSuffix),
		zap.String("working_directory", workingDirectory),
		zap.Uint64("start_block_num", startBlockNum),
		zap.Uint64("stop_block_num", stopBlockNum),
		zap.Int("channel_capacity", channelCapacity),
		zap.Bool("with_head_block_updater", headBlockUpdater != nil),
		zap.Bool("with_shutdown_func", shutdownFunc != nil),
		zap.Bool("test_mode", testModeEnabled),
	)

	var archiver *Archiver
	if !testModeEnabled {
		// Create directory and its parent(s), it's a no-op if everything already exists
		err = os.MkdirAll(workingDirectory, os.ModePerm)
		if err != nil {
			return nil, fmt.Errorf("create working directory: %w", err)
		}

		// local store
		localOnBlocksStoreURL := path.Join(workingDirectory, "uploadable-oneblock")
		localOneBlocksStore, err := dstore.NewStore(localOnBlocksStoreURL, "dbin", "", false)
		if err != nil {
			return nil, fmt.Errorf("new local one block store: %w", err)
		}

		remoteOneBlocksStore, err := dstore.NewStore(oneBlocksStoreURL, "dbin.zst", "zstd", false)
		if err != nil {
			return nil, fmt.Errorf("new remote one block store: %w", err)
		}

		archiver = NewArchiver(
			startBlockNum,
			oneBlockSuffix,
			localOneBlocksStore,
			remoteOneBlocksStore,
			zlogger,
			tracer,
		)
	} else {
		zlogger.Info("test mode enabled, skipping archiver initialization")
	}

	zlogger.Info("creating new mindreader plugin")
	return &MindReaderPlugin{
		Shutter:                  shutter.New(),
		archiver:                 archiver,
		consoleReaderFactory:     consoleReaderFactory,
		stopBlock:                stopBlockNum,
		channelCapacity:          channelCapacity,
		headBlockUpdater:         headBlockUpdater,
		blockStreamServer:        blockStreamServer,
		forceFinalityAfterBlocks: utils.GetEnvForceFinalityAfterBlocks(),
		testModeComparator:       testModeComparator,
		zlogger:                  zlogger,
	}, nil
}

// Other components may have issues finding the one block files if suffix is invalid
func validateOneBlockSuffix(suffix string) error {
	if suffix == "" {
		return fmt.Errorf("oneblock_suffix cannot be empty")
	}
	if !oneblockSuffixRegexp.MatchString(suffix) {
		return fmt.Errorf("oneblock_suffix contains invalid characters: %q", suffix)
	}
	return nil
}

func (p *MindReaderPlugin) Name() string {
	return "MindReaderPlugin"
}

func (p *MindReaderPlugin) Launch() {
	ctx, cancel := context.WithCancel(context.Background())
	p.OnTerminating(func(_ error) {
		cancel()
	})

	p.zlogger.Info("starting mindreader")

	p.consumeReadFlowDone = make(chan interface{})

	lines := make(chan string, 10000) //need a config here?
	p.lines = lines

	consoleReader, err := p.consoleReaderFactory(lines)
	if err != nil {
		p.Shutdown(err)
		return
	}

	if blockLineReader, ok := consoleReader.(BlockLineConsoleReader); ok {
		p.consoleLines = make(chan consoleline.Line, cap(lines))
		blockLineReader.ReadLines(p.consoleLines)
	}

	p.consoleReader = consoleReader
	if closer, ok := consoleReader.(CloseableConsoleReader); ok {
		p.OnTerminating(func(_ error) { closer.Close() })
	}

	if p.archiver != nil {
		p.zlogger.Debug("starting archiver")
		p.archiver.Start(ctx)
	}
	p.launch()

}
func (p *MindReaderPlugin) recordSample(samples *[]readBlockSample, at time.Time) {
	p.samplesMu.Lock()
	*samples = append(*samples, readBlockSample{at: at, duration: time.Since(at)})
	p.samplesMu.Unlock()
}

func pruneSamples(samples *[]readBlockSample, cutoff time.Time) {
	s := *samples
	i := 0
	for i < len(s) && s[i].at.Before(cutoff) {
		i++
	}
	*samples = s[i:]
}

func sampleStats(samples []readBlockSample) (avg, last time.Duration, count int) {
	count = len(samples)
	if count == 0 {
		return
	}
	var total time.Duration
	for _, s := range samples {
		total += s.duration
	}
	avg = total / time.Duration(count)
	last = samples[count-1].duration
	return
}

func (p *MindReaderPlugin) launch() {
	blocks := make(chan *readBlock, p.channelCapacity)
	p.zlogger.Info("launching blocks reading loop", zap.Int("capacity", p.channelCapacity))
	go p.consumeReadFlow(blocks)

	go func() {
		ticker := time.NewTicker(30 * time.Second)
		defer ticker.Stop()
		for {
			select {
			case <-ticker.C:
				channelLen := len(blocks)
				channelCap := cap(blocks)

				p.samplesMu.Lock()
				cutoff := time.Now().Add(-5 * time.Minute)
				pruneSamples(&p.readBlockSamples, cutoff)
				pruneSamples(&p.headUpdaterSamples, cutoff)
				pruneSamples(&p.storeBlockSamples, cutoff)
				pruneSamples(&p.onBlockWrittenSamples, cutoff)
				pruneSamples(&p.pushBlockSamples, cutoff)

				decodeAvg, decodeLast, readBlockCount := sampleStats(p.readBlockSamples)
				headUpdaterAvg, _, _ := sampleStats(p.headUpdaterSamples)
				storeBlockAvg, _, _ := sampleStats(p.storeBlockSamples)
				onBlockWrittenAvg, _, _ := sampleStats(p.onBlockWrittenSamples)
				pushBlockAvg, _, _ := sampleStats(p.pushBlockSamples)
				p.samplesMu.Unlock()

				p.zlogger.Info("mindreader stats",
					zap.Int("channel_len", channelLen),
					zap.Int("channel_cap", channelCap),
					zap.Bool("channel_full", channelLen == channelCap),
					zap.Int("blocks_5m", readBlockCount),
					zap.Duration("received_to_decoded_last", decodeLast),
					zap.Duration("received_to_decoded_avg_5m", decodeAvg),
					zap.Duration("head_updater_avg_5m", headUpdaterAvg),
					zap.Duration("store_block_avg_5m", storeBlockAvg),
					zap.Duration("on_block_written_avg_5m", onBlockWrittenAvg),
					zap.Duration("push_block_avg_5m", pushBlockAvg),
				)
			case <-p.Terminating():
				return
			}
		}
	}()

	go func() {
		for {
			err := p.readOneMessage(blocks)
			if err != nil {
				if errors.Is(err, io.EOF) {
					p.zlogger.Info("reached end of console reader stream, nothing more to do")
					close(blocks)
					return
				}
				p.zlogger.Error("reading from console logs", zap.Error(err))
				p.Shutdown(err)
				// Always read messages otherwise you'll stall the shutdown lifecycle of the managed process, leading to corrupted database if exit uncleanly afterward
				p.drainMessages()
				close(blocks)
				return
			}
		}
	}()
}

func (p *MindReaderPlugin) Stop() {
	p.zlogger.Info("mindreader is stopping")
	if p.lines == nil {
		// If the `lines` channel was not created yet, it means everything was shut down very rapidly
		// and means MindreaderPlugin has not launched yet. Since it has not launched yet, there is
		// no point in waiting for the read flow to complete since the read flow never started. So
		// we exit right now.
		return
	}

	p.Shutdown(nil)

	close(p.lines)
	if p.consoleLines != nil {
		close(p.consoleLines)
	}
	p.waitForReadFlowToComplete()
}

func (p *MindReaderPlugin) waitForReadFlowToComplete() {
	p.zlogger.Info("waiting until consume read flow (i.e. blocks) is actually done processing blocks...")
	<-p.consumeReadFlowDone
	p.zlogger.Info("consume read flow terminate")
}

// consumeReadFlow is the one function blocking termination until consumption/writeBlock/upload is done
func (p *MindReaderPlugin) consumeReadFlow(blocks <-chan *readBlock) {
	p.zlogger.Info("starting consume flow")
	defer close(p.consumeReadFlowDone)
	logger := p.zlogger.Named("consumer flow")
	ctx := context.Background()

	// In test mode, comparing a block is a remote call against the production endpoint, it
	// can take seconds (retries included) and nothing is persisted out of it. Blocking the
	// shutdown until the whole buffered channel has been compared can take minutes, so we
	// abort pending comparisons as soon as we start terminating. The exception is a
	// termination caused by reaching the stop block: there, comparing the blocks that are
	// still buffered *is* the work that was requested, so we let it complete.
	compareCtx := ctx
	skippedComparisons := 0
	if p.testModeComparator != nil {
		var cancelComparisons context.CancelFunc
		compareCtx, cancelComparisons = context.WithCancel(ctx)
		defer cancelComparisons()

		go func() {
			select {
			case <-p.Terminating():
				if !p.stopBlockReached.Load() {
					cancelComparisons()
				}
			case <-compareCtx.Done():
			}
		}()

		defer func() {
			if skippedComparisons > 0 {
				logger.Info("skipped block comparisons because of shutdown", zap.Int("count", skippedComparisons))
			}

			if err := p.testModeComparator.Close(); err != nil {
				logger.Warn("failed to close test mode comparator", zap.Error(err))
			}
		}()
	}

	for {
		p.zlogger.Debug("waiting to consume next block")
		item, ok := <-blocks
		if !ok {
			p.zlogger.Info("all blocks in channel were drained, exiting read flow")
			if p.archiver != nil {
				p.archiver.Shutdown(nil)
				<-p.archiver.Terminated()
				p.zlogger.Info("archiver termination code completed")
			}

			return
		}

		block := item.block
		logger.Debug("got one block", zap.Uint64("block_num", block.Number))

		// In test mode, compare blocks instead of storing them
		if p.testModeComparator != nil {
			logger.Debug("test mode comparator")

			if compareCtx.Err() != nil {
				skippedComparisons++
				continue
			}

			err := p.testModeComparator.CompareBlock(compareCtx, block)
			if err != nil {
				logger.Warn("failed to compare block in test mode",
					zap.Uint64("block_num", block.Number),
					zap.String("block_id", block.Id),
					zap.Error(err),
				)
				// Don't shutdown on comparison errors, just log and continue
			}
		} else if p.archiver != nil {
			logger.Debug("In archiver")
			// Normal mode: store block
			storeBlockStart := time.Now()
			var err error
			if item.envelope != nil {
				err = p.archiver.StoreBlockEnvelope(ctx, block, item.envelope)
			} else {
				err = p.archiver.StoreBlock(ctx, block)
			}
			logger.Debug("Block stored")
			p.recordSample(&p.storeBlockSamples, storeBlockStart)
			latency.ObserveStage(fcmetrics.StageStore, time.Since(storeBlockStart))
			logger.Debug("Block record samples")
			if err != nil {
				logger.Error("failed storing block in archiver, shutting down and trying to send next blocks individually. You will need to reprocess over this range.", zap.Error(err), zap.String("received_block", block.Id), zap.Uint64("received_block_num", block.Number))

				if !p.IsTerminating() {
					go p.Shutdown(fmt.Errorf("archiver store block failed: %w", err))
				}

				continue
			}

			logger.Debug("Post block stored and record")
			p.observeCheckpoint(fcmetrics.CheckpointStored, block, item.receivedAt)

			if p.onBlockWritten != nil {

				logger.Debug("onBlockWritten before")

				onBlockWrittenStart := time.Now()
				err = p.onBlockWritten(block)

				logger.Debug("onBlockWritten after")

				p.recordSample(&p.onBlockWrittenSamples, onBlockWrittenStart)
				latency.ObserveStage(fcmetrics.StageCallback, time.Since(onBlockWrittenStart))

				if err != nil {
					logger.Error("onBlockWritten callback failed", zap.Error(err))

					if !p.IsTerminating() {
						go p.Shutdown(fmt.Errorf("onBlockWritten callback failed: %w", err))
					}

					continue
				}

				p.observeCheckpoint(fcmetrics.CheckpointWrittenCB, block, item.receivedAt)
			}
		}

		logger.Debug("before stream server")

		// Only relay blocks to the block stream server in normal mode (not in test mode)
		if p.blockStreamServer != nil && p.testModeComparator == nil {
			logger.Debug("Block stream server")
			pushBlockStart := time.Now()
			err := p.blockStreamServer.PushBlock(block)
			p.recordSample(&p.pushBlockSamples, pushBlockStart)
			latency.ObserveStage(fcmetrics.StagePush, time.Since(pushBlockStart))

			logger.Debug("Block stream server post record sample")
			if err != nil {
				logger.Error("failed passing block to block stream server (this should not happen, shutting down)", zap.Error(err))

				if !p.IsTerminating() {
					go p.Shutdown(fmt.Errorf("block stream push block failed: %w", err))
				}

				continue
			}

			p.observeCheckpoint(fcmetrics.CheckpointPushed, block, item.receivedAt)
		}
	}
}

// observeCheckpoint records the age of the block at a checkpoint (metric and debug log).
// The age is measured from the block timestamp, receivedAt only gives the time spent in the
// reader in the log.
func (p *MindReaderPlugin) observeCheckpoint(checkpoint fcmetrics.Checkpoint, block *pbbstream.Block, receivedAt time.Time) {
	if block.Timestamp == nil {
		return
	}

	now := time.Now()
	age := latency.ObserveAge(checkpoint, block.Timestamp.AsTime(), now)

	if ce := p.zlogger.Check(zap.DebugLevel, "block checkpoint"); ce != nil {
		ce.Write(
			zap.String("checkpoint", string(checkpoint)),
			zap.Uint64("block_num", block.Number),
			zap.Int64("age_ms", age.Milliseconds()),
			zap.Duration("since_received", now.Sub(receivedAt)),
		)
	}
}

func (p *MindReaderPlugin) drainMessages() {
	if p.consoleLines != nil {
		for range p.consoleLines {
		}
		return
	}

	for range p.lines {
	}
}

func (p *MindReaderPlugin) readOneMessage(blocks chan<- *readBlock) error {
	var block *pbbstream.Block
	var envelope *consoleline.Envelope
	var err error

	if envelopeReader, ok := p.consoleReader.(EnvelopeConsoleReader); ok {
		block, envelope, err = envelopeReader.ReadBlockEnvelope()
	} else {
		block, err = p.consoleReader.ReadBlock()
	}
	if err != nil {
		return err
	}

	// The block is complete when the console reader gives it to us, which is also the best
	// receive time we have for a reader that does not give its own.
	receivedAt := time.Now()
	if envelope != nil {
		receivedAt = envelope.ReceivedAt
	}

	// Received to decoded is the real cost of getting a block out of the received line,
	// timing ReadBlock itself would also time the wait for the next line.
	p.recordSample(&p.readBlockSamples, receivedAt)
	latency.ObserveStage(fcmetrics.StageDecode, time.Since(receivedAt))
	if envelope != nil {
		p.observeNodeToReader(block, receivedAt)
	}
	p.observeCheckpoint(fcmetrics.CheckpointReceived, block, receivedAt)
	p.observeCheckpoint(fcmetrics.CheckpointRead, block, receivedAt)

	libNum := block.LibNum
	utils.ClampLibNum(block, p.zlogger, metrics.InvalidLibNumClampedCount)

	if p.forceFinalityAfterBlocks != nil {
		utils.TweakBlockFinality(block, *p.forceFinalityAfterBlocks)
	}

	if block.LibNum != libNum {
		// The envelope does not describe the block anymore, it is marshaled to be stored.
		envelope = nil
	}

	if block.Number < bstream.GetProtocolFirstStreamableBlock {
		return nil
	}

	p.lastSeenBlockLock.Lock()
	p.lastSeenBlock = block.AsRef()
	p.lastSeenBlockLock.Unlock()

	if p.headBlockUpdater != nil {
		headUpdaterStart := time.Now()
		if err := p.headBlockUpdater(block); err != nil {
			p.zlogger.Info("shutting down because head block updater generated an error", zap.Error(err))

			// We are shutting dow in a separate goroutine because the shutdown signal reaches us back at some point which
			// if we were not on a goroutine, we would dead block with the shutdown pipeline that would wait for us to
			// terminate which would never happen.
			//
			// 0a33f6b578cc4d0b
			go p.Shutdown(err)
		}
		p.recordSample(&p.headUpdaterSamples, headUpdaterStart)
	}

	blocks <- &readBlock{block: block, envelope: envelope, receivedAt: receivedAt}

	if p.stopBlock != 0 && block.Number >= p.stopBlock && !p.IsTerminating() {
		p.zlogger.Info("shutting down because requested end block reached", zap.Stringer("block", block))

		// Blocks still buffered must be fully processed in this case, see `consumeReadFlow`
		p.stopBlockReached.Store(true)

		// See comment tagged 0a33f6b578cc4d0b
		go p.Shutdown(nil)
	}

	return nil
}

// LogLine receives log line and write it to "pipe" of the local console reader
func (p *MindReaderPlugin) LogLine(in string) {
	if p.IsTerminating() {
		return
	}

	if size := float64(len(in)); size > metrics.MaxReadBlockSize.Get() {
		metrics.MaxReadBlockSize.SetFloat64(size)
	}

	if p.consoleLines != nil {
		p.consoleLines <- consoleline.Line{Text: in}
		return
	}

	p.lines <- in
}

// ReadsBlockLines reports whether "FIRE BLOCK" lines must be given to LogBlockLine instead
// of LogLine. It is only meaningful once the plugin is launched.
func (p *MindReaderPlugin) ReadsBlockLines() bool {
	return p.consoleLines != nil
}

// LogBlockLine receives a "FIRE BLOCK" line whose payload was decoded while it was read.
func (p *MindReaderPlugin) LogBlockLine(block *consoleline.Block) {
	if p.IsTerminating() {
		return
	}

	if size := float64(block.LineLength); size > metrics.MaxReadBlockSize.Get() {
		metrics.MaxReadBlockSize.SetFloat64(size)
	}

	p.consoleLines <- consoleline.Line{Block: block}
}

func (p *MindReaderPlugin) OnBlockWritten(callback nodeManager.OnBlockWritten) {
	p.onBlockWritten = callback
}

// GetMindreaderLineChannel is a marker method that `superviser.Superviser` uses to determine if
// `logplugin.LogPlugin` is an actual mindreader plugin without depending on the `mindreader`
// package in which case it would create an import cycle.
//
// The `superviser.Superviser` defines `type mindreaderPlugin interface { LastSeenBlockNum() bstream.BlockRef }`
// which is respected. This is a trick to avoid circual dependency in imports.
func (p *MindReaderPlugin) LastSeenBlock() bstream.BlockRef {
	p.lastSeenBlockLock.RLock()
	defer p.lastSeenBlockLock.RUnlock()

	return p.lastSeenBlock
}

// observeNodeToReader records the node to reader legs from the timings set by the tracer, each
// one only when its timestamps are present: received_at minus emitted_at, received_at minus
// first_seen_at and the node intake delay (first_seen_at to started_at).
func (p *MindReaderPlugin) observeNodeToReader(block *pbbstream.Block, receivedAt time.Time) {
	timings := block.GetTrailer().GetTimings()

	if timings.GetEmittedAt() != nil {
		d := latency.ObserveNodeToReader(timings.GetEmittedAt().AsTime(), receivedAt)
		p.zlogger.Debug("block node to reader", zap.Uint64("block_num", block.Number), zap.Duration("duration", d))
	}

	if timings.GetFirstSeenAt() != nil {
		firstSeenAt := timings.GetFirstSeenAt().AsTime()
		d := latency.ObserveFirstSeenToReader(firstSeenAt, receivedAt)
		p.zlogger.Debug("block first seen to reader", zap.Uint64("block_num", block.Number), zap.Duration("duration", d))

		if timings.GetStartedAt() != nil {
			intake := timings.GetStartedAt().AsTime().Sub(firstSeenAt)
			latency.ObserveStage(fcmetrics.StageNodeIntake, intake)
			p.zlogger.Debug("block node intake", zap.Uint64("block_num", block.Number), zap.Duration("duration", intake))
		}
	}
}
