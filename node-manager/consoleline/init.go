package consoleline

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"github.com/emmansun/base64"
	"github.com/streamingfast/bstream"
	pbbstream "github.com/streamingfast/bstream/pb/sf/bstream/v1"
	"go.uber.org/zap/zapcore"
	"google.golang.org/protobuf/encoding/protojson"
)

// ProtocolVersion4 is the version token of the "FIRE INIT" line of protocol 4.0.
const ProtocolVersion4 = "4.0"

// Init is a parsed and supported protocol 4.0 "FIRE INIT" line.
type Init struct {
	// Proto is the declaration as sent by the node, validated.
	Proto *pbbstream.ProtocolInit
}

// MarshalLogObject implements zapcore.ObjectMarshaler, logging the whole declaration.
func (i *Init) MarshalLogObject(encoder zapcore.ObjectEncoder) error {
	features := i.Proto.GetFeatures()

	transport := "inline"
	if fd, ok := features.GetTransport().(*pbbstream.Features_Fd); ok {
		transport = fmt.Sprintf("fd(%d)", fd.Fd.GetNumber())
	}

	encoder.AddString("transport", transport)
	encoder.AddString("encoding", features.GetEncoding().String())
	encoder.AddString("compression", features.GetCompression().String())
	encoder.AddString("checksum", features.GetChecksum().String())

	if node := i.Proto.GetInfo().GetNode(); node != nil {
		encoder.AddString("node_name", node.GetName())
		encoder.AddString("node_version", node.GetVersion())
	}

	return nil
}

// ParseInit parses what follows "FIRE INIT 4.0 " in a protocol 4.0 "FIRE INIT" line, a
// ProtoJSON ProtocolInit, and checks that this build supports what it declares.
//
// "features" is parsed strictly, an unknown field, enum name or oneof member is an error since
// a feature this reader does not know changes how the bytes that follow must be read. "info" is
// parsed leniently, unknown fields are dropped. Nothing else is accepted at the top level.
//
// Only the inline transport, the BASE64 encoding and no compression are supported for now.
func ParseInit(text string) (*Init, error) {
	var top map[string]json.RawMessage
	if err := json.Unmarshal([]byte(text), &top); err != nil {
		return nil, fmt.Errorf("protocol init is not a valid JSON object: %w", err)
	}

	init := &pbbstream.ProtocolInit{}
	for key, raw := range top {
		switch key {
		case "features":
			features := &pbbstream.Features{}
			if err := (protojson.UnmarshalOptions{}).Unmarshal(raw, features); err != nil {
				return nil, fmt.Errorf("parsing protocol init features (strict, unknown content is fatal): %w", err)
			}
			init.Features = features

		case "info":
			info := &pbbstream.Info{}
			if err := (protojson.UnmarshalOptions{DiscardUnknown: true}).Unmarshal(raw, info); err != nil {
				return nil, fmt.Errorf("parsing protocol init info: %w", err)
			}
			init.Info = info

		default:
			return nil, fmt.Errorf("unknown protocol init field %q, expected only \"features\" and \"info\"", key)
		}
	}

	if err := bstream.ValidateProtocolInit(init); err != nil {
		return nil, fmt.Errorf("invalid protocol init: %w", err)
	}

	features := init.GetFeatures()
	if f, ok := features.GetTransport().(*pbbstream.Features_Fd); ok {
		return nil, fmt.Errorf("protocol init declares blocks on fd %d, but this reader never opens an extra fd for the node (only the inline transport is supported)", f.Fd.GetNumber())
	}

	if c := features.GetCompression(); c != pbbstream.Compression_NONE {
		return nil, fmt.Errorf("protocol init declares compression %s, this reader only supports %s", c, pbbstream.Compression_NONE)
	}

	if e := features.GetEncoding(); e != pbbstream.Encoding_BASE64 {
		return nil, fmt.Errorf("protocol init declares encoding %s, this reader only supports %s for now", e, pbbstream.Encoding_BASE64)
	}

	return &Init{Proto: init}, nil
}

var errInitHasNoJSON = errors.New("protocol init has no content, expected at least \"{}\"")

// ParseInitFields is ParseInit on the fields following "FIRE INIT " of a line, the version
// token included.
func ParseInitFields(fields string) (*Init, error) {
	version, rest, _ := bytes.Cut([]byte(fields), []byte(" "))
	if string(version) != ProtocolVersion4 {
		return nil, fmt.Errorf("not a protocol %s init line", ProtocolVersion4)
	}
	if len(bytes.TrimSpace(rest)) == 0 {
		return nil, errInitHasNoJSON
	}

	return ParseInit(string(rest))
}

// DecodeEnvelope decodes the base64 payload of a protocol 4.0 "FIRE BLOCK" line into one buffer
// allocated from envelopeLen, failing before allocating when the payload does not decode to
// exactly that size.
func DecodeEnvelope(envelopeLen int, encoded string) ([]byte, error) {
	if envelopeLen < 0 || envelopeLen > maxEnvelopeLength {
		return nil, fmt.Errorf("envelope_len %d is out of range [0, %d]", envelopeLen, maxEnvelopeLength)
	}

	decodedLen := len(encoded) / 4 * 3
	if padding := len(encoded) - len(strings.TrimRight(encoded, "=")); len(encoded)%4 == 0 && padding <= 2 {
		decodedLen -= padding
	}
	if decodedLen != envelopeLen {
		return nil, fmt.Errorf("decoded payload is %d bytes, envelope_len says %d", decodedLen, envelopeLen)
	}

	envelope := make([]byte, envelopeLen)
	if _, err := base64.StdEncoding.Decode(envelope, []byte(encoded)); err != nil {
		return nil, errDecodeBase64(err.Error())
	}

	return envelope, nil
}
