// mautrix - A Matrix-Telegram puppeting bridge.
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
	"bytes"
	"context"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/rs/zerolog"
	"go.mau.fi/util/exfmt"
	"go.mau.fi/util/exmaps"
	"go.mau.fi/util/jsontime"
	"go.mau.fi/util/ptr"
	"golang.org/x/net/html"
	"maunium.net/go/mautrix/bridgev2"
	"maunium.net/go/mautrix/bridgev2/database"
	"maunium.net/go/mautrix/bridgev2/networkid"
	"maunium.net/go/mautrix/bridgev2/simplevent"
	"maunium.net/go/mautrix/bridgev2/status"
	"maunium.net/go/mautrix/event"

	"go.mau.fi/mautrix-telegram/pkg/connector/emojis"
	"go.mau.fi/mautrix-telegram/pkg/connector/ids"
	"go.mau.fi/mautrix-telegram/pkg/connector/media"
	"go.mau.fi/mautrix-telegram/pkg/connector/store"
	"go.mau.fi/mautrix-telegram/pkg/connector/tljson"
	"go.mau.fi/mautrix-telegram/pkg/gotd/telegram/auth"
	"go.mau.fi/mautrix-telegram/pkg/gotd/tg"
	"go.mau.fi/mautrix-telegram/pkg/gotd/tgerr"
)

type IGetMessage interface {
	GetMessage() tg.MessageClass
}

type IGetMessages interface {
	GetMessages() []int
}

func (tc *TelegramClient) selfLeaveChat(ctx context.Context, portalKey networkid.PortalKey, reason error) error {
	peerType, id, _, err := ids.ParsePortalID(portalKey.ID)
	if err != nil {
		return err
	}
	if peerType == ids.PeerTypeChannel {
		tc.updatesManager.RemoveChannel(id, reason)
		topics, err := tc.main.Store.Topic.GetAll(context.WithoutCancel(ctx), id)
		if err != nil {
			return err
		}
		for _, topicID := range topics {
			res := tc.main.Bridge.QueueRemoteEvent(tc.userLogin, &simplevent.ChatDelete{
				EventMeta: simplevent.EventMeta{
					Type:      bridgev2.RemoteEventChatDelete,
					PortalKey: tc.makePortalKeyFromID(peerType, id, topicID),
					Sender:    tc.mySender(),
					LogContext: func(c zerolog.Context) zerolog.Context {
						return c.AnErr("self_leave_reason", reason)
					},
				},
				OnlyForMe: true,
			})
			if err = resultToError(res); err != nil {
				return err
			}
		}
	}
	res := tc.main.Bridge.QueueRemoteEvent(tc.userLogin, &simplevent.ChatDelete{
		EventMeta: simplevent.EventMeta{
			Type:      bridgev2.RemoteEventChatDelete,
			PortalKey: portalKey,
			Sender:    tc.mySender(),
			LogContext: func(c zerolog.Context) zerolog.Context {
				return c.AnErr("self_leave_reason", reason)
			},
		},
		OnlyForMe: true,
	})
	if err = resultToError(res); err != nil {
		return err
	}
	if peerType == ids.PeerTypeChannel {
		// This is a no-op if there's no space portal
		res = tc.main.Bridge.QueueRemoteEvent(tc.userLogin, &simplevent.ChatDelete{
			EventMeta: simplevent.EventMeta{
				Type:      bridgev2.RemoteEventChatDelete,
				PortalKey: tc.makePortalKeyFromID(peerType, id, ids.TopicIDSpaceRoom),
				Sender:    tc.mySender(),
				LogContext: func(c zerolog.Context) zerolog.Context {
					return c.AnErr("self_leave_reason", reason)
				},
			},
			OnlyForMe: true,
		})
		if err = resultToError(res); err != nil {
			return err
		}
	}
	return nil
}

func (tc *TelegramClient) onNotChannelMember(ctx context.Context, channelID int64) error {
	return tc.selfLeaveChat(ctx, tc.makePortalKeyFromID(ids.PeerTypeChannel, channelID, 0), fmt.Errorf("startup channel member check failed"))
}

func (tc *TelegramClient) onUpdateChannel(ctx context.Context, e tg.Entities, update *tg.UpdateChannel) error {
	log := zerolog.Ctx(ctx).With().
		Str("handler", "on_update_channel").
		Int64("channel_id", update.ChannelID).
		Logger()

	// TODO resync topic portals?
	portalKey := tc.makePortalKeyFromID(ids.PeerTypeChannel, update.ChannelID, 0)

	// TODO is using the info in entities safe?
	channel, ok := e.Channels[update.ChannelID]
	community, communityOK := e.Communities[update.ChannelID]
	if !ok && !communityOK {
		log.Debug().Msg("Fetching channel due to UpdateChannel event")
		chats, err := APICallWithOnlyChatUpdates(ctx, tc, func() (tg.MessagesChatsClass, error) {
			if accessHash, err := tc.ScopedStore.GetAccessHash(ctx, ids.PeerTypeChannel, update.ChannelID); err != nil {
				return nil, err
			} else {
				return tc.client.API().ChannelsGetChannels(ctx, []tg.InputChannelClass{
					&tg.InputChannel{ChannelID: update.ChannelID, AccessHash: accessHash},
				})
			}
		})
		if err != nil {
			if tgerr.Is(err, tg.ErrChannelInvalid, tg.ErrChannelPrivate) {
				return tc.selfLeaveChat(ctx, portalKey, fmt.Errorf("error fetching after UpdateChannel: %w", err))
			}
			log.Err(err).Msg("Failed to get channel info after UpdateChannel event")
			return nil
		} else if len(chats.GetChats()) != 1 {
			log.Warn().Int("chat_count", len(chats.GetChats())).Msg("Got more than 1 chat in GetChannels response")
			return nil
		}
		firstChat := chats.GetChats()[0]
		switch typedChat := firstChat.(type) {
		case *tg.Channel:
			channel = typedChat
		case *tg.Community:
			community = typedChat
		default:
			log.Error().Type("chat_type", firstChat).Msg("Expected channel, got something else. Leaving the channel.")
			return tc.selfLeaveChat(ctx, portalKey, fmt.Errorf("channel not returned in getChannels after UpdateChannel"))
		}
	}
	if (channel != nil && channel.Left) || (community != nil && community.Left) {
		log.Debug().Msg("Update was for a left channel. Leaving the channel.")
		return tc.selfLeaveChat(ctx, portalKey, fmt.Errorf("channel has left=true after UpdateChannel"))
	}
	existingPortal, err := tc.main.Bridge.GetExistingPortalByKey(ctx, portalKey)
	if err != nil {
		return err
	}
	res := tc.main.Bridge.QueueRemoteEvent(tc.userLogin, &simplevent.ChatResync{
		EventMeta: simplevent.EventMeta{
			Type:         bridgev2.RemoteEventChatResync,
			PortalKey:    portalKey,
			CreatePortal: true,
			LogContext: func(c zerolog.Context) zerolog.Context {
				return c.Str("tg_event", "updateChannel")
			},
		},
		GetChatInfoFunc: func(ctx context.Context, portal *bridgev2.Portal) (*bridgev2.ChatInfo, error) {
			var chatInfoClass tg.ChatClass
			if channel != nil {
				chatInfoClass = channel
			} else if community != nil {
				chatInfoClass = community
			} else {
				return nil, nil
			}
			chatInfo, mfm, err := tc.wrapChatInfo(portal.ID, chatInfoClass)
			if err == nil && portal.MXID == "" {
				err = tc.fillChannelMembers(ctx, mfm, chatInfo.Members)
			}
			if err != nil {
				return nil, fmt.Errorf("%w: %w", ErrChatInfoUnavailable, err)
			}
			return chatInfo, nil
		},
	})
	if err = resultToError(res); err != nil || channel == nil || !channel.Forum {
		return err
	}
	if (existingPortal == nil || existingPortal.MXID == "") && !tc.metadata.IsBot {
		tc.syncForumTopicsInBackground(ctx, update.ChannelID)
	}
	editTimeLimit := hasEditTimeLimit(channel)
	topics, err := tc.main.Store.Topic.GetAll(ctx, update.ChannelID)
	if err != nil {
		return err
	}
	for _, topicID := range topics {
		res = tc.main.Bridge.QueueRemoteEvent(tc.userLogin, &simplevent.ChatInfoChange{
			EventMeta: simplevent.EventMeta{
				Type:      bridgev2.RemoteEventChatInfoChange,
				PortalKey: tc.makePortalKeyFromID(ids.PeerTypeChannel, update.ChannelID, topicID),
				LogContext: func(c zerolog.Context) zerolog.Context {
					return c.Str("tg_event", "updateChannel").Int("topic_id", topicID)
				},
			},
			ChatInfoChange: &bridgev2.ChatInfoChange{
				ChatInfo: &bridgev2.ChatInfo{
					ExtraUpdates: func(ctx context.Context, portal *bridgev2.Portal) bool {
						return portal.Metadata.(*PortalMetadata).SetEditTimeLimit(tc.telegramUserID, editTimeLimit)
					},
				},
			},
		})
		if err = resultToError(res); err != nil {
			return err
		}
	}
	return nil
}

func telegramViewLimit(ttl int) *event.BeeperViewLimitedMedia {
	if ttl == telegramViewOnceTTL {
		return &event.BeeperViewLimitedMedia{Type: "count", Count: 1}
	} else if ttl > 0 {
		return &event.BeeperViewLimitedMedia{Type: "time", Time: jsontime.MS(time.Duration(ttl) * time.Second)}
	}
	return nil
}

func (tc *TelegramClient) onViewLimitedMediaRead(ctx context.Context, update *tg.UpdateReadMessagesContents) (err error) {
	viewedAt := time.Now()
	if date, ok := update.GetDate(); ok && date > 0 {
		viewedAt = time.Unix(int64(date), 0)
	}
	for _, msgID := range update.Messages {
		messageID := ids.MakeMessageID(int64(0), msgID)
		portalKey, ok := tc.recentMessageRooms.Get(messageID)
		if !ok {
			msg, dbErr := tc.main.Bridge.DB.Message.GetFirstPartByID(ctx, tc.loginID, messageID)
			if dbErr != nil {
				err = errors.Join(err, dbErr)
				continue
			} else if msg == nil {
				continue
			}
			portalKey = msg.Room
		}
		res := tc.main.Bridge.QueueRemoteEvent(tc.userLogin, &simplevent.EventMeta{
			Type:      bridgev2.RemoteEventUnknown,
			PortalKey: portalKey,
			PreHandleFunc: func(ctx context.Context, portal *bridgev2.Portal) {
				msg, dbErr := tc.main.Bridge.DB.Message.GetFirstPartByID(ctx, tc.loginID, messageID)
				if dbErr != nil {
					zerolog.Ctx(ctx).Err(dbErr).Msg("Failed to get viewed media")
					return
				} else if msg == nil || msg.SenderID == tc.userID {
					return
				}
				limit := msg.Metadata.(*MessageMetadata).ViewLimited
				if limit == nil {
					return
				}
				if addErr := tc.main.Bridge.DisappearLoop.Add(ctx, &database.DisappearingMessage{
					RoomID: portal.MXID, EventID: msg.MXID, Timestamp: msg.Timestamp,
					DisappearingSetting: database.DisappearingSetting{
						Type: "view_limited", DisappearAt: viewedAt.Add(limit.Time.Duration),
					},
				}); addErr != nil {
					zerolog.Ctx(ctx).Err(addErr).Msg("Failed to queue viewed media expiry")
				}
			},
		})
		err = errors.Join(err, resultToError(res))
	}
	return err
}

