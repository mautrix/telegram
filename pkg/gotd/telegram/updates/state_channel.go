package updates

import (
	"context"
	"fmt"
	"math/rand/v2"
	"time"

	"github.com/go-faster/errors"
	"go.opentelemetry.io/otel/trace"
	"go.uber.org/zap"

	"go.mau.fi/mautrix-telegram/pkg/gotd/telegram"
	"go.mau.fi/mautrix-telegram/pkg/gotd/tg"
	"go.mau.fi/mautrix-telegram/pkg/gotd/tgerr"
)

type channelUpdate struct {
	update   tg.UpdateClass
	entities entities
	span     trace.SpanContext
}

type channelState struct {
	// Updates from *internalState.
	updates chan channelUpdate
	// Channel to pass diff.OtherUpdates into *internalState.
	out chan<- tracedUpdate

	// Channel internalState.
	pts         *sequenceBox
	idleTimeout *time.Timer
	diffTimeout time.Time

	// Immutable fields.
	channelID  int64
	accessHash int64
	selfID     int64
	diffLim    int
	client     API
	storage    StateStorage
	log        *zap.Logger
	tracer     trace.Tracer
	handler    telegram.UpdateHandler
	onTooLong  func(channelID int64) error
	onEntities func(ctx context.Context, users []tg.UserClass, chats []tg.ChatClass) error

	runCtx context.Context
	stop   context.CancelCauseFunc
}

type channelStateConfig struct {
	Out              chan tracedUpdate
	InitialPts       int
	ChannelID        int64
	AccessHash       int64
	SelfID           int64
	DiffLimit        int
	RawClient        API
	Storage          StateStorage
	Handler          telegram.UpdateHandler
	OnChannelTooLong func(channelID int64) error
	OnEntities       func(ctx context.Context, users []tg.UserClass, chats []tg.ChatClass) error
	Logger           *zap.Logger
	Tracer           trace.Tracer
}

func newChannelState(ctx context.Context, cfg channelStateConfig) *channelState {
	state := &channelState{
		updates: make(chan channelUpdate, 10),
		out:     cfg.Out,

		idleTimeout: time.NewTimer(channelIdleTimeout()),

		channelID:  cfg.ChannelID,
		accessHash: cfg.AccessHash,
		selfID:     cfg.SelfID,
		diffLim:    cfg.DiffLimit,
		client:     cfg.RawClient,
		storage:    cfg.Storage,
		log:        cfg.Logger,
		handler:    cfg.Handler,
		onTooLong:  cfg.OnChannelTooLong,
		onEntities: cfg.OnEntities,
		tracer:     cfg.Tracer,
	}

	state.pts = newSequenceBox(sequenceConfig{
		InitialState: cfg.InitialPts,
		Apply:        state.applyPts,
		Logger:       cfg.Logger.Named("pts"),
		Tracer:       cfg.Tracer,
	})

	state.runCtx, state.stop = context.WithCancelCause(ctx)

	return state
}

var ErrRemoveChannelState = errors.New("remove channel state")

func (s *channelState) isRemoved() bool {
	return errors.Is(context.Cause(s.runCtx), ErrRemoveChannelState)
}

func (s *channelState) Run(ctx context.Context, resync bool) error {
	defer s.stop(nil)
	if resync {
		if err := s.onTooLong(s.channelID); err != nil {
			return fmt.Errorf("%w: failed to resync channel without stored pts: %w", ErrRemoveChannelState, err)
		} else if err = s.storage.SetChannelPts(s.runCtx, s.selfID, s.channelID, s.pts.State()); err != nil {
			s.log.Error("SetChannelPts error", zap.Error(err))
		}
	}
	// Subscribe to channel updates.
	if err := s.getDifference(s.runCtx); err != nil {
		s.log.Error("Failed to subscribe to channel updates", zap.Error(err))
	}

	for {
		select {
		case u := <-s.updates:
			if s.runCtx.Err() != nil {
				continue
			}
			ctx := trace.ContextWithSpanContext(s.runCtx, u.span)
			if err := s.handleUpdate(ctx, u.update, u.entities); err != nil {
				s.log.Error("Handle update error", zap.Error(err))
			}
		case <-s.pts.gapTimeout.C:
			s.log.Debug("Gap timeout")
			s.getDifferenceLogger(s.runCtx)
		case <-s.runCtx.Done():
			if cause := context.Cause(s.runCtx); cause != nil && ctx.Err() == nil {
				return cause
			}
			return s.runCtx.Err()
		case <-s.idleTimeout.C:
			s.log.Debug("Idle timeout")
			s.resetIdleTimer()
			s.getDifferenceLogger(s.runCtx)
		}
	}
}

