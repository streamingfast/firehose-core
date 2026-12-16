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
	"bytes"
	"context"
	"encoding/binary"
	"fmt"
	"io"

	pbbstream "github.com/streamingfast/bstream/pb/sf/bstream/v1"

	"github.com/streamingfast/bstream"
	"github.com/streamingfast/dbin"
	"github.com/streamingfast/dstore"
	"github.com/streamingfast/firehose-core/node-manager/consoleline"
	"github.com/streamingfast/logging"
	"github.com/streamingfast/shutter"
	"go.uber.org/zap"
)

type Archiver struct {
	*shutter.Shutter

	startBlock     uint64
	oneblockSuffix string

	localOneBlocksStore dstore.Store

	fileUploader *FileUploader
	logger       *zap.Logger
	tracer       logging.Tracer
}

func NewArchiver(
	startBlock uint64,
	oneblockSuffix string,
	localOneBlocksStore dstore.Store,
	remoteOneBlocksStore dstore.Store,
	logger *zap.Logger,
	tracer logging.Tracer,
) *Archiver {

	fileUploader := NewFileUploader(
		localOneBlocksStore,
		remoteOneBlocksStore,
		logger)

	a := &Archiver{
		Shutter:             shutter.New(),
		startBlock:          startBlock,
		oneblockSuffix:      oneblockSuffix,
		localOneBlocksStore: localOneBlocksStore,
		fileUploader:        fileUploader,
		logger:              logger,
		tracer:              tracer,
	}

	return a
}

func (a *Archiver) Start(ctx context.Context) {
	a.OnTerminating(func(err error) {
		a.logger.Info("archiver selector is terminating", zap.Error(err))

		// Shut down the file uploader and wait for it to complete its final
		// upload pass, so that no one-block file remains stranded locally.
		a.fileUploader.Shutdown(err)
		<-a.fileUploader.Done()
		a.logger.Info("file uploader terminated")
	})

	a.OnTerminated(func(err error) {
		a.logger.Info("archiver selector is terminated", zap.Error(err))
	})
	go a.fileUploader.Start(ctx)
}

func (a *Archiver) StoreBlock(ctx context.Context, block *pbbstream.Block) error {
	if block.Number < a.startBlock {
		a.logger.Debug("skipping block below start_block", zap.Uint64("block_num", block.Number), zap.Uint64("start_block", a.startBlock))
		return nil
	}
	if block.PartialIndex != 0 {
		// never write partialIndex to oneblocks
		return nil
	}

	// The timings trailer only lives on the live path, one-block files never carry it. A
	// block read without its envelope (protocol 1.0/3.x never has one, a block modified after
	// it was read does not match its envelope anymore) is marshaled, so clear the trailer for
	// the duration of the marshal. The block is not shared yet, the push to the block stream
	// happens after the store.
	if trailer := block.Trailer; trailer != nil {
		block.Trailer = nil
		defer func() { block.Trailer = trailer }()
	}

	pipeRead, pipeWrite := io.Pipe()

	// We are in a pipe context and `a.blockWriterFactory.New(pipeWrite)` writes some bytes to the writer when called.
	// To avoid blocking everything, we must start reading bytes in a goroutine first to ensure the called is not block
	// forever because nobody is reading the pipe.
	writeObjectErrChan := make(chan error)
	go func() {
		writeObjectErrChan <- a.localOneBlocksStore.WriteObject(ctx, bstream.BlockFileNameWithSuffix(block, a.oneblockSuffix), pipeRead)
	}()

	blockWriter, err := bstream.NewDBinBlockWriter(pipeWrite)
	if err != nil {
		return fmt.Errorf("write block factory: %w", err)
	}

	// If `blockWriter.Write()` emits `nil`, the fact that we close with a `nil` error will actually forwards
	// `io.EOF` to the `pipeRead` (e.g. our `WriteObject` call above) which is what we want. If it emits a non
	// `nil`, it will be forwarded to the `pipeRead` which is also correct.
	pipeWrite.CloseWithError(blockWriter.Write(block))

	// We are in a pipe context here, wait until the `WriteObject` call has finished
	err = <-writeObjectErrChan
	if err != nil {
		return err
	}

	return nil
}

// StoreBlockEnvelope stores the block like [Archiver.StoreBlock] but from the envelope it
// was decoded from, without marshaling it again: dbin header, 4 bytes length, then the
// envelope bytes minus the timings trailer. That is one slice when the trailer is last (the
// canonical order) and two otherwise. The file is byte identical to what StoreBlock writes
// for the same block without timings.
//
// The envelope must still describe the block (the caller falls back to StoreBlock otherwise).
func (a *Archiver) StoreBlockEnvelope(ctx context.Context, block *pbbstream.Block, envelope *consoleline.Envelope) error {
	if block.Number < a.startBlock {
		a.logger.Debug("skipping block below start_block", zap.Uint64("block_num", block.Number), zap.Uint64("start_block", a.startBlock))
		return nil
	}
	if block.PartialIndex != 0 {
		// never write partialIndex to oneblocks
		return nil
	}

	reader, err := oneBlockFileReader(block.Payload.TypeUrl, envelope)
	if err != nil {
		return err
	}

	return a.localOneBlocksStore.WriteObject(ctx, bstream.BlockFileNameWithSuffix(block, a.oneblockSuffix), reader)
}

// oneBlockFileReader reads a one-block file (dbin header, length prefixed message) whose
// message is the envelope bytes without its trailer, all segments alias the envelope.
func oneBlockFileReader(typeURL string, envelope *consoleline.Envelope) (io.Reader, error) {
	head, tail := envelope.Trailer.Without(envelope.Bytes)

	// Same bytes as dbin.Writer.WriteHeader and WriteMessage, through the library
	prefix := &bytes.Buffer{}
	if err := dbin.NewWriter(prefix).WriteHeader(typeURL); err != nil {
		return nil, fmt.Errorf("write file header: %w", err)
	}
	prefix.Write(binary.BigEndian.AppendUint32(nil, uint32(len(head)+len(tail))))

	if len(tail) == 0 {
		return io.MultiReader(prefix, bytes.NewReader(head)), nil
	}

	return io.MultiReader(prefix, bytes.NewReader(head), bytes.NewReader(tail)), nil
}
