package updates

import (
	"context"
	"fmt"
	"sync"
	"sync/atomic"
	"time"

	"github.com/go-faster/errors"
	"go.opentelemetry.io/otel/trace"
	"go.uber.org/zap"
	"golang.org/x/sync/errgroup"

	"go.mau.fi/mautrix-telegram/pkg/gotd/telegram"
	"go.mau.fi/mautrix-telegram/pkg/gotd/telegram/auth"
	"go.mau.fi/mautrix-telegram/pkg/gotd/tg"
	"go.mau.fi/mautrix-telegram/pkg/gotd/tgerr"
)

var _ telegram.UpdateHandler = (*Manager)(nil)

// Manager deals with gaps.
//
// Important:
// Updates produced by this manager may contain
// negative Pts/Qts/Seq values in tg.UpdateClass/tg.UpdatesClass
// (does not affects to the tg.MessageClass).
//
// This is because telegram server does not return these sequences
// for getDifference/getChannelDifference results.
// You SHOULD NOT use them in update handlers at all.
type Manager struct {
	state          *internalState
	mux            sync.Mutex
	simBindWaiting bool
	pendingUpdates []tg.UpdatesClass

	// immutable:

	cfg    Config
	lg     *zap.Logger
	tracer trace.Tracer
}

// New creates new manager.
func New(cfg Config) *Manager {
	cfg.setDefaults()
	return &Manager{
		cfg:    cfg,
		lg:     cfg.Logger,
		tracer: cfg.TracerProvider.Tracer(""),
	}
}

func adjustStateForPendingUpdates(state *State, pending []tg.UpdatesClass) bool {
	changed := false
	lowerPts := func(pts, ptsCount int) {
		if pts > ptsCount && pts-ptsCount < state.Pts {
			state.Pts = pts - ptsCount
			changed = true
		}
	}
	lowerQts := func(qts int) {
		if qts > 1 && qts-1 < state.Qts {
			state.Qts = qts - 1
			changed = true
		}
	}
	inspectList := func(list []tg.UpdateClass) {
		for _, upd := range list {
			if pts, ptsCount, ok := tg.IsPtsUpdate(upd); ok {
				lowerPts(pts, ptsCount)
			}
			if qts, ok := tg.IsQtsUpdate(upd); ok {
				lowerQts(qts)
			}
		}
	}
	for _, u := range pending {
		switch u := u.(type) {
		case *tg.UpdateShort:
			inspectList([]tg.UpdateClass{u.Update})
		case *tg.UpdateShortMessage:
			lowerPts(u.Pts, u.PtsCount)
		case *tg.UpdateShortChatMessage:
			lowerPts(u.Pts, u.PtsCount)
		case *tg.UpdateShortSentMessage:
			lowerPts(u.Pts, u.PtsCount)
		case *tg.Updates:
			inspectList(u.Updates)
		case *tg.UpdatesCombined:
			inspectList(u.Updates)
		}
	}
	return changed
}

func splitSimBindUpdates(u tg.UpdatesClass) (simBind []tg.UpdateClass, rest tg.UpdatesClass) {
	switch u := u.(type) {
	case *tg.UpdateShort:
		if sb, ok := u.Update.(*tg.UpdateSimBindState); ok {
			return []tg.UpdateClass{sb}, nil
		}
		return nil, u
	case *tg.Updates:
		var other []tg.UpdateClass
		for _, upd := range u.Updates {
			if sb, ok := upd.(*tg.UpdateSimBindState); ok {
				simBind = append(simBind, sb)
			} else {
				other = append(other, upd)
			}
		}
		if len(simBind) == 0 {
			return nil, u
		}
		if len(other) == 0 {
			return simBind, nil
		}
		cp := *u
		cp.Updates = other
		return simBind, &cp
	case *tg.UpdatesCombined:
		var other []tg.UpdateClass
		for _, upd := range u.Updates {
			if sb, ok := upd.(*tg.UpdateSimBindState); ok {
				simBind = append(simBind, sb)
			} else {
				other = append(other, upd)
			}
		}
		if len(simBind) == 0 {
			return nil, u
		}
		if len(other) == 0 {
			return simBind, nil
		}
		cp := *u
		cp.Updates = other
		return simBind, &cp
	default:
		return nil, u
	}
}

