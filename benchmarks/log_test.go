package benchmarks

import (
	"testing"

	firecore "github.com/streamingfast/firehose-core"
	"github.com/streamingfast/firehose-core/node-manager/consoleline"
	"github.com/streamingfast/logging"
	"github.com/stretchr/testify/require"
)

var zlogTest, tracerTest = logging.PackageLogger("benchmarks", "github.com/streamingfast/firehose-core/benchmarks")

func init() { logging.InstantiateLoggers() }

// newBenchReader returns a ConsoleReader reading from `lines`, after queuing a protocol 3.0
// INIT line so it is ready to read blocks. `lines` must have room for one more element.
func newBenchReader(tb testing.TB, lines chan consoleline.Line) *firecore.ConsoleReader {
	tb.Helper()

	reader, err := firecore.NewConsoleReader(nil, nil, zlogTest, tracerTest)
	require.NoError(tb, err)

	cr := reader.(*firecore.ConsoleReader)
	cr.ReadLines(lines)
	lines <- consoleline.Line{Text: "FIRE INIT 3.0 sf.ethereum.type.v2.Block geth 1.0"}
	return cr
}
