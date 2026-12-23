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
	"crypto/sha256"
	"errors"
	"fmt"
	"iter"
	"maps"
	"slices"
	"time"

	"github.com/rs/zerolog"
	"go.mau.fi/util/ptr"
	"maunium.net/go/mautrix"
	"maunium.net/go/mautrix/bridgev2"
	"maunium.net/go/mautrix/bridgev2/database"
	"maunium.net/go/mautrix/bridgev2/networkid"
	"maunium.net/go/mautrix/event"

	"go.mau.fi/mautrix-telegram/pkg/connector/ids"
	"go.mau.fi/mautrix-telegram/pkg/gotd/tg"
	"go.mau.fi/mautrix-telegram/pkg/gotd/tgerr"
)

var (
	mutedPowerLevel      = ptr.Ptr(-1)
	anyonePowerLevel     = ptr.Ptr(0)
	modPowerLevel        = ptr.Ptr(50)
	superadminPowerLevel = ptr.Ptr(75)
	creatorPowerLevel    = ptr.Ptr(95)
	nobodyPowerLevel     = ptr.Ptr(99)

	otherPowerLevel          = ptr.Ptr(40)
	anonymousPowerLevel      = ptr.Ptr(41)
	postMessagesPowerLevel   = ptr.Ptr(42)
	editMessagesPowerLevel   = ptr.Ptr(43)
	deleteMessagesPowerLevel = ptr.Ptr(44)
	postStoriesPowerLevel    = ptr.Ptr(45)
	editStoriesPowerLevel    = ptr.Ptr(46)
	deleteStoriesPowerLevel  = ptr.Ptr(47)
	changeInfoPowerLevel     = ptr.Ptr(50)
	inviteUsersPowerLevel    = ptr.Ptr(51)
	manageCallPowerLevel     = ptr.Ptr(52)
	pinMessagesPowerLevel    = ptr.Ptr(53)
	manageTopicsPowerLevel   = ptr.Ptr(54)
	banUsersPowerLevel       = ptr.Ptr(55)
	addAdminsPowerLevel      = ptr.Ptr(60)
)

func adminRightsToPowerLevel(rights tg.ChatAdminRights) *int {
	if rights.AddAdmins {
		return addAdminsPowerLevel
	} else if rights.BanUsers {
		return banUsersPowerLevel
	} else if rights.ManageTopics {
		return manageTopicsPowerLevel
	} else if rights.PinMessages {
		return pinMessagesPowerLevel
	} else if rights.ManageCall {
		return manageCallPowerLevel
	} else if rights.InviteUsers {
		return inviteUsersPowerLevel
	} else if rights.ChangeInfo || rights.ManageLinkedPeers {
		return changeInfoPowerLevel
	} else if rights.DeleteStories {
		return deleteStoriesPowerLevel
	} else if rights.EditStories {
		return editStoriesPowerLevel
	} else if rights.PostStories {
		return postStoriesPowerLevel
	} else if rights.DeleteMessages {
		return deleteMessagesPowerLevel
	} else if rights.EditMessages {
		return editMessagesPowerLevel
	} else if rights.PostMessages {
		return postMessagesPowerLevel
	} else if rights.Anonymous {
		return anonymousPowerLevel
	}
	return otherPowerLevel
}

func (tc *TelegramClient) getDMChatInfo(userID int64) (*bridgev2.ChatInfo, error) {
	chatInfo := bridgev2.ChatInfo{
		Type: ptr.Ptr(database.RoomTypeDM),
		Members: &bridgev2.ChatMemberList{
			IsFull:      true,
			MemberMap:   map[networkid.UserID]bridgev2.ChatMember{},
			PowerLevels: tc.getDMPowerLevels(),
		},
		CanBackfill:  !tc.metadata.IsBot,
		ExtraUpdates: updatePortalLastSyncAt,
	}
	chatInfo.Members.MemberMap.Add(bridgev2.ChatMember{EventSender: tc.mySender()})
	chatInfo.Members.MemberMap.Add(bridgev2.ChatMember{EventSender: tc.senderForUserID(userID)})
	if userID == tc.telegramUserID {
		chatInfo.Avatar = &bridgev2.Avatar{
			ID:     networkid.AvatarID(tc.main.Config.SavedMessagesAvatar),
			Remove: len(tc.main.Config.SavedMessagesAvatar) == 0,
			MXC:    tc.main.Config.SavedMessagesAvatar,
			Hash:   sha256.Sum256([]byte(tc.main.Config.SavedMessagesAvatar)),
		}
		chatInfo.Name = ptr.Ptr("Telegram Saved Messages")
		chatInfo.Topic = ptr.Ptr("Your Telegram cloud storage chat")
	}
	return &chatInfo, nil
}

type memberFetchMeta struct {
	Input              *tg.InputChannel
	IsBroadcast        bool
	ParticipantsHidden bool
	IsForum            bool
}

