// mautrix-telegram - A Matrix-Telegram puppeting bridge.
// Copyright (C) 2025 Sumner Evans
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
	"sync"
	"time"

	"github.com/rs/zerolog"
	"go.mau.fi/util/exmaps"
	"maunium.net/go/mautrix/bridgev2"
	"maunium.net/go/mautrix/bridgev2/database"
	"maunium.net/go/mautrix/bridgev2/networkid"

	"go.mau.fi/mautrix-telegram/pkg/connector/ids"
	"go.mau.fi/mautrix-telegram/pkg/gotd/bin"
	"go.mau.fi/mautrix-telegram/pkg/gotd/tg"
	"go.mau.fi/mautrix-telegram/pkg/gotd/tgerr"
)

var (
	_ bridgev2.BackfillingNetworkAPI           = (*TelegramClient)(nil)
	_ bridgev2.BackfillingNetworkAPIWithLimits = (*TelegramClient)(nil)
)

type migratedFromInfo struct {
	chatID         int64
	maxID          int
	availableMinID int
}

func (m migratedFromInfo) canBackfill() bool {
	return m.chatID != 0 && m.availableMinID == 0
}

func (tc *TelegramClient) getMigratedFromInfo(ctx context.Context, channelPeer *tg.InputPeerChannel) (migratedFromInfo, error) {
	if info, ok := tc.migratedFrom.Get(channelPeer.ChannelID); ok {
		return info, nil
	}
	fullChat, err := APICallWithUpdates(ctx, tc, func() (*tg.MessagesChatFull, error) {
		var resp *tg.MessagesChatFull
		retry := true
		attempts := 0
		var err error
		for retry && attempts < 5 {
			resp, err = tc.client.API().ChannelsGetFullChannel(ctx, &tg.InputChannel{
				ChannelID:  channelPeer.ChannelID,
				AccessHash: channelPeer.AccessHash,
			})
			retry, err = tgerr.FloodWait(ctx, err)
			attempts++
		}
		return resp, err
	})
	if err != nil {
		return migratedFromInfo{}, err
	}
	channelFull, ok := fullChat.FullChat.(*tg.ChannelFull)
	if !ok {
		return migratedFromInfo{}, fmt.Errorf("unexpected full chat type %T", fullChat.FullChat)
	}
	migratedFromChatID, _ := channelFull.GetMigratedFromChatID()
	migratedFromMaxID, _ := channelFull.GetMigratedFromMaxID()
	availableMinID, _ := channelFull.GetAvailableMinID()
	info := migratedFromInfo{
		chatID:         migratedFromChatID,
		maxID:          migratedFromMaxID,
		availableMinID: availableMinID,
	}
	tc.migratedFrom.Set(channelPeer.ChannelID, info)
	return info, nil
}

func (tc *TelegramClient) clampMigratedOffsetID(ctx context.Context, portal *bridgev2.Portal, ts time.Time, offsetID int) int {
	sameTSIDs, err := tc.main.Store.GetMigratedMessageIDsAtTimestamp(ctx, tc.main.Bridge.ID, portal.PortalKey, ts)
	if err != nil {
		zerolog.Ctx(ctx).Warn().Err(err).Msg("Failed to get migrated message IDs at anchor timestamp")
		return offsetID
	}
	for _, candidate := range sameTSIDs {
		candidateID, candidateSuffix, ok := ids.ParseMigratedMessageID(candidate)
		if !ok || (portal.Receiver == "" && candidateSuffix != tc.telegramUserID) {
			continue
		}
		if offsetID == 0 || candidateID < offsetID {
			offsetID = candidateID
		}
	}
	return offsetID
}

func isMigratedChatUnavailableError(err error) bool {
	rpcErr, ok := tgerr.As(err)
	return ok && rpcErr.IsOneOf(
		tg.ErrChatIDInvalid,
		tg.ErrChatInvalid,
		tg.ErrChannelPrivate,
		tg.ErrPeerIDInvalid,
	)
}

func messagesContainMigrateFrom(messages []tg.MessageClass) bool {
	for _, msg := range messages {
		if svc, ok := msg.(*tg.MessageService); ok {
			if _, ok := svc.Action.(*tg.MessageActionChannelMigrateFrom); ok {
				return true
			}
		}
	}
	return false
}