// Handle handles updates.
//
// Important:
// If Run method not called, all updates will be passed
// to the provided handler as-is without any order verification
// or short updates transformation.
func (m *Manager) Handle(ctx context.Context, u tg.UpdatesClass) error {
	ctx, span := m.tracer.Start(ctx, "updates.Manager.Handle")
	defer span.End()

	m.mux.Lock()
	state := m.state
	simBindWaiting := m.simBindWaiting
	var simBind []tg.UpdateClass
	if state == nil && simBindWaiting {
		var rest tg.UpdatesClass
		simBind, rest = splitSimBindUpdates(u)
		if rest != nil && len(m.pendingUpdates) < 100 {
			m.pendingUpdates = append(m.pendingUpdates, rest)
		}
	}
	m.mux.Unlock()

	if state == nil {
		if simBindWaiting {
			if len(simBind) == 0 {
				return nil
			}
			return m.cfg.Handler.Handle(ctx, &tg.Updates{Updates: simBind})
		}
		m.lg.Debug("Handle (no internalState)")
		var err error
		switch u := u.(type) {
		case *tg.Updates:
			err = m.cfg.OnEntities(ctx, u.Users, u.Chats)
		case *tg.UpdatesCombined:
			err = m.cfg.OnEntities(ctx, u.Users, u.Chats)
		}
		if err != nil {
			m.lg.Error("Handle entities error", zap.Error(err))
		}
		return m.cfg.Handler.Handle(ctx, u)
	}

	return state.Push(ctx, u)
}

type AuthOptions struct {
	IsBot   bool
	Forget  bool
	OnStart func(ctx context.Context)
}

type PtsAccessHashTuple struct {
	Pts        int
	AccessHash int64
}

func (m *Manager) checkParticipant(ctx context.Context, api API, userID, channelID, hash int64) (isMember bool, floodWait time.Duration, err error) {
	lg := m.lg.With(zap.Int64("channel_id", channelID))
	lg.Info("Ensuring user is still in channel")
	pcp, err := api.ChannelsGetParticipant(ctx, &tg.ChannelsGetParticipantRequest{
		Channel: &tg.InputChannel{
			ChannelID:  channelID,
			AccessHash: hash,
		},
		Participant: &tg.InputPeerSelf{},
	})
	if err != nil {
		if tgerr.Is(err, tg.ErrChannelInvalid, tg.ErrChannelPrivate, tg.ErrUserNotParticipant) {
			lg.Warn("Removing update state for channel after error", zap.Error(err))
		} else if wait, ok := tgerr.AsFloodWait(err); ok {
			lg.Warn("Flood wait checking channel membership", zap.Duration("wait", wait))
			return true, wait + time.Second, nil
		} else if ctx.Err() != nil {
			return true, 0, nil
		} else {
			lg.Error("channels.getParticipant failed", zap.Error(err))
			// TODO fatal error?
			return true, 0, nil
		}
	} else {
		switch participant := pcp.Participant.(type) {
		case *tg.ChannelParticipantLeft:
			lg.Warn("Removing update state for channel as user has left")
		case *tg.ChannelParticipantBanned:
			if !participant.Left && !participant.BannedRights.ViewMessages {
				lg.Debug("Membership confirmed (restricted)", zap.Any("participant", participant))
				return true, 0, nil
			}
			lg.Warn("Removing update state for channel as user is left or banned")
		default:
			lg.Debug("Membership confirmed", zap.Any("participant", pcp.Participant))
			return true, 0, nil
		}
	}

	if err := m.cfg.Storage.SetChannelPts(ctx, userID, channelID, -1); err != nil {
		return false, 0, fmt.Errorf("failed to clear pts: %w", err)
	} else if err = m.cfg.OnNotChannelMember(ctx, channelID); err != nil {
		return false, 0, fmt.Errorf("OnNotChannelMember callback failed: %w", err)
	}
	return false, 0, nil
}

