package consoleline

import (
	"testing"

	pbbstream "github.com/streamingfast/bstream/pb/sf/bstream/v1"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestParseInit(t *testing.T) {
	tests := []struct {
		name      string
		input     string
		binary    bool
		checksum  bool
		node      string
		expectErr string
	}{
		{name: "defaults", input: `{}`, checksum: true},
		{name: "node info", input: `{"info":{"node":{"name":"geth","version":"1.10.17-fh+hotfix (deadbeef)"}}}`, checksum: true, node: "geth"},
		{name: "binary no checksum", input: `{"features":{"encoding":"BINARY","checksum":"NONE_CHECKSUM"}}`, binary: true},
		{name: "explicit inline", input: `{"features":{"inline":{}}}`, checksum: true},
		{name: "unknown field in info is fine", input: `{"info":{"future":1,"node":{"name":"x","other":true}}}`, checksum: true, node: "x"},

		{name: "not json", input: `geth 1.0`, expectErr: "not a valid JSON object"},
		{name: "unknown field in features", input: `{"features":{"future":true}}`, expectErr: "unknown field"},
		{name: "unknown encoding", input: `{"features":{"encoding":"CBOR"}}`, expectErr: "CBOR"},
		{name: "unknown enum number", input: `{"features":{"checksum":9}}`, expectErr: "features.checksum: unknown value 9"},
		{name: "unknown oneof member", input: `{"features":{"unix_socket":{"path":"/x"}}}`, expectErr: "unknown field"},
		{name: "unknown top level field", input: `{"extra":1}`, expectErr: `unknown protocol init field "extra"`},
		{name: "node without name", input: `{"info":{"node":{"version":"1"}}}`, expectErr: "info.node: name is required"},
		{name: "fd transport", input: `{"features":{"fd":{"number":3}}}`, expectErr: "fd 3"},
		{name: "fd without number", input: `{"features":{"fd":{}}}`, expectErr: "features.fd"},
		{name: "compression", input: `{"features":{"compression":"S2"}}`, expectErr: "compression S2"},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			init, err := ParseInit(test.input)
			if test.expectErr != "" {
				require.ErrorContains(t, err, test.expectErr)
				return
			}

			require.NoError(t, err)
			assert.Equal(t, test.binary, init.Binary)
			assert.Equal(t, test.checksum, init.Checksum)
			assert.Equal(t, test.node, init.Proto.GetInfo().GetNode().GetName())
			assert.Equal(t, pbbstream.Compression_NONE, init.Proto.GetFeatures().GetCompression())
		})
	}
}

func TestParseInitFields(t *testing.T) {
	_, err := ParseInitFields("4.0 {}")
	require.NoError(t, err)

	_, err = ParseInitFields("4.0")
	require.ErrorIs(t, err, errInitHasNoJSON)

	_, err = ParseInitFields("3.1 {}")
	require.Error(t, err)
}