func (tc *TelegramClient) wrapChatInfo(portalID networkid.PortalID, portalExists, boostsUnrestrict bool, rawChat tg.ChatClass) (*bridgev2.ChatInfo, *memberFetchMeta, error) {
	info := bridgev2.ChatInfo{
		Type:        ptr.Ptr(database.RoomTypeDefault),
		CanBackfill: !tc.metadata.IsBot,
		Members: &bridgev2.ChatMemberList{
			ExcludeChangesFromTimeline: true,
			MemberMap:                  bridgev2.ChatMemberMap{},
		},
		ExcludeChangesFromTimeline: true,
	}
	var mfm memberFetchMeta
	var isMegagroup, isForumGeneral, isCommunity, editTimeLimit, left bool
	var avatarErr error
	var ownPL *int
	switch chat := rawChat.(type) {
	case *tg.Chat:
		info.Name = &chat.Title
		info.Members.TotalMemberCount = chat.ParticipantsCount
		info.Avatar, avatarErr = tc.convertChatPhoto(chat.AsInputPeer(), chat.Photo)
		info.Members.PowerLevels = tc.getPowerLevelOverridesFromBannedRights(chat, chat.DefaultBannedRights, false)
		left = chat.Left
		if chat.Creator {
			ownPL = creatorPowerLevel
		} else if rights, isAdmin := chat.GetAdminRights(); isAdmin {
			ownPL = adminRightsToPowerLevel(rights)
		} else {
			ownPL = anyonePowerLevel
		}
	case *tg.Channel:
		mfm.Input = chat.AsInput()
		mfm.IsBroadcast = chat.Broadcast
		info.Name = &chat.Title
		info.Members.TotalMemberCount = chat.ParticipantsCount
		isMegagroup = chat.Megagroup
		editTimeLimit = hasEditTimeLimit(chat)
		info.Avatar, avatarErr = tc.convertChatPhoto(chat.AsInputPeer(), chat.Photo)
		info.Members.PowerLevels = tc.getPowerLevelOverridesFromBannedRights(chat, chat.DefaultBannedRights, boostsUnrestrict)
		if chat.Creator {
			ownPL = creatorPowerLevel
		} else if rights, isAdmin := chat.GetAdminRights(); isAdmin {
			ownPL = adminRightsToPowerLevel(rights)
		} else {
			ownPL = anyonePowerLevel
		}
		if chat.LinkedCommunityID != 0 && tc.main.Config.BridgeCommunities {
			// Note: must be set before forum child check, as the forum parent will overwrite this
			info.ParentID = ptr.Ptr(ids.MakePortalID(ids.PeerTypeChannel, chat.LinkedCommunityID))
		} else {
			info.ParentID = ptr.Ptr(networkid.PortalID(""))
		}
		_, _, topicID, _ := ids.ParsePortalID(portalID)
		if chat.Forum {
			if topicID == ids.TopicIDSpaceRoom {
				info.Type = ptr.Ptr(database.RoomTypeSpace)
			} else if topicID == 0 {
				isForumGeneral = true
				info.Name = ptr.Ptr("#General - " + *info.Name)
			}
			if topicID != ids.TopicIDSpaceRoom {
				info.ParentID = ptr.Ptr(ids.MakeForumParentPortalID(chat.ID))
			}
			mfm.IsForum = true
		} else if topicID != 0 {
			return nil, nil, fmt.Errorf("channel %d is not a forum, cannot have topics", chat.GetID())
		}
		left = chat.Left
		if chat.Broadcast {
			info.Members.MemberMap.Set(bridgev2.ChatMember{
				EventSender: bridgev2.EventSender{Sender: ids.MakeChannelUserID(chat.GetID())},
				PowerLevel:  superadminPowerLevel,
			})
		} else if chat.Megagroup && !portalExists && !tc.main.Config.ShouldBridge(chat.ParticipantsCount) {
			// TODO change this to a better error whenever that is implemented in mautrix-go
			return nil, nil, fmt.Errorf("too many participants (%d) in chat %d", chat.ParticipantsCount, chat.GetID())
		}
	case *tg.Community:
		if !tc.main.Config.BridgeCommunities {
			return nil, nil, fmt.Errorf("community bridging is disabled in the config")
		}
		info.Type = ptr.Ptr(database.RoomTypeSpace)
		mfm.ParticipantsHidden = true
		isCommunity = true
		left = chat.Left
		info.CanBackfill = false
		info.Name = &chat.Title
		info.Avatar, avatarErr = tc.convertChatPhoto(&tg.InputPeerChannel{
			ChannelID:  chat.ID,
			AccessHash: chat.AccessHash,
		}, chat.Photo)
		info.Members.PowerLevels = tc.getPowerLevelOverridesFromBannedRights(chat, chat.DefaultBannedRights, false)
		if chat.Creator {
			ownPL = creatorPowerLevel
		} else if rights, isAdmin := chat.GetAdminRights(); isAdmin {
			ownPL = adminRightsToPowerLevel(rights)
		} else {
			ownPL = anyonePowerLevel
		}
	default:
		return nil, nil, fmt.Errorf("unsupported chat type %T", rawChat)
	}
	if avatarErr != nil {
		return nil, nil, fmt.Errorf("failed to wrap chat avatar: %w", avatarErr)
	}
	if !left {
		info.Members.MemberMap.Add(bridgev2.ChatMember{EventSender: tc.mySender(), PowerLevel: ownPL})
	}
	info.ExtraUpdates = func(ctx context.Context, portal *bridgev2.Portal) bool {
		meta := portal.Metadata.(*PortalMetadata)
		_ = updatePortalLastSyncAt(ctx, portal)
		changed := meta.SetIsSuperGroup(isMegagroup)
		changed = meta.SetIsCommunity(isCommunity) || changed
		changed = meta.SetIsForumGeneral(isForumGeneral) || changed
		changed = meta.SetEditTimeLimit(tc.telegramUserID, editTimeLimit) || changed
		if info.Members.TotalMemberCount != 0 && meta.ParticipantsCount != info.Members.TotalMemberCount {
			meta.ParticipantsCount = info.Members.TotalMemberCount
			changed = true
		}
		return changed
	}
	return &info, &mfm, nil
}

func hasEditTimeLimit(chat *tg.Channel) bool {
	adminRights, _ := chat.GetAdminRights()
	if chat.Creator {
		return false
	} else if chat.Broadcast {
		return !adminRights.EditMessages
	} else if adminRights.PinMessages {
		return false
	} else if chat.Username != "" || chat.HasGeo || slices.ContainsFunc(chat.Usernames, func(username tg.Username) bool {
		return username.Active
	}) {
		return true
	}
	ownPinRestricted := chat.BannedRights.PinMessages && (chat.BannedRights.UntilDate == 0 || int64(chat.BannedRights.UntilDate) > time.Now().Unix())
	return chat.DefaultBannedRights.PinMessages || ownPinRestricted
}

func (tc *TelegramClient) overrideChatInfoWithTopic(info *bridgev2.ChatInfo, channelID int64, topic *tg.ForumTopic) {
	info.Name = ptr.Ptr(topic.Title + " - " + *info.Name)
	info.Members.PowerLevels.Events[event.BeeperDeleteChat] = *deleteMessagesPowerLevel
	if topic.Closed {
		info.Members.PowerLevels.EventsDefault = manageTopicsPowerLevel
		info.Members.PowerLevels.SetEvent(event.EventSticker, *manageTopicsPowerLevel)
		info.Members.PowerLevels.SetEvent(event.EventUnstablePollStart, *manageTopicsPowerLevel)
		anonymousAdminMXID := tc.main.Bridge.Matrix.FormatGhostMXID(ids.MakeChannelUserID(channelID))
		info.Members.PowerLevels.SetExtraUser(anonymousAdminMXID, *manageTopicsPowerLevel)
	}
}

func (tc *TelegramClient) getChannelParticipants(ctx context.Context, req *tg.ChannelsGetParticipantsRequest) (*tg.ChannelsChannelParticipants, error) {
	return APICallWithUpdates(ctx, tc, func() (*tg.ChannelsChannelParticipants, error) {
		p, err := tc.client.API().ChannelsGetParticipants(ctx, req)
		if err != nil {
			return nil, err
		}
		participants, _ := p.(*tg.ChannelsChannelParticipants)
		return participants, nil
	})
}

