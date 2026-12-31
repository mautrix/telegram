// mautrix-telegram - A Matrix-Telegram puppeting bridge.
// Copyright (C) 2025 Sumner Evans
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
	"maunium.net/go/mautrix/bridgev2"
	"maunium.net/go/mautrix/bridgev2/database"
	"maunium.net/go/mautrix/bridgev2/networkid"
	"maunium.net/go/mautrix/bridgev2/simplevent"

	"go.mau.fi/mautrix-telegram/pkg/connector/ids"
	"go.mau.fi/mautrix-telegram/pkg/gotd/bin"
	"go.mau.fi/mautrix-telegram/pkg/gotd/tg"
	"go.mau.fi/mautrix-telegram/pkg/gotd/tgerr"
)

type peerfulDialog interface {
	GetPeer() tg.PeerClass
}

var (
	_ peerfulDialog = (*tg.Dialog)(nil)
	_ peerfulDialog = (*tg.DialogFolder)(nil)
)

func (tc *TelegramClient) syncChats(ctx context.Context, takeoutID int64, onLogin, restart bool) error {
	if takeoutID != 0 && !tc.main.Config.Takeout.DialogSync {
		return nil
	}
	logWith := zerolog.Ctx(ctx).With().Str("loop", "chat sync")
	if onLogin {
		logWith = logWith.Bool("on_login", true)
	}
	if takeoutID != 0 {
		logWith = logWith.Int64("takeout_id", takeoutID)
	}
	log := logWith.Logger()

	if !tc.syncChatsLock.TryLock() {
		log.Warn().Msg("Waiting for chat sync lock")
		tc.syncChatsLock.Lock()
		log.Debug().Msg("Acquired chat sync lock after waiting")
	}
	defer tc.syncChatsLock.Unlock()

	if restart {
		tc.metadata.DialogSyncCount = 0
		tc.metadata.DialogSyncComplete = false
		tc.metadata.DialogSyncCursor = ""
		tc.metadata.DialogSyncOffsetID = 0
		tc.metadata.DialogSyncOffsetDate = 0
	} else if tc.metadata.DialogSyncComplete {
		log.Debug().Msg("Dialogs already synced")
		return nil
	}

	isFullSync := true
	updateLimit := subtractLimit(tc.main.Config.Sync.UpdateLimit, tc.metadata.DialogSyncCount)
	if onLogin && tc.main.Config.Takeout.DialogSync {
		updateLimit = tc.main.Config.Sync.LoginLimit
		isFullSync = false
	}
	createLimit := subtractLimit(tc.main.Config.Sync.CreateLimit, tc.metadata.DialogSyncCount)

	var req tg.MessagesGetDialogsRequest
	isFirst := true
	if tc.metadata.DialogSyncCursor != "" {
		isFirst = false
		var err error
		req.OffsetPeer, _, err = tc.inputPeerForPortalID(ctx, tc.metadata.DialogSyncCursor)
		if err != nil {
			return fmt.Errorf("failed to get input peer for pagination: %w", err)
		}
		req.OffsetID = tc.metadata.DialogSyncOffsetID
		req.OffsetDate = tc.metadata.DialogSyncOffsetDate
	} else {
		req.OffsetPeer = &tg.InputPeerEmpty{}
	}
	var wrappedReq bin.Object
	if takeoutID != 0 {
		wrappedReq = &tg.InvokeWithTakeoutRequest{TakeoutID: takeoutID, Query: &req}
	} else {
		wrappedReq = &req
	}
	for updateLimit < 0 || updateLimit > 0 {
		if updateLimit < 0 {
			req.Limit = 100
		} else {
			req.Limit = min(100, updateLimit)
		}
		log.Info().
			Stringer("request", &req).
			Int("update_limit", updateLimit).
			Int("create_limit", createLimit).
			Msg("Fetching dialogs")
		dialogs, err := tc.getDialogs(ctx, wrappedReq)
		if err != nil {
			return fmt.Errorf("failed to get dialogs: %w", err)
		} else if len(dialogs.GetDialogs()) == 0 {
			log.Debug().Msg("No more dialogs found (empty response)")
			break
		}

		if isFirst {
			// This is the first fetch of dialogs, reset the pinned dialogs based on the list.
			if err = tc.resetPinnedDialogs(ctx, dialogs.GetDialogs()); err != nil {
				return fmt.Errorf("failed to save pinned dialogs: %w", err)
			}
		}
		isFirst = false

		dialogList := dialogs.GetDialogs()
		if updateLimit > 0 && len(dialogList) > updateLimit {
			dialogList = dialogList[:updateLimit]
		}
		err = tc.handleDialogs(ctx, dialogList, dialogs, createLimit, onLogin)
		if err != nil {
			return fmt.Errorf("failed to handle dialogs: %w", err)
		}
		updateLimit = subtractLimit(updateLimit, len(dialogList))
		createLimit = subtractLimit(createLimit, len(dialogList))

		cursorPortalKey := tc.dialogToPortalKey(dialogList[len(dialogList)-1])
		if tc.metadata.DialogSyncCursor == cursorPortalKey.ID {
			log.Debug().Msg("No more dialogs found (last dialog is same as old cursor)")
			break
		}
		tc.metadata.DialogSyncCursor = cursorPortalKey.ID
		tc.metadata.DialogSyncOffsetID, tc.metadata.DialogSyncOffsetDate = getDialogOffset(dialogList, dialogs.GetMessages())
		tc.metadata.DialogSyncCount += len(dialogList)
		if err = tc.userLogin.Save(ctx); err != nil {
			return fmt.Errorf("failed to save user login to update cursor: %w", err)
		}

		req.OffsetPeer, _, err = tc.inputPeerForPortalID(ctx, cursorPortalKey.ID)
		if err != nil {
			return fmt.Errorf("failed to get input peer for pagination: %w", err)
		}
		req.OffsetID = tc.metadata.DialogSyncOffsetID
		req.OffsetDate = tc.metadata.DialogSyncOffsetDate
	}
	// TODO fetch and sync block list too
	if isFullSync {
		tc.metadata.DialogSyncComplete = true
		tc.metadata.DialogSyncCursor = ""
		tc.metadata.DialogSyncCount = 0
		tc.metadata.DialogSyncOffsetID = 0
		tc.metadata.DialogSyncOffsetDate = 0
		if err := tc.userLogin.Save(ctx); err != nil {
			return fmt.Errorf("failed to save user login after successful sync: %w", err)
		}
	}
	log.Info().Msg("Finished dialog sync")
	return nil
}

