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
	"errors"
	"net/http"
	"strings"
	"sync"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"maunium.net/go/mautrix"

	"go.mau.fi/mautrix-telegram/pkg/gotd/bin"
	"go.mau.fi/mautrix-telegram/pkg/gotd/tg"
	"go.mau.fi/mautrix-telegram/pkg/gotd/tgerr"
)

// fakeInvoker records every request and answers from a per-type handler.
type fakeInvoker struct {
	mu       sync.Mutex
	requests []bin.Encoder
	handle   func(req bin.Encoder) (bin.Encoder, error)
}

func (f *fakeInvoker) Invoke(_ context.Context, input bin.Encoder, output bin.Decoder) error {
	f.mu.Lock()
	f.requests = append(f.requests, input)
	f.mu.Unlock()
	resp, err := f.handle(input)
	if err != nil {
		return err
	}
	var buf bin.Buffer
	if err = resp.Encode(&buf); err != nil {
		return err
	}
	return output.Decode(&buf)
}

func (f *fakeInvoker) requestsOfType(typ bin.Encoder) []bin.Encoder {
	f.mu.Lock()
	defer f.mu.Unlock()
	var out []bin.Encoder
	for _, req := range f.requests {
		if sameType(req, typ) {
			out = append(out, req)
		}
	}
	return out
}

func sameType(a, b bin.Encoder) bool {
	ta, oka := a.(interface{ TypeID() uint32 })
	tb, okb := b.(interface{ TypeID() uint32 })
	return oka && okb && ta.TypeID() == tb.TypeID()
}

var selfUser = &tg.User{Self: true, ID: 42, FirstName: "New", AccessHash: 1}

func photoResponse() *tg.PhotosPhoto {
	return &tg.PhotosPhoto{
		Photo: &tg.PhotoEmpty{ID: 1},
		Users: []tg.UserClass{&tg.User{ID: 7, FirstName: "Other"}, selfUser},
	}
}

func okHandler(req bin.Encoder) (bin.Encoder, error) {
	switch req.(type) {
	case *tg.UploadSaveFilePartRequest, *tg.UploadSaveBigFilePartRequest:
		return &tg.BoolBox{Bool: &tg.BoolTrue{}}, nil
	case *tg.PhotosUploadProfilePhotoRequest, *tg.PhotosUpdateProfilePhotoRequest:
		return photoResponse(), nil
	case *tg.AccountUpdateProfileRequest:
		return &tg.UserBox{User: selfUser}, nil
	}
	return nil, errors.New("unexpected request")
}

func TestValidateProfileName(t *testing.T) {
	for _, tc := range []struct {
		name    string
		in      string
		want    string
		wantErr bool
	}{
		{"plain", "Alice Example", "Alice Example", false},
		{"trimmed", "  Alice  ", "Alice", false},
		{"empty", "", "", true},
		{"whitespace", "   ", "", true},
		{"max length", strings.Repeat("é", 64), strings.Repeat("é", 64), false},
		{"too long", strings.Repeat("a", 65), "", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, err := validateProfileName(tc.in)
			if tc.wantErr {
				require.Error(t, err)
				assert.ErrorIs(t, err, mautrix.MInvalidParam)
				return
			}
			require.NoError(t, err)
			assert.Equal(t, tc.want, got)
		})
	}
}

func TestProfileUpdateError(t *testing.T) {
	assert.NoError(t, profileUpdateError(nil, "x"))

	var respErr mautrix.RespError
	err := profileUpdateError(tgerr.New(420, "FLOOD_WAIT_30"), "to set the avatar")
	require.ErrorAs(t, err, &respErr)
	assert.Equal(t, mautrix.MLimitExceeded.ErrCode, respErr.ErrCode)
	assert.Equal(t, http.StatusBadRequest, respErr.StatusCode)
	assert.EqualValues(t, 30000, respErr.ExtraData["retry_after_ms"])

	err = profileUpdateError(tgerr.New(400, "FIRSTNAME_INVALID"), "to update the name")
	require.ErrorAs(t, err, &respErr)
	assert.Equal(t, mautrix.MInvalidParam.ErrCode, respErr.ErrCode)

	err = profileUpdateError(tgerr.New(400, "IMAGE_PROCESS_FAILED"), "to set the avatar")
	require.ErrorAs(t, err, &respErr)
	assert.Equal(t, mautrix.MInvalidParam.ErrCode, respErr.ErrCode)

	err = profileUpdateError(tgerr.New(500, "INTERNAL"), "to set the avatar")
	require.ErrorAs(t, err, &respErr)
	assert.Equal(t, http.StatusInternalServerError, respErr.StatusCode)

	plain := errors.New("connection lost")
	err = profileUpdateError(plain, "to set the avatar")
	assert.ErrorIs(t, err, plain)
}