func (s *channelState) handleUpdate(ctx context.Context, u tg.UpdateClass, ents entities) error {
	ctx, span := s.tracer.Start(ctx, "channelState.handleUpdate")
	defer span.End()

	s.resetIdleTimer()

	if long, ok := u.(*tg.UpdateChannelTooLong); ok {
		return s.handleTooLong(ctx, long)
	}

	channelID, pts, ptsCount, ok, err := tg.IsChannelPtsUpdate(u)
	if err != nil {
		return errors.Wrap(err, "invalid update")
	}

	if !ok {
		return errors.Errorf("expected channel update, got: %T", u)
	}

	if channelID != s.channelID {
		return errors.Errorf("update for wrong channel (channelID: %d)", channelID)
	}

	return s.pts.Handle(ctx, update{
		Value:    u,
		State:    pts,
		Count:    ptsCount,
		Entities: ents,
	})
}

func (s *channelState) handleTooLong(ctx context.Context, long *tg.UpdateChannelTooLong) error {
	ctx, span := s.tracer.Start(ctx, "channelState.handleTooLong")
	defer span.End()

	if _, ok := long.GetPts(); !ok {
		s.log.Warn("Got UpdateChannelTooLong without pts field")
	}

	return s.getDifference(ctx)
}

func (s *channelState) applyPts(ctx context.Context, state int, updates []update) error {
	ctx, span := s.tracer.Start(ctx, "channelState.applyPts")
	defer span.End()

	var (
		converted []tg.UpdateClass
		ents      entities
	)

	for _, update := range updates {
		converted = append(converted, update.Value.(tg.UpdateClass))
		ents.Merge(update.Entities)
	}

	if s.isRemoved() {
		return nil
	}

	if err := s.handler.Handle(ctx, &tg.Updates{
		Updates: converted,
		Users:   ents.Users,
		Chats:   ents.Chats,
	}); err != nil {
		s.log.Error("Handle update error (applyPts)", zap.Error(err))
		return nil
	}

	if err := s.storage.SetChannelPts(ctx, s.selfID, s.channelID, state); err != nil {
		s.log.Error("SetChannelPts error (applyPts)", zap.Error(err))
	}

	return nil
}

