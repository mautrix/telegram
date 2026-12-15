// mautrix-telegram - A Matrix-Telegram puppeting bridge.
// Copyright (C) 2026 Aroy
//
// This program is free software: you can redistribute it and/or modify
// it under the terms of the GNU Affero General Public License as published by
// the Free Software Foundation, either version 3 of the License, or
// (at your option) any later version.
//
// This program is distributed in the hope that it will be useful,
// but WITHOUT ANY WARRANTY; without even the implied warranty of
// MERCHANTABILITY or FITNESS FOR A PARTICULAR PURPOSE.  See the
// GNU Affero General Public License for more details.
//
// You should have received a copy of the GNU Affero General Public License
// along with this program.  If not, see <https://www.gnu.org/licenses/>.

package connector

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"go.mau.fi/util/exsync"

	"go.mau.fi/mautrix-telegram/pkg/gotd/tg"
)

func groupedMsg(id int, groupedID int64) *tg.Message {
	m := &tg.Message{ID: id, PeerID: &tg.PeerChannel{ChannelID: 1}}
	if groupedID != 0 {
		m.SetGroupedID(groupedID)
	}
	return m
}

func TestTelegramMediaFileName(t *testing.T) {
	date := int(time.Date(2026, 12, 15, 14, 30, 5, 0, time.Local).Unix())
	assert.Equal(t, "TG_IMG_20261215_143005", telegramMediaFileName("IMG", date))
}

func TestAlbumMessageIDs(t *testing.T) {
	const gid = 42
	messages := []tg.MessageClass{
		groupedMsg(98, 0),    // unrelated, not grouped
		groupedMsg(99, 7),    // different album
		groupedMsg(102, gid), // returned out of order
		groupedMsg(100, gid),
		groupedMsg(101, gid),
		&tg.MessageEmpty{ID: 103},
		&tg.MessageService{ID: 104},
		groupedMsg(105, 7),
	}
	assert.Equal(t, []int{100, 101, 102}, albumMessageIDs(101, gid, messages))
	// Current message is included even when the fetch didn't return it
	assert.Equal(t, []int{100, 102, 110}, albumMessageIDs(110, gid, messages[2:4]))
	assert.Equal(t, []int{5}, albumMessageIDs(5, gid, nil))
}

func TestAlbumIndexSuffix(t *testing.T) {
	ids := []int{100, 101, 102}
	assert.Equal(t, "_1", albumIndexSuffix(ids, 100))
	assert.Equal(t, "_2", albumIndexSuffix(ids, 101))
	assert.Equal(t, "_3", albumIndexSuffix(ids, 102))
	// Single item album (e.g. other items deleted) gets no suffix
	assert.Equal(t, "", albumIndexSuffix([]int{100}, 100))
	// Not found falls back to the message ID so names stay unique
	assert.Equal(t, "_555", albumIndexSuffix(ids, 555))
}

func TestAlbumCandidateIDs(t *testing.T) {
	toInts := func(in []tg.InputMessageClass) (out []int) {
		for _, m := range in {
			out = append(out, m.(*tg.InputMessageID).ID)
		}
		return
	}
	got := toInts(albumCandidateIDs(100))
	assert.Len(t, got, 2*maxAlbumSize-1)
	assert.Equal(t, 91, got[0])
	assert.Equal(t, 109, got[len(got)-1])
	// Never asks for IDs below 1
	assert.Equal(t, []int{1, 2, 3, 4, 5, 6, 7, 8, 9, 10, 11, 12}, toInts(albumCandidateIDs(3)))
}

func TestAlbumFileNameSuffix_NoAPICalls(t *testing.T) {
	// client is nil, so any API call would panic: these paths must not hit the network.
	tc := &TelegramClient{albumMessageIDs: exsync.NewRingBuffer[albumKey, []int](32)}
	ctx := context.Background()

	// Non-album messages never look anything up
	assert.Equal(t, "", tc.albumFileNameSuffix(ctx, groupedMsg(100, 0)))

	// Album items come from cache
	tc.albumMessageIDs.Push(albumKey{peer: (&tg.PeerChannel{ChannelID: 1}).String(), groupedID: 42}, []int{100, 101, 102})
	assert.Equal(t, "_1", tc.albumFileNameSuffix(ctx, groupedMsg(100, 42)))
	assert.Equal(t, "_3", tc.albumFileNameSuffix(ctx, groupedMsg(102, 42)))

	// Same grouped ID in a different chat must not reuse the cache entry
	other := groupedMsg(100, 42)
	other.PeerID = &tg.PeerChannel{ChannelID: 2}
	assert.Panics(t, func() { tc.albumFileNameSuffix(ctx, other) })
}
