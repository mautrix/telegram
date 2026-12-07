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
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"strings"

	"github.com/rs/zerolog"
	"maunium.net/go/mautrix"
	"maunium.net/go/mautrix/bridgev2"
	"maunium.net/go/mautrix/bridgev2/networkid"
	"maunium.net/go/mautrix/mediaproxy"

	"go.mau.fi/mautrix-telegram/pkg/connector/ids"
	"go.mau.fi/mautrix-telegram/pkg/connector/media"
	"go.mau.fi/mautrix-telegram/pkg/connector/store"
	"go.mau.fi/mautrix-telegram/pkg/gotd/tg"
	"go.mau.fi/mautrix-telegram/pkg/gotd/tgerr"
)

var _ bridgev2.DirectMediableNetwork = (*TelegramConnector)(nil)

var errMediaNotAvailable = mautrix.MNotFound.WithMessage("Media is no longer available on Telegram")
var errDirectMediaNotLoggedIn = mautrix.MForbidden.WithMessage("User not logged in")

func (tc *TelegramClient) refetchMedia(ctx context.Context, peerType ids.PeerType, peerID int64, msgID int) (tg.MessageMediaClass, error) {
	var messages tg.ModifiedMessagesMessages
	var err error
	switch peerType {
	case ids.PeerTypeUser, ids.PeerTypeChat:
		messages, err = APICallWithUpdates(ctx, tc, func() (tg.ModifiedMessagesMessages, error) {
			m, err := tc.client.API().MessagesGetMessages(ctx, []tg.InputMessageClass{
				&tg.InputMessageID{ID: msgID},
			})
			if err != nil {
				return nil, err
			} else if messages, ok := m.(tg.ModifiedMessagesMessages); !ok {
				return nil, fmt.Errorf("unsupported messages type %T", messages)
			} else {
				return messages, nil
			}
		})
	case ids.PeerTypeChannel:
		var accessHash int64
		accessHash, err = tc.ScopedStore.GetAccessHash(ctx, ids.PeerTypeChannel, peerID)
		if err != nil {
			return nil, fmt.Errorf("failed to get channel access hash: %w", err)
		}
		messages, err = APICallWithUpdates(ctx, tc, func() (tg.ModifiedMessagesMessages, error) {
			m, err := tc.client.API().ChannelsGetMessages(ctx, &tg.ChannelsGetMessagesRequest{
				Channel: &tg.InputChannel{ChannelID: peerID, AccessHash: accessHash},
				ID: []tg.InputMessageClass{
					&tg.InputMessageID{ID: msgID},
				},
			})
			if err != nil {
				return nil, err
			} else if messages, ok := m.(tg.ModifiedMessagesMessages); !ok {
				return nil, fmt.Errorf("unsupported messages type %T", messages)
			} else {
				return messages, nil
			}
		})
	default:
		return nil, fmt.Errorf("unknown peer type %s", peerType)
	}
	if err != nil {
		return nil, fmt.Errorf("failed to get message %d/%d for media info: %w", peerID, msgID, err)
	}

	if len(messages.GetMessages()) != 1 {
		return nil, fmt.Errorf("wrong number of messages retrieved %d", len(messages.GetMessages()))
	} else if _, ok := messages.GetMessages()[0].(*tg.MessageEmpty); ok {
		return nil, fmt.Errorf("%w: message %d was deleted", errMediaNotAvailable, msgID)
	} else if msg, ok := messages.GetMessages()[0].(*tg.Message); !ok {
		return nil, fmt.Errorf("message was of the wrong type %s", messages.GetMessages()[0].TypeName())
	} else if msg.ID != msgID {
		return nil, fmt.Errorf("no media found with ID %d", msgID)
	} else {
		return msg.Media, nil
	}
}

