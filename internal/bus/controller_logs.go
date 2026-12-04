package bus

// ControllerLogMaxTail is the most lines that one controllers.logs read asks for.
const ControllerLogMaxTail = 500

// ControllerLogReadBytes bounds the bytes that the operator reads from the
// kubelet for one controllers.logs request.
const ControllerLogReadBytes = 2 << 20

// ControllerLogReplyBytes bounds the log bytes of one controllers.logs reply.
// The reply carries them as base64, so the encoded reply stays under
// ListPageBudget and the NATS max_payload.
const ControllerLogReplyBytes = 600 << 10

// ControllersLogsRequest is the payload for operator.<cluster>.controllers.logs.
// Container is jenkins or mite. Tail is 1 to ControllerLogMaxTail. Previous
// reads the previous jenkins container and takes no SinceTime. SinceTime is an
// RFC 3339 time; the read starts at its second.
type ControllersLogsRequest struct {
	Namespace string `json:"namespace"`
	Name      string `json:"name"`
	Container string `json:"container"`
	Tail      int64  `json:"tail"`
	Previous  bool   `json:"previous,omitempty"`
	SinceTime string `json:"sinceTime,omitempty"`
}

// ControllersLogsResponse is the reply for operator.<cluster>.controllers.logs.
// Log holds whole log lines with their kubelet time prefix, at most
// ControllerLogReplyBytes, newest lines kept. A container with no previous
// instance answers an empty Log. Code and Error are set on a failed read.
type ControllersLogsResponse struct {
	Log   []byte `json:"log,omitempty"`
	Error string `json:"error,omitempty"`
	Code  string `json:"code,omitempty"`
}
