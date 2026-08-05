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
	"maps"
	"slices"
	"sync"

	"go.mau.fi/util/exsync"
	"go.mau.fi/util/jsontime"
	"maunium.net/go/mautrix/bridgev2"
	"maunium.net/go/mautrix/bridgev2/database"
	"maunium.net/go/mautrix/bridgev2/networkid"
	"maunium.net/go/mautrix/event"
	"maunium.net/go/mautrix/id"

	"go.mau.fi/mautrix-telegram/pkg/gotd/crypto"
	"go.mau.fi/mautrix-telegram/pkg/gotd/session"
)

func (tc *TelegramConnector) GetDBMetaTypes() database.MetaTypes {
	return database.MetaTypes{
		Ghost:     func() any { return &GhostMetadata{} },
		Portal:    func() any { return &PortalMetadata{} },
		Message:   func() any { return &MessageMetadata{} },
		Reaction:  nil,
		UserLogin: func() any { return &UserLoginMetadata{} },
	}
}

type GhostMetadata struct {
	IsPremium bool `json:"is_premium,omitempty"`
	Deleted   bool `json:"deleted,omitempty"`
	NotMin    bool `json:"not_min,omitempty"`

	ContactSource   int64 `json:"contact_source,omitempty"`
	SourceIsContact bool  `json:"source_is_contact,omitempty"`

	ThreadedBot bool `json:"threaded_bot,omitzero"`
}

func (gm *GhostMetadata) IsMin() bool {
	return !gm.NotMin
}

type PortalMetadata struct {
	IsSuperGroup      bool          `json:"is_supergroup,omitempty"`
	IsForumGeneral    bool          `json:"is_forum_general,omitempty"`
	IsCommunity       bool          `json:"is_community,omitempty"`
	ReadUpTo          int           `json:"read_up_to,omitempty"` // FIXME this shouldn't be here
	AllowedReactions  []string      `json:"allowed_reactions"`
	LastSync          jsontime.Unix `json:"last_sync,omitzero"`
	FullSynced        bool          `json:"full_synced,omitempty"`
	ParticipantsCount int           `json:"member_count,omitempty"`

	EditTimeLimit map[int64]bool `json:"edit_time_limit,omitempty"`

	SponsoredMessagePollTS    jsontime.Unix       `json:"sponsored_message_poll_ts,omitzero"`
	SponsoredMessageEventID   id.EventID          `json:"sponsored_message_event_id,omitempty"`
	SponsoredMessageRandomID  []byte              `json:"sponsored_message_random_id,omitempty"`
	LastMessageOnSponsorFetch networkid.MessageID `json:"last_message_on_sponsor_fetch,omitempty"`

	sponsoredMessageLock sync.Mutex
	sponsoredMessageSeen *exsync.Set[int64]
}

func (pm *PortalMetadata) SetIsSuperGroup(isSupergroup bool) (changed bool) {
	changed = pm.IsSuperGroup != isSupergroup
	pm.IsSuperGroup = isSupergroup
	return changed
}

func (pm *PortalMetadata) SetIsCommunity(isCommunity bool) (changed bool) {
	changed = pm.IsCommunity != isCommunity
	pm.IsCommunity = isCommunity
	return changed
}

func (pm *PortalMetadata) SetEditTimeLimit(userID int64, hasEditTimeLimit bool) (changed bool) {
	if pm.EditTimeLimit[userID] == hasEditTimeLimit {
		return false
	}
	editTimeLimit := maps.Clone(pm.EditTimeLimit)
	if hasEditTimeLimit {
		if editTimeLimit == nil {
			editTimeLimit = make(map[int64]bool)
		}
		editTimeLimit[userID] = true
	} else {
		delete(editTimeLimit, userID)
	}
	pm.EditTimeLimit = editTimeLimit
	return true
}

func (pm *PortalMetadata) SetIsForumGeneral(isForumGeneral bool) (changed bool) {
	changed = pm.IsForumGeneral != isForumGeneral
	pm.IsForumGeneral = isForumGeneral
	return changed
}

type MessageMetadata struct {
	ViewLimited *event.BeeperViewLimitedMedia `json:"view_limited,omitempty"`
	ContentHash []byte                        `json:"content_hash,omitempty"`
	ContentURI  id.ContentURIString           `json:"content_uri,omitempty"`
	Poll        *PollMetadata                 `json:"poll,omitempty"`
}

type PollMetadata struct {
	MatrixAnswerIDs map[string]string `json:"matrix_answer_ids,omitempty"`
}

type UserLoginMetadata struct {
	LoginPhone  string           `json:"phone,omitempty"`
	LoginMethod string           `json:"login_method,omitempty"`
	IsBot       bool             `json:"is_bot,omitempty"`
	Session     UserLoginSession `json:"session"`
	TakeoutID   int64            `json:"takeout_id,omitempty"`

	DialogSyncComplete   bool               `json:"takeout_portal_crawl_done,omitempty"`
	DialogSyncCursor     networkid.PortalID `json:"takeout_portal_crawl_cursor,omitempty"`
	DialogSyncCount      int                `json:"dialog_sync_count,omitempty"`
	DialogSyncOffsetID   int                `json:"dialog_sync_offset_id,omitempty"`
	DialogSyncOffsetDate int                `json:"dialog_sync_offset_date,omitempty"`

	PinnedDialogs   []networkid.PortalID `json:"pinned_dialogs,omitempty"`
	ArchivedDialogs []networkid.PortalID `json:"archived_dialogs,omitempty"`

	PushEncryptionKey []byte `json:"push_encryption_key,omitempty"`
}