func (tc *TelegramClient) onUpdateNewMessage(ctx context.Context, entities tg.Entities, update IGetMessage) error {
	log := *zerolog.Ctx(ctx)
	switch msg := update.GetMessage().(type) {
	case *tg.Message:
		var isBroadcastChannel bool
		switch peer := msg.PeerID.(type) {
		case *tg.PeerChannel:
			log = log.With().Int64("channel_id", peer.ChannelID).Logger()
			if c, ok := entities.Channels[peer.ChannelID]; ok && c.Left {
				log.Debug().Msg("Received message in left channel, ignoring")
				return nil
			} else if ok && !c.GetMegagroup() {
				isBroadcastChannel = true
			}
		case *tg.PeerChat:
			log = log.With().Int64("chat_id", peer.ChatID).Logger()
			if c, ok := entities.Chats[peer.ChatID]; ok && c.Left {
				log.Debug().Msg("Received message in left chat, ignoring")
				return nil
			}
		}

		sender := tc.getEventSender(msg, isBroadcastChannel)

		if media, ok := msg.GetMedia(); ok && media.TypeID() == tg.MessageMediaContactTypeID {
			contact := media.(*tg.MessageMediaContact)
			// TODO update the corresponding puppet
			log.Info().Int64("user_id", contact.UserID).Msg("received contact")
		}

		topicID := tc.getTopicID(ctx, msg.PeerID, msg.ReplyTo)
		portalKey := tc.makePortalKeyFromPeer(msg.PeerID, topicID)
		msgID := ids.GetMessageIDFromMessage(msg)
		res := tc.main.Bridge.QueueRemoteEvent(tc.userLogin, &simplevent.Message[*tg.Message]{
			EventMeta: simplevent.EventMeta{
				Type: bridgev2.RemoteEventMessage,
				LogContext: func(c zerolog.Context) zerolog.Context {
					return c.
						Int("message_id", msg.GetID()).
						Str("sender", string(sender.Sender)).
						Str("sender_login", string(sender.SenderLogin)).
						Bool("is_from_me", sender.IsFromMe).
						Stringer("peer_id", msg.PeerID)
				},
				Sender:       sender,
				PortalKey:    portalKey,
				CreatePortal: true,
				Timestamp:    time.Unix(int64(msg.Date), 0),
				StreamOrder:  int64(msg.GetID()),
			},
			ID:                 msgID,
			Data:               msg,
			ConvertMessageFunc: tc.convertToMatrix,
		})
		tc.recentMessageRooms.Push(msgID, portalKey)
		tc.trackPendingWebPage(msg)

		if err := resultToError(res); err != nil {
			return err
		}

		if len(msg.Reactions.Results) > 0 {
			return tc.handleTelegramReactions(ctx, msg.PeerID, topicID, msg.ID, msg.Reactions, "updateNewMessage")
		}
		return nil
	case *tg.MessageService:
		err := tc.handleServiceMessage(ctx, msg)
		tc.recentMessageRooms.Push(ids.GetMessageIDFromMessage(msg), tc.makePortalKeyFromPeer(msg.PeerID, tc.getTopicID(ctx, msg.PeerID, msg.ReplyTo)))
		return err
	default:
		log.Warn().
			Type("action_type", msg).
			Msg("ignoring unknown message type")
		return nil
	}
}

func (tc *TelegramClient) getTopicID(ctx context.Context, peerID tg.PeerClass, rawReplyTo tg.MessageReplyHeaderClass) int {
	topicID := rawGetTopicID(rawReplyTo)
	if topicID != 0 {
		channelPeer, _ := peerID.(*tg.PeerChannel)
		err := tc.main.Store.Topic.Add(ctx, channelPeer.GetChannelID(), topicID)
		if err != nil {
			zerolog.Ctx(ctx).Err(err).Msg("Failed to save topic ID")
		}
	}
	return topicID
}

func rawGetTopicID(rawReplyTo tg.MessageReplyHeaderClass) int {
	switch replyTo := rawReplyTo.(type) {
	case *tg.MessageReplyHeader:
		if replyTo.ForumTopic {
			if replyTo.ReplyToTopID != 0 {
				return replyTo.ReplyToTopID
			}
			return replyTo.ReplyToMsgID
		}
	}
	return 0
}

