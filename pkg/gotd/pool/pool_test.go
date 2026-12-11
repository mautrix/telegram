package pool

import (
	"context"
	"sync/atomic"
	"testing"
	"time"

	"github.com/cenkalti/backoff/v4"
	"github.com/go-faster/errors"

	"github.com/stretchr/testify/require"

	"go.mau.fi/mautrix-telegram/pkg/gotd/bin"
	"go.mau.fi/mautrix-telegram/pkg/gotd/tdsync"
)

type mockConn struct {
	ready      *tdsync.Ready
	readyOnRun bool
}

func (mockConn) Ping(ctx context.Context) error {
	return errors.New("not implemented")
}

func newMockConn(readyOnRun bool) mockConn {
	return mockConn{
		ready:      tdsync.NewReady(),
		readyOnRun: readyOnRun,
	}
}

func (m mockConn) Run(ctx context.Context) error {
	if m.readyOnRun {
		m.ready.Signal()
	}

	<-ctx.Done()
	return ctx.Err()
}

func (m mockConn) Invoke(ctx context.Context, input bin.Encoder, output bin.Decoder) error {
	return nil
}

func (m mockConn) Ready() <-chan struct{} {
	return m.ready.Ready()
}

func TestDC_acquire(t *testing.T) {
	t.Run("AcquireRelease", func(t *testing.T) {
		a := require.New(t)
		ctx := context.Background()

		created := 0
		p := NewDC(ctx, 2, func() Conn {
			created++
			return newMockConn(true)
		}, DCOptions{
			MaxOpenConnections: 1,
		})
		defer func() {
			a.NoError(p.Close())
		}()

		c, err := p.acquire(ctx)
		a.NoError(err)
		a.NotNil(c)
		a.Equal(1, created, "Pool must create new connection")

		p.release(c)

		_, err = p.acquire(ctx)
		a.NoError(err)
		a.Equal(1, created, "Pool must re-use connection")

		p.release(c)
	})
	t.Run("CancelWhileWait", func(t *testing.T) {
		a := require.New(t)
		ctx := context.Background()

		created := 0
		p := NewDC(ctx, 2, func() Conn {
			created++
			return newMockConn(true)
		}, DCOptions{
			MaxOpenConnections: 1,
		})
		defer func() {
			a.NoError(p.Close())
		}()

		c, err := p.acquire(ctx)
		a.NoError(err)
		a.NotNil(c)
		a.Equal(1, created, "Pool must create new connection")

		canceledCtx, cancel := context.WithCancel(ctx)
		cancel()
		c2, err := p.acquire(canceledCtx)
		a.ErrorIs(err, context.Canceled)
		a.Nil(c2)
		a.Empty(p.freeReq.m)
	})
	t.Run("Dead", func(t *testing.T) {
		a := require.New(t)
		ctx := context.Background()

		created := 0
		p := NewDC(ctx, 2, func() Conn {
			created++
			return newMockConn(true)
		}, DCOptions{
			MaxOpenConnections: 1,
		})
		defer func() {
			a.NoError(p.Close())
		}()

		c, err := p.acquire(ctx)
		a.NoError(err)
		a.NotNil(c)
		a.Equal(1, created, "Pool must create new connection")

		p.release(c)
		c.dead.Signal()

		_, err = p.acquire(ctx)
		a.NoError(err)
		a.Equal(2, created, "Pool must not re-use dead connection")
	})
	t.Run("CancelWhileCreate", func(t *testing.T) {
		a := require.New(t)
		ctx := context.Background()

		created := 0
		p := NewDC(ctx, 2, func() Conn {
			created++
			return newMockConn(false)
		}, DCOptions{
			MaxOpenConnections: 1,
		})
		defer func() {
			a.NoError(p.Close())
		}()

		canceledCtx, cancel := context.WithCancel(ctx)
		cancel()
		c, err := p.acquire(canceledCtx)
		a.ErrorIs(err, context.Canceled)
		a.Nil(c)
	})
	t.Run("BackoffAfterDialFailure", func(t *testing.T) {
		a := require.New(t)
		ctx := context.Background()

		var created, failing atomic.Int64
		failing.Store(1)
		dialBackoff := NewDialBackoff(backoff.NewConstantBackOff(200 * time.Millisecond))
		newPool := func() *DC {
			return NewDC(ctx, 2, func() Conn {
				created.Add(1)
				if failing.Load() == 1 {
					return failingConn{ready: tdsync.NewReady()}
				}
				return newMockConn(true)
			}, DCOptions{
				MaxOpenConnections: 1,
				DialBackoff:        dialBackoff,
			})
		}

		p := newPool()
		timeoutCtx, cancel := context.WithTimeout(ctx, time.Second)
		defer cancel()
		_, err := p.acquire(timeoutCtx)
		a.ErrorIs(err, context.DeadlineExceeded)
		a.LessOrEqual(created.Load(), int64(6), "Pool must back off after failed connections")
		a.NoError(p.Close())
		dialBackoff.reset()
		dialBackoff.failed()

		p = newPool()
		defer func() {
			a.NoError(p.Close())
		}()
		before := created.Load()
		shortCtx, cancelShort := context.WithTimeout(ctx, 50*time.Millisecond)
		defer cancelShort()
		_, err = p.acquire(shortCtx)
		a.ErrorIs(err, context.DeadlineExceeded)
		a.Equal(before, created.Load(), "New pool for the same DC must share the backoff")

		failing.Store(0)
		c, err := p.acquire(ctx)
		a.NoError(err)
		a.NotNil(c)
		a.Zero(dialBackoff.delay())
	})
}

type failingConn struct {
	ready *tdsync.Ready
}

func (failingConn) Run(ctx context.Context) error {
	return errors.New("dial failed")
}

func (failingConn) Invoke(ctx context.Context, input bin.Encoder, output bin.Decoder) error {
	return errors.New("not connected")
}

func (failingConn) Ping(ctx context.Context) error {
	return errors.New("not connected")
}

func (f failingConn) Ready() <-chan struct{} {
	return f.ready.Ready()
}