func (tc *TelegramClient) getDialogs(ctx context.Context, req bin.Object) (tg.ModifiedMessagesDialogs, error) {
	return APICallWithUpdates(ctx, tc, func() (tg.ModifiedMessagesDialogs, error) {
		var dialogs tg.MessagesDialogsBox
		retry := true
		attempts := 0
		var err error
		for retry && attempts < 5 {
			retry, err = tgerr.FloodWait(ctx, tc.client.Invoke(ctx, req, &dialogs))
			attempts++
		}
		if err != nil {
			return nil, err
		} else if modified, ok := dialogs.Dialogs.AsModified(); !ok {
			return nil, fmt.Errorf("unexpected response type: %T", dialogs.Dialogs)
		} else {
			return modified, nil
		}
	})
}

func (tc *TelegramClient) onDifferenceTooLong(ctx context.Context, date int) error {
	if tc.metadata.IsBot {
		return nil
	}
	log := tc.userLogin.Log.With().Str("action", "resync chats after difference too long").Int("since", date).Logger()
	ctx = log.WithContext(ctx)
	req := tg.MessagesGetDialogsRequest{OffsetPeer: &tg.InputPeerEmpty{}, Limit: 100}
	var prevCursor networkid.PortalID
	for {
		log.Debug().Stringer("request", &req).Msg("Fetching dialogs")
		dialogs, err := tc.getDialogs(ctx, &req)
		if err != nil {
			return fmt.Errorf("failed to get dialogs: %w", err)
		}
		messageDates := make(map[networkid.MessageID]int, len(dialogs.GetMessages()))
		for _, msg := range dialogs.GetMessages() {
			if notEmpty, ok := msg.AsNotEmpty(); ok {
				messageDates[ids.GetMessageIDFromMessage(msg)] = notEmpty.GetDate()
			}
		}
		dialogList := dialogs.GetDialogs()
		var changedDialogs []*tg.Dialog
		for _, rawDialog := range dialogList {
			dialog, ok := rawDialog.(*tg.Dialog)
			if !ok || messageDates[ids.MakeMessageID(dialog.Peer, dialog.TopMessage)] < date {
				continue
			}
			if _, isChannel := dialog.Peer.(*tg.PeerChannel); !isChannel {
				changedDialogs = append(changedDialogs, dialog)
			}
		}
		for _, dialog := range changedDialogs {
			if err = tc.handleDialogs(ctx, []tg.DialogClass{dialog}, dialogs, -1, false); err != nil {
				log.Err(err).Stringer("peer", dialog.Peer).Msg("Failed to resync dialog")
			}
		}
		if len(dialogList) == 0 {
			return nil
		}
		req.OffsetID, req.OffsetDate = getDialogOffset(dialogList, dialogs.GetMessages())
		cursorPortalID := tc.dialogToPortalKey(dialogList[len(dialogList)-1]).ID
		if req.OffsetDate < date || cursorPortalID == prevCursor {
			return nil
		}
		prevCursor = cursorPortalID
		req.OffsetPeer, _, err = tc.inputPeerForPortalID(ctx, cursorPortalID)
		if err != nil {
			return fmt.Errorf("failed to get input peer for pagination: %w", err)
		}
	}
}