func (tc *TelegramClient) handleServiceMessage(ctx context.Context, msg *tg.MessageService) error {
	log := zerolog.Ctx(ctx)
	sender := tc.getEventSender(msg, false)

	eventMeta := simplevent.EventMeta{
		PortalKey: tc.makePortalKeyFromPeer(msg.PeerID, tc.getTopicID(ctx, msg.PeerID, msg.ReplyTo)),
		Sender:    sender,
		Timestamp: time.Unix(int64(msg.Date), 0),
		LogContext: func(c zerolog.Context) zerolog.Context {
			return c.
				Int("message_id", msg.GetID()).
				Str("sender", string(sender.Sender)).
				Str("sender_login", string(sender.SenderLogin)).
				Bool("is_from_me", sender.IsFromMe).
				Stringer("peer_id", msg.PeerID).
				Type("action_message_type", msg.Action)
		},
		StreamOrder: int64(msg.GetID()),
	}
	switch action := msg.Action.(type) {
	case *tg.MessageActionChatEditTitle:
		res := tc.main.Bridge.QueueRemoteEvent(tc.userLogin, &simplevent.ChatInfoChange{
			EventMeta:      eventMeta.WithType(bridgev2.RemoteEventChatInfoChange),
			ChatInfoChange: &bridgev2.ChatInfoChange{ChatInfo: &bridgev2.ChatInfo{Name: &action.Title}},
		})
		return resultToError(res)
	case *tg.MessageActionChatEditPhoto:
		switch peer := msg.PeerID.(type) {
		case *tg.PeerChat:
			res := tc.main.Bridge.QueueRemoteEvent(tc.userLogin, &simplevent.ChatInfoChange{
				EventMeta: eventMeta.WithType(bridgev2.RemoteEventChatInfoChange),
				ChatInfoChange: &bridgev2.ChatInfoChange{ChatInfo: &bridgev2.ChatInfo{
					Avatar: tc.avatarFromPhoto(ctx, ids.PeerTypeChat, peer.ChatID, action.Photo),
				}},
			})
			return resultToError(res)
		case *tg.PeerChannel:
			res := tc.main.Bridge.QueueRemoteEvent(tc.userLogin, &simplevent.ChatInfoChange{
				EventMeta: eventMeta.WithType(bridgev2.RemoteEventChatInfoChange),
				ChatInfoChange: &bridgev2.ChatInfoChange{ChatInfo: &bridgev2.ChatInfo{
					Avatar: tc.avatarFromPhoto(ctx, ids.PeerTypeChannel, peer.ChannelID, action.Photo),
				}},
			})
			return resultToError(res)
		default:
			return nil
		}
	case *tg.MessageActionChatDeletePhoto:
		res := tc.main.Bridge.QueueRemoteEvent(tc.userLogin, &simplevent.ChatInfoChange{
			EventMeta:      eventMeta.WithType(bridgev2.RemoteEventChatInfoChange),
			ChatInfoChange: &bridgev2.ChatInfoChange{ChatInfo: &bridgev2.ChatInfo{Avatar: &bridgev2.Avatar{Remove: true}}},
		})
		return resultToError(res)
	case *tg.MessageActionChangeCommunity:
		if !tc.main.Config.BridgeCommunities {
			return nil
		}
		var newParentID networkid.PortalID
		if action.CommunityID != 0 {
			newParentID = ids.MakePortalID(ids.PeerTypeChannel, action.CommunityID)
		}
		res := tc.main.Bridge.QueueRemoteEvent(tc.userLogin, &simplevent.ChatInfoChange{
			EventMeta: eventMeta.WithType(bridgev2.RemoteEventChatInfoChange),
			ChatInfoChange: &bridgev2.ChatInfoChange{ChatInfo: &bridgev2.ChatInfo{
				ParentID: &newParentID,
			}},
		})
		return resultToError(res)
	case *tg.MessageActionChatAddUser:
		memberChanges := &bridgev2.ChatMemberList{
			MemberMap: map[networkid.UserID]bridgev2.ChatMember{},
		}
		for _, userID := range action.Users {
			memberChanges.MemberMap.Set(bridgev2.ChatMember{
				EventSender: tc.senderForUserID(userID),
				Membership:  event.MembershipJoin,
			})
		}
		res := tc.main.Bridge.QueueRemoteEvent(tc.userLogin, &simplevent.ChatInfoChange{
			EventMeta:      eventMeta.WithType(bridgev2.RemoteEventChatInfoChange),
			ChatInfoChange: &bridgev2.ChatInfoChange{MemberChanges: memberChanges},
		})
		return resultToError(res)
	case *tg.MessageActionChatJoinedByLink, *tg.MessageActionChatJoinedByRequest, *tg.MessageActionChatJoinedViaCommunity:
		res := tc.main.Bridge.QueueRemoteEvent(tc.userLogin, &simplevent.ChatInfoChange{
			EventMeta: eventMeta.WithType(bridgev2.RemoteEventChatInfoChange),
			ChatInfoChange: &bridgev2.ChatInfoChange{
				MemberChanges: &bridgev2.ChatMemberList{
					MemberMap: bridgev2.ChatMemberMap{}.Set(bridgev2.ChatMember{
						EventSender: sender,
						Membership:  event.MembershipJoin,
					}),
				},
			},
		})
		return resultToError(res)
	case *tg.MessageActionChatDeleteUser:
		if action.UserID == tc.telegramUserID {
			return tc.selfLeaveChat(ctx, eventMeta.PortalKey, fmt.Errorf("delete user event for chat"))
		}
		res := tc.main.Bridge.QueueRemoteEvent(tc.userLogin, &simplevent.ChatInfoChange{
			EventMeta: eventMeta.WithType(bridgev2.RemoteEventChatInfoChange),
			ChatInfoChange: &bridgev2.ChatInfoChange{
				MemberChanges: &bridgev2.ChatMemberList{
					MemberMap: bridgev2.ChatMemberMap{}.Set(bridgev2.ChatMember{
						EventSender:    tc.senderForUserID(action.UserID),
						Membership:     event.MembershipLeave,
						PrevMembership: event.MembershipJoin,
					}),
				},
			},
		})
		return resultToError(res)
	case *tg.MessageActionChatCreate:
		res := tc.main.Bridge.QueueRemoteEvent(tc.userLogin, &simplevent.Message[any]{
			EventMeta: eventMeta.WithType(bridgev2.RemoteEventMessage).WithCreatePortal(true),
			ID:        ids.GetMessageIDFromMessage(msg),
			ConvertMessageFunc: func(ctx context.Context, portal *bridgev2.Portal, intent bridgev2.MatrixAPI, data any) (*bridgev2.ConvertedMessage, error) {
				return &bridgev2.ConvertedMessage{
					Parts: []*bridgev2.ConvertedMessagePart{{
						Type: event.EventMessage,
						Content: &event.MessageEventContent{
							MsgType: event.MsgNotice,
							Body:    "Created the group",
						},
					}},
				}, nil
			},
		})
		return resultToError(res)

	case *tg.MessageActionChannelCreate:
		res := tc.main.Bridge.QueueRemoteEvent(tc.userLogin, &simplevent.ChatResync{
			EventMeta: eventMeta.
				WithType(bridgev2.RemoteEventChatResync).
				WithCreatePortal(true),
			GetChatInfoFunc: tc.GetChatInfo,
		})
		if err := resultToError(res); err != nil {
			return err
		}
		res = tc.main.Bridge.QueueRemoteEvent(tc.userLogin, &simplevent.Message[any]{
			EventMeta: eventMeta.WithType(bridgev2.RemoteEventMessage),
			ID:        ids.GetMessageIDFromMessage(msg),
			ConvertMessageFunc: func(ctx context.Context, portal *bridgev2.Portal, intent bridgev2.MatrixAPI, data any) (*bridgev2.ConvertedMessage, error) {
				return &bridgev2.ConvertedMessage{
					Parts: []*bridgev2.ConvertedMessagePart{
						{
							Type:    event.EventMessage,
							Content: &event.MessageEventContent{MsgType: event.MsgNotice, Body: "Created the group"},
						},
					},
				}, nil
			},
		})
		return resultToError(res)
	case *tg.MessageActionSetMessagesTTL:
		setting := database.DisappearingSetting{
			Type:  event.DisappearingTypeAfterSend,
			Timer: time.Duration(action.Period) * time.Second,
		}.Normalize()
		res := tc.main.Bridge.QueueRemoteEvent(tc.userLogin, &simplevent.ChatInfoChange{
			EventMeta: eventMeta.WithType(bridgev2.RemoteEventChatInfoChange),
			ChatInfoChange: &bridgev2.ChatInfoChange{
				ChatInfo: &bridgev2.ChatInfo{
					Disappear: &setting,
				},
			},
		})
		return resultToError(res)
	case *tg.MessageActionPhoneCall:
		var body strings.Builder
		if action.Video {
			body.WriteString("Video call ")
		} else {
			body.WriteString("Call ")
		}
		switch action.Reason.(type) {
		case *tg.PhoneCallDiscardReasonMissed:
			body.WriteString("missed")
		case *tg.PhoneCallDiscardReasonDisconnect:
			body.WriteString("disconnected")
		case *tg.PhoneCallDiscardReasonHangup, nil:
			body.WriteString("ended")
		case *tg.PhoneCallDiscardReasonBusy:
			body.WriteString("rejected")
		default:
			log.Warn().Stringer("end_reason", action.Reason).Msg("Unknown call end reason")
			return nil
		}

		if action.Duration > 0 {
			body.WriteString(" (")
			body.WriteString(exfmt.Duration(time.Duration(action.Duration) * time.Second))
			body.WriteString(")")
		}

		res := tc.main.Bridge.QueueRemoteEvent(tc.userLogin, &simplevent.Message[any]{
			EventMeta: eventMeta.WithType(bridgev2.RemoteEventMessage),
			ID:        ids.GetMessageIDFromMessage(msg),
			ConvertMessageFunc: func(ctx context.Context, portal *bridgev2.Portal, intent bridgev2.MatrixAPI, data any) (*bridgev2.ConvertedMessage, error) {
				return &bridgev2.ConvertedMessage{
					Parts: []*bridgev2.ConvertedMessagePart{
						{
							Type:    event.EventMessage,
							Content: &event.MessageEventContent{MsgType: event.MsgNotice, Body: body.String()},
						},
					},
				}, nil
			},
		})
		return resultToError(res)
	case *tg.MessageActionGroupCall:
		var body string
		if action.Duration == 0 {
			body = "Started a video chat"
		} else {
			body = fmt.Sprintf("Ended the video chat (%s)", exfmt.Duration(time.Duration(action.Duration)*time.Second))
		}

		res := tc.main.Bridge.QueueRemoteEvent(tc.userLogin, &simplevent.Message[any]{
			EventMeta: eventMeta.WithType(bridgev2.RemoteEventMessage),
			ID:        ids.GetMessageIDFromMessage(msg),
			ConvertMessageFunc: func(ctx context.Context, portal *bridgev2.Portal, intent bridgev2.MatrixAPI, data any) (*bridgev2.ConvertedMessage, error) {
				return &bridgev2.ConvertedMessage{
					Parts: []*bridgev2.ConvertedMessagePart{{
						Type: event.EventMessage,
						Content: &event.MessageEventContent{
							MsgType: event.MsgNotice,
							Body:    body,
							BeeperActionMessage: &event.BeeperActionMessage{
								Type:     event.BeeperActionMessageCall,
								CallType: event.BeeperActionMessageCallTypeVideo,
							},
						},
					}},
				}, nil
			},
		})
		return resultToError(res)
	case *tg.MessageActionInviteToGroupCall:
		var body, formatted strings.Builder
		var mentions event.Mentions
		body.WriteString("Invited ")
		formatted.WriteString("Invited ")
		for i, userID := range action.Users {
			if i > 0 {
				body.WriteString(", ")
				formatted.WriteString(", ")
			}

			if ghost, err := tc.main.Bridge.GetGhostByID(ctx, ids.MakeUserID(userID)); err != nil {
				return err
			} else {
				name := ghost.Name
				if username, err := tc.main.Store.Username.Get(ctx, ids.PeerTypeUser, userID); err == nil && username != "" {
					name = "@" + username
				}

				mentions.UserIDs = append(mentions.UserIDs, ghost.Intent.GetMXID())
				body.WriteString(name)
				formatted.WriteString(fmt.Sprintf(`<a href="%s">%s</a>`, ghost.Intent.GetMXID().URI().MatrixToURL(), html.EscapeString(name)))
			}
		}
		body.WriteString(" to the video chat")
		formatted.WriteString(" to the video chat")
		res := tc.main.Bridge.QueueRemoteEvent(tc.userLogin, &simplevent.Message[any]{
			EventMeta: eventMeta.WithType(bridgev2.RemoteEventMessage),
			ID:        ids.GetMessageIDFromMessage(msg),
			ConvertMessageFunc: func(ctx context.Context, portal *bridgev2.Portal, intent bridgev2.MatrixAPI, data any) (*bridgev2.ConvertedMessage, error) {
				return &bridgev2.ConvertedMessage{
					Parts: []*bridgev2.ConvertedMessagePart{{
						Type: event.EventMessage,
						Content: &event.MessageEventContent{
							MsgType:       event.MsgNotice,
							Body:          body.String(),
							Format:        event.FormatHTML,
							FormattedBody: formatted.String(),
							Mentions:      &mentions,
						},
					}},
				}, nil
			},
		})
		return resultToError(res)
	case *tg.MessageActionGroupCallScheduled:
		start := time.Unix(int64(action.ScheduleDate), 0)
		res := tc.main.Bridge.QueueRemoteEvent(tc.userLogin, &simplevent.Message[any]{
			EventMeta: eventMeta.
				WithType(bridgev2.RemoteEventMessage).
				WithSender(bridgev2.EventSender{}), // Telegram shows it as not coming from a specific user
			ID: ids.GetMessageIDFromMessage(msg),
			ConvertMessageFunc: func(ctx context.Context, portal *bridgev2.Portal, intent bridgev2.MatrixAPI, data any) (*bridgev2.ConvertedMessage, error) {
				return &bridgev2.ConvertedMessage{
					Parts: []*bridgev2.ConvertedMessagePart{{
						Type: event.EventMessage,
						Content: &event.MessageEventContent{
							MsgType: event.MsgNotice,
							Body:    fmt.Sprintf("Video chat scheduled for %s", start.Format("Jan 2, 15:04")),
						},
					}},
				}, nil
			},
		})
		return resultToError(res)

	case *tg.MessageActionChatMigrateTo:
		log.Debug().
			Str("old_portal_id", string(eventMeta.PortalKey.ID)).
			Int64("channel_id", action.ChannelID).
			Msg("MessageActionChatMigrateTo")
		newPortalKey := tc.makePortalKeyFromID(ids.PeerTypeChannel, action.ChannelID, 0)
		tc.chatMigrateSender.Set(action.ChannelID, sender)
		if err := tc.migrateChat(ctx, eventMeta.PortalKey, newPortalKey); err != nil {
			log.Err(err).Msg("Failed to migrate chat to channel")
			return err
		}
		return nil

	case *tg.MessageActionChannelMigrateFrom:
		oldPortalKey := tc.makePortalKeyFromID(ids.PeerTypeChat, action.ChatID, 0)
		if err := tc.migrateChat(ctx, oldPortalKey, eventMeta.PortalKey); err != nil {
			return err
		}
		// We want the message id of MigrateFrom with the sender of MigrateTo,
		// because MigrateFrom has no sender and MigrateTo has a message ID in the old scope.
		ch, ok := msg.PeerID.(*tg.PeerChannel)
		if ok {
			senderOverride, ok := tc.chatMigrateSender.Pop(ch.ChannelID)
			if ok {
				eventMeta = eventMeta.WithSender(senderOverride)
			}
		}
		res := tc.main.Bridge.QueueRemoteEvent(tc.userLogin, &simplevent.Message[any]{
			EventMeta: eventMeta.
				WithType(bridgev2.RemoteEventMessage),
			ID: ids.GetMessageIDFromMessage(msg),
			ConvertMessageFunc: func(ctx context.Context, portal *bridgev2.Portal, intent bridgev2.MatrixAPI, data any) (*bridgev2.ConvertedMessage, error) {
				return &bridgev2.ConvertedMessage{
					Parts: []*bridgev2.ConvertedMessagePart{{
						Type: event.EventMessage,
						Content: &event.MessageEventContent{
							MsgType: event.MsgNotice,
							Body:    "Upgraded this group to a supergroup",

							BeeperActionMessage: &event.BeeperActionMessage{
								Type: "telegram_supergroup_upgrade",
							},
						},
					}},
				}, nil
			},
		})
		return resultToError(res)

	case *tg.MessageActionTopicCreate:
		channelPeer, _ := msg.PeerID.(*tg.PeerChannel)
		err := tc.main.Store.Topic.Add(ctx, channelPeer.GetChannelID(), msg.ID)
		if err != nil {
			return fmt.Errorf("failed to store new topic: %w", err)
		}
		res := tc.main.Bridge.QueueRemoteEvent(tc.userLogin, &simplevent.ChatResync{
			EventMeta: eventMeta.
				WithPortalKey(tc.makePortalKeyFromPeer(msg.PeerID, msg.ID)).
				WithType(bridgev2.RemoteEventChatResync).
				WithCreatePortal(true),
			GetChatInfoFunc: tc.GetChatInfo,
		})
		return resultToError(res)
	case *tg.MessageActionPinMessage:
		var replyTo *networkid.MessageOptionalPartID
		if header, ok := msg.ReplyTo.(*tg.MessageReplyHeader); ok && header.ReplyToMsgID != 0 {
			replyTo = &networkid.MessageOptionalPartID{MessageID: ids.MakeMessageID(msg.PeerID, header.ReplyToMsgID)}
		}
		res := tc.main.Bridge.QueueRemoteEvent(tc.userLogin, &simplevent.Message[any]{
			EventMeta: eventMeta.WithType(bridgev2.RemoteEventMessage),
			ID:        ids.GetMessageIDFromMessage(msg),
			ConvertMessageFunc: func(ctx context.Context, portal *bridgev2.Portal, intent bridgev2.MatrixAPI, data any) (*bridgev2.ConvertedMessage, error) {
				return &bridgev2.ConvertedMessage{
					ReplyTo: replyTo,
					Parts: []*bridgev2.ConvertedMessagePart{{
						Type:    event.EventMessage,
						Content: &event.MessageEventContent{MsgType: event.MsgNotice, Body: "Pinned a message"},
					}},
				}, nil
			},
		})
		return resultToError(res)
	case *tg.MessageActionTopicEdit:
		// TODO specific changes?
		res := tc.main.Bridge.QueueRemoteEvent(tc.userLogin, &simplevent.ChatResync{
			EventMeta: eventMeta.
				WithType(bridgev2.RemoteEventChatResync).
				WithCreatePortal(true),
			GetChatInfoFunc: tc.GetChatInfo,
		})
		return resultToError(res)
	case *tg.MessageActionContactSignUp:
		return tc.queueServiceNotice(eventMeta, msg, "Joined Telegram")
	case *tg.MessageActionScreenshotTaken:
		return tc.queueServiceNotice(eventMeta, msg, "Took a screenshot")
	case *tg.MessageActionCustomAction:
		return tc.queueServiceNotice(eventMeta, msg, action.Message)
	case *tg.MessageActionBoostApply:
		if action.Boosts > 1 {
			return tc.queueServiceNotice(eventMeta, msg, fmt.Sprintf("Boosted the group %d times", action.Boosts))
		}
		return tc.queueServiceNotice(eventMeta, msg, "Boosted the group")
	case *tg.MessageActionSetChatTheme:
		body := "Changed the chat theme"
		if theme, ok := action.Theme.(*tg.ChatTheme); ok && theme.Emoticon == "" {
			body = "Disabled the chat theme"
		} else if ok {
			body = fmt.Sprintf("Changed the chat theme to %s", theme.Emoticon)
		}
		return tc.queueServiceNotice(eventMeta, msg, body)
	case *tg.MessageActionSetChatWallPaper:
		return tc.queueServiceNotice(eventMeta, msg, "Set a new wallpaper for this chat")
	case *tg.MessageActionGiftPremium:
		return tc.queueServiceNotice(eventMeta, msg, withGiftMessage("Sent a gift: "+premiumMonthsText(action.Days), action.Message))
	case *tg.MessageActionGiftCode:
		return tc.queueServiceNotice(eventMeta, msg, withGiftMessage("Sent a gift: "+premiumMonthsText(action.Days), action.Message))
	case *tg.MessageActionGiftStars:
		return tc.queueServiceNotice(eventMeta, msg, "Sent a gift: "+starsText(int(action.Stars)))
	case *tg.MessageActionStarGift:
		body := "Sent a gift"
		switch gift := action.Gift.(type) {
		case *tg.StarGift:
			body = "Sent a gift for " + starsText(int(gift.Stars))
			if gift.Title != "" {
				body += ": " + gift.Title
			}
		case *tg.StarGiftUnique:
			body = fmt.Sprintf("Sent a unique collectible item: %s #%d", gift.Title, gift.Num)
		}
		return tc.queueServiceNotice(eventMeta, msg, withGiftMessage(body, action.Message))
	case *tg.MessageActionStarGiftUnique:
		body := "Unique collectible"
		if action.Upgrade {
			body = "Turned the gift into a unique collectible"
		} else if resale, ok := action.GetResaleAmount(); ok {
			body = "Sent a gift"
			if stars, ok := resale.(*tg.StarsAmount); ok {
				body = "Sent a gift for " + starsText(int(stars.Amount))
			}
		} else if action.Transferred {
			body = "Transferred a gift"
		}
		if gift, ok := action.Gift.(*tg.StarGiftUnique); ok {
			body += fmt.Sprintf(": %s #%d", gift.Title, gift.Num)
		}
		return tc.queueServiceNotice(eventMeta, msg, body)
	default:
		log.Warn().
			Type("action_type", action).
			Msg("ignoring unknown action type")
		return nil
	}
}