// Run notifies manager about user authentication on the telegram server.
//
// If forget is true, local internalState (if exist) will be overwritten
// with remote internalState.
func (m *Manager) Run(ctx context.Context, api API, userID int64, opt AuthOptions) error {
	lg := m.lg.With(
		zap.Int64("user_id", userID),
		zap.Bool("is_bot", opt.IsBot),
		zap.Bool("forget", opt.Forget),
	)
	lg.Debug("Starting update manager")
	defer lg.Debug("Update manager exiting")

	wg, ctx := errgroup.WithContext(ctx)

	var st *internalState
	var pendingUpdates []tg.UpdatesClass
	if err := func() error {
		m.mux.Lock()
		defer m.mux.Unlock()

		if m.state != nil {
			return errors.Errorf("already authorized (userID: %d)", m.state.selfID)
		}

		state, err := m.loadState(ctx, api, userID, opt.Forget)
		if err != nil {
			m.pendingUpdates = nil
			return errors.Wrap(err, "load internalState")
		}
		channels := make(map[int64]PtsAccessHashTuple)
		var leftChannels []int64
		if err := m.cfg.Storage.ForEachChannels(ctx, userID, func(ctx context.Context, channelID int64, pts int) error {
			if pts == -1 {
				leftChannels = append(leftChannels, channelID)
				return nil
			}
			hash, found, err := m.cfg.AccessHasher.GetChannelAccessHash(ctx, userID, channelID)
			if err != nil {
				return errors.Wrap(err, "get channel access hash")
			} else if found {
				channels[channelID] = PtsAccessHashTuple{Pts: pts, AccessHash: hash}
			}
			return nil
		}); err != nil {
			return err
		}

		var leftChannelsLock sync.Mutex
		var serialCheckLock sync.Mutex
		var floodWaitUntil time.Time
		var totalFloodWait time.Duration
		var floodWaited atomic.Bool
		const maxFloodWait = 10 * time.Second
		const maxTotalFloodWait = 30 * time.Second
		checkGroup, checkCtx := errgroup.WithContext(ctx)
		checkGroup.SetLimit(4)
		for channelID, tuple := range channels {
			if checkCtx.Err() != nil {
				break
			}
			checkGroup.Go(func() error {
				locked := false
				defer func() {
					if locked {
						serialCheckLock.Unlock()
					}
				}()
				if floodWaited.Load() {
					serialCheckLock.Lock()
					locked = true
				}
				var isMember bool
				var err error
				for attempt := 0; attempt < 2; attempt++ {
					if checkCtx.Err() != nil {
						return nil
					}
					if locked {
						if d := time.Until(floodWaitUntil); d > 0 {
							timer := time.NewTimer(d)
							select {
							case <-timer.C:
							case <-checkCtx.Done():
								timer.Stop()
								return nil
							}
						}
					}
					var wait time.Duration
					isMember, wait, err = m.checkParticipant(checkCtx, api, userID, channelID, tuple.AccessHash)
					if err != nil || wait == 0 {
						break
					}
					until := time.Now().Add(wait)
					if !locked {
						serialCheckLock.Lock()
						locked = true
					}
					if floodWaited.CompareAndSwap(false, true) {
						lg.Warn("Flood wait checking channel membership, reducing concurrency to 1", zap.Duration("wait", wait))
					}
					if wait > maxFloodWait {
						break
					}
					now := time.Now()
					extra := until.Sub(floodWaitUntil)
					if floodWaitUntil.IsZero() || now.After(floodWaitUntil) {
						extra = until.Sub(now)
					}
					if extra > 0 {
						if totalFloodWait+extra > maxTotalFloodWait {
							break
						}
						totalFloodWait += extra
						floodWaitUntil = until
					} else if totalFloodWait >= maxTotalFloodWait {
						break
					}
				}
				if locked {
					serialCheckLock.Unlock()
					locked = false
				}
				if err != nil {
					return fmt.Errorf("failed to check if user is participant in channel %d: %w", channelID, err)
				} else if !isMember {
					leftChannelsLock.Lock()
					leftChannels = append(leftChannels, channelID)
					leftChannelsLock.Unlock()
				}
				return nil
			})
		}
		if err := checkGroup.Wait(); err != nil {
			return err
		}
		for _, channelID := range leftChannels {
			delete(channels, channelID)
		}

		diffLim := diffLimitUser
		if opt.IsBot {
			diffLim = diffLimitBot
		}

		pendingUpdates = m.pendingUpdates
		m.pendingUpdates = nil
		if adjustStateForPendingUpdates(&state, pendingUpdates) {
			if err := m.cfg.Storage.SetState(ctx, userID, state); err != nil {
				return err
			}
		}

		m.state = newState(ctx, stateConfig{
			State:            state,
			Channels:         channels,
			LeftChannels:     leftChannels,
			RawClient:        api,
			Tracer:           m.tracer,
			Logger:           m.cfg.Logger,
			Handler:          m.cfg.Handler,
			OnChannelTooLong: m.cfg.OnChannelTooLong,
			OnDiffStuck:      m.cfg.OnDifferenceStuck,
			OnDiffTooLong:    m.cfg.OnDiffTooLong,
			OnEntities:       m.cfg.OnEntities,
			Storage:          m.cfg.Storage,
			Hasher:           m.cfg.AccessHasher,
			SelfID:           userID,
			DiffLimit:        diffLim,
			WorkGroup:        wg,
		})
		st = m.state

		return nil
	}(); err != nil {
		return errors.Wrap(err, "setup")
	}
	if opt.OnStart != nil {
		opt.OnStart(ctx)
	}
	wg.Go(func() error {
		return st.Run(ctx)
	})
	for _, u := range pendingUpdates {
		if err := st.Push(ctx, u); err != nil {
			break
		}
	}
	lg.Debug("Waiting for manager workgroup to exit")
	return wg.Wait()
}