func (tc *TelegramClient) dialogToPortalKey(dialog tg.DialogClass) networkid.PortalKey {
	switch v := dialog.(type) {
	case *tg.Dialog:
		return tc.makePortalKeyFromPeer(v.Peer, 0)
	case *tg.DialogFolder:
		return tc.makePortalKeyFromPeer(v.Peer, 0)
	case *tg.DialogCommunity:
		return tc.makePortalKeyFromID(ids.PeerTypeChannel, v.CommunityID, 0)
	default:
		panic(fmt.Errorf("unknown dialog type %T", dialog))
	}
}

// getDialogOffset returns the ID and date of the last dialog's top message.
// Telegram ignores offset_peer unless offset_id and offset_date are also set.
func getDialogOffset(dialogList []tg.DialogClass, messages []tg.MessageClass) (offsetID, offsetDate int) {
	for i := len(dialogList) - 1; i >= 0; i-- {
		var peer tg.PeerClass
		var topMessage int
		switch typedDialog := dialogList[i].(type) {
		case *tg.Dialog:
			peer, topMessage = typedDialog.Peer, typedDialog.TopMessage
		case *tg.DialogFolder:
			peer, topMessage = typedDialog.Peer, typedDialog.TopMessage
		default:
			continue
		}
		msgID := ids.MakeMessageID(peer, topMessage)
		for _, msg := range messages {
			if notEmpty, ok := msg.AsNotEmpty(); ok && ids.GetMessageIDFromMessage(msg) == msgID {
				return topMessage, notEmpty.GetDate()
			}
		}
	}
	return 0, 0
}

func subtractLimit(limit, count int) int {
	if limit < 0 {
		return limit
	}
	limit -= count
	if limit < 0 {
		return 0
	}
	return limit
}

func (tc *TelegramClient) resetPinnedDialogs(ctx context.Context, dialogs []tg.DialogClass) error {
	tc.metadata.PinnedDialogs = nil
	for _, dialog := range dialogs {
		if dialog.GetPinned() {
			portalKey := tc.dialogToPortalKey(dialog)
			tc.metadata.PinnedDialogs = append(tc.metadata.PinnedDialogs, portalKey.ID)
		}
	}
	return tc.userLogin.Save(ctx)
}

