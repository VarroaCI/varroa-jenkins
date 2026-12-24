package mitev1

import (
	"encoding/json"
	"fmt"

	"google.golang.org/grpc"
)

// ServerCodec gives a gRPC server the codec of the mite protocol. Each server
// that serves the Mite service needs it. MiteClient sets the same codec on each
// of its calls.
func ServerCodec() grpc.ServerOption {
	return grpc.ForceServerCodec(&jsonCodec{})
}

// jsonCodec encodes the messages of this package as JSON. They are plain
// structs and not protobuf messages, so the default codec of gRPC refuses them.
// Never register this codec. A registration applies to each gRPC client of the
// process, and an OTLP collector reads only protobuf.
type jsonCodec struct{}

func (c *jsonCodec) Marshal(v interface{}) ([]byte, error) {
	data, err := json.Marshal(v)
	if err != nil {
		return nil, fmt.Errorf("json codec marshal: %w", err)
	}
	return data, nil
}

func (c *jsonCodec) Unmarshal(data []byte, v interface{}) error {
	return json.Unmarshal(data, v)
}

// Name returns the content subtype of each call. Do not change the value: a
// gateway of an earlier release finds its JSON codec by it.
func (c *jsonCodec) Name() string {
	return "proto"
}