// getTakeoutID blocks until the takeout ID is available.
func (tc *TelegramClient) getTakeoutID(ctx context.Context) (takeoutID int64, err error) {
	// Always stop the takeout timeout timer
	if tc.stopTakeoutTimer != nil {
		tc.stopTakeoutTimer.Stop()
	}
	log := zerolog.Ctx(ctx).With().Str("function", "getTakeoutID").Logger()

	if tc.metadata.TakeoutID != 0 {
		// Resume fetching dialogs using takeout and enqueueing them for
		// backfill.
		go tc.takeoutDialogsOnce.Do(func() {
			if err = tc.syncChats(ctx, takeoutID, false, false); err != nil {
				log.Err(err).Msg("Failed to takeout dialogs")
			}
		})
		return tc.metadata.TakeoutID, nil
	}

	tc.stopTakeoutTimer = time.AfterFunc(max(time.Hour, time.Duration(tc.main.Bridge.Config.Backfill.Queue.BatchDelay*2)), sync.OnceFunc(func() { tc.stopTakeout(ctx) }))

	for {
		tc.takeoutAccepted.Clear()

		accountTakeout, err := tc.client.API().AccountInitTakeoutSession(ctx, &tg.AccountInitTakeoutSessionRequest{
			MessageUsers:      true,
			MessageChats:      true,
			MessageMegagroups: true,
			MessageChannels:   true,
			Files:             true,
			FileMaxSize:       min(tc.main.maxFileSize, 2000*1024*1024),
		})
		if rpcErr, ok := tgerr.As(err); ok && rpcErr.IsOneOf(tg.ErrTakeoutInitDelay) {
			log.Warn().
				Err(err).
				Int("delay", rpcErr.Argument).
				Msg("Takeout requested, will wait for retry request or delay")
			tc.takeoutAccepted.WaitTimeout(time.Duration(rpcErr.Argument) * time.Second)
			continue
		} else if err != nil {
			return 0, err
		}

		// Fetch all dialogs using takeout and enqueue them for backfill.
		go tc.takeoutDialogsOnce.Do(func() {
			if err = tc.syncChats(ctx, takeoutID, false, false); err != nil {
				log.Err(err).Msg("Failed to takeout dialogs")
			}
		})

		tc.metadata.TakeoutID = accountTakeout.ID
		return accountTakeout.ID, tc.userLogin.Save(ctx)
	}
}

func (tc *TelegramClient) stopTakeout(ctx context.Context) error {
	tc.takeoutLock.Lock()
	defer tc.takeoutLock.Unlock()

	_, err := tc.client.API().AccountFinishTakeoutSession(ctx, &tg.AccountFinishTakeoutSessionRequest{Success: true})
	if err != nil {
		return err
	}
	tc.metadata.TakeoutID = 0
	return tc.userLogin.Save(ctx)
}