func (tc *TelegramClient) handleDialogs(
	ctx context.Context, dialogList []tg.DialogClass, meta tg.ModifiedMessagesDialogs, createLimit int, onLogin bool,
) error {
	users := map[int64]tg.UserClass{}
	for _, user := range meta.GetUsers() {
		users[user.GetID()] = user
	}
	chats := map[int64]tg.ChatClass{}
	for _, chat := range meta.GetChats() {
		chats[chat.GetID()] = chat
		if basicChat, ok := chat.(*tg.Chat); ok {
			if channel, ok := basicChat.MigratedTo.(*tg.InputChannel); ok {
				if err := tc.migrateChat(
					ctx,
					tc.makePortalKeyFromID(ids.PeerTypeChat, basicChat.ID, 0),
					tc.makePortalKeyFromID(ids.PeerTypeChannel, channel.ChannelID, 0),
				); err != nil {
					return fmt.Errorf("failed to migrate chat from dialogs: %w", err)
				}
			}
		}
	}
	messages := map[networkid.MessageID]tg.MessageClass{}
	for _, message := range meta.GetMessages() {
		messages[ids.GetMessageIDFromMessage(message)] = message
	}

	for i, d := range dialogList {
		var err error
		switch dialog := d.(type) {
		case *tg.Dialog:
			err = tc.syncNormalDialog(ctx, dialog, createLimit < 0 || i < createLimit, onLogin, users, chats, messages)
		case *tg.DialogCommunity:
			err = tc.syncCommunityDialog(ctx, dialog, chats)
		//case *tg.DialogFolder:
		default:
			continue
		}
		if err != nil {
			return err
		}
	}
	return nil
}

func (tc *TelegramClient) checkDialogMigrated(ctx context.Context, dialog *tg.Dialog, chats map[int64]tg.ChatClass) (bool, error) {
	peer, ok := dialog.Peer.(*tg.PeerChat)
	if !ok {
		return false, nil
	}
	chat, ok := chats[peer.ChatID].(*tg.Chat)
	if !ok {
		return false, nil
	}
	channel, ok := chat.MigratedTo.(*tg.InputChannel)
	if !ok {
		return false, nil
	}
	zerolog.Ctx(ctx).Debug().Msg("Found migrated chat in dialog list, migrating portal and skipping sync")
	return true, tc.migrateChat(
		ctx,
		tc.makePortalKeyFromID(ids.PeerTypeChat, peer.ChatID, 0),
		tc.makePortalKeyFromID(ids.PeerTypeChannel, channel.ChannelID, 0),
	)
}