func (tc *TelegramClient) fillChannelMembers(ctx context.Context, mfm *memberFetchMeta, info *bridgev2.ChatMemberList) error {
	if mfm.Input == nil || (mfm.IsBroadcast && !tc.main.Config.MemberList.SyncBroadcastChannels) {
		return nil
	} else if mfm.ParticipantsHidden {
		if mfm.IsBroadcast {
			return nil
		}
		err := tc.fillChannelAdmins(ctx, mfm.Input, info.MemberMap)
		if err != nil {
			zerolog.Ctx(ctx).Warn().Err(err).Msg("Failed to get admins of channel with hidden participants")
		}
		return nil
	}
	memberSyncLimit := tc.main.Config.MemberList.NormalizedMaxInitialSync()

	if memberSyncLimit <= 200 {
		participants, err := tc.getChannelParticipants(ctx, &tg.ChannelsGetParticipantsRequest{
			Channel: mfm.Input,
			Filter:  &tg.ChannelParticipantsRecent{},
			Limit:   memberSyncLimit,
		})
		if err != nil || participants == nil {
			return err
		}
		info.IsFull = len(participants.Participants) < memberSyncLimit &&
			len(participants.Participants) >= info.TotalMemberCount &&
			info.TotalMemberCount > 0
		for participant := range tc.filterChannelParticipants(participants.Participants, memberSyncLimit) {
			info.MemberMap.Set(participant)
		}
	} else {
		remaining := memberSyncLimit
		var offset int
		for remaining > 0 {
			participants, err := tc.getChannelParticipants(ctx, &tg.ChannelsGetParticipantsRequest{
				Channel: mfm.Input,
				Filter:  &tg.ChannelParticipantsSearch{},
				Limit:   min(remaining, 200),
				Offset:  offset,
			})
			if err != nil || participants == nil {
				return err
			}
			if len(participants.Participants) == 0 {
				info.IsFull = len(info.MemberMap) >= info.TotalMemberCount &&
					info.TotalMemberCount > 0
				break
			}

			for participant := range tc.filterChannelParticipants(participants.Participants, remaining) {
				info.MemberMap.Set(participant)
			}

			offset += len(participants.Participants)
			remaining -= len(participants.Participants)
		}
	}

	if info.IsFull {
		return nil
	}
	return tc.fillChannelAdmins(ctx, mfm.Input, info.MemberMap)
}

func (tc *TelegramClient) fillChannelAdmins(ctx context.Context, input *tg.InputChannel, members bridgev2.ChatMemberMap) error {
	admins, err := tc.getChannelParticipants(ctx, &tg.ChannelsGetParticipantsRequest{
		Channel: input,
		Filter:  &tg.ChannelParticipantsAdmins{},
		Limit:   100,
	})
	if err != nil || admins == nil {
		return err
	}
	for participant := range tc.filterChannelParticipants(admins.Participants, len(admins.Participants)) {
		members.Set(participant)
	}
	return nil
}

type cachedChannelMembers struct {
	members   bridgev2.ChatMemberMap
	isFull    bool
	fetchedAt time.Time
}

func (tc *TelegramClient) fillTopicMembers(ctx context.Context, channelID int64, mfm *memberFetchMeta, info *bridgev2.ChatMemberList) error {
	tc.topicMembersLock.Lock()
	defer tc.topicMembersLock.Unlock()
	cached, ok := tc.topicMembers[channelID]
	if !ok || time.Since(cached.fetchedAt) > 10*time.Minute {
		fetched := &bridgev2.ChatMemberList{
			MemberMap:        bridgev2.ChatMemberMap{},
			TotalMemberCount: info.TotalMemberCount,
		}
		if err := tc.fillChannelMembers(ctx, mfm, fetched); err != nil {
			return err
		}
		cached = cachedChannelMembers{members: fetched.MemberMap, isFull: fetched.IsFull, fetchedAt: time.Now()}
		if tc.topicMembers == nil {
			tc.topicMembers = make(map[int64]cachedChannelMembers)
		}
		tc.topicMembers[channelID] = cached
	}
	maps.Copy(info.MemberMap, cached.members)
	info.IsFull = cached.isFull
	return nil
}

type userLocalDialog interface {
	GetNotifySettings() tg.PeerNotifySettings
	GetPinned() bool
}

var (
	_ userLocalDialog = (*tg.Dialog)(nil)
	_ userLocalDialog = (*tg.DialogCommunity)(nil)
)

func notifyScopeForPeer(peer tg.PeerClass, broadcast bool) tg.InputNotifyPeerClass {
	switch peer.(type) {
	case *tg.PeerUser:
		return &tg.InputNotifyUsers{}
	case *tg.PeerChannel:
		if broadcast {
			return &tg.InputNotifyBroadcasts{}
		}
	}
	return &tg.InputNotifyChats{}
}

func (tc *TelegramClient) getNotifyDefaults(ctx context.Context, scope tg.InputNotifyPeerClass) *tg.PeerNotifySettings {
	tc.notifyDefaultsLock.Lock()
	settings, ok := tc.notifyDefaults[scope.TypeID()]
	retryAt := tc.notifyDefaultsRetryAt
	tc.notifyDefaultsLock.Unlock()
	if ok {
		return settings
	} else if time.Now().Before(retryAt) {
		return nil
	}
	settings, err := tc.client.API().AccountGetNotifySettings(ctx, scope)
	tc.notifyDefaultsLock.Lock()
	defer tc.notifyDefaultsLock.Unlock()
	if err != nil {
		zerolog.Ctx(ctx).Err(err).Str("scope", scope.TypeName()).Msg("Failed to get default notification settings")
		wait, _ := tgerr.AsFloodWait(err)
		tc.notifyDefaultsRetryAt = time.Now().Add(max(wait, time.Minute))
		return nil
	} else if existing, ok := tc.notifyDefaults[scope.TypeID()]; ok {
		return existing
	}
	tc.notifyDefaults[scope.TypeID()] = settings
	return settings
}

func (tc *TelegramClient) getMutedUntil(ctx context.Context, scope tg.InputNotifyPeerClass, settings tg.PeerNotifySettings, parent *time.Time) *time.Time {
	if tc.metadata.IsBot {
		return nil
	} else if mu, ok := settings.GetMuteUntil(); ok {
		return ptr.Ptr(time.Unix(int64(mu), 0))
	} else if parent != nil {
		return parent
	} else if defaults := tc.getNotifyDefaults(ctx, scope); defaults == nil {
		return nil
	} else if mu, ok = defaults.GetMuteUntil(); ok {
		return ptr.Ptr(time.Unix(int64(mu), 0))
	}
	return &bridgev2.Unmuted
}

func (tc *TelegramClient) getForumMutedUntil(ctx context.Context, channelID int64) *time.Time {
	up, err := tc.main.Bridge.DB.UserPortal.Get(ctx, tc.userLogin.UserLogin, tc.makePortalKeyFromID(ids.PeerTypeChannel, channelID, 0))
	if err != nil {
		zerolog.Ctx(ctx).Err(err).Msg("Failed to get forum mute")
		return nil
	} else if up == nil || up.MutedUntil.IsZero() {
		return nil
	}
	return &up.MutedUntil
}

func (tc *TelegramClient) fillUserLocalMeta(ctx context.Context, info *bridgev2.ChatInfo, dialog userLocalDialog, scope tg.InputNotifyPeerClass) {
	info.UserLocal = &bridgev2.UserLocalPortalInfo{
		MutedUntil: tc.getMutedUntil(ctx, scope, dialog.GetNotifySettings(), nil),
	}
	if dialog.GetPinned() {
		info.UserLocal.Tag = ptr.Ptr(event.RoomTagFavourite)
	}
}

