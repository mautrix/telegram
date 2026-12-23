package updates

import (
	"context"

	"github.com/go-faster/errors"
	"go.uber.org/zap"

	"go.mau.fi/mautrix-telegram/pkg/gotd/tg"
)

// differenceContents are the contents of updates.difference or updates.differenceSlice.
type differenceContents struct {
	NewMessages          []tg.MessageClass
	NewEncryptedMessages []tg.EncryptedMessageClass
	OtherUpdates         []tg.UpdateClass
	Users                []tg.UserClass
	Chats                []tg.ChatClass
	State                tg.UpdatesState
}

// isDifferencePrelude reports whether u must be dispatched before the new messages of a difference,
// like TDLib process_get_difference_updates.
func isDifferencePrelude(u tg.UpdateClass) bool {
	switch u.(type) {
	case *tg.UpdateMessageID, *tg.UpdateStoryID, *tg.UpdateEncryption, *tg.UpdateFolderPeers:
		return true
	default:
		return false
	}
}

// applyDifference dispatches the contents of a common difference and then sets the local state to d.State.
//
// Common pts/qts updates in OtherUpdates must bypass the gap check: the new messages of the difference occupy
// the pts between the local state and the other updates, so the gap check would postpone them and then drop
// them as outdated once the state is set. Channel updates are still routed to their channel workers.
//
// It reports whether the difference contained updatePtsChanged, in which case d.State shouldn't be trusted
// and the caller should refetch the difference.
func (s *internalState) applyDifference(ctx context.Context, d differenceContents, reason string) (ptsChanged bool, err error) {
	ctx, span := s.tracer.Start(ctx, "internalState.applyDifference")
	defer span.End()

	s.handleEntities(ctx, d.Users, d.Chats)
	ents := entities{
		Users: d.Users,
		Chats: d.Chats,
	}

	updates := make([]tg.UpdateClass, 0, len(d.OtherUpdates)+len(d.NewMessages)+len(d.NewEncryptedMessages))
	rest := make([]tg.UpdateClass, 0, len(d.OtherUpdates))
	for _, u := range d.OtherUpdates {
		if isDifferencePrelude(u) {
			updates = append(updates, u)
		} else {
			rest = append(rest, u)
		}
	}
	updates = append(updates, msgsToUpdates(d.NewMessages, false)...)
	updates = append(updates, encryptedMsgsToUpdates(d.NewEncryptedMessages)...)

	sortUpdatesByPts(rest)
	for _, u := range rest {
		if _, ok := u.(*tg.UpdatePtsChanged); ok {
			ptsChanged = true
			continue
		}
		if routed, err := s.routeChannelUpdate(ctx, u, ents, d.State.Date); err != nil {
			return false, err
		} else if routed {
			continue
		}
		updates = append(updates, u)
	}

	if len(updates) > 0 {
		if err := s.handler.Handle(ctx, &tg.Updates{
			Updates: updates,
			Users:   d.Users,
			Chats:   d.Chats,
		}); err != nil {
			return false, err
		}
	}

	// Don't advance the state if the context is done: updates routed to channel workers may have been lost,
	// so let the next difference re-deliver them.
	if err := ctx.Err(); err != nil {
		return false, errors.Wrap(err, "apply difference")
	}

	if err := s.storage.SetState(ctx, s.selfID, State{}.fromRemote(&d.State)); err != nil {
		s.log.Warn("SetState error", zap.Error(err))
	}
	s.pts.SetState(d.State.Pts, reason)
	s.qts.SetState(d.State.Qts, reason)
	s.seq.SetState(d.State.Seq, reason)
	s.date = d.State.Date

	for _, box := range []*sequenceBox{s.pts, s.qts, s.seq} {
		if err := box.resyncPending(ctx); err != nil {
			return ptsChanged, errors.Wrap(err, "apply pending")
		}
	}
	return ptsChanged, nil
}