func (tc *TelegramClient) syncNormalDialog(
	ctx context.Context, dialog *tg.Dialog, allowCreate, onLogin bool,
	users map[int64]tg.UserClass,
	chats map[int64]tg.ChatClass,
	messages map[networkid.MessageID]tg.MessageClass,
) error {
	log := zerolog.Ctx(ctx).With().
		Stringer("peer", dialog.Peer).
		Int("top_message", dialog.TopMessage).
		Logger()
	ctx = log.WithContext(ctx)
	log.Debug().Msg("Syncing dialog")

	if migrated, err := tc.checkDialogMigrated(ctx, dialog, chats); err != nil {
		return fmt.Errorf("failed to migrate chat from dialogs: %w", err)
	} else if migrated {
		return nil
	}

	portalKey := tc.makePortalKeyFromPeer(dialog.GetPeer(), 0)
	var fullChannel *tg.MessagesChatFull
	if peer, ok := dialog.Peer.(*tg.PeerChannel); ok && allowCreate && !onLogin {
		if channel, ok := chats[peer.ChannelID].(*tg.Channel); ok && channel.Megagroup {
			existingPortal, err := tc.main.Bridge.GetExistingPortalByKey(ctx, portalKey)
			if err != nil {
				return err
			} else if existingPortal == nil || existingPortal.MXID == "" {
				fullChannel, _, err = tc.fetchFullChannelAndMigrate(ctx, channel.ID, channel.AccessHash)
				if err != nil {
					log.Warn().Err(err).Msg("Not syncing portal because full channel info is unavailable")
					return nil
				}
			}
		}
	}
	portal, err := tc.main.Bridge.GetPortalByKey(ctx, portalKey)
	if err != nil {
		return err
	}
	if dialog.UnreadCount == 0 && !dialog.UnreadMark {
		portal.Metadata.(*PortalMetadata).ReadUpTo = dialog.TopMessage
	}

	var chatInfo *bridgev2.ChatInfo
	var forum *tg.Channel
	switch peer := dialog.Peer.(type) {
	case *tg.PeerUser:
		switch user := users[peer.UserID].(type) {
		case *tg.User:
			if user.GetDeleted() {
				log.Debug().Int64("user_id", peer.UserID).Msg("Not syncing portal because user is deleted")
				return nil
			}
			chatInfo, err = tc.getDMChatInfo(peer.UserID)
			if err != nil {
				return fmt.Errorf("failed to get dm info for %d: %w", peer.UserID, err)
			}
		default:
			log.Debug().
				Int64("user_id", peer.UserID).
				Type("user_type", user).
				Msg("Not syncing portal because user type is unsupported")
			return nil
		}
	case *tg.PeerChat:
		switch chat := chats[peer.ChatID].(type) {
		case *tg.Chat:
			// Need to get full chat info to get the member list
			chatInfo, err = tc.GetChatInfo(ctx, portal)
			if err != nil {
				log.Warn().Err(err).Msg("Not syncing portal because chat info is unavailable")
				return nil
			}
		case *tg.ChatForbidden:
			log.Debug().
				Int64("chat_id", peer.ChatID).
				Msg("Not syncing portal because chat is forbidden")
			return nil
		default:
			log.Debug().
				Int64("chat_id", peer.ChatID).
				Type("chat_type", chat).
				Msg("Not syncing portal because chat type is unsupported")
			return nil
		}
	case *tg.PeerChannel:
		switch channel := chats[peer.ChannelID].(type) {
		case *tg.Channel:
			var mfm *memberFetchMeta
			if fullChannel != nil {
				chatInfo, mfm, err = tc.wrapFullChatInfo(ctx, portal.ID, fullChannel)
			} else {
				chatInfo, mfm, err = tc.wrapChatInfo(portal.ID, channel)
			}
			if err != nil {
				log.Warn().Err(err).Msg("Failed to wrap channel info")
				return nil
			}
			err = tc.fillChannelMembers(ctx, mfm, chatInfo.Members)
			if err != nil {
				log.Err(err).Msg("Failed to get channel members")
			}
			if channel.Forum {
				forum = channel
			}
		case *tg.ChannelForbidden:
			log.Debug().
				Int64("channel_id", peer.ChannelID).
				Msg("Not syncing portal because channel is forbidden")
			return nil
		default:
			log.Debug().
				Int64("channel_id", peer.ChannelID).
				Type("channel_type", channel).
				Msg("Not syncing portal because channel type is unsupported")
			return nil
		}
	}

	topMessage := messages[ids.MakeMessageID(dialog.Peer, dialog.TopMessage)]
	if portal.MXID == "" {
		// Check what the latest message is
		if topMessage == nil {
			if dialog.TopMessage == 0 {
				log.Debug().Msg("Not syncing portal because there are no messages")
				return nil
			}
			log.Warn().Msg("TopMessage of dialog not in messages map")
		} else if topMessage.TypeID() == tg.MessageServiceTypeID {
			action := topMessage.(*tg.MessageService).Action
			if action.TypeID() == tg.MessageActionContactSignUpTypeID || action.TypeID() == tg.MessageActionHistoryClearTypeID {
				log.Debug().Str("action_type", action.TypeName()).Msg("Not syncing portal because it's a contact sign up or history clear")
				return nil
			}
		}

		if !allowCreate {
			return nil
		}
	}

	var broadcast bool
	if peer, ok := dialog.Peer.(*tg.PeerChannel); ok {
		channel, ok := chats[peer.ChannelID].(*tg.Channel)
		broadcast = ok && channel.Broadcast
	}
	tc.fillUserLocalMeta(ctx, chatInfo, dialog, notifyScopeForPeer(dialog.Peer, broadcast))

	res := tc.main.Bridge.QueueRemoteEvent(tc.userLogin, &simplevent.ChatResync{
		ChatInfo: chatInfo,
		EventMeta: simplevent.EventMeta{
			Type: bridgev2.RemoteEventChatResync,
			LogContext: func(c zerolog.Context) zerolog.Context {
				return c.Str("update", "sync")
			},
			PortalKey:    portalKey,
			CreatePortal: true,
		},
		CheckNeedsBackfillFunc: func(ctx context.Context, latestMessage *database.Message) (bool, error) {
			if latestMessage == nil {
				return true, nil
			}
			latestMessageID, err := tc.getLastTelegramMessageID(ctx, latestMessage)
			if err != nil {
				return false, err
			} else if latestMessageID == 0 {
				// The latest bridged message is a call log or pre-supergroup-migration message
				if topMessage == nil {
					return false, nil
				}
				serviceMsg, ok := topMessage.(*tg.MessageService)
				if ok && serviceMsg.Action.TypeID() == tg.MessageActionChannelMigrateFromTypeID {
					return false, nil
				}
				return true, nil
			}
			return dialog.TopMessage > latestMessageID, nil
		},
	})
	if err = resultToError(res); err != nil {
		return err
	}

	if peer, ok := dialog.Peer.(*tg.PeerChannel); ok && dialog.Pts > 0 {
		if pts, found, err := tc.ScopedStore.GetChannelPts(ctx, tc.telegramUserID, peer.ChannelID); err != nil {
			log.Err(err).Msg("Failed to get stored channel pts")
		} else if !found || pts == -1 {
			if err = tc.ScopedStore.SetChannelPts(ctx, tc.telegramUserID, peer.ChannelID, dialog.Pts); err != nil {
				log.Err(err).Msg("Failed to store channel pts from dialog")
			}
		}
	}

	if forum == nil && dialog.ReadInboxMaxID > 0 {
		// Generate a read receipt from the last known read message id
		res = tc.main.Bridge.QueueRemoteEvent(tc.userLogin, &simplevent.Receipt{
			EventMeta: simplevent.EventMeta{
				Type:      bridgev2.RemoteEventReadReceipt,
				PortalKey: portalKey,
				Sender:    tc.mySender(),
			},
			LastTarget:          ids.MakeMessageID(portalKey, dialog.ReadInboxMaxID),
			ReadUpToStreamOrder: int64(dialog.ReadInboxMaxID),
		})
		if err = resultToError(res); err != nil {
			return err
		}
	}
	if user, ok := dialog.Peer.(*tg.PeerUser); ok && user.UserID != tc.telegramUserID && dialog.ReadOutboxMaxID > 0 {
		res = tc.main.Bridge.QueueRemoteEvent(tc.userLogin, &simplevent.Receipt{
			EventMeta: simplevent.EventMeta{
				Type:      bridgev2.RemoteEventReadReceipt,
				PortalKey: portalKey,
				Sender:    tc.senderForUserID(user.UserID),
			},
			LastTarget:          ids.MakeMessageID(portalKey, dialog.ReadOutboxMaxID),
			ReadUpToStreamOrder: int64(dialog.ReadOutboxMaxID),
		})
		if err = resultToError(res); err != nil {
			return err
		}
	}
	if forum != nil && !tc.metadata.IsBot {
		if err = tc.syncForumTopics(ctx, forum.AsInputPeer(), 0); err != nil {
			log.Err(err).Msg("Failed to sync forum topics")
		}
	}
	return nil
}