func (tc *TelegramConnector) Download(ctx context.Context, mediaID networkid.MediaID, params map[string]string) (mediaproxy.GetMediaResponse, error) {
	info, err := ids.ParseDirectMediaInfo(mediaID)
	if err != nil {
		return nil, err
	}
	log := zerolog.Ctx(ctx).With().
		Str("component", "direct download").
		Any("info", info).
		Logger()
	ctx = log.WithContext(ctx)
	log.Info().Any("info", info).Msg("handling direct download")

	// TODO have an in-memory cache for media references?

	userLogin, err := tc.Bridge.GetExistingUserLoginByID(ctx, ids.MakeUserLoginID(info.UserID))
	if err != nil {
		if info.PeerType != ids.PeerTypeChannel {
			return nil, fmt.Errorf("failed to get user login: %w", err)
		}

		logins, err := tc.Bridge.GetUserLoginsInPortal(ctx, ids.InternalMakePortalKey(ids.PeerTypeChannel, info.PeerID, 0, ""))
		if err != nil {
			return nil, err
		} else if len(logins) == 0 {
			return nil, fmt.Errorf("no user logins in the portal (%s %d)", ids.PeerTypeChannel, info.PeerID)
		}
		userLogin = logins[0]
	}

	if userLogin == nil || userLogin.Client == nil {
		log.Error().Msg("User does not have a login or client")
		return nil, errDirectMediaNotLoggedIn
	}

	client := userLogin.Client.(*TelegramClient)

	if !client.IsLoggedIn() {
		if client.metadata.Session.HasAuthKey() && !client.clientInitialized.IsSet() {
			log.Debug().Msg("Client is still connecting, returning media proxy error")
			return nil, fmt.Errorf("%w: %w (client is connecting)", errDirectMediaNotLoggedIn, bridgev2.ErrNotLoggedIn)
		}
		log.Error().Msg("User is not logged in, returning media proxy error")
		return nil, errDirectMediaNotLoggedIn
	}

	transferer := media.NewTransferer(client.client.API())
	var readyTransferer *media.ReadyTransferer

	if info.PeerType == ids.FakePeerTypeSticker {
		pack, err := client.GetCachedStickerPack(ctx, "", &tg.InputStickerSetID{
			ID:         info.PeerID,
			AccessHash: info.MessageID, // sticker pack direct media abuses the user ID field for access hashes
		}, false)
		if err != nil {
			return nil, directMediaError(fmt.Errorf("failed to get sticker pack: %w", err))
		}
		doc, ok := pack.docs[info.ID]
		if !ok {
			return nil, fmt.Errorf("sticker %d not found in pack %s", info.ID, pack.meta.ShortName)
		}
		readyTransferer = transferer.
			WithStickerConfig(tc.Config.AnimatedSticker).
			WithForceWebmStickerConvert(pack.meta.Emojis).
			WithDocument(doc, info.Thumbnail)
	} else if info.PeerType == ids.FakePeerTypeMinUser {
		readyTransferer = transferer.WithPeerPhoto(&tg.InputPeerUser{UserID: info.PeerID, AccessHash: info.MessageID}, info.ID)
	} else if info.MessageID > 0 {
		rawMsgMedia, err := client.refetchMedia(ctx, info.PeerType, info.PeerID, int(info.MessageID))
		if err != nil {
			return nil, directMediaError(fmt.Errorf("failed to refetch media message: %w", err))
		}

		switch msgMedia := rawMsgMedia.(type) {
		case *tg.MessageMediaPhoto:
			if msgMedia.Video != nil && !info.Thumbnail {
				log.Debug().
					Int64("document_id", msgMedia.Video.GetID()).
					Msg("downloading live photo")
				readyTransferer = transferer.WithDocument(msgMedia.Video, false)
			} else {
				photo, ok := msgMedia.Photo.(*tg.Photo)
				if !ok {
					return nil, errMediaNotAvailable
				}
				log.Debug().
					Int64("photo_id", photo.GetID()).
					Msg("downloading photo")
				readyTransferer = transferer.WithPhoto(photo)
			}
		case *tg.MessageMediaDocument:
			document, ok := msgMedia.Document.(*tg.Document)
			if !ok {
				return nil, fmt.Errorf("unknown document type %T", msgMedia.Document)
			}
			var isSticker bool
			for _, attr := range document.GetAttributes() {
				if attr.TypeID() == tg.DocumentAttributeStickerTypeID {
					transferer = transferer.WithStickerConfig(tc.Config.AnimatedSticker)
					isSticker = true
				}
			}

			log.Debug().
				Int64("document_id", msgMedia.Document.GetID()).
				Bool("is_sticker", isSticker).
				Msg("downloading document")
			readyTransferer = transferer.WithDocument(msgMedia.Document, info.Thumbnail)
		case *tg.MessageMediaWebPage:
			webpage, ok := msgMedia.Webpage.(*tg.WebPage)
			if !ok {
				return nil, fmt.Errorf("not a *tg.WebPage: %T", msgMedia.Webpage)
			}

			if doc, ok := webpage.GetDocument(); ok && !info.Thumbnail && doc.TypeID() == tg.DocumentTypeID {
				log.Debug().
					Int64("document_id", doc.GetID()).
					Msg("downloading webpage document")
				readyTransferer = transferer.WithDocument(doc, false)
			} else if pc, ok := webpage.GetPhoto(); ok && pc.TypeID() == tg.PhotoTypeID {
				log.Debug().
					Int64("photo_id", pc.GetID()).
					Msg("downloading webpage photo")
				readyTransferer = transferer.WithPhoto(pc)
			} else {
				return nil, fmt.Errorf("no photo found in webpage item")
			}
		default:
			return nil, fmt.Errorf("unhandled media type %T", msgMedia)
		}
	} else if info.PeerType == ids.PeerTypeUser {
		readyTransferer, err = transferer.WithUserPhoto(ctx, client.ScopedStore, info.PeerID, info.ID)
		if errors.Is(err, store.ErrNoAccessHash) {
			return nil, fmt.Errorf("%w: %w", errMediaNotAvailable, err)
		} else if err != nil {
			return nil, fmt.Errorf("failed to create user photo transferer: %w", err)
		}
	} else if info.PeerType == ids.PeerTypeChat {
		readyTransferer = transferer.WithPeerPhoto(&tg.InputPeerChat{ChatID: info.PeerID}, info.ID)
	} else if info.PeerType == ids.PeerTypeChannel {
		// TODO min access hashes here too
		readyTransferer, err = transferer.WithChannelPhoto(ctx, client.ScopedStore, info.PeerID, info.ID)
		if err != nil {
			return nil, err
		}
	} else if info.PeerType == ids.FakePeerTypeEmoji {
		customEmojiDocuments, err := client.client.API().MessagesGetCustomEmojiDocuments(ctx, []int64{info.ID})
		if err != nil {
			return nil, directMediaError(fmt.Errorf("failed to get custom emoji documents: %w", err))
		}
		if len(customEmojiDocuments) == 0 {
			return nil, fmt.Errorf("emoji id did not result in a document")
		}

		readyTransferer = media.NewTransferer(client.client.API()).
			WithStickerConfig(tc.Config.AnimatedSticker).
			WithDocument(customEmojiDocuments[0], false)
	}

	resp, err := readyTransferer.ToDirectMediaResponse(ctx)
	if err != nil {
		return nil, directMediaError(err)
	}
	return resp, nil
}

