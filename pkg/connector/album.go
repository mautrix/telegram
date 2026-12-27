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
	"fmt"
	"slices"
	"strconv"

	"github.com/rs/zerolog"

	"go.mau.fi/mautrix-telegram/pkg/gotd/tg"
)

// maxAlbumSize is the maximum number of items Telegram allows in one album.
const maxAlbumSize = 10

type albumKey struct {
	peer      string
	groupedID int64
}

// albumFileNameSuffix returns a suffix like "_2" for messages that are part
// of an album (grouped media), so that generated filenames of album items
// don't collide. The index is the 1-based position of the message within the
// album, ordered by message ID. Returns an empty string for non-album
// messages.
func (tc *TelegramClient) albumFileNameSuffix(ctx context.Context, msg *tg.Message) string {
	groupedID, ok := msg.GetGroupedID()
	if !ok || groupedID == 0 || msg.PeerID == nil {
		return ""
	}
	key := albumKey{peer: msg.PeerID.String(), groupedID: groupedID}
	albumIDs, ok := tc.albumMessageIDs.Get(key)
	if !ok || !slices.Contains(albumIDs, msg.ID) {
		fetched, err := tc.fetchAlbumMessages(ctx, msg.PeerID, msg.ID)
		if err != nil {
			zerolog.Ctx(ctx).Warn().Err(err).
				Int64("grouped_id", groupedID).
				Msg("Failed to fetch album messages, falling back to message ID in filename")
			return "_" + strconv.Itoa(msg.ID)
		}
		albumIDs = albumMessageIDs(msg.ID, groupedID, fetched)
		if !tc.albumMessageIDs.Replace(key, albumIDs) {
			tc.albumMessageIDs.Push(key, albumIDs)
		}
	}
	return albumIndexSuffix(albumIDs, msg.ID)
}

// albumMessageIDs returns the sorted IDs of all messages in the given list that
// belong to the album with the given grouped ID. The ID of the message being
// converted is always included, even if the fetch didn't return it.
func albumMessageIDs(msgID int, groupedID int64, messages []tg.MessageClass) []int {
	albumIDs := []int{msgID}
	for _, m := range messages {
		tgMsg, ok := m.(*tg.Message)
		if !ok || tgMsg.ID == msgID {
			continue
		}
		if gid, ok := tgMsg.GetGroupedID(); ok && gid == groupedID {
			albumIDs = append(albumIDs, tgMsg.ID)
		}
	}
	slices.Sort(albumIDs)
	return slices.Compact(albumIDs)
}

// albumIndexSuffix returns "_<n>" where n is the 1-based position of msgID in
// albumIDs, or an empty string if the album only has a single item.
func albumIndexSuffix(albumIDs []int, msgID int) string {
	if len(albumIDs) <= 1 {
		return ""
	}
	idx := slices.Index(albumIDs, msgID)
	if idx < 0 {
		return "_" + strconv.Itoa(msgID)
	}
	return "_" + strconv.Itoa(idx+1)
}

// albumCandidateIDs returns the message IDs that may belong to the same album
// as msgID. Album items get consecutive IDs, so they're all within
// maxAlbumSize-1 of each other.
func albumCandidateIDs(msgID int) []tg.InputMessageClass {
	ids := make([]tg.InputMessageClass, 0, 2*maxAlbumSize-1)
	for id := max(1, msgID-(maxAlbumSize-1)); id <= msgID+(maxAlbumSize-1); id++ {
		ids = append(ids, &tg.InputMessageID{ID: id})
	}
	return ids
}

func (tc *TelegramClient) fetchAlbumMessages(ctx context.Context, peer tg.PeerClass, msgID int) ([]tg.MessageClass, error) {
	candidates := albumCandidateIDs(msgID)
	var messages tg.ModifiedMessagesMessages
	var err error
	switch peer := peer.(type) {
	case *tg.PeerUser, *tg.PeerChat:
		messages, err = APICallWithUpdates(ctx, tc, func() (tg.ModifiedMessagesMessages, error) {
			m, err := tc.client.API().MessagesGetMessages(ctx, candidates)
			if err != nil {
				return nil, err
			} else if messages, ok := m.(tg.ModifiedMessagesMessages); !ok {
				return nil, fmt.Errorf("unsupported messages type %T", m)
			} else {
				return messages, nil
			}
		})
	case *tg.PeerChannel:
		var inputChannel tg.InputChannelClass
		inputChannel, err = tc.getInputChannel(ctx, peer.ChannelID)
		if err != nil {
			return nil, fmt.Errorf("failed to get input channel: %w", err)
		}
		messages, err = APICallWithUpdates(ctx, tc, func() (tg.ModifiedMessagesMessages, error) {
			m, err := tc.client.API().ChannelsGetMessages(ctx, &tg.ChannelsGetMessagesRequest{
				Channel: inputChannel,
				ID:      candidates,
			})
			if err != nil {
				return nil, err
			} else if messages, ok := m.(tg.ModifiedMessagesMessages); !ok {
				return nil, fmt.Errorf("unsupported messages type %T", m)
			} else {
				return messages, nil
			}
		})
	default:
		return nil, fmt.Errorf("unsupported peer type %T", peer)
	}
	if err != nil {
		return nil, err
	}
	return messages.GetMessages(), nil
}