var monthsPluralizer = exfmt.Pluralizable("month")

func premiumMonthsText(days int) string {
	return fmt.Sprintf("%s of Telegram Premium", monthsPluralizer(days/30))
}

var starsText = exfmt.Pluralizable("Star")

func withGiftMessage(body string, message tg.TextWithEntities) string {
	if message.Text == "" {
		return body
	}
	return body + "\n\n" + message.Text
}

func (tc *TelegramClient) queueServiceNotice(eventMeta simplevent.EventMeta, msg *tg.MessageService, body string) error {
	res := tc.main.Bridge.QueueRemoteEvent(tc.userLogin, &simplevent.Message[any]{
		EventMeta: eventMeta.WithType(bridgev2.RemoteEventMessage),
		ID:        ids.GetMessageIDFromMessage(msg),
		ConvertMessageFunc: func(ctx context.Context, portal *bridgev2.Portal, intent bridgev2.MatrixAPI, data any) (*bridgev2.ConvertedMessage, error) {
			return &bridgev2.ConvertedMessage{
				Parts: []*bridgev2.ConvertedMessagePart{{
					Type:    event.EventMessage,
					Content: &event.MessageEventContent{MsgType: event.MsgNotice, Body: body},
				}},
			}, nil
		},
	})
	return resultToError(res)
}

func (tc *TelegramClient) migrateChat(ctx context.Context, oldPortalKey, newPortalKey networkid.PortalKey) error {
	if affected, err := tc.main.Store.NamespaceMigratedMessages(ctx, tc.main.Bridge.ID, oldPortalKey); err != nil {
		return fmt.Errorf("failed to namespace pre-migration messages: %w", err)
	} else if affected > 0 {
		zerolog.Ctx(ctx).Debug().
			Stringer("old_portal_key", oldPortalKey).
			Stringer("new_portal_key", newPortalKey).
			Int64("affected_messages", affected).
			Msg("Namespaced messages from pre-migration minigroup")
	}

	if tc.main.Config.AlwaysTombstoneOnSupergroupMigration {
		newPortal, err := tc.main.Bridge.GetPortalByKey(ctx, newPortalKey)
		if err != nil {
			return fmt.Errorf("failed to get new portal for chat migration: %w", err)
		}
		info, err := tc.GetChatInfo(ctx, newPortal)
		if err != nil {
			return fmt.Errorf("failed to get chat info for new portal: %w", err)
		}
		err = newPortal.CreateMatrixRoom(ctx, tc.userLogin, info)
		if err != nil {
			return fmt.Errorf("failed to create Matrix room for new portal: %w", err)
		}
	}

	result, portal, err := tc.main.Bridge.ReIDPortal(ctx, oldPortalKey, newPortalKey)
	if err != nil {
		return fmt.Errorf("failed to re-ID portal: %w", err)
	} else if result == bridgev2.ReIDResultSourceReIDd || result == bridgev2.ReIDResultTargetDeletedAndSourceReIDd {
		// If the source portal is re-ID'd, we need to sync metadata and participants.
		// If the source is deleted, then it doesn't matter, any existing target will already be correct
		info, err := tc.GetChatInfo(ctx, portal)
		if err != nil {
			zerolog.Ctx(ctx).Err(err).Msg("Failed to get chat info after re-ID")
			if tgerr.Is(err, tg.ErrChannelPrivate) {
				go func() {
					select {
					case <-time.After(5 * time.Second):
					case <-ctx.Done():
						return
					}
					zerolog.Ctx(ctx).Debug().Msg("Retrying GetChatInfo after re-ID")
					info, err := tc.GetChatInfo(ctx, portal)
					if err != nil {
						zerolog.Ctx(ctx).Err(err).Msg("Failed to get chat info after re-ID retry")
					} else {
						portal.UpdateInfo(ctx, info, tc.userLogin, nil, time.Time{})
					}
				}()
			}
		} else {
			portal.UpdateInfo(ctx, info, tc.userLogin, nil, time.Time{})
		}
	}
	return nil
}

type eventSenderable interface {
	GetOut() bool
	GetFromID() (tg.PeerClass, bool)
	GetPeerID() tg.PeerClass
}

type extendedEventSenderable interface {
	eventSenderable
	GetGuestchatViaFrom() (value tg.PeerClass, ok bool)
}

func (tc *TelegramClient) getEventSender(msg eventSenderable, isBroadcastChannel bool) bridgev2.EventSender {
	if isBroadcastChannel && msg.GetPeerID().TypeID() == tg.PeerChannelTypeID {
		// Always send as the channel in broadcast channels. We set a
		// per-message profile to indicate the actual user it was from.
		return tc.getPeerSender(msg.GetPeerID())
	}

	if msg.GetOut() {
		return tc.mySender()
	}

	var peer tg.PeerClass
	var ok bool
	var extended extendedEventSenderable
	if extended, ok = msg.(extendedEventSenderable); ok {
		peer, ok = extended.GetGuestchatViaFrom()
	}
	if !ok {
		peer, ok = msg.GetFromID()
	}
	if !ok {
		peer = msg.GetPeerID()
	}
	return tc.getPeerSender(peer)
}

func (tc *TelegramClient) getPeerSender(peer tg.PeerClass) bridgev2.EventSender {
	switch from := peer.(type) {
	case *tg.PeerUser:
		return tc.senderForUserID(from.UserID)
	case *tg.PeerChannel:
		return bridgev2.EventSender{
			Sender: ids.MakeChannelUserID(from.ChannelID),
		}
	default:
		panic(fmt.Sprintf("couldn't determine sender (peer: %+v)", peer))
	}
}

func (tc *TelegramClient) onUserName(ctx context.Context, e tg.Entities, update *tg.UpdateUserName) error {
	ghost, err := tc.main.Bridge.GetGhostByID(ctx, ids.MakeUserID(update.UserID))
	if err != nil {
		return err
	}
	meta := ghost.Metadata.(*GhostMetadata)

	userInfo := bridgev2.UserInfo{Identifiers: []string{}}

	for _, ident := range ghost.Identifiers {
		if !strings.HasPrefix(ident, "telegram:") {
			userInfo.Identifiers = append(userInfo.Identifiers, ident)
		}
	}
	for _, username := range update.Usernames {
		if username.Active {
			userInfo.Identifiers = append(userInfo.Identifiers, fmt.Sprintf("telegram:%s", username.Username))
		}
	}
	slices.Sort(userInfo.Identifiers)
	userInfo.Identifiers = slices.Compact(userInfo.Identifiers)
	firstUsername := primaryUsername("", update.Usernames)
	err = tc.main.Store.Username.Set(ctx, ids.PeerTypeUser, update.UserID, firstUsername)
	if err != nil {
		return fmt.Errorf("failed to store username: %w", err)
	}

	name := tc.main.Config.FormatDisplayname(update.FirstName, update.LastName, firstUsername, false, update.UserID)
	userInfo.Name = &name
	if meta.ContactSource != 0 && meta.ContactSource != tc.telegramUserID && !tc.main.Config.ContactNames {
		// TODO fetch full info to accurately detect if the user is a contact or not
		userInfo.Name = nil
	} else if meta.SourceIsContact && meta.ContactSource == tc.telegramUserID {
		userInfo.Name = nil
	}

	ghost.UpdateInfo(ctx, &userInfo)
	if ghost.ID == tc.userID {
		tc.updateRemoteProfile(ctx, &tg.User{
			Self:      true,
			ID:        update.UserID,
			FirstName: update.FirstName,
			LastName:  update.LastName,
			Username:  firstUsername,
			Usernames: update.Usernames,
		}, ghost)
	}

	return nil
}

func (tc *TelegramClient) onDeleteMessages(ctx context.Context, channelID int64, update IGetMessages) error {
	messages := update.GetMessages()

	if !tc.main.Config.ShouldBridgeDeletion(len(messages)) {
		zerolog.Ctx(ctx).Debug().
			Int64("channel_id", channelID).
			Int("deleted_message_count", len(messages)).
			Msg("Ignoring delete message event with too many targets")
		return nil
	}

	start := time.Now()
	for _, messageID := range messages {
		wrappedMessageID := ids.MakeMessageID(channelID, messageID)
		var portalKey networkid.PortalKey
		var ok bool
		if portalKey, ok = tc.recentMessageRooms.Get(wrappedMessageID); ok {
			// key found in cache
		} else if parts, err := tc.main.Bridge.DB.Message.GetAllPartsByID(ctx, tc.loginID, wrappedMessageID); err != nil {
			return err
		} else if len(parts) > 0 {
			portalKey = parts[0].Room
		} else if channelID != 0 {
			// This won't work for topics, but should work for any other channels
			portalKey = tc.makePortalKeyFromPeer(&tg.PeerChannel{ChannelID: channelID}, 0)
		} else {
			zerolog.Ctx(ctx).Debug().
				Int("message_id", messageID).
				Msg("Ignoring delete of unknown message")
			continue
		}
		res := tc.main.Bridge.QueueRemoteEvent(tc.userLogin, &simplevent.MessageRemove{
			EventMeta: simplevent.EventMeta{
				Type:      bridgev2.RemoteEventMessageRemove,
				PortalKey: portalKey,
			},
			TargetMessage:   wrappedMessageID,
			HidePlaceholder: true,
		})
		if err := resultToError(res); err != nil {
			return err
		}
	}
	end := time.Since(start)
	tc.userLogin.TrackAnalytics("Telegram Message Deletion", map[string]any{
		"duration_ms": end.Milliseconds(),
		"count":       len(messages),
		"is_channel":  channelID != 0,
	})
	return nil
}

func (tc *TelegramClient) updateGhost(ctx context.Context, userID int64, user *tg.User) (*bridgev2.UserInfo, error) {
	ghost, err := tc.main.Bridge.GetGhostByID(ctx, ids.MakeUserID(userID))
	if err != nil {
		return nil, err
	}
	userInfo, err := tc.wrapUserInfo(ctx, user, ghost)
	if err != nil {
		return nil, err
	}
	ghost.UpdateInfo(ctx, userInfo)

	if !user.Min && ghost.ID == tc.userID && tc.updateRemoteProfile(ctx, user, ghost) {
		tc.userLogin.BridgeState.Send(status.BridgeState{StateEvent: status.StateConnected})
	}

	return userInfo, nil
}