const telegramArchiveFolderID = 1

// getDialogTag returns the room tag that a dialog should have based on the
// pinned and archived dialog lists stored in the metadata. Archived dialogs are
// low priority, even if they're pinned inside the archive folder.
func (u *UserLoginMetadata) getDialogTag(portalID networkid.PortalID) event.RoomTag {
	switch {
	case slices.Contains(u.ArchivedDialogs, portalID):
		return event.RoomTagLowPriority
	case slices.Contains(u.PinnedDialogs, portalID):
		return event.RoomTagFavourite
	default:
		return ""
	}
}

// setDialogState records the pin and folder state of a dialog. Only pins in the
// main folder are tracked, as pins inside the archive aren't favourites. It
// returns true if the metadata was changed.
//
// The lists are replaced rather than changed in place. Metadata saves elsewhere
// don't hold dialogListsLock, and this way they at least never see elements of a
// list being moved around.
func (u *UserLoginMetadata) setDialogState(portalID networkid.PortalID, pinned bool, folderID int) (changed bool) {
	u.PinnedDialogs, changed = setContains(u.PinnedDialogs, portalID, pinned && folderID == 0)
	var archivedChanged bool
	u.ArchivedDialogs, archivedChanged = setContains(u.ArchivedDialogs, portalID, folderID == telegramArchiveFolderID)
	return changed || archivedChanged
}

// setDialogArchived records whether a dialog is archived when its pin state isn't
// known. Pins inside the archive aren't tracked, so archiving removes the pin.
func (u *UserLoginMetadata) setDialogArchived(portalID networkid.PortalID, archived bool) (changed bool) {
	if archived {
		return u.setDialogState(portalID, false, telegramArchiveFolderID)
	}
	u.ArchivedDialogs, changed = setContains(u.ArchivedDialogs, portalID, false)
	return changed
}

// moveDialog moves the pin and folder state of a dialog to a new ID, e.g. when a group
// is migrated to a supergroup.
func (u *UserLoginMetadata) moveDialog(from, to networkid.PortalID) (changed bool) {
	move := func(list []networkid.PortalID) []networkid.PortalID {
		if !slices.Contains(list, from) {
			return list
		}
		changed = true
		list, _ = setContains(list, from, false)
		list, _ = setContains(list, to, true)
		return list
	}
	u.PinnedDialogs = move(u.PinnedDialogs)
	u.ArchivedDialogs = move(u.ArchivedDialogs)
	return changed
}

func setContains(list []networkid.PortalID, portalID networkid.PortalID, contains bool) ([]networkid.PortalID, bool) {
	if contains == slices.Contains(list, portalID) {
		return list, false
	} else if contains {
		return append(slices.Clone(list), portalID), true
	}
	return slices.DeleteFunc(slices.Clone(list), func(id networkid.PortalID) bool {
		return id == portalID
	}), true
}

func (u *UserLoginMetadata) ResetOnLogout() {
	u.Session.AuthKey = nil
	u.TakeoutID = 0
	u.DialogSyncComplete = false
	u.DialogSyncCursor = networkid.PortalID("")
	u.DialogSyncCount = 0
	u.DialogSyncOffsetID = 0
	u.DialogSyncOffsetDate = 0
	u.ArchivedDialogs = nil
	u.PushEncryptionKey = nil
}

type UserLoginSession struct {
	AuthKey       []byte `json:"auth_key,omitempty"`
	Datacenter    int    `json:"dc_id,omitempty"`
	ServerAddress string `json:"server_address,omitempty"`
	Salt          int64  `json:"salt,omitempty"`
}

func (u UserLoginSession) HasAuthKey() bool {
	return len(u.AuthKey) == 256
}

func (s *UserLoginSession) Load(_ context.Context) (*session.Data, error) {
	if !s.HasAuthKey() {
		return nil, session.ErrNotFound
	}
	keyID := crypto.Key(s.AuthKey).ID()
	return &session.Data{
		DC:        s.Datacenter,
		Addr:      s.ServerAddress,
		AuthKey:   s.AuthKey,
		AuthKeyID: keyID[:],
		Salt:      s.Salt,
	}, nil
}

func (s *UserLoginSession) Save(ctx context.Context, data *session.Data) error {
	s.Datacenter = data.DC
	s.ServerAddress = data.Addr
	s.AuthKey = data.AuthKey
	s.Salt = data.Salt
	// TODO save UserLogin to database?
	return nil
}

func updatePortalLastSyncAt(_ context.Context, portal *bridgev2.Portal) bool {
	meta := portal.Metadata.(*PortalMetadata)
	meta.LastSync = jsontime.UnixNow()
	return true
}