func (m *Manager) RemoveChannel(channelID int64, reason error) {
	if m == nil {
		return
	}
	m.state.RemoveChannel(channelID, reason)
}

func (m *Manager) loadState(ctx context.Context, api API, userID int64, forget bool) (State, error) {
onNotFound:
	var state State
	if forget {
		retryDelay := 5 * time.Second
		for {
			remote, err := api.UpdatesGetState(ctx)
			if err == nil {
				state = state.fromRemote(remote)
				if err := m.cfg.Storage.SetState(ctx, userID, state); err != nil {
					return State{}, err
				}
				return state, nil
			}
			if !auth.IsSimBindRequired(err) {
				return State{}, errors.Wrap(err, "get remote internalState")
			}
			m.lg.Warn("Waiting to load update state while SIM binding is required",
				zap.Error(err),
				zap.Duration("retry_in", retryDelay),
			)
			timer := time.NewTimer(retryDelay)
			retryDelay = min(retryDelay*2, time.Minute)
			m.simBindWaiting = true
			m.mux.Unlock()
			select {
			case <-timer.C:
			case <-ctx.Done():
				timer.Stop()
			}
			m.mux.Lock()
			m.simBindWaiting = false
			if ctx.Err() != nil {
				return State{}, errors.Wrap(ctx.Err(), "get remote internalState")
			}
			if m.state != nil {
				return State{}, errors.Errorf("already authorized (userID: %d)", m.state.selfID)
			}
		}
	}

	state, found, err := m.cfg.Storage.GetState(ctx, userID)
	if err != nil {
		return State{}, errors.Wrap(err, "restore local internalState")
	}

	if !found || state.Pts == 0 {
		forget = true
		goto onNotFound
	}

	return state, nil
}

// Reset notifies manager about user logout.
func (m *Manager) Reset() {
	m.mux.Lock()
	defer m.mux.Unlock()
	m.state = nil
	m.pendingUpdates = nil
}
