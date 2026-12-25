package supervisor

import (
	"context"
	"time"

	"github.com/actions/scaleset"
	"github.com/actions/scaleset/listener"
)

// promptSession polls with the scale set's capacity. A change of it ends the open
// long poll (advertise) and starts one with the new value, so GitHub hears of it
// now and not when the poll returns, up to 50 s later. A message GitHub sent into
// the poll that ended is not lost: it stays until it is deleted, and comes with
// the next poll. A poll GitHub throttled is left to wait out its Retry-After.
type promptSession struct {
	listener.Client
	st *scaleSet
}

func (p promptSession) GetMessage(ctx context.Context, lastMessageID, _ int) (*scaleset.RunnerScaleSetMessage, error) {
	set := func(end context.CancelFunc) (capacity int) {
		p.st.mu.Lock()
		defer p.st.mu.Unlock()
		p.st.endPoll = end
		return p.st.advertised
	}
	for {
		poll, end := context.WithCancel(ctx)
		capacity := set(end)
		msg, err := p.Client.GetMessage(scaleset.WithRequestRetry(poll, func(c *scaleset.RetryConfig) {
			decide := c.OnRateLimit
			if decide == nil {
				decide = scaleset.DefaultOnRateLimit
			}
			c.OnRateLimit = func(ctx context.Context, rl *scaleset.RateLimitError) (time.Duration, bool) {
				set(nil)
				return decide(ctx, rl)
			}
		}), lastMessageID, capacity)
		ended := poll.Err() != nil && ctx.Err() == nil
		end()
		if err == nil || !ended {
			return msg, err
		}
	}
}