func (s *channelState) getDifference(ctx context.Context) error {
	ctx, span := s.tracer.Start(ctx, "channelState.getDifference")
	defer span.End()
	s.pts.gaps.Clear()

	s.log.Debug("Getting difference")

	if now := time.Now(); now.Before(s.diffTimeout) {
		dur := s.diffTimeout.Sub(now)
		s.log.Debug("GetChannelDifference timeout", zap.Duration("duration", dur))
		if err := s.waitIgnoringUpdates(ctx, dur); err != nil {
			return err
		}
	}

	log := s.log.With(zap.Int("pts", s.pts.State()))
	diff, err := retryDifference(ctx, log, nil, isFatalChannelDifferenceError, s.waitIgnoringUpdates, func() (tg.UpdatesChannelDifferenceClass, error) {
		return s.client.UpdatesGetChannelDifference(ctx, &tg.UpdatesGetChannelDifferenceRequest{
			Channel: &tg.InputChannel{
				ChannelID:  s.channelID,
				AccessHash: s.accessHash,
			},
			Filter: &tg.ChannelMessagesFilterEmpty{},
			Pts:    s.pts.State(),
			Limit:  s.diffLim,
		})
	})
	if err != nil {
		if tgerr.Is(err, tg.ErrChannelPrivate) || tgerr.Is(err, tg.ErrChannelInvalid) {
			if err := s.storage.SetChannelPts(ctx, s.selfID, s.channelID, -1); err != nil {
				s.log.Error("SetChannelPts error (clear)", zap.Error(err))
			}
			s.stop(fmt.Errorf("%w: %w", ErrRemoveChannelState, err))
		}
		return errors.Wrap(err, "get channel difference")
	}

	switch diff := diff.(type) {
	case *tg.UpdatesChannelDifference:
		// Other updates of this channel are dispatched directly without the pts gap check, like TDLib
		// process_get_channel_difference_updates. Sending them through internalState would route them back
		// here only after the pts is set to diff.Pts, which would make the gap check drop them as outdated.
		updates := make([]tg.UpdateClass, 0, len(diff.NewMessages)+len(diff.OtherUpdates))
		rest := make([]tg.UpdateClass, 0, len(diff.OtherUpdates))
		var foreign []tg.UpdateClass
		for _, u := range diff.OtherUpdates {
			if _, ok := u.(*tg.UpdateMessageID); ok {
				updates = append(updates, u)
			} else if long, ok := u.(*tg.UpdateChannelTooLong); ok && long.ChannelID == s.channelID {
				// This difference is the recovery itself.
			} else if s.foreignUpdate(u) {
				foreign = append(foreign, u)
			} else {
				rest = append(rest, u)
			}
		}
		updates = append(updates, msgsToUpdates(diff.NewMessages, true)...)
		sortUpdatesByPts(rest)
		updates = append(updates, rest...)

		if len(updates) > 0 {
			if err := s.onEntities(ctx, diff.Users, diff.Chats); err != nil {
				s.log.Error("Handle entities error (getDifference)", zap.Error(err))
			}
			if err := s.handler.Handle(ctx, &tg.Updates{
				Updates: updates,
				Users:   diff.Users,
				Chats:   diff.Chats,
			}); err != nil {
				if !s.isRemoved() {
					return err
				}
				s.log.Warn("Handle error after channel state removal (getDifference)", zap.Error(err))
			}
		}

		if len(foreign) > 0 {
			select {
			case s.out <- tracedUpdate{
				span: trace.SpanContextFromContext(ctx),
				update: &tg.Updates{
					Updates: foreign,
					Users:   diff.Users,
					Chats:   diff.Chats,
				},
			}:
			case <-ctx.Done():
				return ctx.Err()
			}
		}

		if s.isRemoved() {
			if err := s.storage.SetChannelPts(context.WithoutCancel(ctx), s.selfID, s.channelID, diff.Pts); err != nil {
				s.log.Warn("SetChannelPts error (getDifference after remove)", zap.Error(err))
			}
			return nil
		}

		// Don't advance pts if the context is done, so that the next difference re-delivers the updates.
		if err := ctx.Err(); err != nil {
			return errors.Wrap(err, "apply channel difference")
		}

		if err := s.storage.SetChannelPts(ctx, s.selfID, s.channelID, diff.Pts); err != nil {
			s.log.Warn("SetChannelPts error (getDifference)", zap.Error(err))
		}

		s.pts.SetState(diff.Pts, "updates.channelDifference")
		if err := s.pts.resyncPending(ctx); err != nil {
			return errors.Wrap(err, "apply pending")
		}
		if seconds, ok := diff.GetTimeout(); ok {
			s.diffTimeout = time.Now().Add(time.Second * time.Duration(seconds))
		}

		if !diff.Final {
			return s.getDifference(ctx)
		}

		return nil

	case *tg.UpdatesChannelDifferenceEmpty:
		if err := s.storage.SetChannelPts(ctx, s.selfID, s.channelID, diff.Pts); err != nil {
			s.log.Warn("SetChannelPts error (getDifference empty)", zap.Error(err))
		}

		s.pts.SetState(diff.Pts, "updates.channelDifferenceEmpty")
		if seconds, ok := diff.GetTimeout(); ok {
			s.diffTimeout = time.Now().Add(time.Second * time.Duration(seconds))
		}

		return nil

	case *tg.UpdatesChannelDifferenceTooLong:
		if seconds, ok := diff.GetTimeout(); ok {
			s.diffTimeout = time.Now().Add(time.Second * time.Duration(seconds))
		}

		if err := s.onTooLong(s.channelID); err != nil {
			return err
		}

		remotePts, err := getDialogPts(diff.Dialog)
		if err != nil {
			s.log.Warn("UpdatesChannelDifferenceTooLong invalid Dialog", zap.Error(err))
		} else {
			if err := s.storage.SetChannelPts(ctx, s.selfID, s.channelID, remotePts); err != nil {
				s.log.Warn("SetChannelPts error (getDifference too long)", zap.Error(err))
			}

			s.pts.SetState(remotePts, "updates.channelDifferenceTooLong dialog new pts")
		}

		return nil

	default:
		return errors.Errorf("unexpected channel diff type: %T", diff)
	}
}

func (s *channelState) waitIgnoringUpdates(ctx context.Context, dur time.Duration) error {
	afterC := time.After(dur)
	for {
		select {
		case <-afterC:
			return nil
		case _, ok := <-s.updates:
			if !ok {
				continue
			}

			// Ignoring updates to prevent *internalState worker from blocking.
			// All ignored updates should be restored by future getChannelDifference call.
			// At least I hope so...
			s.log.Debug("Ignoring update due to getChannelDifference timeout") // , zap.Any("update", u.update))
		case <-ctx.Done():
			return ctx.Err()
		}
	}
}

// foreignUpdate reports whether u belongs to a sequence other than this channel's pts.
func (s *channelState) foreignUpdate(u tg.UpdateClass) bool {
	if channelID, _, _, ok, _ := tg.IsChannelPtsUpdate(u); ok {
		return channelID != s.channelID
	}
	if _, _, ok := tg.IsPtsUpdate(u); ok {
		return true
	}
	if _, ok := tg.IsQtsUpdate(u); ok {
		return true
	}
	return false
}

func (s *channelState) getDifferenceLogger(ctx context.Context) {
	if err := s.getDifference(ctx); errors.Is(err, context.Canceled) {
		s.log.Warn("get channel difference error", zap.Error(err))
	} else if err != nil {
		s.log.Error("get channel difference error", zap.Error(err))
	}
}

func (s *channelState) resetIdleTimer() {
	if len(s.idleTimeout.C) > 0 {
		<-s.idleTimeout.C
	}

	_ = s.idleTimeout.Reset(channelIdleTimeout())
}

func channelIdleTimeout() time.Duration {
	return idleTimeout/2 + rand.N(idleTimeout)
}