func (tc *TelegramClient) syncForumTopics(ctx context.Context, peer *tg.InputPeerChannel, minTopMessage int, floodWaitOpts ...tgerr.FloodWaitOption) error {
	updateLimit := tc.main.Config.Sync.TopicUpdateLimit
	createLimit := tc.main.Config.Sync.TopicCreateLimit
	req := tg.MessagesGetForumTopicsRequest{Peer: peer}
	fetched := 0
	syncedGeneral := false
	for updateLimit != 0 {
		req.Limit = 100
		if updateLimit > 0 {
			req.Limit = min(100, updateLimit)
		}
		resp, err := APICallWithUpdates(ctx, tc, func() (resp *tg.MessagesForumTopics, err error) {
			retry := true
			for attempts := 0; retry && attempts < 5; attempts++ {
				resp, err = tc.client.API().MessagesGetForumTopics(ctx, &req)
				retry, err = tgerr.FloodWait(ctx, err, floodWaitOpts...)
			}
			return
		})
		if err != nil {
			return fmt.Errorf("failed to get forum topics: %w", err)
		}
		var channel *tg.Channel
		for _, chat := range resp.Chats {
			if chat.GetID() == peer.ChannelID {
				channel, _ = chat.(*tg.Channel)
			}
		}
		if channel == nil {
			return fmt.Errorf("channel %d not found in forum topics response", peer.ChannelID)
		}
		fetched += len(resp.Topics)
		var lastTopic *tg.ForumTopic
		for _, rawTopic := range resp.Topics {
			topic, ok := rawTopic.(*tg.ForumTopic)
			if !ok {
				continue
			}
			lastTopic = topic
			if topic.ID == 1 {
				syncedGeneral = true
				if err = tc.onOwnReadReceipt(tc.makePortalKeyFromID(ids.PeerTypeChannel, channel.ID, 0), topic.ReadInboxMaxID); err != nil {
					return err
				}
				continue
			} else if updateLimit == 0 {
				continue
			}
			updateLimit = subtractLimit(updateLimit, 1)
			allowCreate := createLimit != 0
			createLimit = subtractLimit(createLimit, 1)
			if topic.TopMessage <= minTopMessage {
				continue
			}
			if err = tc.main.Store.Topic.Add(ctx, channel.ID, topic.ID); err != nil {
				return fmt.Errorf("failed to store topic %d: %w", topic.ID, err)
			}
			portalKey := tc.makePortalKeyFromID(ids.PeerTypeChannel, channel.ID, topic.ID)
			res := tc.main.Bridge.QueueRemoteEvent(tc.userLogin, &simplevent.ChatResync{
				EventMeta: simplevent.EventMeta{
					Type: bridgev2.RemoteEventChatResync,
					LogContext: func(c zerolog.Context) zerolog.Context {
						return c.Str("update", "sync").Int("topic_id", topic.ID)
					},
					PortalKey:    portalKey,
					CreatePortal: allowCreate,
				},
				GetChatInfoFunc: func(ctx context.Context, portal *bridgev2.Portal) (*bridgev2.ChatInfo, error) {
					info, mfm, err := tc.wrapChatInfo(portal.ID, channel)
					if err != nil {
						return nil, fmt.Errorf("%w: %w", ErrChatInfoUnavailable, err)
					}
					tc.overrideChatInfoWithTopic(info, channel.ID, topic)
					if err = tc.fillTopicMembers(ctx, channel.ID, mfm, info.Members); err != nil {
						zerolog.Ctx(ctx).Err(err).Msg("Failed to get channel members")
					}
					return info, nil
				},
				CheckNeedsBackfillFunc: func(ctx context.Context, latestMessage *database.Message) (bool, error) {
					if latestMessage == nil {
						return true, nil
					}
					_, latestMessageID, err := ids.ParseMessageID(latestMessage.ID)
					return err != nil || topic.TopMessage > latestMessageID, nil
				},
			})
			if err = resultToError(res); err != nil {
				return err
			}
			if err = tc.onOwnReadReceipt(portalKey, topic.ReadInboxMaxID); err != nil {
				return err
			}
		}
		if lastTopic == nil || fetched >= resp.Count || (!resp.OrderByCreateDate && lastTopic.TopMessage <= minTopMessage) {
			break
		}
		req.OffsetTopic, req.OffsetID, req.OffsetDate = lastTopic.ID, lastTopic.TopMessage, lastTopic.Date
		if !resp.OrderByCreateDate {
			for _, msg := range resp.Messages {
				if notEmpty, ok := msg.AsNotEmpty(); ok && msg.GetID() == lastTopic.TopMessage {
					req.OffsetDate = notEmpty.GetDate()
				}
			}
		}
	}
	if !syncedGeneral {
		if err := tc.syncForumGeneralReadState(ctx, peer, floodWaitOpts...); tgerr.Is(err, "CHANNEL_FORUM_MISSING") {
			return err
		} else if err != nil {
			zerolog.Ctx(ctx).Err(err).Msg("Failed to sync forum #General read state")
		}
	}
	return nil
}

