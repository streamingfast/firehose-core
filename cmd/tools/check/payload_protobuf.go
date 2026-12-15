//go:build !amd64 && !arm64

package check

import (
	"errors"

	"google.golang.org/protobuf/reflect/protoreflect"
)

// hyperpb does not build here, every type is decoded with the protobuf runtime.
type fastPayloadType = struct{}

func compileFastPayloadType(protoreflect.MessageDescriptor) (fastPayloadType, error) {
	return fastPayloadType{}, errors.New("hyperpb is only available on amd64 and arm64")
}

type fastPayloadDecoder struct{}

func (d *fastPayloadDecoder) decode(fastPayloadType, []byte) error {
	return errors.New("no fast decoder on this platform")
}