func (tc *TelegramClient) updateChannel(ctx context.Context, channel *tg.Channel) (*bridgev2.UserInfo, error) {
	// TODO resync portal metadata?
	userInfo, err := tc.wrapChannelGhostInfo(ctx, channel)
	if err != nil {
		return nil, err
	}
	ghost, err := tc.main.Bridge.GetGhostByID(ctx, ids.MakeChannelUserID(channel.ID))
	if err != nil {
		return nil, err
	}
	ghost.UpdateInfo(ctx, userInfo)
	return userInfo, nil
}

const updateHandlerStuck status.BridgeStateErrorCode = "tg-update-handler-stuck"
const getDifferenceStuck status.BridgeStateErrorCode = "tg-get-difference-stuck"

func (tc *TelegramClient) onDifferenceStuck(stuck bool, err error) {
	if stuck {
		tc.userLogin.Log.Warn().Err(err).Msg("Getting difference has been failing for a while, sending bridge state")
		tc.userLogin.BridgeState.Send(status.BridgeState{
			StateEvent: status.StateUnknownError,
			Error:      getDifferenceStuck,
			Message:    "Telegram is failing to send new messages",
			Info: map[string]any{
				"go_error": err.Error(),
			},
		})
	} else if tc.userLogin.BridgeState.GetPrevUnsent().Error == getDifferenceStuck {
		tc.userLogin.BridgeState.Send(status.BridgeState{
			StateEvent: status.StateConnected,
			Info: map[string]any{
				"update_reason": "getting difference succeeded",
			},
		})
	}
}

func (tc *TelegramClient) onEntitiesWrapper(ctx context.Context, users []tg.UserClass, chats []tg.ChatClass) error {
	if len(users) == 0 && len(chats) == 0 {
		return nil
	}
	return tc.runWithStuckCheck(ctx, func() error {
		return tc.onEntities(ctx, users, chats)
	})
}

func (tc *TelegramClient) dispatchUpdates(ctx context.Context, updates tg.UpdatesClass) error {
	if u, ok := updates.(*tg.Updates); ok {
		if err := tc.onEntitiesWrapper(ctx, u.Users, u.Chats); err != nil {
			zerolog.Ctx(ctx).Err(err).Msg("Failed to handle entities in updates")
		}
	}
	return tc.dispatcher.Handle(ctx, updates)
}

func (tc *TelegramClient) onUpdateWrapper(ctx context.Context, e tg.Entities, upd tg.UpdateClass) error {
	return tc.runWithStuckCheck(ctx, func() error {
		return tc.onUpdate(ctx, e, upd)
	})
}

func (tc *TelegramClient) runWithStuckCheck(ctx context.Context, fn func() error) error {
	doneChan := make(chan error, 1)
	go func() {
		doneChan <- fn()
	}()
	ticker := time.NewTicker(10 * time.Second)
	defer ticker.Stop()
	startedAt := time.Now()
	bridgeStateUpdated := false
	for {
		select {
		case <-ticker.C:
			zerolog.Ctx(ctx).Warn().
				Time("started_at", startedAt).
				Msg("Telegram update handling is taking long")
			if time.Since(startedAt) > 3*time.Minute && !bridgeStateUpdated {
				bridgeStateUpdated = true
				tc.userLogin.BridgeState.Send(status.BridgeState{
					StateEvent: status.StateUnknownError,
					Error:      updateHandlerStuck,
					Message:    "Processing messages from Telegram is stuck",
				})
			}
		case err := <-doneChan:
			if bridgeStateUpdated && tc.userLogin.BridgeState.GetPrevUnsent().Error == updateHandlerStuck {
				tc.userLogin.BridgeState.Send(status.BridgeState{
					StateEvent: status.StateConnected,
					Info: map[string]any{
						"update_reason": "finished processing slow update",
					},
				})
			}
			if errors.Is(err, ErrChatInfoUnavailable) {
				zerolog.Ctx(ctx).Warn().Err(err).Msg("Update handling failed due to chat info fetch error")
				return nil
			} else if tgErr, ok := tgerr.As(err); ok && tgErr.Code >= 400 && tgErr.Code < 500 && tgErr.Code != 420 && !auth.IsUnauthorized(err) {
				zerolog.Ctx(ctx).Warn().Err(err).Msg("Update handling failed due to Telegram API error")
				return nil
			}
			return err
		}
	}
}

func (tc *TelegramClient) onEntities(ctx context.Context, users []tg.UserClass, chats []tg.ChatClass) error {
	for userID, user := range tg.UserClassArray(users).NotEmptyToMap() {
		zerolog.Ctx(ctx).Trace().Stringer("user", user).Msg("Raw user info in update")
		if _, err := tc.updateGhost(ctx, userID, user); err != nil {
			return err
		}
	}
	for chatID, chat := range tg.ChatClassArray(chats).ChatToMap() {
		zerolog.Ctx(ctx).Trace().Stringer("chat", chat).Msg("Raw chat info in update")
		if chat.GetLeft() {
			// TODO don't ignore errors
			tc.selfLeaveChat(ctx, tc.makePortalKeyFromID(ids.PeerTypeChat, chatID, 0), fmt.Errorf("left flag in entity update"))
		}
	}
	for _, channel := range tg.ChatClassArray(chats).ChannelToMap() {
		zerolog.Ctx(ctx).Trace().Stringer("channel", channel).Msg("Raw channel info in update")
		if channel.GetLeft() {
			tc.selfLeaveChat(ctx, tc.makePortalKeyFromID(ids.PeerTypeChannel, channel.ID, 0), fmt.Errorf("left flag in entity update"))
			ctx = context.WithoutCancel(ctx)
		}
		if _, err := tc.updateChannel(ctx, channel); err != nil {
			return err
		}
	}
	return nil
}

func (tc *TelegramClient) onUpdate(ctx context.Context, e tg.Entities, upd tg.UpdateClass) error {
	zerolog.Ctx(ctx).Trace().Stringer("update", upd).Msg("Raw update")
	switch update := upd.(type) {
	case *tg.UpdateNewMessage:
		return tc.onUpdateNewMessage(ctx, e, update)
	case *tg.UpdateNewChannelMessage:
		return tc.onUpdateNewMessage(ctx, e, update)
	case *tg.UpdateChannel:
		return tc.onUpdateChannel(ctx, e, update)
	case *tg.UpdateUserName:
		return tc.onUserName(ctx, e, update)
	case *tg.UpdateReadMessagesContents:
		return tc.onViewLimitedMediaRead(ctx, update)
	case *tg.UpdateDeleteMessages:
		return tc.onDeleteMessages(ctx, 0, update)
	case *tg.UpdateDeleteChannelMessages:
		return tc.onDeleteMessages(ctx, update.ChannelID, update)
	case *tg.UpdateEditMessage:
		return tc.onMessageEdit(ctx, update)
	case *tg.UpdateEditChannelMessage:
		return tc.onMessageEdit(ctx, update)
	case *tg.UpdateMessageReactions:
		return tc.onMessageReactions(ctx, update)
	case *tg.UpdateBotMessageReaction:
		return tc.onBotMessageReaction(ctx, update)
	case *tg.UpdateUserTyping:
		return tc.handleTyping(ctx, tc.makePortalKeyFromID(ids.PeerTypeUser, update.UserID, 0), tc.senderForUserID(update.UserID), update.Action)
	case *tg.UpdateChatUserTyping:
		if update.FromID.TypeID() != tg.PeerUserTypeID {
			zerolog.Ctx(ctx).Warn().Str("from_id_type", update.FromID.TypeName()).Msg("unsupported from_id type")
			return nil
		}
		return tc.handleTyping(ctx, tc.makePortalKeyFromID(ids.PeerTypeChat, update.ChatID, 0), tc.getPeerSender(update.FromID), update.Action)
	case *tg.UpdateChannelUserTyping:
		return tc.handleTyping(ctx, tc.makePortalKeyFromID(ids.PeerTypeChannel, update.ChannelID, update.TopMsgID), tc.getPeerSender(update.FromID), update.Action)
	case *tg.UpdateReadHistoryOutbox:
		return tc.updateReadReceipt(ctx, e, update)
	case *tg.UpdateReadHistoryInbox:
		return tc.onOwnReadReceipt(tc.makePortalKeyFromPeer(update.Peer, update.TopMsgID), update.MaxID)
	case *tg.UpdateReadChannelInbox:
		return tc.onOwnReadReceipt(tc.makePortalKeyFromID(ids.PeerTypeChannel, update.ChannelID, 0), update.MaxID)
	case *tg.UpdateReadChannelDiscussionInbox:
		return tc.onReadChannelDiscussionInbox(ctx, update)
	case *tg.UpdateNotifySettings:
		return tc.onNotifySettings(ctx, e, update)
	case *tg.UpdatePinnedDialogs:
		return tc.onPinnedDialogs(ctx, e, update)
	case *tg.UpdateChatDefaultBannedRights:
		return tc.onChatDefaultBannedRights(ctx, e, update)
	case *tg.UpdatePeerBlocked:
		return tc.onPeerBlocked(ctx, e, update)
	case *tg.UpdateChat:
		return tc.onChat(ctx, e, update)
	case *tg.UpdatePhoneCall:
		return tc.onPhoneCall(ctx, e, update)
	case *tg.UpdateWebPage:
		return tc.onWebPage(ctx, update.Webpage)
	case *tg.UpdateChannelWebPage:
		return tc.onWebPage(ctx, update.Webpage)
	case *tg.UpdateUserStatus:
		// ignored
		return nil
	case *tg.UpdateConfig:
		tc.appConfigLock.Lock()
		tc.appConfig = nil
		tc.appConfigHash = 0
		tc.appConfigLock.Unlock()
		return nil
	default:
		zerolog.Ctx(ctx).Debug().Type("update_type", update).Msg("Unhandled update type")
		return nil
	}
}

func (tc *TelegramClient) onMessageReactions(ctx context.Context, update *tg.UpdateMessageReactions) error {
	return tc.handleTelegramReactions(ctx, update.Peer, update.TopMsgID, update.MsgID, update.Reactions, "updateMessageReactions")
}

func (tc *TelegramClient) onBotMessageReaction(ctx context.Context, update *tg.UpdateBotMessageReaction) error {
	wrappedMessageID := ids.MakeMessageID(update.Peer, update.MsgID)
	var portalKey networkid.PortalKey
	var ok bool
	if portalKey, ok = tc.recentMessageRooms.Get(wrappedMessageID); ok {
		// key found in cache
	} else if parts, err := tc.main.Bridge.DB.Message.GetAllPartsByID(ctx, tc.loginID, wrappedMessageID); err != nil {
		return err
	} else if len(parts) > 0 {
		portalKey = parts[0].Room
	} else {
		// This won't work for topics, but hopefully the cases above will cover most messages
		portalKey = tc.makePortalKeyFromPeer(update.Peer, 0)
	}
	var eventSender bridgev2.EventSender
	switch update.Actor.(type) {
	case *tg.PeerUser, *tg.PeerChannel:
		eventSender = tc.getPeerSender(update.Actor)
	default:
		zerolog.Ctx(ctx).Warn().
			Type("actor_type", update.Actor).
			Msg("Unexpected actor type in bot message reaction")
		return nil
	}
	var customEmojiIDs []int64
	for _, reaction := range update.NewReactions {
		if e, ok := reaction.(*tg.ReactionCustomEmoji); ok {
			customEmojiIDs = append(customEmojiIDs, e.DocumentID)
		}
	}
	customEmojis, err := tc.transferEmojisToMatrix(ctx, customEmojiIDs)
	if err != nil {
		return fmt.Errorf("failed to transfer custom emojis for bot message reaction: %w", err)
	}
	reactions := make([]*bridgev2.BackfillReaction, 0, len(update.NewReactions))
	for _, reaction := range update.NewReactions {
		emojiID, emoji, err := computeEmojiAndID(reaction, customEmojis)
		if err != nil {
			zerolog.Ctx(ctx).Err(err).Msg("Failed to compute emoji and ID for reaction")
			continue
		}
		reactions = append(reactions, &bridgev2.BackfillReaction{
			Timestamp: time.Unix(int64(update.Date), 0),
			Sender:    eventSender,
			EmojiID:   emojiID,
			Emoji:     emoji,
		})
	}

	return resultToError(tc.main.Bridge.QueueRemoteEvent(tc.userLogin, &simplevent.ReactionSync{
		EventMeta: simplevent.EventMeta{
			Type: bridgev2.RemoteEventReactionSync,
			LogContext: func(c zerolog.Context) zerolog.Context {
				return c.
					Int("message_id", update.MsgID).
					Any("peer_id", update.Peer).
					Str("sync_source", "updateBotMessageReaction")
			},
			PortalKey: portalKey,
		},
		TargetMessage: wrappedMessageID,
		Reactions: &bridgev2.ReactionSyncData{
			Users: map[networkid.UserID]*bridgev2.ReactionSyncUser{
				eventSender.Sender: {
					Reactions:       reactions,
					HasAllReactions: true,
				},
			},
		},
	}))
}

