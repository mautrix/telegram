package pool

import (
	"sync"
	"time"

	"github.com/cenkalti/backoff/v4"
)

type DialBackoff struct {
	mu    sync.Mutex
	b     backoff.BackOff
	until time.Time
}

func NewDialBackoff(b backoff.BackOff) *DialBackoff {
	if b == nil {
		eb := backoff.NewExponentialBackOff()
		eb.InitialInterval = 100 * time.Millisecond
		eb.MaxInterval = time.Minute
		eb.MaxElapsedTime = 0
		b = eb
	}
	b.Reset()
	return &DialBackoff{b: b}
}

func (d *DialBackoff) delay() time.Duration {
	d.mu.Lock()
	defer d.mu.Unlock()
	return max(time.Until(d.until), 0)
}

func (d *DialBackoff) failed() time.Duration {
	d.mu.Lock()
	defer d.mu.Unlock()
	now := time.Now()
	if now.Before(d.until) {
		return d.until.Sub(now)
	}
	next := d.b.NextBackOff()
	if next == backoff.Stop {
		next = time.Minute
	}
	d.until = now.Add(next)
	return next
}

func (d *DialBackoff) reset() {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.b.Reset()
	d.until = time.Time{}
}
