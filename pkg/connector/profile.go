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
	"net/http"
	"strings"
	"unicode/utf8"

	"github.com/rs/zerolog"
	"maunium.net/go/mautrix"
	"maunium.net/go/mautrix/bridgev2"

	"go.mau.fi/mautrix-telegram/pkg/gotd/telegram/uploader"
	"go.mau.fi/mautrix-telegram/pkg/gotd/tg"
	"go.mau.fi/mautrix-telegram/pkg/gotd/tgerr"
)

var _ bridgev2.ProfileUpdatingNetworkAPI = (*TelegramClient)(nil)

// maxFirstNameLength is the length limit Telegram applies to first names.
const maxFirstNameLength = 64

// ownProfileUpdate is a validated change to the logged-in user's own profile.
type ownProfileUpdate struct {
	// FirstName is the new first name, or nil to leave the name unchanged.
	FirstName *string
	// SetAvatar is true when the avatar should change.
	SetAvatar bool
	// Avatar is the new photo. An empty slice removes the current photo.
	Avatar []byte
}

// validateProfileName turns a bridgev2 display name into a Telegram first name.
// Telegram has separate first and last names, the whole name goes into the
// first name and the last name is cleared.
func validateProfileName(name string) (string, error) {
	name = strings.TrimSpace(name)
	if name == "" {
		return "", bridgev2.RespError(mautrix.MInvalidParam.WithMessage("Telegram requires a non-empty name"))
	}
	if utf8.RuneCountInString(name) > maxFirstNameLength {
		return "", bridgev2.RespError(mautrix.MInvalidParam.WithMessage("Telegram names can be at most %d characters long", maxFirstNameLength))
	}
	return name, nil
}

// profileUpdateError converts a Telegram RPC error from a profile change into
// an error the provisioning API can return as-is.
func profileUpdateError(err error, action string) error {
	if err == nil {
		return nil
	}
	if wait, ok := tgerr.AsFloodWait(err); ok {
		return bridgev2.RespError(mautrix.MLimitExceeded.
			WithMessage("Telegram rate limited %s, try again in %s", action, wait).
			WithStatus(http.StatusBadRequest).
			WithExtraField("retry_after_ms", wait.Milliseconds())).
			WithInternalError(err)
	}
	switch {
	case tg.IsFirstnameInvalid(err):
		return bridgev2.RespError(mautrix.MInvalidParam.WithMessage("Telegram rejected the name")).WithInternalError(err)
	case tg.IsImageProcessFailed(err), tg.IsPhotoExtInvalid(err), tg.IsPhotoCropSizeSmall(err), tg.IsPhotoInvalidDimensions(err):
		return bridgev2.RespError(mautrix.MInvalidParam.WithMessage("Telegram rejected the image")).WithInternalError(err)
	}
	if _, ok := tgerr.As(err); ok {
		return bridgev2.RespError(mautrix.MUnknown.
			WithMessage("Telegram failed %s: %s", action, err.Error()).
			WithStatus(http.StatusInternalServerError)).WithInternalError(err)
	}
	return fmt.Errorf("failed %s: %w", action, err)
}

// applyOwnProfileUpdate sends the change to Telegram and returns the updated
// own user object if Telegram returned one.
func applyOwnProfileUpdate(ctx context.Context, api *tg.Client, upd *ownProfileUpdate) (*tg.User, error) {
	var self *tg.User
	if upd.FirstName != nil {
		req := &tg.AccountUpdateProfileRequest{}
		req.SetFirstName(*upd.FirstName)
		req.SetLastName("")
		user, err := api.AccountUpdateProfile(ctx, req)
		if err != nil {
			return nil, profileUpdateError(err, "to update the name")
		}
		if u, ok := user.(*tg.User); ok {
			self = u
		}
	}
	if upd.SetAvatar {
		var photo *tg.PhotosPhoto
		var err error
		if len(upd.Avatar) == 0 {
			photo, err = api.PhotosUpdateProfilePhoto(ctx, &tg.PhotosUpdateProfilePhotoRequest{
				ID: &tg.InputPhotoEmpty{},
			})
			if err != nil {
				return self, profileUpdateError(err, "to remove the avatar")
			}
		} else {
			upload, err := uploader.NewUploader(api).FromBytes(ctx, "avatar.jpg", upd.Avatar)
			if err != nil {
				return self, profileUpdateError(err, "to upload the avatar")
			}
			req := &tg.PhotosUploadProfilePhotoRequest{}
			req.SetFile(upload)
			photo, err = api.PhotosUploadProfilePhoto(ctx, req)
			if err != nil {
				return self, profileUpdateError(err, "to set the avatar")
			}
		}
		for _, u := range photo.GetUsers() {
			if user, ok := u.(*tg.User); ok && user.Self {
				self = user
			}
		}
	}
	return self, nil
}

// UpdateProfile changes the logged-in user's own Telegram name and/or profile
// photo.
func (tc *TelegramClient) UpdateProfile(ctx context.Context, params *bridgev2.ProfileUpdateParams) error {
	if tc.metadata.IsBot {
		return bridgev2.RespError(mautrix.MUnrecognized.WithMessage("Bot accounts can't change their profile through the bridge"))
	}
	if err := tc.clientInitialized.Wait(ctx); err != nil {
		return err
	}
	var upd ownProfileUpdate
	if params.Name != nil {
		name, err := validateProfileName(*params.Name)
		if err != nil {
			return err
		}
		upd.FirstName = &name
	}
	if params.Avatar != nil {
		upd.SetAvatar = true
		if *params.Avatar != "" {
			data, err := tc.main.Bridge.Bot.DownloadMedia(ctx, *params.Avatar, nil)
			if err != nil {
				return fmt.Errorf("%w: %w", bridgev2.ErrMediaDownloadFailed, err)
			}
			if len(data) == 0 {
				return bridgev2.RespError(mautrix.MInvalidParam.WithMessage("Avatar file is empty"))
			}
			upd.Avatar = data
		}
	}
	self, err := applyOwnProfileUpdate(ctx, tc.client.API(), &upd)
	if self != nil {
		if _, ghostErr := tc.updateGhost(ctx, self.ID, self); ghostErr != nil {
			zerolog.Ctx(ctx).Err(ghostErr).Msg("Failed to update own ghost after profile change")
		}
	}
	return err
}