func (tc *TelegramClient) syncForumGeneralReadState(ctx context.Context, peer *tg.InputPeerChannel, floodWaitOpts ...tgerr.FloodWaitOption) error {
	generalKey := tc.makePortalKeyFromID(ids.PeerTypeChannel, peer.ChannelID, 0)
	if portal, err := tc.main.Bridge.GetExistingPortalByKey(ctx, generalKey); err != nil {
		return err
	} else if portal == nil {
		return nil
	}
	resp, err := APICallWithUpdates(ctx, tc, func() (resp *tg.MessagesForumTopics, err error) {
		retry := true
		for attempts := 0; retry && attempts < 5; attempts++ {
			resp, err = tc.client.API().MessagesGetForumTopicsByID(ctx, &tg.MessagesGetForumTopicsByIDRequest{
				Peer:   peer,
				Topics: []int{1},
			})
			retry, err = tgerr.FloodWait(ctx, err, floodWaitOpts...)
		}
		return
	})
	if err != nil {
		return err
	}
	for _, rawTopic := range resp.GetTopics() {
		if topic, ok := rawTopic.(*tg.ForumTopic); ok && topic.ID == 1 {
			return tc.onOwnReadReceipt(generalKey, topic.ReadInboxMaxID)
		}
	}
	return nil
}