type realFullChat interface {
	GetAvailableReactions() (value tg.ChatReactionsClass, ok bool)
	GetTTLPeriod() (value int, ok bool)
	GetNotifySettings() tg.PeerNotifySettings
}

var (
	_ realFullChat = (*tg.ChatFull)(nil)
	_ realFullChat = (*tg.ChannelFull)(nil)
)

func (tc *TelegramClient) wrapFullChatInfo(ctx context.Context, portal *bridgev2.Portal, fullChat *tg.MessagesChatFull) (*bridgev2.ChatInfo, *memberFetchMeta, error) {
	var chat tg.ChatClass
	for _, c := range fullChat.GetChats() {
		if c.GetID() == fullChat.FullChat.GetID() {
			chat = c
			break
		}
	}
	if chat == nil {
		return nil, nil, fmt.Errorf("chat ID %d not found in full chat", fullChat.FullChat.GetID())
	}

	channelFull, isChannelFull := fullChat.FullChat.(*tg.ChannelFull)
	boostsUnrestrict := isChannelFull && channelFull.BoostsUnrestrict > 0
	info, mfm, err := tc.wrapChatInfo(portal.ID, portal.MXID != "", boostsUnrestrict, chat)
	if err != nil {
		return nil, nil, err
	}

	var newAllowedReactions []string
	rfc, ok := fullChat.FullChat.(realFullChat)
	if ok {
		var scope tg.InputNotifyPeerClass = &tg.InputNotifyChats{}
		if channel, ok := chat.(*tg.Channel); ok && channel.Broadcast {
			scope = &tg.InputNotifyBroadcasts{}
		}
		info.UserLocal = &bridgev2.UserLocalPortalInfo{
			MutedUntil: tc.getMutedUntil(ctx, scope, rfc.GetNotifySettings(), nil),
		}
		if reactions, ok := rfc.GetAvailableReactions(); ok {
			switch typedReactions := reactions.(type) {
			case *tg.ChatReactionsAll:
				newAllowedReactions = nil
			case *tg.ChatReactionsNone:
				newAllowedReactions = []string{}
			case *tg.ChatReactionsSome:
				newAllowedReactions = make([]string, 0, len(typedReactions.Reactions))
				for _, react := range typedReactions.Reactions {
					emoji, ok := react.(*tg.ReactionEmoji)
					if ok {
						newAllowedReactions = append(newAllowedReactions, emoji.Emoticon)
					}
				}
			}
		} else {
			newAllowedReactions = []string{}
		}
		if ttl, ok := rfc.GetTTLPeriod(); ok {
			info.Disappear = &database.DisappearingSetting{
				Type:  event.DisappearingTypeAfterSend,
				Timer: time.Duration(ttl) * time.Second,
			}
		}
	}
	if about := fullChat.FullChat.GetAbout(); about != "" {
		info.Topic = &about
	}
	info.ExtraUpdates = bridgev2.MergeExtraUpdaters(
		info.ExtraUpdates,
		reactionUpdater(newAllowedReactions),
		markFullSynced,
	)
	if isChannelFull {
		info.ExtraUpdates = bridgev2.MergeExtraUpdaters(info.ExtraUpdates, boostsUnrestrictUpdater(boostsUnrestrict))
	}

	switch typedFullChat := fullChat.FullChat.(type) {
	case *tg.ChatFull:
		participants, _ := typedFullChat.GetParticipants().(*tg.ChatParticipants)
		memberSyncLimit := tc.main.Config.MemberList.NormalizedMaxInitialSync()
		info.Members.IsFull = true
		for i, user := range participants.GetParticipants() {
			var powerLevel *int
			switch user.(type) {
			case *tg.ChatParticipantCreator:
				powerLevel = creatorPowerLevel
			case *tg.ChatParticipantAdmin:
				powerLevel = modPowerLevel
			default:
				if i >= memberSyncLimit {
					info.Members.IsFull = false
					continue
				}
				powerLevel = anyonePowerLevel
			}

			info.Members.MemberMap.Set(bridgev2.ChatMember{
				EventSender: tc.senderForUserID(user.GetUserID()),
				PowerLevel:  powerLevel,
			})
		}
	case *tg.ChannelFull:
		mfm.ParticipantsHidden = !typedFullChat.CanViewParticipants || typedFullChat.ParticipantsHidden
		if linkedChatID, ok := typedFullChat.GetLinkedChatID(); ok && !mfm.IsBroadcast && info.Members.PowerLevels != nil {
			linkedChannelMXID := tc.main.Bridge.Matrix.FormatGhostMXID(ids.MakeChannelUserID(linkedChatID))
			info.Members.PowerLevels.SetExtraUser(linkedChannelMXID, *postMessagesPowerLevel)
		}
	case *tg.CommunityFull:
	}

	return info, mfm, nil
}

func reactionUpdater(newAllowedReactions []string) bridgev2.ExtraUpdater[*bridgev2.Portal] {
	return func(ctx context.Context, portal *bridgev2.Portal) bool {
		meta := portal.Metadata.(*PortalMetadata)
		if newAllowedReactions == nil {
			if meta.AllowedReactions == nil {
				return false
			}
			meta.AllowedReactions = nil
			return true
		}
		if meta.AllowedReactions == nil || !slices.Equal(newAllowedReactions, meta.AllowedReactions) {
			meta.AllowedReactions = newAllowedReactions
			return true
		}
		return false
	}
}

func boostsUnrestrictUpdater(boostsUnrestrict bool) bridgev2.ExtraUpdater[*bridgev2.Portal] {
	return func(ctx context.Context, portal *bridgev2.Portal) bool {
		return portal.Metadata.(*PortalMetadata).SetBoostsUnrestrict(boostsUnrestrict)
	}
}

func markFullSynced(ctx context.Context, portal *bridgev2.Portal) bool {
	meta := portal.Metadata.(*PortalMetadata)
	if !meta.FullSynced {
		meta.FullSynced = true
		return true
	}
	return false
}

func (tc *TelegramClient) avatarFromPhoto(ctx context.Context, peerType ids.PeerType, peerID int64, photo tg.PhotoClass) *bridgev2.Avatar {
	if photo == nil {
		zerolog.Ctx(ctx).Trace().Msg("Chat photo is nil, returning no avatar")
		return nil
	} else if photo.TypeID() != tg.PhotoTypeID {
		zerolog.Ctx(ctx).Debug().Str("type_name", photo.TypeName()).Msg("Chat photo type unknown, returning no avatar")
		return nil
	}
	avatar, err := tc.convertPhoto(ctx, peerType, peerID, photo)
	if err != nil {
		zerolog.Ctx(ctx).Err(err).Int64("id", photo.GetID()).Msg("Failed to convert avatar")
		return nil
	}
	return avatar
}

