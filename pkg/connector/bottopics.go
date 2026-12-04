// mautrix-telegram - A Matrix-Telegram puppeting bridge.
// Copyright (C) 2026 Tulir Asokan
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

	"github.com/rs/zerolog"
	"go.mau.fi/util/ptr"
	"maunium.net/go/mautrix/bridgev2"
	"maunium.net/go/mautrix/bridgev2/database"
	"maunium.net/go/mautrix/bridgev2/simplevent"

	"go.mau.fi/mautrix-telegram/pkg/connector/ids"
	"go.mau.fi/mautrix-telegram/pkg/gotd/tg"
)

// A private chat with a bot can have topics (the bot's threaded mode). Each topic is bridged as a portal of
// its own, like a forum topic, with the ID "user:<bot ID>:<topic ID>". Messages outside any topic stay in the
// private chat's own portal.

// syncBotTopicsOnce makes a portal for each topic of the chat with a bot, once per bot while the client runs,
// in the background.
func (tc *TelegramClient) syncBotTopicsOnce(ctx context.Context, userID int64) {
	if !tc.botTopicsSynced.Add(userID) {
		return
	}
	go func() {
		log := zerolog.Ctx(ctx).With().Int64("bot_user_id", userID).Logger()
		if err := tc.syncBotTopics(log.WithContext(tc.clientCtx), userID); err != nil {
			log.Err(err).Msg("Failed to sync the topics of a chat with a bot")
			// Try again with the next message in one of its topics.
			tc.botTopicsSynced.Remove(userID)
		}
	}()
}

// maxBotTopicSync is how many topics of a chat with a bot are synced: the most recently active ones.
const maxBotTopicSync = 100

func (tc *TelegramClient) syncBotTopics(ctx context.Context, userID int64) error {
	peer, _, err := tc.inputPeerForPortalID(ctx, ids.MakePortalID(ids.PeerTypeUser, userID))
	if err != nil {
		return err
	}
	resp, err := APICallWithUpdates(ctx, tc, func() (*tg.MessagesForumTopics, error) {
		return tc.client.API().MessagesGetForumTopics(ctx, &tg.MessagesGetForumTopicsRequest{
			Peer:  peer,
			Limit: maxBotTopicSync,
		})
	})
	if err != nil {
		return fmt.Errorf("failed to get topics: %w", err)
	}
	botName := tc.botTopicChatName(ctx, userID, resp.GetUsers())
	log := zerolog.Ctx(ctx)
	for _, raw := range resp.GetTopics() {
		topic, ok := raw.(*tg.ForumTopic)
		if !ok {
			continue
		}
		info, err := tc.getDMChatInfo(userID)
		if err != nil {
			return err
		}
		info.Name = ptr.Ptr(topic.Title + " - " + botName)
		topMessage := topic.TopMessage
		res := tc.main.Bridge.QueueRemoteEvent(tc.userLogin, &simplevent.ChatResync{
			ChatInfo: info,
			EventMeta: simplevent.EventMeta{
				Type: bridgev2.RemoteEventChatResync,
				LogContext: func(c zerolog.Context) zerolog.Context {
					return c.Str("update", "bot_topic_sync").Int("topic_id", topic.ID)
				},
				PortalKey:    tc.makePortalKeyFromID(ids.PeerTypeUser, userID, topic.ID),
				CreatePortal: true,
			},
			CheckNeedsBackfillFunc: func(ctx context.Context, latestMessage *database.Message) (bool, error) {
				if latestMessage == nil {
					return true, nil
				}
				_, latestMessageID, err := ids.ParseMessageID(latestMessage.ID)
				if err != nil {
					return false, nil
				}
				return topMessage > latestMessageID, nil
			},
		})
		if err = resultToError(res); err != nil {
			return err
		}
	}
	log.Debug().Int("topic_count", len(resp.GetTopics())).Msg("Synced the topics of a chat with a bot")
	return nil
}
