package firecore

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/reflect/protoreflect"
	"google.golang.org/protobuf/types/dynamicpb"
)

func Test_findBlockDescriptor(t *testing.T) {
	md, err := findBlockDescriptor("sf.ethereum.type.v2.Block")
	require.NoError(t, err)
	assert.Equal(t, protoreflect.FullName("sf.ethereum.type.v2.Block"), md.FullName())

	_, err = findBlockDescriptor("sf.unknown.v1.Block")
	assert.Error(t, err)
}

func Test_ConsoleReader_blockStats(t *testing.T) {
	md, err := findBlockDescriptor("sf.ethereum.type.v2.Block")
	require.NoError(t, err)

	block := dynamicpb.NewMessage(md)
	fd := md.Fields().ByName("transaction_traces")
	for range 3 {
		block.Mutable(fd).List().Append(protoreflect.ValueOfMessage(dynamicpb.NewMessage(fd.Message())))
	}
	payload, err := proto.Marshal(block)
	require.NoError(t, err)

	t.Run("plan", func(t *testing.T) {
		reader := newConsoleReader(nil, zlogTest, tracerTest)
		require.NoError(t, reader.readInit("1.0 sf.ethereum.type.v2.Block"))
		defer reader.stats.Load().stop()

		_, err := reader.buildBlock(
			[]string{"10", "hash", "9", "parent", "8", "1700000000000000000"},
			func() ([]byte, error) { return payload, nil },
		)
		require.NoError(t, err)

		recorder := reader.stats.Load()
		require.NotNil(t, recorder.plan)
		assert.Equal(t, []uint64{3, 0, 0}, recorder.stats.Elements)
		assert.Len(t, recorder.elementRates, 3)
		assert.Len(t, recorder.quantityRates, 1)
		assert.NotPanics(t, reader.printStats)
	})

	t.Run("malformed payload never fails the block", func(t *testing.T) {
		reader := newConsoleReader(nil, zlogTest, tracerTest)
		require.NoError(t, reader.readInit("1.0 sf.ethereum.type.v2.Block"))
		defer reader.stats.Load().stop()

		_, err := reader.buildBlock(
			[]string{"10", "hash", "9", "parent", "8", "1700000000000000000"},
			func() ([]byte, error) { return []byte{0xff, 0xff}, nil },
		)
		require.NoError(t, err)
	})

	t.Run("unknown type is size only", func(t *testing.T) {
		reader := newConsoleReader(nil, zlogTest, tracerTest)
		require.NoError(t, reader.readInit("1.0 sf.unknown.v1.Block"))

		_, err := reader.buildBlock(
			[]string{"10", "hash", "9", "parent", "8", "1700000000000000000"},
			func() ([]byte, error) { return payload, nil },
		)
		require.NoError(t, err)
		assert.Nil(t, reader.stats.Load().plan)
	})
}
