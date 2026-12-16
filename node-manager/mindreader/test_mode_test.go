package mindreader

import (
	"testing"
	"time"

	pbbstream "github.com/streamingfast/bstream/pb/sf/bstream/v1"
	fcproto "github.com/streamingfast/firehose-core/proto"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"
	"google.golang.org/protobuf/encoding/protowire"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/descriptorpb"
	"google.golang.org/protobuf/types/known/anypb"
	"google.golang.org/protobuf/types/known/timestamppb"
)

func newSetWithUnknown(t *testing.T, number protowire.Number) *descriptorpb.FileDescriptorSet {
	t.Helper()

	file := &descriptorpb.FileDescriptorProto{Name: proto.String("a.proto")}
	if number != 0 {
		file.ProtoReflect().SetUnknown(protowire.AppendVarint(protowire.AppendTag(nil, number, protowire.VarintType), 7))
	}

	return &descriptorpb.FileDescriptorSet{File: []*descriptorpb.FileDescriptorProto{file}}
}

func TestUnknownFieldsDiffNote(t *testing.T) {
	testing_ := newSetWithUnknown(t, 99)
	production := newSetWithUnknown(t, 0)

	require.False(t, proto.Equal(testing_, production))

	note := unknownFieldsDiffNote(testing_, production)
	assert.Contains(t, note, "testing: google.protobuf.FileDescriptorProto has unknown field numbers [99]")
	assert.Contains(t, note, "production: no unknown fields")
}

func TestTestModeComparator_GenerateDiff_OnlyUnknownFields(t *testing.T) {
	c := &TestModeComparator{logger: zap.NewNop(), diffOutput: "-"}

	require.NoError(t, c.generateDiff(1, "abc", newSetWithUnknown(t, 99), newSetWithUnknown(t, 0)))
}

func TestTestModeComparator_ComparePayloads_IgnoresTimings(t *testing.T) {
	registry, err := fcproto.NewRegistry(timestamppb.File_google_protobuf_timestamp_proto)
	require.NoError(t, err)

	c := &TestModeComparator{logger: zap.NewNop(), registry: registry}

	newBlock := func(payload *timestamppb.Timestamp, timings *pbbstream.BlockTimings) *pbbstream.Block {
		return &pbbstream.Block{Number: 1, Id: "a", Payload: mustAny(t, payload), Trailer: &pbbstream.BlockTrailer{Timings: timings}}
	}

	testing_ := newBlock(timestamppb.New(time.Unix(10, 0)), &pbbstream.BlockTimings{
		StartedAt:  timestamppb.New(time.Unix(1, 0)),
		EmittedAt:  timestamppb.New(time.Unix(2, 0)),
		ReceivedAt: timestamppb.New(time.Unix(3, 0)),
	})
	production := newBlock(timestamppb.New(time.Unix(10, 0)), &pbbstream.BlockTimings{ReceivedAt: timestamppb.New(time.Unix(99, 0))})

	_, _, equal, err := c.comparePayloads(testing_, production)
	require.NoError(t, err)
	assert.True(t, equal)

	different := newBlock(timestamppb.New(time.Unix(11, 0)), nil)
	_, _, equal, err = c.comparePayloads(testing_, different)
	require.NoError(t, err)
	assert.False(t, equal)
}

func mustAny(t *testing.T, message proto.Message) *anypb.Any {
	t.Helper()

	out, err := anypb.New(message)
	require.NoError(t, err)
	return out
}
