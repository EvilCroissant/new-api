package helper

import (
	"context"
	"errors"
	"sync"
	"time"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/constant"
	"github.com/gin-gonic/gin"
)

var ErrStreamDrainTimeout = errors.New("upstream usage collection timed out")

// RelayClientContext identifies connection cancellation independently of a
// gateway reply check canceling the current attempt.
func RelayClientContext(c *gin.Context) context.Context {
	if ctx, ok := common.GetContextKeyType[context.Context](c, constant.ContextKeyRelayClientContext); ok {
		return ctx
	}
	return c.Request.Context()
}

func StreamDrainTimeout() time.Duration {
	seconds := max(constant.StreamDrainTimeout, 0)
	if constant.StreamingTimeout > 0 {
		seconds = min(seconds, constant.StreamingTimeout)
	}
	if int64(seconds) > int64((1<<63-1)/int64(time.Second)) {
		return time.Duration(1<<63 - 1)
	}
	return time.Duration(seconds) * time.Second
}

// NewStreamUpstreamContext owns exactly one HTTP attempt. Closing its body
// releases this context without canceling the incoming request used by retries.
// Client cancellation starts a bounded drain timer that covers both waiting for
// response headers and reading the current response body.
// Gateway cancellation and provider deadlines still end the attempt immediately.
func NewStreamUpstreamContext(client, attempt, upstream context.Context) (context.Context, context.CancelFunc) {
	parent := context.WithoutCancel(upstream)
	releaseDeadline := func() {}
	if deadline, ok := upstream.Deadline(); ok {
		parent, releaseDeadline = context.WithDeadline(parent, deadline)
	}
	ctx, cancel := context.WithCancelCause(parent)
	budget := StreamDrainTimeout()
	var mu sync.Mutex
	var timer *time.Timer
	closed := false
	onCancellation := func() {
		if client.Err() == nil {
			cause := context.Cause(attempt)
			if cause == nil {
				cause = context.Cause(upstream)
			}
			cancel(cause)
			return
		}
		mu.Lock()
		defer mu.Unlock()
		if closed {
			return
		}
		if budget == 0 {
			cancel(context.Canceled)
			return
		}
		if timer == nil {
			timer = time.AfterFunc(budget, func() { cancel(ErrStreamDrainTimeout) })
		}
	}
	stopAttempt := context.AfterFunc(attempt, onCancellation)
	stopUpstream := context.AfterFunc(upstream, onCancellation)
	return ctx, func() {
		stopAttempt()
		stopUpstream()
		mu.Lock()
		closed = true
		if timer != nil {
			timer.Stop()
		}
		mu.Unlock()
		cancel(context.Canceled)
		releaseDeadline()
	}
}
