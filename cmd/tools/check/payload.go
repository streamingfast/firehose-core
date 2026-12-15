package check

import (
	"errors"
	"fmt"
	"maps"
	"slices"
	"sync"

	fcproto "github.com/streamingfast/firehose-core/proto"
	"go.uber.org/zap"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/reflect/protoreflect"
	"google.golang.org/protobuf/reflect/protoregistry"
	"google.golang.org/protobuf/types/dynamicpb"
)

var errNoPayload = errors.New("block has no payload")

// payloadTypes resolves block payload types by their type URL and compiles a decoder for
// each once. It is shared by every file read, concurrently.
//
// A type is looked up in the types linked into the binary first (a chain binary links its
// block type), then in the well-known types embedded in firehose-core, so `firecore` can
// validate payloads too.
//
// A type that cannot be resolved says nothing about the data: its blocks are counted as
// not checked and reported once, they don't make their file broken.
type payloadTypes struct {
	logger *zap.Logger

	mu        sync.Mutex
	registry  *fcproto.Registry
	types     map[string]payloadTypeEntry
	unchecked map[string]uint64
}

type payloadTypeEntry struct {
	compiled compiledPayloadType
	err      error
}

func newPayloadTypes(logger *zap.Logger) *payloadTypes {
	return &payloadTypes{
		logger:    logger,
		types:     make(map[string]payloadTypeEntry),
		unchecked: make(map[string]uint64),
	}
}

// lookup returns the compiled decoder for a type URL. A type that cannot be resolved
// returns the same error on every call, without looking it up again.
func (t *payloadTypes) lookup(typeURL string) (compiledPayloadType, error) {
	t.mu.Lock()
	defer t.mu.Unlock()

	if entry, found := t.types[typeURL]; found {
		return entry.compiled, entry.err
	}

	var entry payloadTypeEntry
	descriptor, err := t.resolve(typeURL)
	if err == nil {
		entry.compiled = t.compile(descriptor)
	}
	entry.err = err

	t.types[typeURL] = entry
	return entry.compiled, entry.err
}

func (t *payloadTypes) resolve(typeURL string) (protoreflect.MessageDescriptor, error) {
	if messageType, err := protoregistry.GlobalTypes.FindMessageByURL(typeURL); err == nil {
		return messageType.Descriptor(), nil
	}

	if t.registry == nil {
		registry, err := fcproto.NewRegistry(nil)
		if err != nil {
			return nil, fmt.Errorf("loading well-known types: %w", err)
		}
		t.registry = registry
	}

	messageType, err := t.registry.FindMessageByURL(typeURL)
	if err != nil {
		return nil, errors.New("unknown type, neither linked in this binary nor a well-known type")
	}

	return messageType.Descriptor(), nil
}

// compile builds the fast decoder of a type, falling back to the protobuf runtime when
// there is none on this platform or when the type is beyond what it supports.
func (t *payloadTypes) compile(descriptor protoreflect.MessageDescriptor) compiledPayloadType {
	fast, err := compileFastPayloadType(descriptor)
	if err == nil {
		return compiledPayloadType{fast: fast}
	}

	t.logger.Warn("decoding payloads with the protobuf runtime, which is slower", zap.String("type", string(descriptor.FullName())), zap.Error(err))
	return compiledPayloadType{runtime: runtimePayloadType(descriptor)}
}

// compiledPayloadType decodes one payload type, with the fast decoder when it could be
// compiled, with the protobuf runtime otherwise.
type compiledPayloadType struct {
	fast    fastPayloadType
	runtime protoreflect.MessageType
}

// runtimePayloadType is the generated type when it is linked in the binary, a dynamic
// message (about 5x slower) otherwise.
func runtimePayloadType(descriptor protoreflect.MessageDescriptor) protoreflect.MessageType {
	if messageType, err := protoregistry.GlobalTypes.FindMessageByName(descriptor.FullName()); err == nil {
		return messageType
	}

	return dynamicpb.NewMessageType(descriptor)
}

// payloadDecoder decodes payloads for a single goroutine, reusing memory across them.
type payloadDecoder struct {
	fast fastPayloadDecoder
}

func (d *payloadDecoder) decode(messageType compiledPayloadType, data []byte) error {
	if messageType.runtime != nil {
		return proto.Unmarshal(data, messageType.runtime.New().Interface())
	}

	return d.fast.decode(messageType.fast, data)
}

func (t *payloadTypes) addUnchecked(counts map[string]uint64) {
	if len(counts) == 0 {
		return
	}

	t.mu.Lock()
	defer t.mu.Unlock()

	for typeURL, count := range counts {
		t.unchecked[typeURL] += count
	}
}

// uncheckedSummary returns one line per type whose blocks could not be checked, sorted by
// type URL. It must be called once every file has been read.
func (t *payloadTypes) uncheckedSummary() (lines []string) {
	t.mu.Lock()
	defer t.mu.Unlock()

	for _, typeURL := range slices.Sorted(maps.Keys(t.unchecked)) {
		lines = append(lines, fmt.Sprintf("> 🔶 %d block payload(s) of type %s not checked: %s\n", t.unchecked[typeURL], typeURL, t.types[typeURL].err))
	}

	return lines
}

// payloadChecker records which blocks of one file have a payload that does not decode.
// It is used by a single goroutine, files read concurrently each have their own.
type payloadChecker struct {
	types   *payloadTypes
	decoder payloadDecoder

	// a store holds a single payload type in practice, remembering the last one keeps
	// concurrent readers off the payloadTypes lock
	lastTypeURL  string
	lastCompiled compiledPayloadType
	lastErr      error

	unchecked map[string]uint64

	failures     uint64
	firstFailure uint64
	firstType    string
	firstErr     error
}

func newPayloadChecker(types *payloadTypes) *payloadChecker {
	return &payloadChecker{types: types, unchecked: make(map[string]uint64)}
}

// check decodes one block payload, the decoded message is dropped right away.
func (c *payloadChecker) check(blockNum uint64, typeURL string, data []byte) {
	if typeURL == "" {
		c.fail(blockNum, typeURL, errNoPayload)
		return
	}

	if typeURL != c.lastTypeURL {
		c.lastTypeURL = typeURL
		c.lastCompiled, c.lastErr = c.types.lookup(typeURL)
	}

	if c.lastErr != nil {
		c.unchecked[typeURL]++
		return
	}

	if err := c.decoder.decode(c.lastCompiled, data); err != nil {
		c.fail(blockNum, typeURL, err)
	}
}

func (c *payloadChecker) fail(blockNum uint64, typeURL string, err error) {
	c.failures++
	if c.failures == 1 {
		c.firstFailure = blockNum
		c.firstType = typeURL
		c.firstErr = err
	}
}

func (c *payloadChecker) broken() bool {
	return c.failures > 0
}

// finish hands the blocks that could not be checked over to the run-wide report and
// returns the lines printed about this file.
func (c *payloadChecker) finish(segment string) (lines []string) {
	c.types.addUnchecked(c.unchecked)

	if c.failures > 0 {
		lines = append(lines, fmt.Sprintf("❌ Merged blocks file %s holds %d block(s) whose payload does not decode, first #%d (%s): %s\n", segment, c.failures, c.firstFailure, c.firstType, c.firstErr))
	}

	return lines
}
