package substrate

import (
	"fmt"

	"google.golang.org/grpc/mem"
	"google.golang.org/protobuf/proto"
)

// protoCodec encodes a gRPC message as protobuf. The client forces it, so its
// calls do not read the codec registry of the process. Do not register this
// codec: a registration applies to each gRPC client of the process.
type protoCodec struct{}

// Name returns the content subtype that the server reads.
func (protoCodec) Name() string { return "proto" }

// Marshal encodes one message.
func (protoCodec) Marshal(v any) (mem.BufferSlice, error) {
	msg, ok := v.(proto.Message)
	if !ok {
		return nil, fmt.Errorf("substrate: cannot marshal %T: not a protobuf message", v)
	}
	b, err := proto.Marshal(msg)
	if err != nil {
		return nil, err
	}
	return mem.BufferSlice{mem.SliceBuffer(b)}, nil
}

// Unmarshal decodes one message.
func (protoCodec) Unmarshal(data mem.BufferSlice, v any) error {
	msg, ok := v.(proto.Message)
	if !ok {
		return fmt.Errorf("substrate: cannot unmarshal into %T: not a protobuf message", v)
	}
	return proto.Unmarshal(data.Materialize(), msg)
}