func (tc *TelegramClient) onMessageEdit(ctx context.Context, update IGetMessage) error {
	msg, ok := update.GetMessage().(*tg.Message)
	if !ok {
		if svcMsg, ok := update.GetMessage().(*tg.MessageService); ok {
			if _, isChannel := svcMsg.PeerID.(*tg.PeerChannel); !isChannel {
				err := tc.handleTelegramReactions(ctx, svcMsg.PeerID, 0, svcMsg.ID, svcMsg.Reactions, "updateMessageEdit")
				if err != nil {
					zerolog.Ctx(ctx).Err(err).Msg("Failed to handle reactions on edited service message")
				}
				return nil
			}
		}
		zerolog.Ctx(ctx).Warn().
			Str("type_name", update.GetMessage().TypeName()).
			Msg("edit message is not *tg.Message")
		return nil
	}
	tc.trackPendingWebPage(msg)

	topicID := tc.getTopicID(ctx, msg.PeerID, msg.ReplyTo)
	// Channels don't use edits to signal reactions, and when sending the first reaction they send a no-op edit
	// with an empty reactions list, which would confuse the handle method. Therefore, just don't sync reactions
	// on channel message edits.
	if _, isChannel := msg.PeerID.(*tg.PeerChannel); !isChannel {
		err := tc.handleTelegramReactions(ctx, msg.PeerID, topicID, msg.ID, msg.Reactions, "updateMessageEdit")
		if err != nil {
			zerolog.Ctx(ctx).Err(err).Msg("Failed to handle reactions on edited message")
		}
	}
	return tc.queueMessageEdit(ctx, msg, topicID, time.Unix(int64(msg.EditDate), 0))
}

func (tc *TelegramClient) queueMessageEdit(ctx context.Context, msg *tg.Message, topicID int, timestamp time.Time) error {
	portalKey := tc.makePortalKeyFromPeer(msg.PeerID, topicID)
	portal, err := tc.main.Bridge.GetPortalByKey(ctx, portalKey)
	if err != nil {
		return err
	}
	sender := tc.getEventSender(msg, !portal.Metadata.(*PortalMetadata).IsSuperGroup)

	// Check if this edit was a data export request acceptance message
	if sender.Sender == networkid.UserID("777000") {
		if strings.Contains(msg.Message, "Data export request") && strings.Contains(msg.Message, "Accepted") {
			zerolog.Ctx(ctx).Info().
				Int("message_id", msg.ID).
				Msg("Received an edit to message that looks like the data export was accepted, marking takeout as retriable")
			tc.takeoutAccepted.Set()
		}
		// TODO detect takeout being rejected too
	}

	res := tc.main.Bridge.QueueRemoteEvent(tc.userLogin, &simplevent.Message[*tg.Message]{
		EventMeta: simplevent.EventMeta{
			Type: bridgev2.RemoteEventEdit,
			LogContext: func(c zerolog.Context) zerolog.Context {
				return c.
					Str("action", "edit_message").
					Str("conversion_direction", "to_matrix").
					Int("message_id", msg.ID)
			},
			Sender:    sender,
			PortalKey: portalKey,
			Timestamp: timestamp,
		},
		ID:            ids.GetMessageIDFromMessage(msg),
		TargetMessage: ids.GetMessageIDFromMessage(msg),
		Data:          msg,
		ConvertEditFunc: func(ctx context.Context, portal *bridgev2.Portal, intent bridgev2.MatrixAPI, existing []*database.Message, data *tg.Message) (*bridgev2.ConvertedEdit, error) {
			log := zerolog.Ctx(ctx)
			converted, err := tc.convertToMatrix(ctx, portal, intent, msg)
			if err != nil {
				return nil, err
			}
			convertedPart := converted.Parts[0]

			existingPart := existing[0]
			if len(existing) > 1 {
				log.Warn().Msg("Multiple parts found, using the first one that has a nonzero timestamp")
				for _, e := range existing {
					if !e.Timestamp.IsZero() {
						existingPart = e
						break
					}
				}
			}

			if bytes.Equal(existingPart.Metadata.(*MessageMetadata).ContentHash, convertedPart.DBMetadata.(*MessageMetadata).ContentHash) {
				return nil, fmt.Errorf("%w (content hash didn't change)", bridgev2.ErrIgnoringRemoteEvent)
			}
			editPart := convertedPart.ToEditPart(existingPart)
			if data.EditHide {
				if editPart.TopLevelExtra == nil {
					editPart.TopLevelExtra = make(map[string]any)
				}
				editPart.TopLevelExtra["com.beeper.dont_render_edited"] = true
			}
			return &bridgev2.ConvertedEdit{
				ModifiedParts: []*bridgev2.ConvertedEditPart{editPart},
			}, nil
		},
	})
	return resultToError(res)
}

func (tc *TelegramClient) trackPendingWebPage(msg *tg.Message) {
	msgID := ids.GetMessageIDFromMessage(msg)
	if media, ok := msg.Media.(*tg.MessageMediaWebPage); ok && media.Webpage.TypeID() == tg.WebPagePendingTypeID {
		if !tc.pendingWebPages.Replace(msgID, msg) {
			tc.pendingWebPages.Push(msgID, msg)
		}
	} else {
		tc.pendingWebPages.Replace(msgID, nil)
	}
}

func (tc *TelegramClient) onWebPage(ctx context.Context, rawWebpage tg.WebPageClass) error {
	webpage, ok := rawWebpage.(*tg.WebPage)
	if !ok {
		return nil
	}
	var messages []*tg.Message
	tc.pendingWebPages.Iter(func(_ networkid.MessageID, msg *tg.Message) error {
		if msg == nil {
			return nil
		}
		pending, ok := msg.Media.(*tg.MessageMediaWebPage).Webpage.(*tg.WebPagePending)
		if ok && pending.ID == webpage.ID {
			messages = append(messages, msg)
		}
		return nil
	})
	for _, msg := range messages {
		tc.pendingWebPages.Replace(ids.GetMessageIDFromMessage(msg), nil)
		media := *msg.Media.(*tg.MessageMediaWebPage)
		media.Webpage = webpage
		edited := *msg
		edited.Media = &media
		edited.EditHide = true
		err := tc.queueMessageEdit(ctx, &edited, rawGetTopicID(msg.ReplyTo), time.Time{})
		if err != nil {
			return err
		}
	}
	return nil
}

func (tc *TelegramClient) handleTyping(ctx context.Context, portal networkid.PortalKey, sender bridgev2.EventSender, action tg.SendMessageActionClass) error {
	if sender.IsFromMe || (sender.Sender == tc.userID && sender.SenderLogin == tc.userLogin.ID) {
		return nil
	}
	if ghost, err := tc.main.Bridge.GetExistingGhostByID(ctx, sender.Sender); err != nil {
		return err
	} else if ghost == nil || ghost.Name == "" {
		return nil
	}
	timeout := time.Duration(6) * time.Second
	var typingType bridgev2.TypingType
	switch action.(type) {
	case *tg.SendMessageTypingAction:
		typingType = bridgev2.TypingTypeText
	case *tg.SendMessageRecordAudioAction, *tg.SendMessageRecordRoundAction, *tg.SendMessageRecordVideoAction:
		typingType = bridgev2.TypingTypeRecordingMedia
	case *tg.SendMessageUploadAudioAction, *tg.SendMessageUploadDocumentAction, *tg.SendMessageUploadPhotoAction, *tg.SendMessageUploadRoundAction, *tg.SendMessageUploadVideoAction:
		typingType = bridgev2.TypingTypeUploadingMedia
	case *tg.SendMessageCancelAction:
		timeout = 0
	default:
		timeout = 0
	}
	res := tc.main.Bridge.QueueRemoteEvent(tc.userLogin, &simplevent.Typing{
		EventMeta: simplevent.EventMeta{
			Type:      bridgev2.RemoteEventTyping,
			PortalKey: portal,
			Sender:    sender,
			LogContext: func(c zerolog.Context) zerolog.Context {
				return c.Str("tg_event", "update*Typing")
			},
		},
		Timeout: timeout,
		Type:    typingType,
	})
	return resultToError(res)
}

func (tc *TelegramClient) updateReadReceipt(ctx context.Context, e tg.Entities, update *tg.UpdateReadHistoryOutbox) error {
	user, ok := update.Peer.(*tg.PeerUser)
	if !ok {
		// Read receipts from other users are meaningless in chats/channels
		// (they only say "someone read the message" and not who)
		return nil
	}
	res := tc.main.Bridge.QueueRemoteEvent(tc.userLogin, &simplevent.Receipt{
		EventMeta: simplevent.EventMeta{
			Type:      bridgev2.RemoteEventReadReceipt,
			PortalKey: tc.makePortalKeyFromPeer(update.Peer, 0),
			Sender: bridgev2.EventSender{
				SenderLogin: ids.MakeUserLoginID(user.UserID),
				Sender:      ids.MakeUserID(user.UserID),
			},
			LogContext: func(c zerolog.Context) zerolog.Context {
				return c.Str("tg_event", "updateReadHistoryOutbox")
			},
		},
		LastTarget:          ids.MakeMessageID(update.Peer, update.MaxID),
		ReadUpToStreamOrder: int64(update.MaxID),
	})
	return resultToError(res)
}

func (tc *TelegramClient) onReadChannelDiscussionInbox(ctx context.Context, update *tg.UpdateReadChannelDiscussionInbox) error {
	if update.BroadcastID != 0 {
		return nil
	}
	topicID := update.TopMsgID
	if topicID == 1 {
		topicID = 0
	}
	portalKey := tc.makePortalKeyFromID(ids.PeerTypeChannel, update.ChannelID, topicID)
	portal, err := tc.main.Bridge.GetExistingPortalByKey(ctx, portalKey)
	if err != nil {
		return err
	} else if portal == nil || portal.MXID == "" || (topicID == 0 && !portal.Metadata.(*PortalMetadata).IsForumGeneral) {
		return nil
	}
	return tc.onOwnReadReceipt(portalKey, update.ReadMaxID)
}

func (tc *TelegramClient) onOwnReadReceipt(portalKey networkid.PortalKey, maxID int) error {
	res := tc.main.Bridge.QueueRemoteEvent(tc.userLogin, &simplevent.Receipt{
		EventMeta: simplevent.EventMeta{
			Type:      bridgev2.RemoteEventReadReceipt,
			PortalKey: portalKey,
			Sender:    tc.mySender(),
			LogContext: func(c zerolog.Context) zerolog.Context {
				return c.Str("tg_event", "updateRead*Inbox")
			},
		},
		LastTarget:          ids.MakeMessageID(portalKey, maxID),
		ReadUpToStreamOrder: int64(maxID),
	})
	return resultToError(res)
}

