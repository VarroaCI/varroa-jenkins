package bus

import (
	"time"

	"github.com/nats-io/nats.go"
)

// noResponderStatus is the status header of the message that the server sends
// when a request has no subscriber.
const noResponderStatus = "503"

// RequestAsync publishes a request and returns with no wait for its answer. The
// publish is complete when it returns, so a later message of this connection
// follows it. done runs one time in another goroutine with the answer, or with
// an error: IsNoResponder tells that nobody got the request, and
// nats.ErrTimeout ends the wait. When RequestAsync returns an error, nothing
// was sent, and done never runs.
func (c *Conn) RequestAsync(subject string, data []byte, timeout time.Duration, done func([]byte, error)) error {
	inbox := c.nc.NewInbox()
	sub, err := c.nc.SubscribeSync(inbox)
	if err != nil {
		return err
	}
	if err := c.nc.PublishRequest(subject, inbox, data); err != nil {
		_ = sub.Unsubscribe()
		return err
	}
	go func() {
		defer func() { _ = sub.Unsubscribe() }()
		msg, err := sub.NextMsg(timeout)
		switch {
		case err != nil:
			done(nil, err)
		case len(msg.Data) == 0 && msg.Header.Get("Status") == noResponderStatus:
			done(nil, nats.ErrNoResponders)
		default:
			done(msg.Data, nil)
		}
	}()
	return nil
}