func (tc *TelegramClient) filterChannelParticipants(participants []tg.ChannelParticipantClass, limit int) iter.Seq[bridgev2.ChatMember] {
	return func(yield func(bridgev2.ChatMember) bool) {
		for i, u := range participants {
			var member bridgev2.ChatMember
			switch participant := u.(type) {
			case *tg.ChannelParticipant:
				member.EventSender = tc.senderForUserID(participant.GetUserID())
				member.PowerLevel = anyonePowerLevel
			case *tg.ChannelParticipantSelf:
				member.EventSender = tc.senderForUserID(participant.GetUserID())
				member.PowerLevel = anyonePowerLevel
			case *tg.ChannelParticipantCreator:
				member.EventSender = tc.senderForUserID(participant.GetUserID())
				member.PowerLevel = creatorPowerLevel
			case *tg.ChannelParticipantAdmin:
				member.EventSender = tc.senderForUserID(participant.GetUserID())
				member.PowerLevel = adminRightsToPowerLevel(participant.AdminRights)
			case *tg.ChannelParticipantBanned:
				if participant.BannedRights.ViewMessages {
					member.Membership = event.MembershipBan
				} else if participant.Left {
					member.Membership = event.MembershipLeave
				}
				if isSendingDisabled(participant.BannedRights) {
					member.PowerLevel = mutedPowerLevel
				} else {
					member.PowerLevel = anyonePowerLevel
				}
				member.EventSender = tc.getPeerSender(participant.GetPeer())
				member.MemberSender = tc.senderForUserID(participant.GetKickedBy())
			case *tg.ChannelParticipantLeft:
				member.Membership = event.MembershipLeave
				member.PrevMembership = event.MembershipJoin
				member.EventSender = tc.getPeerSender(participant.GetPeer())
			default:
				// TODO warning log?
				continue
			}
			if i >= limit && member.Membership == "" && !member.EventSender.IsFromMe {
				continue
			}

			if !yield(member) {
				return
			}
		}
	}
}

func (tc *TelegramClient) GetChatInfo(ctx context.Context, portal *bridgev2.Portal) (info *bridgev2.ChatInfo, err error) {
	retry := true
	for attempts := 0; retry && attempts < 5; attempts++ {
		info, err = tc.getChatInfo(ctx, portal)
		retry, err = tgerr.FloodWait(ctx, err)
	}
	if err != nil {
		return nil, fmt.Errorf("%w: %w", ErrChatInfoUnavailable, err)
	}
	return info, nil
}

func (tc *TelegramClient) getChatInfo(ctx context.Context, portal *bridgev2.Portal) (*bridgev2.ChatInfo, error) {
	peerType, id, topicID, err := ids.ParsePortalID(portal.ID)
	if err != nil {
		return nil, err
	}

	switch peerType {
	case ids.PeerTypeUser:
		info, err := tc.getDMChatInfo(id)
		if err != nil {
			return nil, err
		} else if portal.MXID == "" && !tc.metadata.IsBot {
			if inputPeer, _, err := tc.inputPeerForPortalID(ctx, portal.ID); err != nil {
				zerolog.Ctx(ctx).Err(err).Msg("Failed to get input peer to get notification settings")
			} else if settings, err := tc.client.API().AccountGetNotifySettings(ctx, &tg.InputNotifyPeer{Peer: inputPeer}); err != nil {
				zerolog.Ctx(ctx).Err(err).Msg("Failed to get notification settings")
			} else {
				info.UserLocal = &bridgev2.UserLocalPortalInfo{
					MutedUntil: tc.getMutedUntil(ctx, &tg.InputNotifyUsers{}, *settings, nil),
				}
			}
		}
		return info, nil
	case ids.PeerTypeChat:
		fullChat, err := APICallWithUpdates(ctx, tc, func() (*tg.MessagesChatFull, error) {
			return tc.client.API().MessagesGetFullChat(ctx, id)
		})
		if err != nil {
			return nil, err
		}
		info, _, err := tc.wrapFullChatInfo(ctx, portal, fullChat)
		return info, err
	case ids.PeerTypeChannel:
		accessHash, err := tc.ScopedStore.GetAccessHash(ctx, ids.PeerTypeChannel, id)
		if err != nil {
			return nil, fmt.Errorf("failed to get channel access hash: %w", err)
		}
		if topicID > 0 {
			resp, err := APICallWithUpdates(ctx, tc, func() (*tg.MessagesForumTopics, error) {
				return tc.client.API().MessagesGetForumTopicsByID(ctx, &tg.MessagesGetForumTopicsByIDRequest{
					Peer:   &tg.InputPeerChannel{ChannelID: id, AccessHash: accessHash},
					Topics: []int{topicID},
				})
			})
			if err != nil {
				return nil, err
			}
			channel, topic, err := getTopicInfoFromResponse(resp, id, topicID)
			if err != nil {
				return nil, err
			}
			info, mfm, err := tc.wrapChatInfo(portal.ID, portal.MXID != "", tc.isBoostsUnrestrict(ctx, portal), channel)
			if err != nil {
				return nil, err
			}
			tc.overrideChatInfoWithTopic(info, channel.ID, topic)
			info.UserLocal = &bridgev2.UserLocalPortalInfo{
				MutedUntil: tc.getMutedUntil(ctx, &tg.InputNotifyChats{}, topic.NotifySettings, tc.getForumMutedUntil(ctx, id)),
			}
			err = tc.fillTopicMembers(ctx, id, mfm, info.Members)
			if err != nil {
				zerolog.Ctx(ctx).Err(err).Msg("Failed to get channel members")
			}
			return info, nil
		}
		fullChat, err := APICallWithUpdates(ctx, tc, func() (*tg.MessagesChatFull, error) {
			return tc.client.API().ChannelsGetFullChannel(ctx, &tg.InputChannel{ChannelID: id, AccessHash: accessHash})
		})
		if err != nil {
			return nil, err
		}
		info, mfm, err := tc.wrapFullChatInfo(ctx, portal, fullChat)
		if err != nil {
			return nil, err
		}
		err = tc.fillChannelMembers(ctx, mfm, info.Members)
		if err != nil {
			zerolog.Ctx(ctx).Err(err).Msg("Failed to get channel members")
		}
		return info, nil
	default:
		return nil, fmt.Errorf("unsupported peer type %s", peerType)
	}
}

func getTopicInfoFromResponse(resp *tg.MessagesForumTopics, channelID int64, topicID int) (channel *tg.Channel, topic *tg.ForumTopic, err error) {
	var ok bool
	for _, ch := range resp.GetChats() {
		if ch.GetID() == channelID {
			channel, ok = ch.(*tg.Channel)
			if !ok {
				return nil, nil, fmt.Errorf("chat ID %d is %T not *tg.Channel", channelID, ch)
			}
			break
		}
	}
	if channel == nil {
		return nil, nil, fmt.Errorf("channel ID %d not found in chats", channelID)
	}
	for _, tp := range resp.GetTopics() {
		if tp.GetID() == topicID {
			topic, ok = tp.(*tg.ForumTopic)
			if !ok {
				return nil, nil, fmt.Errorf("topic ID %d is %T not *tg.ForumTopic", topicID, tp)
			}
			break
		}
	}
	if topic == nil {
		return nil, nil, fmt.Errorf("topic ID %d not found in topics", topicID)
	}
	return
}

