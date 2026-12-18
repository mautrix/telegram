package updates

import (
	"context"
	"testing"

	"github.com/stretchr/testify/require"
	"go.opentelemetry.io/otel/trace/noop"
	"go.uber.org/zap/zaptest"

	"go.mau.fi/mautrix-telegram/pkg/gotd/telegram"
	"go.mau.fi/mautrix-telegram/pkg/gotd/tg"
)

func TestApplyDifferenceDispatchesOtherUpdates(t *testing.T) {
	ctx := context.Background()
	var got []tg.UpdateClass
	s := newState(ctx, stateConfig{
		State:  State{Pts: 10, Qts: 5, Seq: 1, Date: 1},
		Logger: zaptest.NewLogger(t),
		Tracer: noop.NewTracerProvider().Tracer(""),
		Handler: telegram.UpdateHandlerFunc(func(ctx context.Context, u tg.UpdatesClass) error {
			got = append(got, u.(*tg.Updates).Updates...)
			return nil
		}),
		OnEntities: func(ctx context.Context, users []tg.UserClass, chats []tg.ChatClass) error { return nil },
		Storage:    newMemStorage(),
		SelfID:     1,
	})

	peer := &tg.PeerUser{UserID: 2}
	newMsg := &tg.Message{ID: 100, PeerID: peer}
	msgID := &tg.UpdateMessageID{ID: 100, RandomID: 1}
	// The new message occupies pts 11, so the other updates (pts 12-13) are not contiguous with the local pts.
	edit := &tg.UpdateEditMessage{Message: &tg.Message{ID: 100, PeerID: peer}, Pts: 12, PtsCount: 1}
	read := &tg.UpdateReadHistoryOutbox{Peer: peer, MaxID: 100, Pts: 13, PtsCount: 1}

	ptsChanged, err := s.applyDifference(ctx, differenceContents{
		NewMessages:  []tg.MessageClass{newMsg},
		OtherUpdates: []tg.UpdateClass{read, edit, msgID},
		State:        tg.UpdatesState{Pts: 13, Qts: 5, Seq: 2, Date: 2},
	}, "test")
	require.NoError(t, err)
	require.False(t, ptsChanged)

	require.Len(t, got, 4)
	require.Equal(t, msgID, got[0])
	require.Equal(t, newMsg, got[1].(*tg.UpdateNewMessage).Message)
	require.Equal(t, edit, got[2])
	require.Equal(t, read, got[3])
	require.Equal(t, 13, s.pts.State())
	require.Empty(t, s.pts.pending)
	require.False(t, s.pts.gaps.Has())

	got = nil
	// A live duplicate of an update the difference already delivered is dropped.
	require.NoError(t, s.handlePts(ctx, 13, 1, edit, entities{}))
	require.Empty(t, got)
}

func TestSequenceBoxResyncPending(t *testing.T) {
	ctx := context.Background()
	var applied []update
	box := newSequenceBox(sequenceConfig{
		InitialState: 10,
		Apply: func(ctx context.Context, state int, u []update) error {
			applied = append(applied, u...)
			return nil
		},
		Logger: zaptest.NewLogger(t),
	})
	// Postponed behind a gap: 11 is missing.
	require.NoError(t, box.Handle(ctx, update{Value: 12, State: 12, Count: 1}))
	require.NoError(t, box.Handle(ctx, update{Value: 14, State: 14, Count: 1}))
	require.NoError(t, box.Handle(ctx, update{Value: 16, State: 16, Count: 1}))
	require.Empty(t, applied)

	// A difference delivered everything up to 13.
	box.SetState(13, "difference")
	require.NoError(t, box.resyncPending(ctx))
	require.Len(t, applied, 1)
	require.Equal(t, 14, applied[0].Value)
	require.Equal(t, 14, box.State())
	require.True(t, box.gaps.Has(), "gap before 16 should be re-armed")
	require.Len(t, box.pending, 1)
}
