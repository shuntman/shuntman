package supervisor

import (
	"context"

	"github.com/actions/scaleset"
	"github.com/actions/scaleset/listener"
)

// promptSession ends the open long poll when the project's capacity changes and
// polls again with the new one, so GitHub hears of it now and not when the poll
// returns, up to 50 s later. A message GitHub sent into the poll that ended is
// not lost: it stays until it is deleted, and comes with the next poll.
type promptSession struct {
	listener.Client
	pr *project
}

func (p promptSession) GetMessage(ctx context.Context, lastMessageID, _ int) (*scaleset.RunnerScaleSetMessage, error) {
	for {
		select {
		case <-p.pr.changed: // the capacity read next has it
		default:
		}
		p.pr.mu.Lock()
		capacity := p.pr.advertised
		p.pr.mu.Unlock()
		poll, end := context.WithCancel(ctx)
		go func() {
			select {
			case <-p.pr.changed:
				end()
			case <-poll.Done():
			}
		}()
		msg, err := p.Client.GetMessage(poll, lastMessageID, capacity)
		ended := poll.Err() != nil && ctx.Err() == nil
		end()
		if err == nil || !ended {
			return msg, err
		}
	}
}