func (tc *TelegramClient) FetchMessages(ctx context.Context, fetchParams bridgev2.FetchMessagesParams) (*bridgev2.FetchMessagesResponse, error) {
	if tc.metadata.IsBot {
		return nil, fmt.Errorf("bots cannot backfill messages")
	}
	log := zerolog.Ctx(ctx).With().Str("method", "FetchMessages").Logger()
	ctx = log.WithContext(ctx)

	var takeoutID int64
	var err error
	if (tc.main.Config.Takeout.ForwardBackfill && fetchParams.Forward) || (tc.main.Config.Takeout.BackwardBackfill && !fetchParams.Forward) {
		tc.takeoutLock.Lock()
		defer tc.takeoutLock.Unlock()
		takeoutID, err = tc.getTakeoutID(ctx)
		if err != nil {
			return nil, err
		}

		if takeoutID != 0 {
			defer func() {
				if tc.stopTakeoutTimer == nil {
					tc.stopTakeoutTimer = time.AfterFunc(max(time.Hour, time.Duration(tc.main.Bridge.Config.Backfill.Queue.BatchDelay*2)), sync.OnceFunc(func() { tc.stopTakeout(ctx) }))
				} else {
					tc.stopTakeoutTimer.Reset(max(time.Hour, time.Duration(tc.main.Bridge.Config.Backfill.Queue.BatchDelay*2)))
				}
			}()
		}
	}

	peer, topicID, err := tc.inputPeerForPortalID(ctx, fetchParams.Portal.ID)
	if err != nil {
		return nil, err
	}
	if topicID == ids.TopicIDSpaceRoom {
		return nil, nil
	}
	channelPeer, isChannel := peer.(*tg.InputPeerChannel)
	portalTopicID := topicID
	canUseMigratedChat := isChannel && portalTopicID == 0
	portal := fetchParams.Portal
	portalMeta := portal.Metadata.(*PortalMetadata)

	var minID, offsetID, offsetDate int
	aggressiveDedup := false
	useMigratedChat := false
	if fetchParams.AnchorMessage != nil {
		if fetchParams.Forward {
			_, minID, err = ids.ParseMessageID(fetchParams.AnchorMessage.ID)
			if err != nil {
				log.Warn().Err(err).Msg("Failed to parse anchor message ID")
				aggressiveDedup = true
			}
		} else if migratedID, migratedSuffix, ok := ids.ParseMigratedMessageID(fetchParams.AnchorMessage.ID); ok && (!isChannel || portalTopicID == 0) {
			if portal.Receiver != "" || migratedSuffix == tc.telegramUserID {
				offsetID = tc.clampMigratedOffsetID(ctx, portal, fetchParams.AnchorMessage.Timestamp, migratedID)
			} else if ownID := tc.clampMigratedOffsetID(ctx, portal, fetchParams.AnchorMessage.Timestamp, 0); ownID > 0 {
				offsetID = ownID
			} else {
				offsetDate = int(fetchParams.AnchorMessage.Timestamp.Unix())
				aggressiveDedup = true
			}
			if canUseMigratedChat {
				useMigratedChat = true
			}
		} else {
			_, offsetID, err = ids.ParseMessageID(fetchParams.AnchorMessage.ID)
			if err != nil {
				log.Warn().Err(err).Msg("Failed to parse anchor message ID")
				aggressiveDedup = true
			}
		}
	}
	if !fetchParams.Forward && fetchParams.Cursor != "" {
		cursorID, cursorUserID, cursorMigrated, err := ids.ParsePaginationCursor(fetchParams.Cursor)
		if err != nil {
			log.Warn().Err(err).Str("cursor", string(fetchParams.Cursor)).Msg("Failed to parse pagination cursor")
		} else if cursorMigrated {
			if canUseMigratedChat {
				sameCursorUser := cursorUserID == tc.telegramUserID || (cursorUserID == 0 && portal.Receiver != "")
				if sameCursorUser {
					if !useMigratedChat {
						useMigratedChat = true
						offsetID = cursorID
						offsetDate = 0
						if fetchParams.AnchorMessage != nil {
							offsetID = tc.clampMigratedOffsetID(ctx, portal, fetchParams.AnchorMessage.Timestamp, offsetID)
						}
					} else if cursorID > 0 && (offsetID == 0 || cursorID < offsetID) {
						offsetID = cursorID
						offsetDate = 0
					}
				} else if !useMigratedChat {
					useMigratedChat = true
					offsetID = 0
					offsetDate = 0
					aggressiveDedup = true
				}
			}
		} else if !useMigratedChat && cursorID > 0 && (offsetID == 0 || cursorID < offsetID) {
			offsetID = cursorID
		}
	}
	if useMigratedChat {
		migratedInfo, err := tc.getMigratedFromInfo(ctx, channelPeer)
		if err != nil {
			return nil, fmt.Errorf("failed to get pre-migration chat info: %w", err)
		} else if !migratedInfo.canBackfill() {
			return &bridgev2.FetchMessagesResponse{
				HasMore: false,
				Forward: false,
			}, nil
		}
		if offsetID == 0 && offsetDate == 0 && migratedInfo.maxID > 0 {
			offsetID = migratedInfo.maxID
			if fetchParams.AnchorMessage != nil {
				offsetID = tc.clampMigratedOffsetID(ctx, portal, fetchParams.AnchorMessage.Timestamp, offsetID)
			}
		}
		peer = &tg.InputPeerChat{ChatID: migratedInfo.chatID}
		topicID = 0
	} else if portalMeta.IsForumGeneral {
		topicID = 1
	}
	origOffsetID := offsetID
	if topicID > 0 {
		aggressiveDedup = true
	}
	limit := fetchParams.Count
	const chunkLimit = 100
	makeReq := func() bin.Object {
		if topicID > 0 {
			return &tg.MessagesGetRepliesRequest{
				Peer:     peer,
				MsgID:    topicID,
				Limit:    min(limit, chunkLimit),
				MinID:    minID,
				OffsetID: offsetID,
			}
		}
		return &tg.MessagesGetHistoryRequest{
			Peer:       peer,
			Limit:      min(limit, chunkLimit),
			MinID:      minID,
			OffsetID:   offsetID,
			OffsetDate: offsetDate,
		}
	}
	fetchOnce := func(req bin.Object) (tg.ModifiedMessagesMessages, error) {
		if takeoutID != 0 {
			req = &tg.InvokeWithTakeoutRequest{TakeoutID: takeoutID, Query: req}
		}
		log.Info().Any("req", req).Msg("Fetching messages")
		resp, err := APICallWithUpdates(ctx, tc, func() (tg.ModifiedMessagesMessages, error) {
			if takeoutID == 0 {
				if err := tc.fetchMessagesSema.Acquire(ctx, 1); err != nil {
					return nil, err
				}
				defer tc.fetchMessagesSema.Release(1)
			}
			var box tg.MessagesMessagesBox
			retry := true
			attempts := 0
			var err error
			for retry && attempts < 5 {
				retry, err = tgerr.FloodWait(ctx, tc.client.Invoke(ctx, req, &box))
				attempts++
			}
			if err != nil {
				return nil, err
			}
			msgs, ok := box.Messages.(tg.ModifiedMessagesMessages)
			if !ok {
				return nil, fmt.Errorf("unsupported messages type %T", box.Messages)
			}
			return msgs, nil
		})
		if err != nil {
			if tgerr.Is(err, tg.ErrTakeoutInvalid) {
				tc.metadata.TakeoutID = 0
				saveErr := tc.userLogin.Save(ctx)
				if saveErr != nil {
					log.Err(saveErr).Msg("Failed to save user login after clearing takeout ID")
				} else {
					log.Debug().Msg("Cleared invalid takeout ID")
				}
			}
			return nil, err
		}
		return resp, nil
	}
	var messages []tg.MessageClass
	dedupMessageIDs := make(exmaps.Set[int])
	requestCount := 0
	for limit > 0 {
		requestCount++
		resp, err := fetchOnce(makeReq())
		if err != nil {
			if useMigratedChat && isMigratedChatUnavailableError(err) {
				log.Debug().Err(err).Msg("Pre-migration chat unavailable during backward backfill")
				return &bridgev2.FetchMessagesResponse{
					HasMore: false,
					Forward: false,
				}, nil
			}
			return nil, err
		}
		if !fetchParams.Forward {
			messages = resp.GetMessages()
			break
		}
		newMessages := resp.GetMessages()
		var duplicateIDs []int
		lowestID := 0
		lowestIdx := -1
		// TODO remove all this after figuring out why topic message fetches return duplicates sometimes
		for i, msg := range newMessages {
			msgID := msg.GetID()
			if !dedupMessageIDs.Add(msgID) {
				duplicateIDs = append(duplicateIDs, msgID)
				continue
			}
			messages = append(messages, msg)
			if lowestIdx == -1 || msgID < lowestID {
				lowestID = msgID
				lowestIdx = i
			}
		}
		if lowestIdx != len(newMessages)-1 {
			log.Warn().
				Int("offset_id", offsetID).
				Int("chunk_size", len(newMessages)).
				Int("lowest_id", lowestID).
				Int("lowest_idx", lowestIdx).
				Msg("Lowest message ID in backfill chunk is not the last message")
		}
		if len(duplicateIDs) > 0 {
			log.Warn().
				Int("offset_id", offsetID).
				Int("chunk_size", len(newMessages)).
				Ints("duplicate_message_ids", duplicateIDs).
				Msg("Dropped messages already fetched in an earlier backfill chunk")
		}
		if len(newMessages) < chunkLimit {
			break
		} else if lowestIdx == -1 {
			return nil, fmt.Errorf("forward backfill chunk at offset %d only contained already fetched messages", offsetID)
		}
		limit -= len(newMessages) - len(duplicateIDs)
		offsetID = lowestID
		if takeoutID == 0 {
			waitTime := time.Duration(min(requestCount*2, 15)) * time.Second
			log.Debug().
				Dur("wait_time", waitTime).
				Msg("Not using takeout, waiting before requesting another batch of messages")
			select {
			case <-time.After(waitTime):
			case <-ctx.Done():
				return nil, ctx.Err()
			}
		}
	}

	onlyMigrateFrom := len(messages) == 1 && messagesContainMigrateFrom(messages)
	emptySupergroup := len(messages) == 0
	var boundaryMigratedInfo migratedFromInfo
	var boundaryMigratedInfoErr error
	hasBoundaryMigratedInfo := false
	if !fetchParams.Forward && !useMigratedChat && requestCount > 0 && canUseMigratedChat && (emptySupergroup || onlyMigrateFrom) {
		boundaryMigratedInfo, boundaryMigratedInfoErr = tc.getMigratedFromInfo(ctx, channelPeer)
		hasBoundaryMigratedInfo = true
		if boundaryMigratedInfoErr != nil {
			if emptySupergroup {
				return nil, fmt.Errorf("failed to get pre-migration chat info: %w", boundaryMigratedInfoErr)
			}
			log.Warn().Err(boundaryMigratedInfoErr).Msg("Failed to get pre-migration chat info at migration boundary")
		} else if boundaryMigratedInfo.canBackfill() {
			useMigratedChat = true
			peer = &tg.InputPeerChat{ChatID: boundaryMigratedInfo.chatID}
			topicID = 0
			offsetDate = 0
			offsetID = boundaryMigratedInfo.maxID
			if fetchParams.AnchorMessage != nil {
				offsetID = tc.clampMigratedOffsetID(ctx, portal, fetchParams.AnchorMessage.Timestamp, offsetID)
			}
			origOffsetID = offsetID
			resp, err := fetchOnce(makeReq())
			if err != nil {
				if isMigratedChatUnavailableError(err) {
					log.Debug().Err(err).Int64("migrated_from_chat_id", boundaryMigratedInfo.chatID).Msg("Pre-migration chat unavailable during backward backfill")
					return &bridgev2.FetchMessagesResponse{
						HasMore: false,
						Forward: false,
					}, nil
				}
				return nil, err
			}
			messages = resp.GetMessages()
		}
	}

	// If the first message is the last read message, mark the chat as read
	// during backfill.
	markRead := fetchParams.Forward &&
		len(messages) > 0 &&
		portalMeta.ReadUpTo == messages[0].GetID()

	var cursor networkid.PaginationCursor
	hasMore := len(messages) > 0
	if len(messages) > 0 && !fetchParams.Forward {
		if useMigratedChat {
			cursor = ids.MakeMigratedPaginationCursorID(messages[len(messages)-1].GetID(), tc.telegramUserID)
		} else if canUseMigratedChat && messagesContainMigrateFrom(messages) {
			if !hasBoundaryMigratedInfo {
				boundaryMigratedInfo, boundaryMigratedInfoErr = tc.getMigratedFromInfo(ctx, channelPeer)
			}
			if boundaryMigratedInfoErr != nil {
				if !hasBoundaryMigratedInfo {
					log.Warn().Err(boundaryMigratedInfoErr).Msg("Failed to get pre-migration chat info at migration boundary")
				}
				cursor = ids.MakePaginationCursorID(messages[len(messages)-1].GetID())
			} else if boundaryMigratedInfo.canBackfill() {
				cursor = ids.MakeMigratedPaginationCursorID(boundaryMigratedInfo.maxID, tc.telegramUserID)
			} else {
				hasMore = false
			}
		} else {
			cursor = ids.MakePaginationCursorID(messages[len(messages)-1].GetID())
		}
	}

	var backfillMessages []*bridgev2.BackfillMessage
	for _, msg := range messages {
		log := log.With().Int("message_id", msg.GetID()).Logger()
		ctx := log.WithContext(ctx)
		if fetchParams.Forward && msg.GetID() <= minID {
			// If we are doing forward backfill and we get to the anchor
			// message, don't convert any more messages.
			log.Debug().Int("min_id", minID).Msg("stopping at anchor message")
			break
		} else if !fetchParams.Forward && origOffsetID > 0 && msg.GetID() >= origOffsetID {
			// If we are doing backwards backfill and we get a message more
			// recent than the anchor message, skip it.
			log.Debug().Int("offset_id", origOffsetID).Msg("skipping message past anchor message")
			continue
		}

		baseMsg, ok := msg.(baseTGMessage)
		if !ok {
			log.Debug().Str("type", msg.TypeName()).Msg("skipping backfilling unsupported message type")
			continue
		}

		sender := tc.getEventSender(baseMsg, !portalMeta.IsSuperGroup)
		intent, ok := portal.GetIntentFor(ctx, sender, tc.userLogin, bridgev2.RemoteEventBackfill)
		if !ok {
			continue
		}
		var converted *bridgev2.ConvertedMessage
		switch message := msg.(type) {
		case *tg.Message:
			converted, err = tc.convertToMatrix(ctx, portal, intent, message)
		case *tg.MessageService:
			converted, err = tc.convertServiceToMatrix(ctx, portal, intent, message)
		default:
			log.Debug().Str("type", msg.TypeName()).Msg("skipping backfilling unsupported message type")
			continue
		}
		if err != nil {
			return nil, err
		}

		msgID := ids.GetMessageIDFromMessage(baseMsg)
		streamOrder := int64(baseMsg.GetID())
		if useMigratedChat {
			msgID = ids.MakeMigratedMessageID(baseMsg.GetID(), tc.telegramUserID)
			streamOrder = 0
		}
		backfillMessage := bridgev2.BackfillMessage{
			ConvertedMessage: converted,
			Sender:           sender,
			ID:               msgID,
			Timestamp:        time.Unix(int64(baseMsg.GetDate()), 0),
			StreamOrder:      streamOrder,
		}

		if reactions, ok := baseMsg.GetReactions(); ok {
			reactionsList, _, customEmojis, err := tc.computeReactionsList(ctx, baseMsg.GetPeerID(), baseMsg.GetID(), reactions)
			if err != nil {
				log.Err(err).Msg("Failed to get reactions for backfill message")
			}

			for _, reaction := range reactionsList {
				reactionSender := tc.computeReactionSender(ctx, reaction)
				if reactionSender.Sender == "" {
					continue
				}

				emojiID, emoji, err := computeEmojiAndID(reaction.Reaction, customEmojis)
				if err != nil {
					log.Err(err).Msg("Failed to compute emoji and ID for backfill reaction")
					continue
				}

				backfillMessage.Reactions = append(backfillMessage.Reactions, &bridgev2.BackfillReaction{
					Timestamp: time.Unix(int64(reaction.Date), 0),
					Sender:    reactionSender,
					EmojiID:   emojiID,
					Emoji:     emoji,
				})
			}
		}

		backfillMessages = append(backfillMessages, &backfillMessage)
	}

	// They are returned with most recent message first, so reverse the order.
	slices.Reverse(backfillMessages)

	return &bridgev2.FetchMessagesResponse{
		Messages: backfillMessages,
		Cursor:   cursor,
		HasMore:  hasMore,
		Forward:  fetchParams.Forward,
		MarkRead: markRead,

		AggressiveDeduplication: aggressiveDedup,
	}, nil
}

