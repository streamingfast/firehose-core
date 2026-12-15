package firehose_reader

import (
	"encoding/json"
	"testing"

	"github.com/streamingfast/logging/zapx"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"
	"go.uber.org/zap/zapcore"
	"go.uber.org/zap/zaptest/observer"
)

func TestConfigLog_DoesNotLeakSecrets(t *testing.T) {
	const fake = "fake-secret-value-for-tests-only"

	cfg := Config{GRPCSecretKey: fake, FirehoseConfig: FirehoseConfig{ApiKey: fake, ApiToken: fake, Endpoint: "localhost:1"}}

	core, logs := observer.New(zapcore.InfoLevel)
	zap.New(core).Info("running", zapx.ReflectRedacted("config", cfg))

	entries := logs.All()
	require.Len(t, entries, 1)

	enc := zapcore.NewMapObjectEncoder()
	for _, field := range entries[0].Context {
		field.AddTo(enc)
	}

	raw, err := json.Marshal(enc.Fields)
	require.NoError(t, err)
	assert.NotContains(t, string(raw), fake)
	assert.Contains(t, string(raw), "***")
}