func directMediaError(err error) error {
	tgErr, ok := tgerr.As(err)
	if !ok {
		return err
	}
	var mapped mautrix.RespError
	switch {
	case tgErr.Code == 420 || strings.HasSuffix(tgErr.Type, "_FLOOD"):
		mapped = mautrix.MLimitExceeded.WithMessage("Telegram is rate limiting media downloads").WithCanRetry(true)
		if wait, ok := tgerr.AsFloodWait(err); ok && wait > 0 {
			mapped = mapped.
				WithExtraField("retry_after_ms", wait.Milliseconds()).
				WithExtraHeader("Retry-After", strconv.Itoa(int(wait.Seconds())))
		}
	case tgErr.Code == http.StatusUnauthorized || tgErr.Code == http.StatusForbidden:
		mapped = mautrix.MForbidden.WithMessage("Telegram denied access to the media")
	case tgErr.Code == http.StatusBadRequest || tgErr.Code == http.StatusNotFound || tgErr.Code == http.StatusNotAcceptable:
		mapped = errMediaNotAvailable
	default:
		mapped = mautrix.MUnknown.WithMessage("Telegram failed to provide the media").WithStatus(http.StatusBadGateway).WithCanRetry(true)
	}
	return mapped.WithInternalError(err)
}

func (tc *TelegramConnector) SetUseDirectMedia() {
	tc.useDirectMedia = true
}