func (tc *TelegramClient) syncChannelReadState(ctx context.Context, channelID int64) error {
	portalKey := tc.makePortalKeyFromID(ids.PeerTypeChannel, channelID, 0)
	if tc.metadata.IsBot {
		return nil
	} else if portal, err := tc.main.Bridge.GetExistingPortalByKey(ctx, portalKey); err != nil {
		return err
	} else if portal == nil || portal.MXID == "" {
		return nil
	}
	peer, _, err := tc.inputPeerForPortalID(ctx, portalKey.ID)
	if err != nil {
		return err
	}
	var dialogs *tg.MessagesPeerDialogs
	retry := true
	for attempts := 0; retry && attempts < 5; attempts++ {
		dialogs, err = APICallWithUpdates(ctx, tc, func() (*tg.MessagesPeerDialogs, error) {
			return tc.client.API().MessagesGetPeerDialogs(ctx, []tg.InputDialogPeerClass{&tg.InputDialogPeer{Peer: peer}})
		})
		retry, err = tgerr.FloodWait(ctx, err, tgerr.FloodWaitWithMaxDuration(5*time.Second))
	}
	if err != nil {
		return err
	}
	for _, d := range dialogs.Dialogs {
		if dialog, ok := d.(*tg.Dialog); ok {
			readUpTo := dialog.ReadInboxMaxID
			if dialog.UnreadCount == 0 && !dialog.UnreadMark {
				readUpTo = dialog.TopMessage
			}
			return tc.onOwnReadReceipt(portalKey, readUpTo)
		}
	}
	return nil
}

func (tc *TelegramClient) inputPeerForPortalID(ctx context.Context, portalID networkid.PortalID) (tg.InputPeerClass, int, error) {
	peerType, id, topicID, err := ids.ParsePortalID(portalID)
	if err != nil {
		return nil, 0, err
	}
	switch peerType {
	case ids.PeerTypeUser:
		if accessHash, err := tc.ScopedStore.GetAccessHash(ctx, ids.PeerTypeUser, id); err != nil {
			return nil, 0, fmt.Errorf("failed to get user access hash for %d: %w", id, err)
		} else {
			return &tg.InputPeerUser{UserID: id, AccessHash: accessHash}, 0, nil
		}
	case ids.PeerTypeChat:
		return &tg.InputPeerChat{ChatID: id}, 0, nil
	case ids.PeerTypeChannel:
		if accessHash, err := tc.ScopedStore.GetAccessHash(ctx, ids.PeerTypeChannel, id); err != nil {
			return nil, 0, err
		} else {
			return &tg.InputPeerChannel{ChannelID: id, AccessHash: accessHash}, topicID, nil
		}
	default:
		panic("invalid peer type")
	}
}

func (tc *TelegramClient) getAppConfigCached(ctx context.Context) (map[string]any, error) {
	if tc.metadata.IsBot {
		return nil, nil
	}
	tc.appConfigLock.Lock()
	defer tc.appConfigLock.Unlock()
	if tc.appConfig == nil {
		cfg, err := tc.client.API().HelpGetAppConfig(ctx, tc.appConfigHash)
		if err != nil {
			return nil, err
		}
		appConfig, ok := cfg.(*tg.HelpAppConfig)
		if !ok {
			return nil, fmt.Errorf("failed to get app config: unexpected type %T", appConfig)
		}
		parsedConfig, err := tljson.Parse(appConfig.Config)
		if err != nil {
			return nil, err
		}
		tc.appConfig, ok = parsedConfig.(map[string]any)
		if !ok {
			return nil, fmt.Errorf("failed to parse app config: unexpected type %T", tc.appConfig)
		}
		tc.appConfigHash = appConfig.Hash
	}
	return tc.appConfig, nil
}

func (tc *TelegramClient) getAvailableReactionsForCapability(ctx context.Context) ([]string, bool) {
	_, err := tc.getAvailableReactions(ctx)
	if err != nil {
		zerolog.Ctx(ctx).Warn().Err(err).Msg("Failed to get available reactions for capability listing")
		tc.reactionCapsStale.Store(true)
	}
	return tc.availableReactionsList, tc.isPremiumCache.Load()
}

func (tc *TelegramClient) getAvailableReactions(ctx context.Context) (exmaps.Set[string], error) {
	if tc.metadata.IsBot {
		return nil, nil
	} else if !tc.IsLoggedIn() {
		return nil, errors.New("you must be logged in to get available reactions")
	}

	log := zerolog.Ctx(ctx).With().Str("handler", "get_available_reactions").Logger()
	tc.availableReactionsLock.Lock()
	defer tc.availableReactionsLock.Unlock()
	if tc.availableReactions == nil || time.Since(tc.availableReactionsFetched) > 12*time.Hour {
		cfg, err := tc.client.API().MessagesGetAvailableReactions(ctx, tc.availableReactionsHash)
		if err != nil {
			return nil, err
		}
		tc.availableReactionsFetched = time.Now()
		switch v := cfg.(type) {
		case *tg.MessagesAvailableReactions:
			availableReactions, ok := cfg.(*tg.MessagesAvailableReactions)
			if !ok {
				return nil, fmt.Errorf("failed to get app config: unexpected type %T", availableReactions)
			}

			log.Debug().Msg("Fetched new available reactions")

			myGhost, err := tc.main.Bridge.GetGhostByID(ctx, tc.userID)
			if err != nil {
				log.Err(err).Msg("failed to get own ghost")
			}
			tc.availableReactions = make(exmaps.Set[string], len(availableReactions.Reactions))
			tc.availableReactionsList = make([]string, 0, len(availableReactions.Reactions))
			for _, reaction := range availableReactions.Reactions {
				if !reaction.Inactive && (myGhost.Metadata.(*GhostMetadata).IsPremium || !reaction.Premium) {
					if tc.availableReactions.Add(reaction.Reaction) {
						tc.availableReactionsList = append(tc.availableReactionsList, reaction.Reaction)
					}
				}
			}

			tc.availableReactionsHash = availableReactions.Hash
			if myGhost.Metadata.(*GhostMetadata).IsPremium {
				// All reactions are allowed via the unicodemojipack feature
				tc.availableReactionsList = nil
				tc.isPremiumCache.Store(true)
			} else {
				tc.isPremiumCache.Store(false)
			}
		case *tg.MessagesAvailableReactionsNotModified:
			log.Debug().Msg("Available reactions not modified")
		default:
			log.Error().Type("reaction_type", v).Msg("failed to get available reactions: unexpected type")
		}
	}
	return tc.availableReactions, nil
}

func (tc *TelegramClient) transferEmojisToMatrix(ctx context.Context, customEmojiIDs []int64) (result map[networkid.EmojiID]emojis.EmojiInfo, err error) {
	result, customEmojiIDs = emojis.ConvertKnownEmojis(customEmojiIDs)

	if len(customEmojiIDs) == 0 {
		return
	}

	if tc.main.useDirectMedia {
		for _, emojiID := range customEmojiIDs {
			mediaID, err := ids.DirectMediaInfo{
				PeerType: ids.FakePeerTypeEmoji,
				UserID:   tc.telegramUserID,
				ID:       emojiID,
			}.AsMediaID()
			if err != nil {
				return nil, err
			}
			if mxcURI, err := tc.main.Bridge.Matrix.GenerateContentURI(ctx, mediaID); err != nil {
				return nil, err
			} else {
				result[ids.MakeEmojiIDFromDocumentID(emojiID)] = emojis.EmojiInfo{EmojiURI: mxcURI, DocumentID: emojiID}
			}
		}

		return result, nil
	}

	missingCustomEmojiIDs := customEmojiIDs[:0]
	for _, emojiID := range customEmojiIDs {
		file, err := tc.main.Store.TelegramFile.GetByLocationID(ctx, store.TelegramFileLocationID(strconv.FormatInt(emojiID, 10)))
		if err != nil {
			return nil, fmt.Errorf("failed to get file for custom emoji %d: %w", emojiID, err)
		} else if file != nil {
			result[ids.MakeEmojiIDFromDocumentID(emojiID)] = emojis.EmojiInfo{EmojiURI: file.MXC, DocumentID: emojiID}
		} else {
			missingCustomEmojiIDs = append(missingCustomEmojiIDs, emojiID)
		}
	}
	if len(missingCustomEmojiIDs) == 0 {
		return
	}

	customEmojiDocuments, err := tc.client.API().MessagesGetCustomEmojiDocuments(ctx, missingCustomEmojiIDs)
	if err != nil {
		return nil, err
	}

	for _, customEmojiDocument := range customEmojiDocuments {
		mxcURI, _, _, err := media.NewTransferer(tc.client.API()).
			WithStickerConfig(tc.main.Config.AnimatedSticker).
			WithForceWebmStickerConvert(true).
			WithDocument(customEmojiDocument, false).
			Transfer(ctx, tc.main.Store, tc.main.Bridge.Bot)
		if err != nil {
			return nil, err
		}
		result[ids.MakeEmojiIDFromDocumentID(customEmojiDocument.GetID())] = emojis.EmojiInfo{EmojiURI: mxcURI, DocumentID: customEmojiDocument.GetID()}
	}
	return
}

func (tc *TelegramClient) onNotifySettings(ctx context.Context, e tg.Entities, update *tg.UpdateNotifySettings) error {
	switch typedPeer := update.Peer.(type) {
	case *tg.NotifyPeer:
		portalKey := tc.makePortalKeyFromPeer(typedPeer.Peer, 0)
		peerChannel, isChannel := typedPeer.Peer.(*tg.PeerChannel)
		var broadcast bool
		if isChannel {
			if channel, ok := e.Channels[peerChannel.ChannelID]; ok {
				broadcast = channel.Broadcast
			} else if portal, err := tc.main.Bridge.GetExistingPortalByKey(ctx, portalKey); err != nil {
				return err
			} else if portal != nil {
				broadcast = !portal.Metadata.(*PortalMetadata).IsSuperGroup && !portal.Metadata.(*PortalMetadata).IsCommunity
			}
		}
		err := tc.queueMutedUntil(portalKey, tc.getMutedUntil(ctx, notifyScopeForPeer(typedPeer.Peer, broadcast), update.NotifySettings))
		if err != nil || !isChannel || tc.main.Bridge.Config.MuteOnlyOnCreate {
			return err
		}
		return tc.syncTopicMutes(ctx, peerChannel.ChannelID, update.NotifySettings)
	case *tg.NotifyForumTopic:
		inputPeer, _, err := tc.inputPeerForPortalID(ctx, tc.makePortalKeyFromPeer(typedPeer.Peer, 0).ID)
		if err != nil {
			return err
		}
		mutedUntil := tc.getMutedUntil(ctx, &tg.InputNotifyChats{}, update.NotifySettings, &tg.InputNotifyPeer{Peer: inputPeer})
		return tc.queueMutedUntil(tc.makePortalKeyFromPeer(typedPeer.Peer, typedPeer.TopMsgID), mutedUntil)
	case *tg.NotifyUsers:
		tc.setNotifyDefaults(&tg.InputNotifyUsers{}, update.NotifySettings)
	case *tg.NotifyChats:
		tc.setNotifyDefaults(&tg.InputNotifyChats{}, update.NotifySettings)
	case *tg.NotifyBroadcasts:
		tc.setNotifyDefaults(&tg.InputNotifyBroadcasts{}, update.NotifySettings)
	default:
		zerolog.Ctx(ctx).Debug().
			Type("peer_type", update.Peer).
			Any("peer", update.Peer).
			Msg("Ignoring unsupported notify settings peer type")
	}
	return nil
}

func (tc *TelegramClient) setNotifyDefaults(scope tg.InputNotifyPeerClass, settings tg.PeerNotifySettings) {
	tc.notifyDefaultsLock.Lock()
	tc.notifyDefaults[scope.TypeID()] = &settings
	if !tc.main.Bridge.Config.MuteOnlyOnCreate {
		tc.notifyDefaultsChanged[scope.TypeID()] = scope
	}
	tc.notifyDefaultsLock.Unlock()
	select {
	case tc.notifyDefaultsWakeup <- struct{}{}:
	default:
	}
}

func (tc *TelegramClient) syncDefaultMutesLoop(ctx context.Context) {
	for {
		tc.notifyDefaultsLock.Lock()
		changed := tc.notifyDefaultsChanged
		tc.notifyDefaultsChanged = map[uint32]tg.InputNotifyPeerClass{}
		tc.notifyDefaultsLock.Unlock()
		for typeID, scope := range changed {
			if err := tc.syncDefaultMutes(ctx, scope); err != nil {
				zerolog.Ctx(ctx).Err(err).Str("scope", scope.TypeName()).Msg("Failed to sync default mute to portals")
				tc.notifyDefaultsLock.Lock()
				tc.notifyDefaultsChanged[typeID] = scope
				tc.notifyDefaultsLock.Unlock()
			}
		}
		select {
		case <-tc.notifyDefaultsWakeup:
		case <-ctx.Done():
			return
		}
	}
}

