//go:build amd64 || arm64

package check

import (
	"fmt"

	"buf.build/go/hyperpb"
	"google.golang.org/protobuf/reflect/protoreflect"
)

// hyperpb compiles a parser from the descriptor and parses into an arena that is reused
// from one block to the next. On Ethereum blocks, it decodes 1.5x to 2.5x faster than
// generated code. It only builds on amd64 and arm64, see payload_protobuf.go for the others.
//
// Parsing does not alias the payload (hyperpb.WithAllowAlias): its UTF-8 check then reads
// past the end of the slice, which checkptr (on with -race) aborts on.
type fastPayloadType = *hyperpb.MessageType

// compileFastPayloadType turns hyperpb's panic on a schema exceeding its limits into an
// error, the type is then decoded with the protobuf runtime.
func compileFastPayloadType(descriptor protoreflect.MessageDescriptor) (compiled fastPayloadType, err error) {
	defer func() {
		if r := recover(); r != nil {
			err = fmt.Errorf("hyperpb cannot compile %s: %v", descriptor.FullName(), r)
		}
	}()

	return hyperpb.CompileMessageDescriptor(descriptor), nil
}

type fastPayloadDecoder struct {
	shared hyperpb.Shared
}

func (d *fastPayloadDecoder) decode(messageType fastPayloadType, data []byte) error {
	defer d.shared.Free()

	return d.shared.NewMessage(messageType).Unmarshal(data)
}