func (tc *TelegramClient) getLastTelegramMessageID(ctx context.Context, msg *database.Message) (int, error) {
	if _, messageID, err := ids.ParseMessageID(msg.ID); err == nil {
		return messageID, nil
	}
	lastID, err := tc.main.Store.GetLastTelegramMessageID(ctx, tc.main.Bridge.ID, msg.Room, msg.Timestamp)
	if err != nil || lastID == "" {
		return 0, err
	}
	_, messageID, err := ids.ParseMessageID(lastID)
	return messageID, err
}

func (tc *TelegramClient) GetBackfillMaxBatchCount(ctx context.Context, portal *bridgev2.Portal, task *database.BackfillTask) int {
	log := zerolog.Ctx(ctx).With().
		Str("method", "GetBackfillMaxBatchCount").
		Logger()
	peerType, _, topicID, err := ids.ParsePortalID(portal.ID)
	if err != nil {
		log.Err(err).Msg("failed to parse portal ID")
		return 0
	}
	switch peerType {
	case ids.PeerTypeUser:
		return tc.main.Bridge.Config.Backfill.Queue.GetOverride("user")
	case ids.PeerTypeChat:
		return tc.main.Bridge.Config.Backfill.Queue.GetOverride("normal_group")
	case ids.PeerTypeChannel:
		if topicID == ids.TopicIDSpaceRoom {
			return 0
		} else if topicID > 0 {
			return tc.main.Bridge.Config.Backfill.Queue.GetOverride("topic", "supergroup")
		} else if portal.Metadata.(*PortalMetadata).IsSuperGroup {
			return tc.main.Bridge.Config.Backfill.Queue.GetOverride("supergroup")
		} else {
			return tc.main.Bridge.Config.Backfill.Queue.GetOverride("channel")
		}
	default:
		log.Error().Str("peer_type", string(peerType)).Msg("unknown peer type")
		return 0
	}
}