func (tc *TelegramClient) getDMPowerLevels() *bridgev2.PowerLevelOverrides {
	var plo bridgev2.PowerLevelOverrides
	plo.Redact = anyonePowerLevel
	plo.EventsDefault = anyonePowerLevel
	plo.Events = map[event.Type]int{
		event.StateRoomName:                0,
		event.StateRoomAvatar:              0,
		event.StateTopic:                   0,
		event.StateBeeperDisappearingTimer: 0,
		event.BeeperDeleteChat:             0,
	}
	return &plo
}

func (tc *TelegramClient) HandleMatrixSendError(ctx context.Context, sendErr *bridgev2.MatrixSendError) bool {
	if !errors.Is(sendErr.Err, mautrix.MForbidden) {
		return false
	}
	peerType, chatID, topicID, err := ids.ParsePortalID(sendErr.Portal.ID)
	if err != nil || (peerType != ids.PeerTypeChannel && peerType != ids.PeerTypeChat) {
		return false
	}
	ghostID, ok := tc.main.Bridge.Matrix.ParseGhostMXID(sendErr.Intent.GetMXID())
	if !ok {
		if sendErr.Intent.GetMXID() != tc.userLogin.UserMXID {
			return false
		}
		ghostID = tc.userID
	}
	senderType, userID, err := ids.ParseUserID(ghostID)
	if err != nil {
		return false
	}
	if peerType == ids.PeerTypeChat && senderType != ids.PeerTypeUser {
		return false
	}
	if peerType == ids.PeerTypeChannel && (senderType != ids.PeerTypeChannel || userID != chatID) && !sendErr.Portal.Metadata.(*PortalMetadata).IsSuperGroup {
		return false
	}
	checkKey := fmt.Sprintf("%s/%s", sendErr.Portal.ID, ghostID)
	if until, ok := tc.forbiddenSenderChecks.Get(checkKey); ok && time.Now().Before(until) {
		return false
	}
	tc.forbiddenSenderChecks.Set(checkKey, time.Now().Add(time.Hour))
	log := zerolog.Ctx(ctx).With().Str("forbidden_sender_id", string(ghostID)).Logger()
	if err = tc.clientInitialized.Wait(ctx); err != nil {
		log.Err(err).Msg("Failed to wait for client to check forbidden sender")
		return false
	}
	pl, err := tc.main.Bridge.Matrix.GetPowerLevels(ctx, sendErr.Portal.MXID)
	if err != nil {
		log.Err(err).Msg("Failed to get power levels to check forbidden sender")
		return false
	}
	requiredLevel := max(pl.GetEventLevel(sendErr.EventType), pl.GetEventLevel(event.EventEncrypted))
	currentUserLevel := pl.GetUserLevel(sendErr.Intent.GetMXID())
	if currentUserLevel >= requiredLevel {
		return false
	}
	portalCheckKey := string(sendErr.Portal.ID)
	var checkedPortal bool
	var propagateChannel *tg.Channel
	var propagateBoosts bool
	var updatedInfo *bridgev2.ChatInfo
	var inputChannel *tg.InputChannel
	var participant tg.ChannelParticipantClass
	switch {
	case peerType == ids.PeerTypeChat:
		if until, ok := tc.forbiddenSenderChecks.Get(portalCheckKey); ok && time.Now().Before(until) {
			tc.forbiddenSenderChecks.Set(checkKey, until)
			return false
		}
		tc.forbiddenSenderChecks.Set(portalCheckKey, time.Now().Add(10*time.Minute))
		checkedPortal = true
		info, err := tc.getChatInfo(ctx, sendErr.Portal)
		if err != nil {
			log.Err(err).Msg("Failed to get chat info to check forbidden sender")
			return false
		}
		members := bridgev2.ChatMemberMap{}
		for memberID, member := range info.Members.MemberMap {
			mxid := tc.main.Bridge.Matrix.FormatGhostMXID(memberID)
			if member.IsFromMe {
				mxid = tc.userLogin.UserMXID
			}
			if memberID == ghostID || (member.PowerLevel != nil && pl.GetUserLevel(mxid) != *member.PowerLevel) {
				members.Set(member)
			}
		}
		log.Debug().
			Int("member_count", len(members)).
			Msg("Updating power levels after homeserver rejected group message")
		updatedInfo = &bridgev2.ChatInfo{
			Members: &bridgev2.ChatMemberList{
				MemberMap:                  members,
				PowerLevels:                info.Members.PowerLevels,
				ExcludeChangesFromTimeline: true,
			},
		}
	case senderType == ids.PeerTypeChannel:
		info, err := tc.getChatInfo(ctx, sendErr.Portal)
		if err != nil {
			log.Err(err).Msg("Failed to get chat info to check forbidden sender")
			return false
		}
		powerLevels := info.Members.PowerLevels
		powerLevels.SetExtraUser(sendErr.Intent.GetMXID(), max(requiredLevel, powerLevels.ExtraUsers[sendErr.Intent.GetMXID()]))
		log.Debug().Int("required_level", requiredLevel).Msg("Updating power levels after homeserver rejected channel message")
		updatedInfo = &bridgev2.ChatInfo{
			Members: &bridgev2.ChatMemberList{PowerLevels: powerLevels},
		}
	default:
		accessHash, err := tc.ScopedStore.GetAccessHash(ctx, ids.PeerTypeChannel, chatID)
		if err != nil {
			log.Err(err).Msg("Failed to get channel access hash to check forbidden sender")
			return false
		}
		inputChannel = &tg.InputChannel{ChannelID: chatID, AccessHash: accessHash}
		members := bridgev2.ChatMemberMap{}
		if err := tc.fillChannelAdmins(ctx, inputChannel, members); err != nil {
			log.Err(err).Msg("Failed to get admins to check forbidden sender")
			members = bridgev2.ChatMemberMap{}
		}
		member, ok := members[ghostID]
		if !ok {
			log.Debug().Msg("Forbidden sender not found in admin list, fetching single participant")
			var inputPeer tg.InputPeerClass
			if userID == tc.telegramUserID {
				inputPeer = &tg.InputPeerSelf{}
			} else {
				inputPeer, err = tc.getInputPeerUser(ctx, userID)
			}
			if err != nil {
				log.Debug().Err(err).Msg("Failed to get input peer to check forbidden sender")
			} else if resp, err := APICallWithUpdates(ctx, tc, func() (*tg.ChannelsChannelParticipant, error) {
				return tc.client.API().ChannelsGetParticipant(ctx, &tg.ChannelsGetParticipantRequest{
					Channel:     inputChannel,
					Participant: inputPeer,
				})
			}); err != nil {
				log.Debug().Err(err).Msg("Failed to get participant info for forbidden sender")
			} else {
				participant = resp.Participant
				for filtered := range tc.filterChannelParticipants([]tg.ChannelParticipantClass{participant}, 1) {
					member = filtered
					ok = true
				}
				if ok && member.PowerLevel != nil {
					members.Set(member)
				}
			}
		}
		var powerLevels *bridgev2.PowerLevelOverrides
		var extraUpdates bridgev2.ExtraUpdater[*bridgev2.Portal]
		if !ok || member.PowerLevel == nil || *member.PowerLevel < requiredLevel {
			if (ok && member.PowerLevel != nil && *member.PowerLevel < 0) || ((!ok || member.PowerLevel == nil) && currentUserLevel < 0) {
				tc.logForbiddenSenderRestrictions(ctx, &log, sendErr.Portal, inputChannel, participant, "participant level too low")
				return false
			}
			if until, ok := tc.forbiddenSenderChecks.Get(portalCheckKey); ok && time.Now().Before(until) {
				tc.forbiddenSenderChecks.Set(checkKey, until)
				return false
			}
			tc.forbiddenSenderChecks.Set(portalCheckKey, time.Now().Add(10*time.Minute))
			checkedPortal = true
			prevBoosts := tc.isBoostsUnrestrict(ctx, sendErr.Portal)
			fullChat, err := APICallWithUpdates(ctx, tc, func() (*tg.MessagesChatFull, error) {
				return tc.client.API().ChannelsGetFullChannel(ctx, inputChannel)
			})
			if err != nil {
				log.Err(err).Msg("Failed to get full channel info to check forbidden sender")
				return false
			}
			info, mfm, err := tc.wrapFullChatInfo(ctx, sendErr.Portal, fullChat)
			if err != nil {
				log.Err(err).Msg("Failed to wrap full channel info to check forbidden sender")
				return false
			}
			if topicID > 0 {
				resp, err := APICallWithUpdates(ctx, tc, func() (*tg.MessagesForumTopics, error) {
					return tc.client.API().MessagesGetForumTopicsByID(ctx, &tg.MessagesGetForumTopicsByIDRequest{
						Peer:   &tg.InputPeerChannel{ChannelID: chatID, AccessHash: accessHash},
						Topics: []int{topicID},
					})
				})
				if err != nil {
					log.Err(err).Msg("Failed to get topic info to check forbidden sender")
					return false
				}
				_, topic, err := getTopicInfoFromResponse(resp, chatID, topicID)
				if err != nil {
					log.Err(err).Msg("Failed to parse topic info to check forbidden sender")
					return false
				}
				tc.overrideChatInfoWithTopic(info, chatID, topic)
			}
			if channelFull, ok := fullChat.FullChat.(*tg.ChannelFull); ok {
				newBoosts := channelFull.BoostsUnrestrict > 0
				if topicID == 0 {
					extraUpdates = boostsUnrestrictUpdater(newBoosts)
				}
				if newBoosts != prevBoosts {
					for _, c := range fullChat.GetChats() {
						if ch, ok := c.(*tg.Channel); ok && ch.ID == chatID {
							propagateChannel = ch
							propagateBoosts = newBoosts
							break
						}
					}
				}
			}
			powerLevels = info.Members.PowerLevels
			if !ok {
				if _, hasFallback := info.Members.MemberMap[ghostID]; !hasFallback {
					var fillErr error
					if topicID > 0 {
						fillErr = tc.fillTopicMembers(ctx, chatID, mfm, info.Members)
					} else {
						fillErr = tc.fillChannelMembers(ctx, mfm, info.Members)
					}
					if fillErr != nil {
						log.Debug().Err(fillErr).Msg("Failed to get channel members for fallback sender check")
					}
				}
				if fallbackMember, hasFallback := info.Members.MemberMap[ghostID]; hasFallback && fallbackMember.PowerLevel != nil {
					members.Set(fallbackMember)
				}
			}
		}
		log.Debug().
			Int("member_count", len(members)).
			Bool("refreshing_room_power_levels", powerLevels != nil).
			Msg("Updating power levels after homeserver rejected message")
		updatedInfo = &bridgev2.ChatInfo{
			Members: &bridgev2.ChatMemberList{
				MemberMap:                  members,
				PowerLevels:                powerLevels,
				ExcludeChangesFromTimeline: true,
			},
			ExtraUpdates: extraUpdates,
		}
	}
	sendErr.Portal.UpdateInfo(ctx, updatedInfo, tc.userLogin, nil, time.Time{})
	if propagateChannel != nil {
		bgCtx := log.With().Int64("channel_id", chatID).Logger().WithContext(tc.clientCtx)
		go tc.propagateBoostsUnrestrict(bgCtx, chatID, propagateChannel, propagateBoosts, topicID)
	}
	pl, err = tc.main.Bridge.Matrix.GetPowerLevels(ctx, sendErr.Portal.MXID)
	if err != nil || pl.GetUserLevel(sendErr.Intent.GetMXID()) < max(pl.GetEventLevel(sendErr.EventType), pl.GetEventLevel(event.EventEncrypted)) {
		if inputChannel != nil {
			tc.logForbiddenSenderRestrictions(ctx, &log, sendErr.Portal, inputChannel, participant, "participant level too low after refresh")
		}
		return false
	}
	tc.forbiddenSenderChecks.Delete(checkKey)
	if checkedPortal {
		tc.forbiddenSenderChecks.Delete(portalCheckKey)
	}
	return true
}