func TestApplyOwnProfileUpdate_Avatar(t *testing.T) {
	inv := &fakeInvoker{handle: okHandler}
	self, err := applyOwnProfileUpdate(context.Background(), tg.NewClient(inv), &ownProfileUpdate{
		SetAvatar: true,
		Avatar:    []byte("\x89PNG fake image data"),
	})
	require.NoError(t, err)
	require.NotNil(t, self)
	assert.EqualValues(t, 42, self.ID)

	assert.NotEmpty(t, inv.requestsOfType(&tg.UploadSaveFilePartRequest{}))
	uploads := inv.requestsOfType(&tg.PhotosUploadProfilePhotoRequest{})
	require.Len(t, uploads, 1)
	req := uploads[0].(*tg.PhotosUploadProfilePhotoRequest)
	file, ok := req.GetFile()
	require.True(t, ok)
	assert.IsType(t, &tg.InputFile{}, file)
	_, hasBot := req.GetBot()
	assert.False(t, hasBot)
	assert.False(t, req.Fallback)
	assert.Empty(t, inv.requestsOfType(&tg.AccountUpdateProfileRequest{}))
}

func TestApplyOwnProfileUpdate_RemoveAvatar(t *testing.T) {
	inv := &fakeInvoker{handle: okHandler}
	_, err := applyOwnProfileUpdate(context.Background(), tg.NewClient(inv), &ownProfileUpdate{SetAvatar: true})
	require.NoError(t, err)
	updates := inv.requestsOfType(&tg.PhotosUpdateProfilePhotoRequest{})
	require.Len(t, updates, 1)
	assert.IsType(t, &tg.InputPhotoEmpty{}, updates[0].(*tg.PhotosUpdateProfilePhotoRequest).ID)
	assert.Empty(t, inv.requestsOfType(&tg.UploadSaveFilePartRequest{}))
	assert.Empty(t, inv.requestsOfType(&tg.PhotosUploadProfilePhotoRequest{}))
}

func TestApplyOwnProfileUpdate_Name(t *testing.T) {
	inv := &fakeInvoker{handle: okHandler}
	name := "Alice Example"
	self, err := applyOwnProfileUpdate(context.Background(), tg.NewClient(inv), &ownProfileUpdate{FirstName: &name})
	require.NoError(t, err)
	require.NotNil(t, self)
	reqs := inv.requestsOfType(&tg.AccountUpdateProfileRequest{})
	require.Len(t, reqs, 1)
	req := reqs[0].(*tg.AccountUpdateProfileRequest)
	first, ok := req.GetFirstName()
	assert.True(t, ok)
	assert.Equal(t, name, first)
	last, ok := req.GetLastName()
	assert.True(t, ok)
	assert.Empty(t, last)
	_, hasAbout := req.GetAbout()
	assert.False(t, hasAbout)
	assert.Empty(t, inv.requestsOfType(&tg.PhotosUploadProfilePhotoRequest{}))
	assert.Empty(t, inv.requestsOfType(&tg.PhotosUpdateProfilePhotoRequest{}))
}

func TestApplyOwnProfileUpdate_FloodWait(t *testing.T) {
	inv := &fakeInvoker{handle: func(req bin.Encoder) (bin.Encoder, error) {
		if _, ok := req.(*tg.PhotosUploadProfilePhotoRequest); ok {
			return nil, tgerr.New(420, "FLOOD_WAIT_5")
		}
		return okHandler(req)
	}}
	name := "Alice"
	self, err := applyOwnProfileUpdate(context.Background(), tg.NewClient(inv), &ownProfileUpdate{
		FirstName: &name,
		SetAvatar: true,
		Avatar:    []byte("image"),
	})
	var respErr mautrix.RespError
	require.ErrorAs(t, err, &respErr)
	assert.Equal(t, http.StatusBadRequest, respErr.StatusCode)
	// The name change went through before the avatar failed, so the caller
	// still gets the updated user to refresh the ghost.
	require.NotNil(t, self)
	assert.EqualValues(t, 42, self.ID)
	// Exactly one attempt, no retry loop inside the request.
	assert.Len(t, inv.requestsOfType(&tg.PhotosUploadProfilePhotoRequest{}), 1)
}
