// mautrix-telegram - A Matrix-Telegram puppeting bridge.
// Copyright (C) 2026 David Jirovec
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
	"testing"

	"github.com/stretchr/testify/assert"
	"maunium.net/go/mautrix/bridgev2/networkid"
	"maunium.net/go/mautrix/event"
)

func TestGetDialogTag(t *testing.T) {
	meta := &UserLoginMetadata{
		PinnedDialogs:   []networkid.PortalID{"chat:1", "chat:3"},
		ArchivedDialogs: []networkid.PortalID{"chat:2", "chat:3"},
	}
	assert.Equal(t, event.RoomTagFavourite, meta.getDialogTag("chat:1"))
	assert.Equal(t, event.RoomTagLowPriority, meta.getDialogTag("chat:2"))
	// Archived wins if both lists have the dialog.
	assert.Equal(t, event.RoomTagLowPriority, meta.getDialogTag("chat:3"))
	assert.Equal(t, event.RoomTag(""), meta.getDialogTag("chat:4"))
}

func TestArchivingPinnedDialogKeepsLowPriority(t *testing.T) {
	const chat networkid.PortalID = "chat:1"
	meta := &UserLoginMetadata{PinnedDialogs: []networkid.PortalID{chat, "chat:2"}}
	assert.Equal(t, event.RoomTagFavourite, meta.getDialogTag(chat))

	// updateFolderPeers: the pinned chat is moved to the archive and Telegram unpins it.
	assert.True(t, meta.setDialogState(chat, false, telegramArchiveFolderID))
	assert.Equal(t, []networkid.PortalID{"chat:2"}, meta.PinnedDialogs)
	assert.Equal(t, []networkid.PortalID{chat}, meta.ArchivedDialogs)

	// The tag synced for it (e.g. when an updatePinnedDialogs arriving afterwards lists
	// it as unpinned) must be low priority, not empty.
	assert.Equal(t, event.RoomTagLowPriority, meta.getDialogTag(chat))
	assert.Equal(t, event.RoomTagFavourite, meta.getDialogTag("chat:2"))

	// A repeated updateFolderPeers is a no-op.
	assert.False(t, meta.setDialogState(chat, false, telegramArchiveFolderID))
	assert.Equal(t, []networkid.PortalID{chat}, meta.ArchivedDialogs)

	// Unarchiving clears the tag again.
	assert.True(t, meta.setDialogState(chat, false, 0))
	assert.Equal(t, event.RoomTag(""), meta.getDialogTag(chat))
	assert.Empty(t, meta.ArchivedDialogs)
}

func TestPinInsideArchiveIsNotFavourite(t *testing.T) {
	const chat networkid.PortalID = "chat:1"
	meta := &UserLoginMetadata{}
	assert.True(t, meta.setDialogState(chat, true, telegramArchiveFolderID))
	assert.Empty(t, meta.PinnedDialogs)
	assert.Equal(t, []networkid.PortalID{chat}, meta.ArchivedDialogs)
	assert.Equal(t, event.RoomTagLowPriority, meta.getDialogTag(chat))
}

func TestPinningInMainFolderClearsStaleArchived(t *testing.T) {
	const chat networkid.PortalID = "chat:1"
	// The updateFolderPeers that moved the chat out of the archive was missed.
	meta := &UserLoginMetadata{ArchivedDialogs: []networkid.PortalID{chat, "chat:2"}}

	// updatePinnedDialogs for the main folder lists the chat, so it can't be archived.
	assert.True(t, meta.setDialogState(chat, true, 0))
	assert.Equal(t, []networkid.PortalID{chat}, meta.PinnedDialogs)
	assert.Equal(t, []networkid.PortalID{"chat:2"}, meta.ArchivedDialogs)
	assert.Equal(t, event.RoomTagFavourite, meta.getDialogTag(chat))
	assert.False(t, meta.setDialogState(chat, true, 0))
	assert.Equal(t, []networkid.PortalID{chat}, meta.PinnedDialogs)
}

func TestSetDialogArchived(t *testing.T) {
	// A group's full info has the folder, but not whether the chat is pinned.
	meta := &UserLoginMetadata{PinnedDialogs: []networkid.PortalID{"chat:1", "chat:2"}}
	assert.False(t, meta.setDialogArchived("chat:1", false))
	assert.Equal(t, []networkid.PortalID{"chat:1", "chat:2"}, meta.PinnedDialogs)

	assert.True(t, meta.setDialogArchived("chat:2", true))
	assert.Equal(t, []networkid.PortalID{"chat:1"}, meta.PinnedDialogs)
	assert.Equal(t, event.RoomTagLowPriority, meta.getDialogTag("chat:2"))

	assert.True(t, meta.setDialogArchived("chat:2", false))
	assert.Empty(t, meta.ArchivedDialogs)
	assert.Equal(t, event.RoomTag(""), meta.getDialogTag("chat:2"))
}

func TestMoveDialog(t *testing.T) {
	// Groups migrated to supergroups keep their pin and folder.
	meta := &UserLoginMetadata{PinnedDialogs: []networkid.PortalID{"chat:1", "chat:2"}, ArchivedDialogs: []networkid.PortalID{"chat:3"}}
	assert.True(t, meta.moveDialog("chat:1", "channel:10"))
	assert.ElementsMatch(t, []networkid.PortalID{"chat:2", "channel:10"}, meta.PinnedDialogs)
	assert.True(t, meta.moveDialog("chat:3", "channel:11"))
	assert.Equal(t, []networkid.PortalID{"channel:11"}, meta.ArchivedDialogs)
	assert.False(t, meta.moveDialog("chat:4", "channel:12"))
}

func TestSetDialogStateReplacesLists(t *testing.T) {
	// The lists are replaced, a previous list (e.g. being saved) must stay as it was.
	pinned := []networkid.PortalID{"chat:1", "chat:2", "chat:3"}
	meta := &UserLoginMetadata{PinnedDialogs: pinned}
	meta.setDialogState("chat:1", false, telegramArchiveFolderID)
	assert.Equal(t, []networkid.PortalID{"chat:1", "chat:2", "chat:3"}, pinned)
	assert.Equal(t, []networkid.PortalID{"chat:2", "chat:3"}, meta.PinnedDialogs)
}