func isSendingDisabled(rights tg.ChatBannedRights) bool {
	return rights.SendPlain &&
		rights.SendPhotos &&
		rights.SendVideos &&
		rights.SendRoundvideos &&
		rights.SendAudios &&
		rights.SendVoices &&
		rights.SendDocs &&
		rights.SendStickers &&
		rights.SendGifs &&
		rights.SendGames &&
		rights.SendInline &&
		rights.SendPolls
}

func (tc *TelegramClient) isBoostsUnrestrict(ctx context.Context, portal *bridgev2.Portal) bool {
	peerType, channelID, topicID, err := ids.ParsePortalID(portal.ID)
	if err != nil || peerType != ids.PeerTypeChannel {
		return false
	}
	if topicID != 0 {
		portal, err = tc.main.Bridge.GetExistingPortalByKey(ctx, tc.makePortalKeyFromID(ids.PeerTypeChannel, channelID, 0))
		if err != nil || portal == nil {
			return false
		}
	}
	return portal.Metadata.(*PortalMetadata).GetBoostsUnrestrict()
}

func (tc *TelegramClient) fetchBoostsUnrestrict(ctx context.Context, channelID int64) (boostsUnrestrict, ok bool) {
	accessHash, err := tc.ScopedStore.GetAccessHash(ctx, ids.PeerTypeChannel, channelID)
	if err != nil {
		zerolog.Ctx(ctx).Debug().Err(err).Int64("channel_id", channelID).Msg("Failed to get channel access hash to refresh boosts_unrestrict")
		return false, false
	}
	fullChat, err := APICallWithUpdates(ctx, tc, func() (*tg.MessagesChatFull, error) {
		return tc.client.API().ChannelsGetFullChannel(ctx, &tg.InputChannel{ChannelID: channelID, AccessHash: accessHash})
	})
	if err != nil {
		zerolog.Ctx(ctx).Debug().Err(err).Int64("channel_id", channelID).Msg("Failed to get full channel to refresh boosts_unrestrict")
		return false, false
	}
	channelFull, isChannelFull := fullChat.FullChat.(*tg.ChannelFull)
	if !isChannelFull {
		return false, false
	}
	return channelFull.BoostsUnrestrict > 0, true
}