func (tc *TelegramClient) syncForumTopicsInBackground(ctx context.Context, channelID int64) {
	log := zerolog.Ctx(ctx).With().Int64("channel_id", channelID).Logger()
	ctx = log.WithContext(tc.clientCtx)
	go func() {
		if channel, err := tc.getSingleChannel(ctx, channelID); err != nil {
			log.Err(err).Msg("Failed to get channel to sync forum topics")
		} else if channel.Forum && !channel.Left {
			if err = tc.syncForumTopics(ctx, channel.AsInputPeer(), 0); err != nil {
				log.Err(err).Msg("Failed to sync forum topics")
			}
		}
	}()
}

func (tc *TelegramClient) syncCommunityDialog(ctx context.Context, dialog *tg.DialogCommunity, chats map[int64]tg.ChatClass) error {
	log := zerolog.Ctx(ctx).With().
		Int64("community_id", dialog.CommunityID).
		Logger()
	log.Debug().Msg("Syncing community dialog")
	portalKey := tc.makePortalKeyFromID(ids.PeerTypeChannel, dialog.CommunityID, 0)
	portal, err := tc.main.Bridge.GetPortalByKey(ctx, portalKey)
	if err != nil {
		return err
	}
	var chatInfo *bridgev2.ChatInfo
	switch channel := chats[dialog.CommunityID].(type) {
	case *tg.Community:
		chatInfo, _, err = tc.wrapChatInfo(portal.ID, channel)
		if err != nil {
			log.Warn().Err(err).Msg("Failed to wrap community info")
			return nil
		}
	case *tg.CommunityForbidden:
		log.Debug().
			Msg("Not syncing portal because community is forbidden")
		return nil
	default:
		log.Debug().
			Int64("community_id", dialog.CommunityID).
			Type("chat_type", channel).
			Msg("Not syncing portal because community type is unsupported")
		return nil
	}

	tc.fillUserLocalMeta(ctx, chatInfo, dialog, &tg.InputNotifyChats{})

	res := tc.main.Bridge.QueueRemoteEvent(tc.userLogin, &simplevent.ChatResync{
		ChatInfo: chatInfo,
		EventMeta: simplevent.EventMeta{
			Type: bridgev2.RemoteEventChatResync,
			LogContext: func(c zerolog.Context) zerolog.Context {
				return c.Str("update", "sync")
			},
			PortalKey:    portalKey,
			CreatePortal: true,
		},
	})
	return resultToError(res)
}

func (tc *TelegramClient) getChatInfoAndSyncForumTopics(ctx context.Context, portal *bridgev2.Portal) (*bridgev2.ChatInfo, error) {
	info, err := tc.GetChatInfo(ctx, portal)
	if err == nil && portal.Metadata.(*PortalMetadata).IsForumGeneral && !tc.metadata.IsBot {
		_, channelID, _, _ := ids.ParsePortalID(portal.ID)
		tc.syncForumTopicsInBackground(ctx, channelID)
	}
	return info, err
}
