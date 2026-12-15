package mindreader

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"
	"google.golang.org/protobuf/encoding/protowire"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/descriptorpb"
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