func (tc *TelegramClient) logForbiddenSenderRestrictions(ctx context.Context, log *zerolog.Logger, portal *bridgev2.Portal, inputChannel *tg.InputChannel, participant tg.ChannelParticipantClass, reason string) {
	evt := log.Warn().Str("unresolved_reason", reason)
	if participant != nil {
		evt.Type("participant_type", participant)
	}
	if pl, err := tc.main.Bridge.Matrix.GetPowerLevels(ctx, portal.MXID); err != nil {
		evt.AnErr("power_levels_error", err)
	} else {
		evt.Int("room_events_default", pl.EventsDefault)
	}
	snapshotKey := "full-channel:" + string(portal.ID)
	if until, ok := tc.forbiddenSenderChecks.Get(snapshotKey); ok && time.Now().Before(until) {
		evt.Bool("full_channel_skipped", true).Msg("Telegram accepted a message from a sender the room doesn't allow")
		return
	}
	tc.forbiddenSenderChecks.Set(snapshotKey, time.Now().Add(time.Hour))
	fetchCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	fullChat, err := APICallWithUpdates(fetchCtx, tc, func() (*tg.MessagesChatFull, error) {
		return tc.client.API().ChannelsGetFullChannel(fetchCtx, inputChannel)
	})
	if err != nil {
		evt.AnErr("full_channel_error", err)
	} else {
		if full, ok := fullChat.FullChat.(*tg.ChannelFull); ok {
			evt.Int("boosts_unrestrict", full.BoostsUnrestrict).Bool("participants_hidden", full.ParticipantsHidden)
		}
		for _, chat := range fullChat.GetChats() {
			if channel, ok := chat.(*tg.Channel); ok && channel.ID == inputChannel.ChannelID {
				evt.Bool("default_send_banned", channel.DefaultBannedRights.SendMessages).
					Bool("default_send_plain_banned", channel.DefaultBannedRights.SendPlain).
					Bool("gigagroup", channel.Gigagroup)
				break
			}
		}
	}
	evt.Msg("Telegram accepted a message from a sender the room doesn't allow")
}

func (tc *TelegramClient) getPowerLevelOverridesFromBannedRights(entity tg.ChatClass, dbr tg.ChatBannedRights, boostsUnrestrict bool) *bridgev2.PowerLevelOverrides {
	var plo bridgev2.PowerLevelOverrides
	plo.Ban = banUsersPowerLevel
	plo.Kick = banUsersPowerLevel
	plo.Redact = deleteMessagesPowerLevel
	if dbr.InviteUsers {
		plo.Invite = inviteUsersPowerLevel
	} else {
		plo.Invite = anyonePowerLevel
	}
	plo.StateDefault = superadminPowerLevel
	plo.UsersDefault = anyonePowerLevel
	channel, isChannel := entity.(*tg.Channel)
	isBroadcast := isChannel && !channel.Megagroup
	_, isCommunity := entity.(*tg.Community)
	if isBroadcast {
		plo.EventsDefault = postMessagesPowerLevel
	} else if !boostsUnrestrict && isSendingDisabled(dbr) {
		plo.EventsDefault = otherPowerLevel
		if isChannel {
			anonymousAdminMXID := tc.main.Bridge.Matrix.FormatGhostMXID(ids.MakeChannelUserID(channel.ID))
			plo.SetExtraUser(anonymousAdminMXID, *anonymousPowerLevel)
		}
	} else {
		plo.EventsDefault = anyonePowerLevel
	}

	plo.Events = map[event.Type]int{
		event.StateEncryption:              99,
		event.StateTombstone:               99,
		event.StatePowerLevels:             85,
		event.StateHistoryVisibility:       85,
		event.StateBeeperDisappearingTimer: 85,
		event.BeeperDeleteChat:             0,
	}

	if isCommunity {
		plo.EventsDefault = nobodyPowerLevel
		if dbr.ManageLinkedPeers {
			plo.Events[event.StateSpaceChild] = *changeInfoPowerLevel
		} else {
			plo.Events[event.StateSpaceChild] = 0
		}
	}

	if dbr.ChangeInfo {
		plo.Events[event.StateRoomName] = *changeInfoPowerLevel
		plo.Events[event.StateRoomAvatar] = *changeInfoPowerLevel
		plo.Events[event.StateTopic] = *changeInfoPowerLevel
		plo.Events[event.StateBeeperDisappearingTimer] = *changeInfoPowerLevel
	} else {
		plo.Events[event.StateRoomName] = 0
		plo.Events[event.StateRoomAvatar] = 0
		plo.Events[event.StateTopic] = 0
		plo.Events[event.StateBeeperDisappearingTimer] = 0
	}

	if dbr.PinMessages {
		plo.Events[event.StatePinnedEvents] = *pinMessagesPowerLevel
	} else {
		plo.Events[event.StatePinnedEvents] = 0
	}

	if isBroadcast {
		plo.Events[event.EventSticker] = *postMessagesPowerLevel
		plo.Events[event.EventUnstablePollStart] = *postMessagesPowerLevel
	} else if isCommunity {
		plo.Events[event.EventSticker] = *nobodyPowerLevel
		plo.Events[event.EventUnstablePollStart] = *nobodyPowerLevel
	} else {
		if dbr.SendStickers && !boostsUnrestrict {
			plo.Events[event.EventSticker] = *otherPowerLevel
		} else {
			plo.Events[event.EventSticker] = 0
		}

		if dbr.SendPolls && !boostsUnrestrict {
			plo.Events[event.EventUnstablePollStart] = *otherPowerLevel
		} else {
			plo.Events[event.EventUnstablePollStart] = 0
		}
	}

	if dbr.SendReactions && !boostsUnrestrict {
		plo.Events[event.EventReaction] = *otherPowerLevel
	} else {
		plo.Events[event.EventReaction] = 0
	}
	plo.Events[event.EventUnstablePollResponse] = 0

	return &plo
}
