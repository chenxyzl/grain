package message

import "google.golang.org/protobuf/proto"

var _ proto.Message = (*LocalProtoWrapper)(nil)

type LocalProtoWrapper struct{ proto.Message }

// BroadcastPublishProtoWrapper publish local msg to event_stream
type BroadcastPublishProtoWrapper LocalProtoWrapper
