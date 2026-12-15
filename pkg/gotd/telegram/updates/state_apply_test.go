package updates

import (
	"context"
	"slices"
	"testing"

	"github.com/stretchr/testify/require"
	"go.opentelemetry.io/otel/trace/noop"
	"go.uber.org/zap/zaptest"

	"go.mau.fi/mautrix-telegram/pkg/gotd/telegram"
	"go.mau.fi/mautrix-telegram/pkg/gotd/tg"
)

func newApplyCombinedTestState(t *testing.T, initialPts, initialQts int, handler telegram.UpdateHandler) *internalState {
	t.Helper()

	const selfID = int64(1)
	storage := newMemStorage()
	require.NoError(t, storage.SetState(context.Background(), selfID, State{
		Pts:  initialPts,
		Qts:  initialQts,
		Date: 0,
		Seq:  0,
	}))

	state := newState(context.Background(), stateConfig{
		State:     State{Pts: initialPts, Qts: initialQts},
		Logger:    zaptest.NewLogger(t),
		Tracer:    noop.NewTracerProvider().Tracer(""),
		Handler:   handler,
		Storage:   storage,
		Hasher:    newMemAccessHasher(),
		SelfID:    selfID,
		DiffLimit: 1,
	})
	return state
}

func countDelivered(batches [][]tg.UpdateClass, target tg.UpdateClass) int {
	var count int
	for _, batch := range batches {
		for _, u := range batch {
			if u == target {
				count++
			}
		}
	}
	return count
}

func TestApplyCombinedPtsDeliveredOnce(t *testing.T) {
	const initialPts = 10
	var batches [][]tg.UpdateClass
	handler := telegram.UpdateHandlerFunc(func(ctx context.Context, u tg.UpdatesClass) error {
		updates, ok := u.(*tg.Updates)
		require.True(t, ok)
		batches = append(batches, slices.Clone(updates.Updates))
		return nil
	})
	state := newApplyCombinedTestState(t, initialPts, 20, handler)

	ptsUpdate := &tg.UpdateNewMessage{Pts: initialPts + 1, PtsCount: 1}
	changed, err := state.applyCombined(context.Background(), &tg.UpdatesCombined{
		Updates: []tg.UpdateClass{ptsUpdate},
	})
	require.NoError(t, err)
	require.False(t, changed)
	require.Equal(t, 1, countDelivered(batches, ptsUpdate))
}

func TestApplyCombinedQtsDeliveredOnce(t *testing.T) {
	const initialQts = 20
	var batches [][]tg.UpdateClass
	handler := telegram.UpdateHandlerFunc(func(ctx context.Context, u tg.UpdatesClass) error {
		updates, ok := u.(*tg.Updates)
		require.True(t, ok)
		batches = append(batches, slices.Clone(updates.Updates))
		return nil
	})
	state := newApplyCombinedTestState(t, 10, initialQts, handler)

	qtsUpdate := &tg.UpdateNewEncryptedMessage{Qts: initialQts + 1}
	changed, err := state.applyCombined(context.Background(), &tg.UpdatesCombined{
		Updates: []tg.UpdateClass{qtsUpdate},
	})
	require.NoError(t, err)
	require.False(t, changed)
	require.Equal(t, 1, countDelivered(batches, qtsUpdate))
}

func TestApplyCombinedMixedDeliveredOnce(t *testing.T) {
	const initialPts = 10
	var batches [][]tg.UpdateClass
	handler := telegram.UpdateHandlerFunc(func(ctx context.Context, u tg.UpdatesClass) error {
		updates, ok := u.(*tg.Updates)
		require.True(t, ok)
		batches = append(batches, slices.Clone(updates.Updates))
		return nil
	})
	state := newApplyCombinedTestState(t, initialPts, 20, handler)

	ptsUpdate := &tg.UpdateNewMessage{Pts: initialPts + 1, PtsCount: 1}
	ordinaryUpdate := &tg.UpdateUserTyping{UserID: 42}
	changed, err := state.applyCombined(context.Background(), &tg.UpdatesCombined{
		Updates: []tg.UpdateClass{ptsUpdate, ordinaryUpdate},
	})
	require.NoError(t, err)
	require.False(t, changed)
	require.Equal(t, 1, countDelivered(batches, ptsUpdate))
	require.Equal(t, 1, countDelivered(batches, ordinaryUpdate))
	require.NotEmpty(t, batches)
	require.Equal(t, []tg.UpdateClass{ordinaryUpdate}, batches[len(batches)-1])
}