func (tc *TelegramClient) syncDefaultMutes(ctx context.Context, scope tg.InputNotifyPeerClass) error {
	userPortals, err := tc.main.Bridge.DB.UserPortal.GetAllForLogin(ctx, tc.userLogin.UserLogin)
	if err != nil {
		return err
	}
	isUsers := scope.TypeID() == tg.InputNotifyUsersTypeID
	var peers []tg.InputDialogPeerClass
	for _, up := range userPortals {
		peerType, _, topicID, err := ids.ParsePortalID(up.Portal.ID)
		if err != nil || topicID != 0 || (peerType == ids.PeerTypeUser) != isUsers {
			continue
		}
		inputPeer, _, err := tc.inputPeerForPortalID(ctx, up.Portal.ID)
		if err != nil {
			zerolog.Ctx(ctx).Err(err).Object("portal_key", up.Portal).Msg("Failed to get input peer to sync default mute")
			continue
		}
		peers = append(peers, &tg.InputDialogPeer{Peer: inputPeer})
	}
	for chunk := range slices.Chunk(peers, 100) {
		resp, err := APICallWithUpdates(ctx, tc, func() (*tg.MessagesPeerDialogs, error) {
			return tc.client.API().MessagesGetPeerDialogs(ctx, chunk)
		})
		if err != nil {
			zerolog.Ctx(ctx).Err(err).Msg("Failed to get dialogs to sync default mute")
			continue
		}
		channels := map[int64]*tg.Channel{}
		for _, chat := range resp.Chats {
			if channel, ok := chat.(*tg.Channel); ok {
				channels[channel.ID] = channel
			}
		}
		for _, rawDialog := range resp.Dialogs {
			dialog, ok := rawDialog.(*tg.Dialog)
			if !ok {
				continue
			} else if _, hasOwn := dialog.NotifySettings.GetMuteUntil(); hasOwn {
				continue
			}
			var channel *tg.Channel
			if peer, ok := dialog.Peer.(*tg.PeerChannel); ok {
				channel = channels[peer.ChannelID]
			}
			if notifyScopeForPeer(dialog.Peer, channel != nil && channel.Broadcast).TypeID() != scope.TypeID() {
				continue
			}
			err = tc.queueMutedUntil(tc.makePortalKeyFromPeer(dialog.Peer, 0), tc.getMutedUntil(ctx, scope, dialog.NotifySettings))
			if err != nil {
				return err
			} else if channel != nil && channel.Forum {
				if err = tc.syncTopicMutes(ctx, channel.ID, dialog.NotifySettings); err != nil {
					zerolog.Ctx(ctx).Err(err).Int64("channel_id", channel.ID).Msg("Failed to sync default mute to topics")
				}
			}
		}
	}
	return ctx.Err()
}

func (tc *TelegramClient) syncTopicMutes(ctx context.Context, channelID int64, channelSettings tg.PeerNotifySettings) error {
	topicIDs, err := tc.main.Store.Topic.GetAll(ctx, channelID)
	if err != nil || len(topicIDs) == 0 {
		return err
	}
	inputPeer, _, err := tc.inputPeerForPortalID(ctx, tc.makePortalKeyFromID(ids.PeerTypeChannel, channelID, 0).ID)
	if err != nil {
		return err
	}
	for chunk := range slices.Chunk(topicIDs, 100) {
		resp, err := APICallWithUpdates(ctx, tc, func() (*tg.MessagesForumTopics, error) {
			return tc.client.API().MessagesGetForumTopicsByID(ctx, &tg.MessagesGetForumTopicsByIDRequest{
				Peer:   inputPeer,
				Topics: chunk,
			})
		})
		if err != nil {
			return err
		}
		for _, rawTopic := range resp.Topics {
			topic, ok := rawTopic.(*tg.ForumTopic)
			if !ok {
				continue
			} else if _, hasOwn := topic.NotifySettings.GetMuteUntil(); hasOwn {
				continue
			}
			err = tc.queueMutedUntil(tc.makePortalKeyFromID(ids.PeerTypeChannel, channelID, topic.ID), tc.getMutedUntil(ctx, &tg.InputNotifyChats{}, channelSettings))
			if err != nil {
				return err
			}
		}
	}
	return nil
}

func (tc *TelegramClient) queueMutedUntil(portalKey networkid.PortalKey, mutedUntil *time.Time) error {
	if mutedUntil == nil {
		return nil
	}
	res := tc.main.Bridge.QueueRemoteEvent(tc.userLogin, &simplevent.ChatInfoChange{
		ChatInfoChange: &bridgev2.ChatInfoChange{
			ChatInfo: &bridgev2.ChatInfo{
				UserLocal: &bridgev2.UserLocalPortalInfo{
					MutedUntil: mutedUntil,
				},
			},
		},
		EventMeta: simplevent.EventMeta{
			Type:      bridgev2.RemoteEventChatInfoChange,
			PortalKey: portalKey,
			LogContext: func(c zerolog.Context) zerolog.Context {
				return c.
					Str("tg_event", "updateNotifySettings").
					Time("muted_until", *mutedUntil)
			},
		},
	})
	return resultToError(res)
}

func (tc *TelegramClient) onPinnedDialogs(ctx context.Context, e tg.Entities, msg *tg.UpdatePinnedDialogs) error {
	if _, hasOrder := msg.GetOrder(); msg.FolderID != 0 || !hasOrder {
		return nil
	}
	needsUnpinning := map[networkid.PortalKey]struct{}{}
	for _, portalID := range tc.metadata.PinnedDialogs {
		pt, id, _, err := ids.ParsePortalID(portalID)
		if err != nil {
			return err
		}
		needsUnpinning[tc.makePortalKeyFromID(pt, id, 0)] = struct{}{}
	}
	tc.metadata.PinnedDialogs = nil

	for _, d := range msg.Order {
		dialog, ok := d.(*tg.DialogPeer)
		if !ok {
			continue
		}
		portalKey := tc.makePortalKeyFromPeer(dialog.Peer, 0)
		delete(needsUnpinning, portalKey)
		tc.metadata.PinnedDialogs = append(tc.metadata.PinnedDialogs, portalKey.ID)

		res := tc.main.Bridge.QueueRemoteEvent(tc.userLogin, &simplevent.ChatInfoChange{
			ChatInfoChange: &bridgev2.ChatInfoChange{
				ChatInfo: &bridgev2.ChatInfo{
					UserLocal: &bridgev2.UserLocalPortalInfo{
						Tag: ptr.Ptr(event.RoomTagFavourite),
					},
				},
			},
			EventMeta: simplevent.EventMeta{
				Type:      bridgev2.RemoteEventChatInfoChange,
				PortalKey: portalKey,
				LogContext: func(c zerolog.Context) zerolog.Context {
					return c.
						Str("tg_event", "updatePinnedDialogs").
						Bool("pinned", true)
				},
			},
		})
		if err := resultToError(res); err != nil {
			return err
		}
	}

	var empty event.RoomTag
	for portalKey := range needsUnpinning {
		res := tc.main.Bridge.QueueRemoteEvent(tc.userLogin, &simplevent.ChatInfoChange{
			ChatInfoChange: &bridgev2.ChatInfoChange{
				ChatInfo: &bridgev2.ChatInfo{
					UserLocal: &bridgev2.UserLocalPortalInfo{
						Tag: &empty,
					},
				},
			},
			EventMeta: simplevent.EventMeta{
				Type:      bridgev2.RemoteEventChatInfoChange,
				PortalKey: portalKey,
				LogContext: func(c zerolog.Context) zerolog.Context {
					return c.
						Str("tg_event", "updatePinnedDialogs").
						Bool("pinned", false)
				},
			},
		})
		if err := resultToError(res); err != nil {
			return err
		}
	}

	return tc.userLogin.Save(ctx)
}

func (tc *TelegramClient) onChatDefaultBannedRights(ctx context.Context, entities tg.Entities, update *tg.UpdateChatDefaultBannedRights) error {
	// TODO update all topic portals
	res := tc.main.Bridge.QueueRemoteEvent(tc.userLogin, &simplevent.ChatInfoChange{
		ChatInfoChange: &bridgev2.ChatInfoChange{
			ChatInfo: &bridgev2.ChatInfo{
				Members: &bridgev2.ChatMemberList{
					PowerLevels: tc.getPowerLevelOverridesFromBannedRights(entities.Chats[0], update.DefaultBannedRights),
				},
			},
		},
		EventMeta: simplevent.EventMeta{
			Type:      bridgev2.RemoteEventChatInfoChange,
			PortalKey: tc.makePortalKeyFromPeer(update.Peer, 0),
			LogContext: func(c zerolog.Context) zerolog.Context {
				return c.Str("tg_event", "updateChatDefaultBannedRights")
			},
		},
	})
	return resultToError(res)
}

func (tc *TelegramClient) onPeerBlocked(ctx context.Context, e tg.Entities, update *tg.UpdatePeerBlocked) error {
	if update.BlockedMyStoriesFrom {
		return nil
	}
	if _, ok := update.PeerID.(*tg.PeerUser); !ok {
		return nil
	}
	res := tc.main.Bridge.QueueRemoteEvent(tc.userLogin, &simplevent.ChatInfoChange{
		EventMeta: simplevent.EventMeta{
			Type:      bridgev2.RemoteEventChatInfoChange,
			PortalKey: tc.makePortalKeyFromPeer(update.PeerID, 0),
			LogContext: func(c zerolog.Context) zerolog.Context {
				return c.Str("tg_event", "updatePeerBlocked")
			},
		},
		ChatInfoChange: &bridgev2.ChatInfoChange{
			ChatInfo: &bridgev2.ChatInfo{
				UserBlocked: &update.Blocked,
			},
		},
	})
	return resultToError(res)
}

func (tc *TelegramClient) onChat(ctx context.Context, e tg.Entities, update *tg.UpdateChat) error {
	return nil
}

func (tc *TelegramClient) onPhoneCall(ctx context.Context, e tg.Entities, update *tg.UpdatePhoneCall) error {
	log := zerolog.Ctx(ctx).With().Str("action", "on_phone_call").Logger()
	call, ok := update.PhoneCall.(*tg.PhoneCallRequested)
	if !ok {
		log.Info().Type("type", update.PhoneCall).Msg("Unhandled phone call update class")
		return nil
	} else if call.ParticipantID != tc.telegramUserID {
		log.Warn().Msg("Received phone call for user that is not us")
		return nil
	}

	var callType event.BeeperActionMessageCallType
	var body strings.Builder
	body.WriteString("Started a ")
	if call.Video {
		callType = event.BeeperActionMessageCallTypeVideo
		body.WriteString("video call")
	} else {
		callType = event.BeeperActionMessageCallTypeVoice
		body.WriteString("call")
	}
	res := tc.main.Bridge.QueueRemoteEvent(tc.userLogin, &simplevent.Message[any]{
		EventMeta: simplevent.EventMeta{
			Type:         bridgev2.RemoteEventMessage,
			PortalKey:    tc.makePortalKeyFromID(ids.PeerTypeUser, call.AdminID, 0),
			CreatePortal: true,
			Sender:       tc.senderForUserID(call.AdminID),
			LogContext: func(c zerolog.Context) zerolog.Context {
				return c.Str("tg_event", "updatePhoneCall")
			},
		},
		ID: networkid.MessageID(fmt.Sprintf("call:requested-%d", call.ID)),
		ConvertMessageFunc: func(ctx context.Context, portal *bridgev2.Portal, intent bridgev2.MatrixAPI, data any) (*bridgev2.ConvertedMessage, error) {
			return &bridgev2.ConvertedMessage{
				Parts: []*bridgev2.ConvertedMessagePart{
					{
						Type: event.EventMessage,
						Content: &event.MessageEventContent{
							MsgType: event.MsgNotice,
							Body:    body.String(),
							BeeperActionMessage: &event.BeeperActionMessage{
								Type:     event.BeeperActionMessageCall,
								CallType: callType,
							},
						},
					},
				},
			}, nil
		},
	})
	return resultToError(res)
}
