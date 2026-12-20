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
	"bytes"
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"image"
	"image/jpeg"
	_ "image/jpeg"
	_ "image/png"
	"io"
	"math"
	"math/rand/v2"
	"net/http"
	"os"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/rs/zerolog"
	"go.mau.fi/util/exmime"
	"go.mau.fi/util/exsync"
	"go.mau.fi/util/ffmpeg"
	"go.mau.fi/util/jsontime"
	"go.mau.fi/util/variationselector"
	"go.mau.fi/webp"
	"golang.org/x/exp/maps"
	_ "golang.org/x/image/webp"
	"golang.org/x/net/html"
	"maunium.net/go/mautrix"
	"maunium.net/go/mautrix/bridgev2"
	"maunium.net/go/mautrix/bridgev2/database"
	"maunium.net/go/mautrix/bridgev2/networkid"
	"maunium.net/go/mautrix/bridgev2/simplevent"
	"maunium.net/go/mautrix/event"
	"maunium.net/go/mautrix/id"

	"go.mau.fi/mautrix-telegram/pkg/connector/emojis"
	"go.mau.fi/mautrix-telegram/pkg/connector/humanise"
	"go.mau.fi/mautrix-telegram/pkg/connector/ids"
	"go.mau.fi/mautrix-telegram/pkg/connector/matrixfmt"
	"go.mau.fi/mautrix-telegram/pkg/connector/media"
	"go.mau.fi/mautrix-telegram/pkg/connector/waveform"
	"go.mau.fi/mautrix-telegram/pkg/gotd/constant"
	"go.mau.fi/mautrix-telegram/pkg/gotd/telegram/uploader"
	"go.mau.fi/mautrix-telegram/pkg/gotd/tg"
	"go.mau.fi/mautrix-telegram/pkg/gotd/tgerr"
)

var (
	_ bridgev2.ViewLimitedMediaHandlingNetworkAPI = (*TelegramClient)(nil)
	_ bridgev2.EditHandlingNetworkAPI             = (*TelegramClient)(nil)
	_ bridgev2.ReactionHandlingNetworkAPI         = (*TelegramClient)(nil)
	_ bridgev2.RedactionHandlingNetworkAPI        = (*TelegramClient)(nil)
	_ bridgev2.ReadReceiptHandlingNetworkAPI      = (*TelegramClient)(nil)
	_ bridgev2.TypingHandlingNetworkAPI           = (*TelegramClient)(nil)
	_ bridgev2.DisappearTimerChangingNetworkAPI   = (*TelegramClient)(nil)
	_ bridgev2.MuteHandlingNetworkAPI             = (*TelegramClient)(nil)
	_ bridgev2.TagHandlingNetworkAPI              = (*TelegramClient)(nil)
	_ bridgev2.ChatViewingNetworkAPI              = (*TelegramClient)(nil)
	_ bridgev2.DeleteChatHandlingNetworkAPI       = (*TelegramClient)(nil)
	_ bridgev2.RoomNameHandlingNetworkAPI         = (*TelegramClient)(nil)
	_ bridgev2.RoomAvatarHandlingNetworkAPI       = (*TelegramClient)(nil)
	_ bridgev2.RoomTopicHandlingNetworkAPI        = (*TelegramClient)(nil)
	_ bridgev2.MembershipHandlingNetworkAPI       = (*TelegramClient)(nil)
	_ bridgev2.UserBlockingNetworkAPI             = (*TelegramClient)(nil)
	_ bridgev2.CommandHandlingNetworkAPI          = (*TelegramClient)(nil)
)

const telegramMediaUploadThreads = 4

func uploadPartSize(size int64) int {
	partSize := 128 * 1024
	for partSize < uploader.MaximumPartSize && int64(partSize)*constant.UploadMaxParts < size {
		partSize *= 2
	}
	return partSize
}

func (tc *TelegramClient) needsDeleteCapResync(portalID networkid.PortalID, meta *PortalMetadata) bool {
	peerType, _, topicID, err := ids.ParsePortalID(portalID)
	if err != nil || (peerType != ids.PeerTypeChat && (peerType != ids.PeerTypeChannel || topicID == ids.TopicIDSpaceRoom)) {
		return false
	}
	if _, ok := meta.CanDeleteForEveryone[tc.telegramUserID]; ok {
		return false
	}
	if prev, ok := tc.deleteCapSyncAttempt.Get(portalID); ok && time.Since(prev) < 24*time.Hour {
		return false
	}
	return true
}

func cancelChatResyncIfAlreadyDone(ctx context.Context, portal *bridgev2.Portal) *bridgev2.EventHandlingResult {
	if time.Since(portal.Metadata.(*PortalMetadata).LastSync.Time) < 24*time.Hour {
		return new(bridgev2.EventHandlingResultIgnored)
	}
	return nil
}

func (tc *TelegramClient) HandleMatrixViewingChat(ctx context.Context, msg *bridgev2.MatrixViewingChat) error {
	if msg.Portal == nil {
		return nil
	}
	_, _, topicID, _ := ids.ParsePortalID(msg.Portal.PortalKey.ID)
	// TODO sync topic parent space
	meta := msg.Portal.Metadata.(*PortalMetadata)
	needsDeleteCap := tc.needsDeleteCapResync(msg.Portal.PortalKey.ID, meta)
	if needsDeleteCap || (topicID == 0 && !meta.FullSynced) || time.Since(meta.LastSync.Time) > 24*time.Hour {
		preHandle := cancelChatResyncIfAlreadyDone
		if needsDeleteCap {
			tc.deleteCapSyncAttempt.Set(msg.Portal.PortalKey.ID, time.Now())
			preHandle = func(ctx context.Context, portal *bridgev2.Portal) *bridgev2.EventHandlingResult {
				if _, ok := portal.Metadata.(*PortalMetadata).CanDeleteForEveryone[tc.telegramUserID]; ok {
					return new(bridgev2.EventHandlingResultIgnored)
				}
				return nil
			}
		}
		tc.userLogin.QueueRemoteEvent(&simplevent.ChatResync{
			EventMeta: simplevent.EventMeta{
				Type:      bridgev2.RemoteEventChatResync,
				PortalKey: msg.Portal.PortalKey,

				PreHandleWithResultFunc: preHandle,
			},
			GetChatInfoFunc: tc.getChatInfoAndSyncForumTopics,
		})
	}
	err := tc.maybePollForReactions(ctx, msg.Portal)
	if err != nil {
		return err
	}
	err = tc.pollSponsoredMessage(ctx, msg.Portal)
	if err != nil {
		return err
	}
	return nil
}

func (tc *TelegramClient) pollSponsoredMessage(ctx context.Context, portal *bridgev2.Portal) error {
	if tc.metadata.IsBot {
		return nil
	}
	meta := portal.Metadata.(*PortalMetadata)
	peerType, id, topicID, err := ids.ParsePortalID(portal.ID)
	if err != nil {
		return err
	} else if peerType != ids.PeerTypeChannel || meta.IsSuperGroup || topicID != 0 {
		return nil
	}
	meta.sponsoredMessageLock.Lock()
	defer meta.sponsoredMessageLock.Unlock()
	if time.Since(meta.SponsoredMessagePollTS.Time) < 5*time.Minute {
		return nil
	}
	latestMessage, err := tc.main.Bridge.DB.Message.GetLastNonFakePartAtOrBeforeTime(ctx, portal.PortalKey, time.Now())
	if err != nil {
		return fmt.Errorf("failed to get latest message for portal: %w", err)
	} else if latestMessage != nil && latestMessage.ID == meta.LastMessageOnSponsorFetch {
		meta.SponsoredMessagePollTS = jsontime.UnixNow()
		return nil
	}
	accessHash, err := tc.ScopedStore.GetAccessHash(ctx, ids.PeerTypeChannel, id)
	if err != nil {
		return err
	}
	resp, err := tc.client.API().MessagesGetSponsoredMessages(ctx, &tg.MessagesGetSponsoredMessagesRequest{
		Peer: &tg.InputPeerChannel{ChannelID: id, AccessHash: accessHash},
	})
	if err != nil {
		return fmt.Errorf("failed to get sponsored messages: %w", err)
	}
	meta.SponsoredMessagePollTS = jsontime.UnixNow()
	if latestMessage != nil {
		meta.LastMessageOnSponsorFetch = latestMessage.ID
	}
	msgs, ok := resp.(*tg.MessagesSponsoredMessages)
	if !ok || len(msgs.Messages) == 0 || (len(msgs.Messages) == 1 && bytes.Equal(msgs.Messages[0].RandomID, meta.SponsoredMessageRandomID)) {
		err = portal.Save(ctx)
		if err != nil {
			return fmt.Errorf("failed to save portal after polling sponsored messages: %w", err)
		}
		return nil
	}
	if meta.sponsoredMessageSeen == nil {
		meta.sponsoredMessageSeen = exsync.NewSet[int64]()
	} else {
		meta.sponsoredMessageSeen.Clear()
	}
	msg := msgs.Messages[0]
	if bytes.Equal(msg.RandomID, meta.SponsoredMessageRandomID) && len(msgs.Messages) > 1 {
		msg = msgs.Messages[1]
	}
	meta.SponsoredMessageRandomID = msg.RandomID
	content := tc.parseBodyAndHTML(ctx, msg.Message, msg.Entities)
	content.MsgType = event.MsgNotice
	content.EnsureHasHTML()
	extra := map[string]any{
		"external_url": msg.URL,
		"fi.mau.telegram.sponsored": map[string]any{
			"random_id":       msg.RandomID,
			"url":             msg.URL,
			"button_text":     msg.ButtonText,
			"title":           msg.Title,
			"content":         content.FormattedBody,
			"sponsor_info":    msg.SponsorInfo,
			"additional_info": msg.AdditionalInfo,
			"recommended":     msg.Recommended,
		},
	}
	var fromStr string
	if msg.SponsorInfo != "" {
		fromStr = fmt.Sprintf(" from %s", html.EscapeString(msg.SponsorInfo))
	}
	prefix := "Ad"
	if msg.Recommended {
		prefix = "Recommended"
	}
	content.FormattedBody = fmt.Sprintf(
		`<strong>%s: %s</strong><blockquote>%s</blockquote><p>Sponsored message%s - <a href="%s">%s</a></p>`,
		prefix, html.EscapeString(msg.Title), content.FormattedBody, fromStr, msg.URL, msg.ButtonText,
	)
	sendResp, err := tc.main.Bridge.Bot.SendMessage(ctx, portal.MXID, event.EventMessage, &event.Content{
		Raw:    extra,
		Parsed: content,
	}, &bridgev2.MatrixSendExtra{Timestamp: time.Now()})
	if err != nil {
		return fmt.Errorf("failed to send sponsored message: %w", err)
	}
	oldSponsoredMessageMXID := meta.SponsoredMessageEventID
	if oldSponsoredMessageMXID != "" {
		_, err = tc.main.Bridge.Bot.SendMessage(ctx, portal.MXID, event.EventRedaction, &event.Content{
			Parsed: &event.RedactionEventContent{
				Reason:                "new sponsored message sent",
				Redacts:               oldSponsoredMessageMXID,
				DontRenderPlaceholder: true,
			},
		}, &bridgev2.MatrixSendExtra{Timestamp: time.Now()})
		if err != nil {
			zerolog.Ctx(ctx).Warn().Err(err).Msg("Failed to redact old sponsored message after sending new one")
		}
	}
	meta.SponsoredMessageEventID = sendResp.EventID
	zerolog.Ctx(ctx).Debug().
		Stringer("event_id", sendResp.EventID).
		Str("random_id", base64.StdEncoding.EncodeToString(msg.RandomID)).
		Msg("Sent sponsored message to Matrix")
	err = portal.Save(ctx)
	if err != nil {
		return fmt.Errorf("failed to save portal after sending sponsored messages: %w", err)
	}
	return nil
}

func gifToWebMParams(emoji bool) []string {
	scaleFilter := "fps=fps='min(source_fps,30)',scale=512:512:force_original_aspect_ratio=decrease:flags=lanczos"
	if emoji {
		scaleFilter = "fps=fps='min(source_fps,30)',scale=100:100:force_original_aspect_ratio=decrease:flags=lanczos,pad=100:100:(ow-iw)/2:(oh-ih)/2:color=0x00000000"
	}
	return []string{
		"-vf", scaleFilter,
		"-c:v", "libvpx-vp9",
		"-pix_fmt", "yuva420p",
		"-t", "3",
		"-f", "webm",
	}
}

func (tc *TelegramClient) transferMediaToTelegram(ctx context.Context, content *event.MessageEventContent, sticker, forceRetry, forceDocument bool) (tg.InputMediaClass, error) {
	var upload tg.InputFileClass
	info := content.GetInfo()
	forceFile := !sticker && (forceDocument || content.MsgType == event.MsgFile)
	if sticker {
		if origFile, err := tc.findOriginalStickerDocument(ctx, info.BridgedSticker, forceRetry); err != nil {
			zerolog.Ctx(ctx).Err(err).Msg("Failed to find original sticker document, falling back to reupload")
		} else if origFile != nil {
			return origFile, nil
		}
	}
	filename := content.GetFileName()
	err := tc.main.Bridge.Bot.DownloadMediaToFile(ctx, content.URL, content.File, false, func(f *os.File) (err error) {
		if info.MimeType == "" {
			header := make([]byte, 512)
			n, err := f.ReadAt(header, 0)
			if err != nil && !errors.Is(err, io.EOF) {
				return fmt.Errorf("%w: failed to read file header for mime type detection: %w", bridgev2.ErrMediaConvertFailed, err)
			}
			info.MimeType = http.DetectContentType(header[:n])
		}
		uploadFilename := f.Name()
		if sticker && (info.MimeType == "image/webp" || info.MimeType == "video/webm" || info.MimeType == "application/x-tgsticker") {
			// no conversion necessary
		} else if sticker && (info.MimeType == "image/png" || info.MimeType == "image/jpeg") {
			if cfg, _, err := image.DecodeConfig(f); err != nil {
				return fmt.Errorf("%w: failed to decode sticker image config: %w", bridgev2.ErrMediaConvertFailed, err)
			} else if cfg.Width <= 0 || cfg.Height <= 0 || cfg.Width > maxStickerSourceSide || cfg.Height > maxStickerSourceSide {
				return fmt.Errorf("%w: sticker image dimensions %dx%d are out of range", bridgev2.ErrMediaConvertFailed, cfg.Width, cfg.Height)
			} else if _, err = f.Seek(0, io.SeekStart); err != nil {
				return fmt.Errorf("%w: failed to seek sticker image file: %w", bridgev2.ErrMediaConvertFailed, err)
			} else if img, _, err := image.Decode(f); err != nil {
				return fmt.Errorf("%w: failed to decode sticker image: %w", bridgev2.ErrMediaConvertFailed, err)
			} else if err = f.Truncate(0); err != nil {
				return fmt.Errorf("%w: failed to truncate sticker image file: %w", bridgev2.ErrMediaConvertFailed, err)
			} else if _, err = f.Seek(0, io.SeekStart); err != nil {
				return fmt.Errorf("%w: failed to seek sticker image file: %w", bridgev2.ErrMediaConvertFailed, err)
			} else if err := webp.Encode(f, img, nil); err != nil {
				return fmt.Errorf("%w: failed to encode sticker webp image: %w", bridgev2.ErrMediaConvertFailed, err)
			}
			info.MimeType = "image/webp"
		} else if sticker && info.MimeType == "video/lottie+json" {
			uploadFilename, err = media.CompressGZip(f)
			if err != nil {
				return fmt.Errorf("%w: failed to compress lottie sticker: %w", bridgev2.ErrMediaConvertFailed, err)
			}
			defer os.Remove(uploadFilename)
			info.MimeType = "application/x-tgsticker"
		} else if sticker && info.MimeType == "image/gif" {
			uploadFilename, err = ffmpeg.ConvertPath(ctx, uploadFilename, ".webm", []string{"-f", "gif"}, gifToWebMParams(false), false)
			if err != nil {
				return fmt.Errorf("%w: failed to convert sticker to webm: %w", bridgev2.ErrMediaConvertFailed, err)
			}
			defer os.Remove(uploadFilename)
			info.MimeType = "video/webm"
		} else if cfg, _, err := image.DecodeConfig(f); err != nil {
			forceDocument = true
		} else if fileInfo, err := f.Stat(); err != nil {
			return err
		} else {
			// Telegram restricts photos in the following ways according to:
			// https://core.telegram.org/tdlib/docs/classtd_1_1td__api_1_1input_message_photo.html#ae1229ec5026a0b29dc398d87211bf572
			//
			// * The photo must be at most 10 MB in size.
			// * The photo's width and height must not exceed 10,000 in total
			// * Width and height ratio must be at most 20.
			//
			// We also have the image_as_file_pixels configuration threshold to
			// prevent Telegram from compressing the file.
			aspectRatio := float64(max(cfg.Height, cfg.Width)) / float64(min(cfg.Height, cfg.Width))
			forceDocument = forceDocument ||
				cfg.Height*cfg.Width > tc.main.Config.ImageAsFilePixels ||
				fileInfo.Size() > int64(10*1024*1024) ||
				aspectRatio > 20 ||
				cfg.Height+cfg.Width > 10000
		}
		if !forceDocument && content.MsgType == event.MsgImage && content.Info.MimeType == "image/webp" {
			_, err = f.Seek(0, io.SeekStart)
			if err != nil {
				return err
			}
			if img, _, err := image.Decode(f); err != nil {
				zerolog.Ctx(ctx).Debug().Err(err).Msg("Failed to decode non-sticker webp image, sending as file")
				forceDocument = true
				forceFile = true
			} else {
				tempFile, err := os.CreateTemp("", "telegram-nonsticker-*.jpeg")
				if err != nil {
					return err
				}
				defer func() {
					_ = tempFile.Close()
					_ = os.Remove(tempFile.Name())
				}()
				if err := jpeg.Encode(tempFile, img, nil); err != nil {
					return fmt.Errorf("%w: failed to encode non-sticker jpeg image: %w", bridgev2.ErrMediaConvertFailed, err)
				}
				uploadFilename = tempFile.Name()
				filename += ".jpg"
				info.MimeType = "image/jpeg"
			}
		}
		if forceDocument && content.MsgType == event.MsgImage && content.BeeperViewLimited != nil {
			return fmt.Errorf("%w: force_document not allowed", bridgev2.ErrUnsupportedViewLimitedType)
		}
		if sticker {
			filename = "sticker" + exmime.ExtensionFromMimetype(info.MimeType)
		} else if !forceDocument && content.MsgType == event.MsgImage {
			expectedExtension := exmime.ExtensionFromMimetype(content.Info.MimeType)
			if !strings.HasSuffix(filename, expectedExtension) {
				filename += expectedExtension
			}
		}

		uploadInfo, err := os.Stat(uploadFilename)
		if err != nil {
			return err
		}
		upload, err = uploader.NewUploader(tc.client.API()).
			WithThreads(telegramMediaUploadThreads).
			WithPartSize(uploadPartSize(uploadInfo.Size())).
			FromPath(ctx, uploadFilename, filename)
		return tc.humaniseSendError(err)
	})
	if err != nil {
		if !errors.As(err, new(bridgev2.CallbackError)) {
			err = fmt.Errorf("%w: %w", bridgev2.ErrMediaDownloadFailed, err)
		}
		return nil, fmt.Errorf("failed to download media from Matrix and upload media to Telegram: %w", err)
	}

	if !forceDocument && content.MsgType == event.MsgImage && (info.MimeType == "image/jpeg" || info.MimeType == "image/png") {
		return &tg.InputMediaUploadedPhoto{File: upload}, nil
	}

	var attributes []tg.DocumentAttributeClass
	attributes = append(attributes, &tg.DocumentAttributeFilename{FileName: filename})

	if info.Width != 0 && info.Height != 0 && content.MsgType == event.MsgImage {
		attributes = append(attributes, &tg.DocumentAttributeImageSize{W: info.Width, H: info.Height})
	}

	if info.MauGIF {
		attributes = append(attributes, &tg.DocumentAttributeAnimated{})
	}

	if sticker {
		attributes = append(attributes, &tg.DocumentAttributeSticker{
			Alt:        content.Body,
			Stickerset: &tg.InputStickerSetEmpty{},
		})
	} else if content.MsgType == event.MsgAudio {
		audioAttr := &tg.DocumentAttributeAudio{
			Voice:    content.MSC3245Voice != nil,
			Duration: info.Duration / 1000,
		}
		if content.MSC1767Audio != nil && len(content.MSC1767Audio.Waveform) > 0 {
			audioAttr.Waveform = waveform.Encode(content.MSC1767Audio.Waveform)
		}
		attributes = append(attributes, audioAttr)
	} else if content.MsgType == event.MsgVideo {
		attributes = append(attributes, &tg.DocumentAttributeVideo{
			Duration: float64(info.Duration) / 1000,
			W:        info.Width,
			H:        info.Height,
		})
	}

	return &tg.InputMediaUploadedDocument{
		File:       upload,
		ForceFile:  forceFile,
		MimeType:   cmp.Or(info.MimeType, "application/octet-stream"),
		Attributes: attributes,
	}, nil
}

func (tc *TelegramClient) humaniseSendError(err error) error {
	if err == nil || errors.As(err, new(bridgev2.MessageStatus)) {
		return err
	}
	tgErr, ok := tgerr.As(err)
	if !ok {
		return bridgev2.WrapErrorInStatus(err).WithMessage("failed to reach Telegram")
	}
	status := bridgev2.WrapErrorInStatus(err).
		WithErrorReason(event.MessageStatusNetworkError).
		WithMessage(humanise.Error(err))

	switch {
	case tg.IsYouBlockedUser(err),
		tg.IsUserIsBlocked(err),
		tg.IsUserBlocked(err),
		tg.IsUserBannedInChannel(err),
		tg.IsChatAdminRequired(err),
		tg.IsChatRestricted(err),
		tg.IsChatWriteForbidden(err),
		tg.IsChatGuestSendForbidden(err),
		tg.IsChatSendMediaForbidden(err),
		tg.IsChatSendStickersForbidden(err),
		tg.IsChatSendGifsForbidden(err),
		tg.IsChatSendPhotosForbidden(err),
		tg.IsChatSendVideosForbidden(err),
		tg.IsChatSendVoicesForbidden(err),
		tg.IsChatSendRoundvideosForbidden(err),
		tg.IsChatSendAudiosForbidden(err),
		tg.IsChatSendDocsForbidden(err),
		tg.IsChatSendPlainForbidden(err),
		tg.IsChatSendPollForbidden(err),
		tg.IsVoiceMessagesForbidden(err),
		tg.IsUserPrivacyRestricted(err),
		tg.IsPrivacyPremiumRequired(err),
		tg.IsAllowPaymentRequired(err),
		tg.IsTopicClosed(err),
		tg.IsUserNotParticipant(err),
		tg.IsChannelPrivate(err),
		tg.IsInputUserDeactivated(err),
		tg.IsMessageDeleteForbidden(err),
		tg.IsMessageAuthorRequired(err):
		status = status.WithErrorReason(event.MessageStatusNoPermission)
	case tg.IsMessageEmpty(err),
		tg.IsMessageTooLong(err),
		tg.IsEntitiesTooLong(err),
		tg.IsEntityBoundsInvalid(err),
		tg.IsEntityMentionUserInvalid(err),
		tg.IsMediaEmpty(err),
		tg.IsMediaInvalid(err),
		tg.IsMediaCaptionTooLong(err),
		tg.IsPhotoInvalidDimensions(err),
		tg.IsMessageEditTimeExpired(err):
		status = status.WithErrorReason(event.MessageStatusUnsupported)
	case tg.IsMessageNotModified(err):
		status = status.WithErrorReason(event.MessageStatusNetworkError)
	default:
		// Telegram rejected the request, but it may succeed if retried later
		if tgErr.Code >= 400 && tgErr.Code < 500 {
			status = status.WithIsCertain(true)
		}
		return status
	}
	return status.WithIsCertain(true).
		WithStatus(event.MessageStatusFail)
}

func (tc *TelegramConnector) GenerateTransactionID(userID id.UserID, roomID id.RoomID, eventType event.Type) networkid.RawTransactionID {
	return networkid.RawTransactionID(strconv.FormatInt(rand.Int64(), 10))
}

func parseRandomID(txnID networkid.RawTransactionID) int64 {
	if txnID != "" {
		if id, err := strconv.ParseInt(string(txnID), 10, 64); err == nil && id > 0 {
			return id
		}
	}
	return rand.Int64()
}

func (tc *TelegramClient) getMaxMessageLength(ctx context.Context, isMedia bool) (val int) {
	if !isMedia {
		return 4096
	}
	config, err := tc.getAppConfigCached(ctx)
	if err != nil {
		return 1024
	}
	myGhost, err := tc.main.Bridge.GetGhostByID(ctx, tc.userID)
	if err != nil {
		return 1024
	}
	isPremium := myGhost.Metadata.(*GhostMetadata).IsPremium
	if isPremium {
		val = 4096
	} else {
		val = 1024
	}
	tc.isPremiumCache.Store(isPremium)
	var configLimit float64
	var ok bool
	if isPremium {
		configLimit, ok = config["caption_length_limit_premium"].(float64)
	} else {
		configLimit, ok = config["caption_length_limit_default"].(float64)
	}
	if ok {
		val = int(configLimit)
	}
	return
}

func (tc *TelegramClient) HandleMatrixMessage(ctx context.Context, msg *bridgev2.MatrixMessage) (resp *bridgev2.MatrixMessageResponse, err error) {
	if msg.Portal.RoomType == database.RoomTypeSpace {
		return nil, errSpacePortal
	}
	viewLimitedTTL, err := telegramMediaTTL(msg.Content.BeeperViewLimited)
	if err != nil {
		return nil, err
	}
	// Handle Matrix events only after initial connection has been established to avoid deadlocking gotd
	err = tc.clientInitialized.Wait(ctx)
	if err != nil {
		return nil, err
	}

	peer, topicID, err := tc.inputPeerForPortalID(ctx, msg.Portal.ID)
	if err != nil {
		return nil, err
	}
	log := zerolog.Ctx(ctx).With().
		Stringer("portal_key", msg.Portal.PortalKey).
		Any("peer_id", peer).
		Logger()
	ctx = log.WithContext(ctx)

	var contentURI id.ContentURIString

	noWebpage := msg.Content.BeeperLinkPreviews != nil && len(msg.Content.BeeperLinkPreviews) == 0

	message, entities := matrixfmt.Parse(ctx, tc.matrixParser, msg.Content, msg.Portal, tc.getMaxMessageLength(ctx, msg.Content.MsgType.IsMedia()))

	replyTo := makeInputReplyTo(ctx, msg.ReplyTo, msg.ThreadRoot, topicID)
	randomID := parseRandomID(msg.InputTransactionID)

	var updates tg.UpdatesClass
	if msg.Event.Type == event.EventSticker {
		mediaReq := &tg.MessagesSendMediaRequest{
			Peer:     peer,
			Message:  message,
			Entities: entities,
			ReplyTo:  replyTo,
			RandomID: randomID,
		}
		mediaReq.Media, err = tc.transferMediaToTelegram(ctx, msg.Content, true, false, true)
		if err != nil {
			return nil, err
		}
		updates, err = tc.client.API().MessagesSendMedia(ctx, mediaReq)
		if tgerr.Is(err, tg.ErrFileReferenceExpired) {
			zerolog.Ctx(ctx).Debug().AnErr("send_error", err).Msg("Trying to refetch sticker pack")
			mediaReq.Media, err = tc.transferMediaToTelegram(ctx, msg.Content, true, true, false)
			if err != nil {
				return nil, err
			}
			updates, err = tc.client.API().MessagesSendMedia(ctx, mediaReq)
		}
	} else {
		switch msg.Content.MsgType {
		case event.MsgText, event.MsgNotice, event.MsgEmote:
			updates, err = tc.client.API().MessagesSendMessage(ctx, &tg.MessagesSendMessageRequest{
				Peer:      peer,
				NoWebpage: noWebpage,
				Message:   message,
				Entities:  entities,
				ReplyTo:   replyTo,
				RandomID:  randomID,
			})
		case event.MsgImage, event.MsgFile, event.MsgAudio, event.MsgVideo:
			var media tg.InputMediaClass
			forceDocument, _ := msg.Event.Content.Raw["fi.mau.telegram.force_document"].(bool)
			media, err = tc.transferMediaToTelegram(ctx, msg.Content, false, false, forceDocument)
			if err != nil {
				return nil, err
			}
			contentURI = msg.Content.URL
			if contentURI == "" {
				contentURI = msg.Content.File.URL
			}
			if viewLimitedTTL > 0 {
				media.(interface{ SetTTLSeconds(int) }).SetTTLSeconds(viewLimitedTTL)
			}
			mediaReq := &tg.MessagesSendMediaRequest{
				Peer:     peer,
				Message:  message,
				Entities: entities,
				Media:    media,
				ReplyTo:  replyTo,
				RandomID: randomID,
			}
			updates, err = tc.client.API().MessagesSendMedia(ctx, mediaReq)
			if tgerr.Is(err, tg.ErrImageProcessFailed) && !forceDocument && viewLimitedTTL == 0 && msg.Content.MsgType == event.MsgImage {
				zerolog.Ctx(ctx).Warn().Err(err).Msg("Telegram failed to process image, retrying as file")
				mediaReq.Media, err = tc.transferMediaToTelegram(ctx, msg.Content, false, false, true)
				if err != nil {
					return nil, err
				}
				updates, err = tc.client.API().MessagesSendMedia(ctx, mediaReq)
			}
		case event.MsgLocation:
			var uri GeoURI
			uri, err = ParseGeoURI(msg.Content.GeoURI)
			if err != nil {
				return nil, wrapUnsupportedError(err).WithMessage("invalid location")
			}
			message = ""
			if location, ok := msg.Event.Content.Raw["org.matrix.msc3488.location"].(map[string]any); ok {
				if desc, ok := location["description"].(string); ok {
					message = desc
				}
			}
			updates, err = tc.client.API().MessagesSendMedia(ctx, &tg.MessagesSendMediaRequest{
				Peer:    peer,
				Message: message,
				Media: &tg.InputMediaGeoPoint{
					GeoPoint: &tg.InputGeoPoint{Lat: uri.Lat, Long: uri.Long},
				},
				ReplyTo:  replyTo,
				RandomID: randomID,
			})
		default:
			return nil, fmt.Errorf("%w %s", bridgev2.ErrUnsupportedMessageType, msg.Content.MsgType)
		}
	}
	if err != nil {
		log.Err(err).Msg("failed to send message to Telegram")
		return nil, tc.humaniseSendError(err)
	}
	resp, _, err = tc.makeSendResponse(ctx, msg.Portal, updates, randomID, msg.Content.Body, contentURI)
	return
}

func makeInputReplyTo(ctx context.Context, replyToMsg, threadRoot *database.Message, topicID int) tg.InputReplyToClass {
	var replyTo *tg.InputReplyToMessage
	if replyToMsg != nil {
		_, messageID, err := ids.ParseMessageID(replyToMsg.ID)
		if err != nil {
			zerolog.Ctx(ctx).Warn().Err(err).Str("reply_to_id", string(replyToMsg.ID)).
				Msg("failed to parse replied-to message ID")
		} else {
			replyTo = &tg.InputReplyToMessage{ReplyToMsgID: messageID}
		}
	}
	if topicID > 0 {
		if replyTo == nil {
			replyTo = &tg.InputReplyToMessage{ReplyToMsgID: topicID}
		} else {
			replyTo.TopMsgID = topicID
		}
	} else if threadRoot != nil {
		channelID, messageID, err := ids.ParseMessageID(threadRoot.ID)
		if err != nil {
			zerolog.Ctx(ctx).Warn().Err(err).Str("thread_root_id", string(threadRoot.ID)).
				Msg("Failed to parse thread root message ID")
		} else if channelID != 0 {
			zerolog.Ctx(ctx).Warn().Str("thread_root_id", string(threadRoot.ID)).
				Msg("Ignoring thread root in non-DM chat")
		} else if replyTo == nil {
			replyTo = &tg.InputReplyToMessage{ReplyToMsgID: messageID}
		} else {
			replyTo.TopMsgID = messageID
		}
	}
	if replyTo == nil {
		return nil
	}
	return replyTo
}

func (tc *TelegramClient) makeSendResponse(
	ctx context.Context,
	portal *bridgev2.Portal,
	updates tg.UpdatesClass,
	randomID int64,
	body string,
	contentURI id.ContentURIString,
) (*bridgev2.MatrixMessageResponse, *tg.Message, error) {
	log := zerolog.Ctx(ctx)
	hasher := sha256.New()

	var tgMessageID, tgDate int
	var realSentMessage *tg.Message
	switch sentMessage := updates.(type) {
	case *tg.UpdateShortSentMessage:
		tgMessageID = sentMessage.ID
		tgDate = sentMessage.Date
		hasher.Write([]byte(body))
		hasher.Write(webPageHashURL(sentMessage.Media))
		hasher.Write(mediaHashID(ctx, sentMessage.Media))
	case *tg.Updates:
		for _, u := range sentMessage.Updates {
			switch update := u.(type) {
			case *tg.UpdateMessageID:
				tgMessageID = update.ID
				if update.RandomID != randomID {
					log.Warn().
						Int64("update_random_id", update.RandomID).
						Int64("expected_random_id", randomID).
						Msg("Random ID in response does not match sent random ID")
				}
			case *tg.UpdateNewMessage:
				newMessage, ok := update.Message.(*tg.Message)
				if !ok {
					log.Debug().
						Type("message_type", update.Message).
						Int("message_id", update.Message.GetID()).
						Msg("Ignoring non-message in send response")
					continue
				}
				if realSentMessage != nil {
					log.Warn().
						Int("prev_id", realSentMessage.ID).
						Int("new_id", newMessage.ID).
						Msg("Multiple messages in send response")
				}
				realSentMessage = newMessage
			case *tg.UpdateNewChannelMessage:
				newMessage, ok := update.Message.(*tg.Message)
				if !ok {
					log.Debug().
						Type("message_type", update.Message).
						Int("message_id", update.Message.GetID()).
						Msg("Ignoring non-message in send response")
					continue
				}
				if realSentMessage != nil {
					log.Warn().
						Int("prev_id", realSentMessage.ID).
						Int("new_id", newMessage.ID).
						Msg("Multiple messages in send response")
				}
				realSentMessage = newMessage
			case *tg.UpdateReadChannelInbox, *tg.UpdateReadHistoryInbox, *tg.UpdateReadMonoForumInbox,
				*tg.UpdateReadHistoryOutbox, *tg.UpdateReadChannelOutbox:
				// ignore
			default:
				log.Warn().Type("update_type", update).Msg("Unexpected update type in send message response")
			}
		}
		if realSentMessage != nil {
			tgDate = realSentMessage.Date
			hasher.Write([]byte(realSentMessage.Message))
			hasher.Write(webPageHashURL(realSentMessage.Media))
			hasher.Write(mediaHashID(ctx, realSentMessage.Media))
		} else {
			hasher.Write([]byte(body))
			tgDate = sentMessage.Date
		}
		if tgMessageID == 0 {
			return nil, nil, fmt.Errorf("couldn't find update message ID update")
		}
	default:
		return nil, nil, fmt.Errorf("unknown update from message response %T", updates)
	}

	messageID := ids.MakeMessageID(portal.PortalKey, tgMessageID)
	timestamp := time.Unix(int64(tgDate), 0)
	hash := hasher.Sum(nil)
	log.Info().
		Int("tg_message_id", tgMessageID).
		Str("message_id", string(messageID)).
		Time("timestamp", timestamp).
		Str("content_hash", base64.StdEncoding.EncodeToString(hash)).
		Msg("sent message successfully")

	return &bridgev2.MatrixMessageResponse{
		DB: &database.Message{
			ID:        messageID,
			SenderID:  tc.userID,
			Timestamp: timestamp,
			Metadata: &MessageMetadata{
				ContentHash: hash,
				ContentURI:  contentURI,
			},
		},
		StreamOrder: int64(tgMessageID),
	}, realSentMessage, nil
}

const telegramViewOnceTTL = 0x7FFFFFFF

func telegramMediaTTL(limit *event.BeeperViewLimitedMedia) (int, error) {
	if limit == nil {
		return 0, nil
	}
	if limit.Type == "count" && limit.Count == 1 && limit.Time.IsZero() {
		return telegramViewOnceTTL, nil
	}
	if limit.Type == "time" && limit.Count == 0 && limit.Time.Duration >= time.Second && limit.Time.Duration <= time.Minute && limit.Time.Duration%time.Second == 0 {
		return int(limit.Time.Duration.Seconds()), nil
	}
	return 0, bridgev2.ErrUnsupportedViewLimitedType
}

func (tc *TelegramClient) HandleMatrixViewLimitedMedia(ctx context.Context, msg *bridgev2.MatrixViewLimitedMedia) error {
	meta, ok := msg.Message.Metadata.(*MessageMetadata)
	if !ok || meta.ViewLimited == nil || msg.Content == nil || *meta.ViewLimited != *msg.Content {
		return mautrix.MInvalidParam.WithMessage("View limit does not match the message")
	}
	channelID, messageID, err := ids.ParseMessageID(msg.Message.ID)
	if err != nil || channelID != 0 || messageID <= 0 || tc.metadata.IsBot {
		return mautrix.MInvalidParam.WithMessage("Invalid view-limited media message")
	}
	if msg.Message.SenderID == tc.userID {
		return mautrix.MInvalidParam.WithMessage("Outgoing media is not view-limited")
	}
	if err = tc.clientInitialized.Wait(ctx); err != nil {
		return err
	}
	_, err = tc.client.API().MessagesReadMessageContents(ctx, []int{messageID})
	if err != nil {
		return wrapUnknownError(ctx, "failed to mark view-limited media as viewed", err)
	}
	return nil
}

func (tc *TelegramClient) HandleMatrixEdit(ctx context.Context, msg *bridgev2.MatrixEdit) error {
	if msg.Content.BeeperViewLimited != nil || msg.EditTarget.Metadata.(*MessageMetadata).ViewLimited != nil {
		return fmt.Errorf("%w: edits not allowed", bridgev2.ErrUnsupportedViewLimitedType)
	}
	if msg.Portal.RoomType == database.RoomTypeSpace {
		return errSpacePortal
	}
	log := zerolog.Ctx(ctx).With().
		Str("conversion_direction", "to_telegram").
		Str("handler", "matrix_edit").
		Logger()

	if err := tc.clientInitialized.Wait(ctx); err != nil {
		return err
	}
	peer, _, err := tc.inputPeerForPortalID(ctx, msg.Portal.ID)
	if err != nil {
		return err
	}

	_, targetID, err := ids.ParseMessageID(msg.EditTarget.ID)
	if err != nil {
		return err
	}

	message, entities := matrixfmt.Parse(ctx, tc.matrixParser, msg.Content, msg.Portal, tc.getMaxMessageLength(ctx, msg.Content.MsgType.IsMedia()))

	var newContentURI id.ContentURIString
	req := tg.MessagesEditMessageRequest{
		Peer:      peer,
		NoWebpage: msg.Content.BeeperLinkPreviews != nil && len(msg.Content.BeeperLinkPreviews) == 0,
		Message:   message,
		Entities:  entities,
		ID:        targetID,
	}
	if msg.Content.MsgType.IsMedia() {
		newContentURI = msg.Content.URL
		if newContentURI == "" {
			newContentURI = msg.Content.File.URL
		}
		if msg.EditTarget.Metadata.(*MessageMetadata).ContentURI == newContentURI {
			log.Info().Msg("media URI unchanged, skipping re-upload, just editing text")
		} else {
			log.Info().Msg("media URI changed, re-uploading media")
			forceDocument, _ := msg.Event.Content.Raw["fi.mau.telegram.force_document"].(bool)
			req.Media, err = tc.transferMediaToTelegram(ctx, msg.Content, false, false, forceDocument)
			if err != nil {
				return err
			}
		}
	} else if !msg.Content.MsgType.IsText() {
		return fmt.Errorf("%w %s", bridgev2.ErrUnsupportedMessageType, msg.Content.MsgType)
	}
	updates, err := tc.client.API().MessagesEditMessage(ctx, &req)
	if tg.IsMessageNotModified(err) {
		return nil
	} else if err != nil {
		return tc.humaniseSendError(err)
	}

	hasher := sha256.New()

	switch sentMessage := updates.(type) {
	case *tg.UpdateShortSentMessage:
		hasher.Write([]byte(msg.Content.Body))
		hasher.Write(webPageHashURL(sentMessage.Media))
		hasher.Write(mediaHashID(ctx, sentMessage.Media))
	case *tg.Updates:
		var realSentMessage *tg.Message
		for _, u := range sentMessage.Updates {
			var msgClass tg.MessageClass
			switch update := u.(type) {
			case *tg.UpdateEditMessage:
				msgClass = update.Message
			case *tg.UpdateEditChannelMessage:
				msgClass = update.Message
			case *tg.UpdateNewMessage:
				msgClass = update.Message
			case *tg.UpdateNewChannelMessage:
				msgClass = update.Message
			default:
				log.Warn().Type("update_type", update).Msg("Unexpected update type in edit message response")
				continue
			}
			newMessage, ok := msgClass.(*tg.Message)
			if !ok {
				log.Debug().
					Type("message_type", msgClass).
					Int("message_id", msgClass.GetID()).
					Msg("Ignoring non-message in edit response")
				continue
			}
			if realSentMessage != nil {
				log.Warn().
					Int("prev_id", realSentMessage.ID).
					Int("new_id", newMessage.ID).
					Msg("Multiple messages in edit response")
			}
			realSentMessage = newMessage
		}
		if realSentMessage != nil {
			hasher.Write([]byte(realSentMessage.Message))
			hasher.Write(webPageHashURL(realSentMessage.Media))
			hasher.Write(mediaHashID(ctx, realSentMessage.Media))
		} else {
			hasher.Write([]byte(msg.Content.Body))
		}
	default:
		return fmt.Errorf("unknown update from message response %T", updates)
	}

	metadata := msg.EditTarget.Metadata.(*MessageMetadata)
	metadata.ContentHash = hasher.Sum(nil)
	metadata.ContentURI = newContentURI
	return nil
}

func (tc *TelegramClient) HandleMatrixMessageRemove(ctx context.Context, msg *bridgev2.MatrixMessageRemove) error {
	if msg.Portal.RoomType == database.RoomTypeSpace {
		return errSpacePortal
	} else if dbMsg, err := tc.main.Bridge.DB.Message.GetPartByMXID(ctx, msg.TargetMessage.MXID); err != nil {
		return err
	} else if strings.HasPrefix(string(dbMsg.PartID), pollVotePartPrefix) {
		return fmt.Errorf("%w: poll votes can't be deleted", bridgev2.ErrUnsupportedMessageType)
	} else if _, messageID, err := ids.ParseMessageID(dbMsg.ID); err != nil {
		return err
	} else if err := tc.clientInitialized.Wait(ctx); err != nil {
		return err
	} else if peer, _, err := tc.inputPeerForPortalID(ctx, msg.Portal.ID); err != nil {
		return err
	} else if ch, ok := peer.(*tg.InputPeerChannel); ok {
		_, err = tc.client.API().ChannelsDeleteMessages(ctx, &tg.ChannelsDeleteMessagesRequest{
			Channel: &tg.InputChannel{
				ChannelID:  ch.ChannelID,
				AccessHash: ch.AccessHash,
			},
			ID: []int{messageID},
		})
		return tc.humaniseSendError(err)
	} else {
		_, err = tc.client.API().MessagesDeleteMessages(ctx, &tg.MessagesDeleteMessagesRequest{
			Revoke: true,
			ID:     []int{messageID},
		})
		return tc.humaniseSendError(err)
	}
}

func (tc *TelegramClient) PreHandleMatrixReaction(ctx context.Context, msg *bridgev2.MatrixReaction) (bridgev2.MatrixReactionPreResponse, error) {
	if msg.Portal.RoomType == database.RoomTypeSpace {
		return bridgev2.MatrixReactionPreResponse{}, errSpacePortal
	}
	log := zerolog.Ctx(ctx).With().
		Str("conversion_direction", "to_telegram").
		Str("handler", "pre_handle_matrix_reaction").
		Str("key", msg.Content.RelatesTo.Key).
		Logger()
	var resp bridgev2.MatrixReactionPreResponse
	if err := tc.clientInitialized.Wait(ctx); err != nil {
		return resp, err
	}

	var maxReactions int
	maxReactions, err := tc.getReactionLimit(ctx, tc.userID)
	if err != nil {
		return resp, tc.humaniseSendError(err)
	}

	keyNoVariation := variationselector.Remove(msg.Content.RelatesTo.Key)
	emojiID := ids.MakeEmojiIDFromEmoticon(msg.Content.RelatesTo.Key)
	if strings.Contains(msg.Content.RelatesTo.Key, "://") {
		if parsedMXC, err := tc.main.Bridge.Matrix.ParseContentURI(ctx, id.ContentURIString(msg.Content.RelatesTo.Key)); err == nil {
			parsedMediaInfo, err := ids.ParseDirectMediaInfo(parsedMXC)
			if err != nil {
				return resp, fmt.Errorf("failed to parse reaction direct media MXC: %w", err)
				// Note: the sticker peer type is only allowed here because custom emoji packs
				// used to be accidentally imported with the wrong type.
			} else if parsedMediaInfo.PeerType != ids.FakePeerTypeEmoji && parsedMediaInfo.PeerType != ids.FakePeerTypeSticker {
				return resp, fmt.Errorf("direct media reaction MXC peer type %q is not emoji", parsedMediaInfo.PeerType)
			}
			emojiID = ids.MakeEmojiIDFromDocumentID(parsedMediaInfo.ID)
		} else if file, err := tc.main.Store.TelegramFile.GetByMXC(ctx, id.ContentURIString(msg.Content.RelatesTo.Key)); err != nil {
			return resp, err
		} else if file == nil {
			return resp, fmt.Errorf("reaction MXC URI %s does not correspond with any known Telegram files", msg.Content.RelatesTo.Key)
		} else if documentID, err := strconv.ParseInt(string(file.LocationID), 10, 64); err != nil {
			return resp, err
		} else {
			emojiID = ids.MakeEmojiIDFromDocumentID(documentID)
		}
	} else if tc.main.Config.AlwaysCustomEmojiReaction {
		// Always use the unicodemoji reaction if available
		if documentID, ok := emojis.GetEmojiDocumentID(keyNoVariation); ok {
			log.Debug().Msg("Using custom emoji reaction")
			emojiID = ids.MakeEmojiIDFromDocumentID(documentID)
		}
	} else if availableReactions, err := tc.getAvailableReactions(ctx); err != nil {
		return resp, tc.humaniseSendError(fmt.Errorf("failed to get available reactions: %w", err))
	} else if _, ok := availableReactions[keyNoVariation]; ok {
		log.Debug().Msg("Not using custom emoji reaction since the emoji is available")
	} else if documentID, ok := emojis.GetEmojiDocumentID(keyNoVariation); ok && !tc.metadata.IsBot {
		log.Debug().Msg("Using custom emoji reaction")
		emojiID = ids.MakeEmojiIDFromDocumentID(documentID)
	}

	log.Debug().Str("emoji_id", string(emojiID)).Msg("Pre-handled reaction")

	return bridgev2.MatrixReactionPreResponse{
		SenderID:     tc.userID,
		EmojiID:      emojiID,
		Emoji:        variationselector.FullyQualify(msg.Content.RelatesTo.Key),
		MaxReactions: maxReactions,
	}, nil
}

func (tc *TelegramClient) appendEmojiID(reactionList []tg.ReactionClass, emojiID networkid.EmojiID) ([]tg.ReactionClass, error) {
	if documentID, emoticon, err := ids.ParseEmojiID(emojiID); err != nil {
		return nil, err
	} else if documentID > 0 {
		return append(reactionList, &tg.ReactionCustomEmoji{DocumentID: documentID}), nil
	} else {
		return append(reactionList, &tg.ReactionEmoji{Emoticon: emoticon}), nil
	}
}

func (tc *TelegramClient) HandleMatrixReaction(ctx context.Context, msg *bridgev2.MatrixReaction) (reaction *database.Reaction, err error) {
	if err = tc.clientInitialized.Wait(ctx); err != nil {
		return nil, err
	}
	peer, _, err := tc.inputPeerForPortalID(ctx, msg.Portal.ID)
	if err != nil {
		return nil, err
	}
	_, targetMessageID, err := ids.ParseMessageID(msg.TargetMessage.ID)
	if err != nil {
		return nil, err
	}

	var newReactions []tg.ReactionClass
	for _, existing := range msg.ExistingReactionsToKeep {
		newReactions, err = tc.appendEmojiID(newReactions, existing.EmojiID)
		if err != nil {
			return nil, err
		}
	}
	newReactions, err = tc.appendEmojiID(newReactions, msg.PreHandleResp.EmojiID)
	if err != nil {
		return nil, err
	}

	_, err = tc.client.API().MessagesSendReaction(ctx, &tg.MessagesSendReactionRequest{
		Peer:        peer,
		AddToRecent: true,
		MsgID:       targetMessageID,
		Reaction:    newReactions,
	})
	if tg.IsReactionInvalid(err) {
		return nil, bridgev2.WrapErrorInStatus(err).
			WithErrorReason(event.MessageStatusUnsupported).
			WithStatus(event.MessageStatusFail).
			WithIsCertain(true).
			WithMessage("Unsupported reaction")
	} else if err != nil && !tg.IsMessageNotModified(err) {
		return nil, tc.humaniseSendError(err)
	}
	return &database.Reaction{}, nil
}

func (tc *TelegramClient) HandleMatrixReactionRemove(ctx context.Context, msg *bridgev2.MatrixReactionRemove) error {
	if msg.Portal.RoomType == database.RoomTypeSpace {
		return errSpacePortal
	}
	if err := tc.clientInitialized.Wait(ctx); err != nil {
		return err
	}
	peer, _, err := tc.inputPeerForPortalID(ctx, msg.Portal.ID)
	if err != nil {
		return err
	}

	var newReactions []tg.ReactionClass

	if maxReactions, err := tc.getReactionLimit(ctx, tc.userID); err != nil {
		return tc.humaniseSendError(err)
	} else if maxReactions > 1 {
		existing, err := tc.main.Bridge.DB.Reaction.GetAllToMessageBySender(ctx, msg.Portal.Receiver, msg.TargetReaction.MessageID, msg.TargetReaction.SenderID)
		if err != nil {
			return err
		}
		for _, existing := range existing {
			if msg.TargetReaction.EmojiID != existing.EmojiID {
				newReactions, err = tc.appendEmojiID(newReactions, existing.EmojiID)
				if err != nil {
					return err
				}
			}
		}
	}

	_, messageID, err := ids.ParseMessageID(msg.TargetReaction.MessageID)
	if err != nil {
		return err
	}
	_, err = tc.client.API().MessagesSendReaction(ctx, &tg.MessagesSendReactionRequest{
		Peer:        peer,
		AddToRecent: true,
		MsgID:       messageID,
		Reaction:    newReactions,
	})
	if tg.IsMessageNotModified(err) {
		return nil
	}
	return tc.humaniseSendError(err)
}

func (tc *TelegramClient) HandleMatrixReadReceipt(ctx context.Context, msg *bridgev2.MatrixReadReceipt) error {
	if msg.Portal.RoomType == database.RoomTypeSpace {
		return nil
	}
	log := zerolog.Ctx(ctx).With().
		Str("action", "handle_matrix_read_receipt").
		Str("portal_id", string(msg.Portal.ID)).
		Bool("is_supergroup", msg.Portal.Metadata.(*PortalMetadata).IsSuperGroup).
		Logger()
	peerType, portalID, topicID, parseErr := ids.ParsePortalID(msg.Portal.ID)
	if parseErr != nil {
		return parseErr
	}
	if msg.Portal.Metadata.(*PortalMetadata).IsForumGeneral {
		topicID = 1
	}
	if err := tc.clientInitialized.Wait(ctx); err != nil {
		return err
	}
	inputPeer, _, parseErr := tc.inputPeerForPortalID(ctx, msg.Portal.ID)
	if parseErr != nil {
		return parseErr
	}

	var readMentionsErr, readReactionsErr, readMessagesErr error
	var wg sync.WaitGroup

	isBot := tc.metadata.IsBot

	// Read mentions
	wg.Add(1)
	go func() {
		defer wg.Done()
		if isBot {
			return
		}
		_, readMentionsErr = tc.client.API().MessagesReadMentions(ctx, &tg.MessagesReadMentionsRequest{
			Peer:     inputPeer,
			TopMsgID: topicID,
		})
	}()

	// Read reactions
	wg.Add(1)
	go func() {
		defer wg.Done()
		if isBot {
			return
		}
		_, readReactionsErr = tc.client.API().MessagesReadReactions(ctx, &tg.MessagesReadReactionsRequest{
			Peer:     inputPeer,
			TopMsgID: topicID,
		})
	}()

	// Read messages
	wg.Add(1)
	go func() {
		defer wg.Done()

		if isBot {
			return
		}

		message := msg.ExactMessage
		if message == nil {
			message, readMessagesErr = tc.main.Bridge.DB.Message.GetLastPartAtOrBeforeTime(ctx, msg.Portal.PortalKey, time.Now())
			if readMessagesErr != nil {
				return
			} else if message == nil {
				zerolog.Ctx(ctx).Warn().Msg("no message found to read")
				return
			}
		}
		var maxID int
		maxID, readMessagesErr = tc.getLastTelegramMessageID(ctx, message)
		if readMessagesErr != nil || maxID == 0 {
			return
		}

		switch peerType {
		case ids.PeerTypeUser, ids.PeerTypeChat:
			_, readMessagesErr = tc.client.API().MessagesReadHistory(ctx, &tg.MessagesReadHistoryRequest{
				Peer:  inputPeer,
				MaxID: maxID,
			})
		case ids.PeerTypeChannel:
			if topicID != 0 {
				_, readMessagesErr = tc.client.API().MessagesReadDiscussion(ctx, &tg.MessagesReadDiscussionRequest{
					Peer:      inputPeer,
					MsgID:     topicID,
					ReadMaxID: maxID,
				})
				return
			}
			var accessHash int64
			accessHash, readMessagesErr = tc.ScopedStore.GetAccessHash(ctx, ids.PeerTypeChannel, portalID)
			if readMessagesErr != nil {
				return
			}
			_, readMessagesErr = tc.client.API().ChannelsReadHistory(ctx, &tg.ChannelsReadHistoryRequest{
				Channel: &tg.InputChannel{ChannelID: portalID, AccessHash: accessHash},
				MaxID:   maxID,
			})

			meta := msg.Portal.Metadata.(*PortalMetadata)
			randomID := meta.SponsoredMessageRandomID
			if !tc.metadata.IsBot &&
				randomID != nil &&
				time.Since(meta.SponsoredMessagePollTS.Time) < 15*time.Minute &&
				(meta.SponsoredMessageEventID == msg.EventID || msg.Receipt.Timestamp.After(meta.SponsoredMessagePollTS.Time)) &&
				meta.sponsoredMessageSeen.Add(tc.telegramUserID) {
				_, viewSponsoredErr := tc.client.API().MessagesViewSponsoredMessage(ctx, randomID)
				if viewSponsoredErr != nil {
					log.Err(viewSponsoredErr).Msg("Failed to mark sponsored message as viewed after read receipt")
				} else {
					log.Debug().
						Str("random_id", base64.StdEncoding.EncodeToString(randomID)).
						Msg("Marked sponsored message as viewed after read receipt")
				}
			}
		default:
			readMessagesErr = fmt.Errorf("unknown peer type %s", peerType)
		}
	}()

	// Poll for reactions (non-blocking to avoid deadlock when portal event buffer is disabled)
	go func() {
		err := tc.maybePollForReactions(ctx, msg.Portal)
		if err != nil {
			log.Err(err).Msg("failed to poll for reactions after read receipt")
		}
		err = tc.pollSponsoredMessage(ctx, msg.Portal)
		if err != nil {
			log.Err(err).Msg("failed to poll for sponsored message after read receipt")
		}
	}()

	meta := msg.Portal.Metadata.(*PortalMetadata)
	if (topicID == 0 || msg.Portal.Metadata.(*PortalMetadata).IsForumGeneral) &&
		time.Since(meta.LastSync.Time) > 72*time.Hour {
		log.Debug().Msg("Scheduling chat resync on read receipt")
		go tc.userLogin.QueueRemoteEvent(&simplevent.ChatResync{
			EventMeta: simplevent.EventMeta{
				Type:      bridgev2.RemoteEventChatResync,
				PortalKey: msg.Portal.PortalKey,

				PreHandleWithResultFunc: cancelChatResyncIfAlreadyDone,
			},
			GetChatInfoFunc: tc.GetChatInfo,
		})
	}

	wg.Wait()
	return errors.Join(readMentionsErr, readReactionsErr, readMessagesErr)
}

func (tc *TelegramClient) HandleMatrixTyping(ctx context.Context, msg *bridgev2.MatrixTyping) error {
	if msg.Portal.RoomType == database.RoomTypeSpace {
		return nil
	}
	peerType, id, _, err := ids.ParsePortalID(msg.Portal.ID)
	if err != nil {
		return err
	}
	switch peerType {
	case ids.PeerTypeUser:
		if id == tc.telegramUserID {
			return nil
		}
	case ids.PeerTypeChannel:
		if !msg.Portal.Metadata.(*PortalMetadata).IsSuperGroup {
			return nil
		}
	}
	if err = tc.clientInitialized.Wait(ctx); err != nil {
		return err
	}
	inputPeer, topicID, err := tc.inputPeerForPortalID(ctx, msg.Portal.ID)
	if err != nil {
		return err
	}
	if msg.Portal.Metadata.(*PortalMetadata).IsForumGeneral {
		topicID = 1
	}
	var action tg.SendMessageActionClass
	switch msg.Type {
	case bridgev2.TypingTypeText:
		action = &tg.SendMessageTypingAction{}
	case bridgev2.TypingTypeRecordingMedia:
		// TODO media types?
		action = &tg.SendMessageRecordVideoAction{}
	case bridgev2.TypingTypeUploadingMedia:
		action = &tg.SendMessageUploadVideoAction{}
	}
	if !msg.IsTyping {
		action = &tg.SendMessageCancelAction{}
	}
	_, err = tc.client.API().MessagesSetTyping(ctx, &tg.MessagesSetTypingRequest{
		Peer:     inputPeer,
		TopMsgID: topicID,
		Action:   action,
	})
	return err
}

func (tc *TelegramClient) HandleMatrixDisappearingTimer(ctx context.Context, msg *bridgev2.MatrixDisappearingTimer) (bool, error) {
	if err := tc.clientInitialized.Wait(ctx); err != nil {
		return false, err
	}
	inputPeer, topicID, err := tc.inputPeerForPortalID(ctx, msg.Portal.ID)
	if err != nil {
		return false, err
	} else if topicID > 0 {
		return false, wrapUnsupportedError(errors.New("topics can't have their own disappearing timer")).
			WithMessage("topics can't have their own disappearing timer")
	}
	_, err = tc.client.API().MessagesSetHistoryTTL(ctx, &tg.MessagesSetHistoryTTLRequest{
		Peer:   inputPeer,
		Period: int(msg.Content.Timer.Seconds()),
	})
	if err == nil {
		msg.Portal.Disappear = database.DisappearingSetting{
			Type:  event.DisappearingTypeAfterSend,
			Timer: msg.Content.Timer.Duration,
		}.Normalize()
	}
	return err == nil, tc.humaniseSendError(err)
}

func (tc *TelegramClient) HandleMute(ctx context.Context, msg *bridgev2.MatrixMute) error {
	if err := tc.clientInitialized.Wait(ctx); err != nil {
		return err
	}
	inputPeer, topicID, err := tc.inputPeerForPortalID(ctx, msg.Portal.ID)
	if err != nil {
		return err
	}

	settings := tg.InputPeerNotifySettings{
		Silent: msg.Content.IsMuted(),
	}
	settings.SetMuteUntil(int(max(0, min(msg.Content.GetMutedUntilTime().Unix(), math.MaxInt32))))
	var peer tg.InputNotifyPeerClass
	if topicID > 0 {
		peer = &tg.InputNotifyForumTopic{Peer: inputPeer, TopMsgID: topicID}
	} else {
		peer = &tg.InputNotifyPeer{Peer: inputPeer}
	}

	_, err = tc.client.API().AccountUpdateNotifySettings(ctx, &tg.AccountUpdateNotifySettingsRequest{
		Peer:     peer,
		Settings: settings,
	})
	return err
}

func (tc *TelegramClient) HandleRoomTag(ctx context.Context, msg *bridgev2.MatrixRoomTag) error {
	if err := tc.clientInitialized.Wait(ctx); err != nil {
		return err
	}
	inputPeer, topicID, err := tc.inputPeerForPortalID(ctx, msg.Portal.ID)
	if err != nil {
		return err
	} else if topicID > 0 {
		return fmt.Errorf("topics can't be pinned for yourself")
	}

	_, err = tc.client.API().MessagesToggleDialogPin(ctx, &tg.MessagesToggleDialogPinRequest{
		Pinned: slices.Contains(maps.Keys(msg.Content.Tags), event.RoomTagFavourite),
		Peer:   &tg.InputDialogPeer{Peer: inputPeer},
	})
	return err
}

func deleteAllHistory(ctx context.Context, deleteHistory func() (*tg.MessagesAffectedHistory, error)) error {
	for {
		var resp *tg.MessagesAffectedHistory
		var err error
		retry := true
		for attempts := 0; retry && attempts < 5; attempts++ {
			resp, err = deleteHistory()
			retry, err = tgerr.FloodWait(ctx, err)
		}
		if err != nil {
			return err
		} else if resp.Offset <= 0 {
			return nil
		}
	}
}

func (tc *TelegramClient) HandleMatrixDeleteChat(ctx context.Context, chat *bridgev2.MatrixDeleteChat) error {
	peerType, id, topicID, err := ids.ParsePortalID(chat.Portal.ID)
	if err != nil {
		return err
	}
	if err = tc.clientInitialized.Wait(ctx); err != nil {
		return err
	}
	switch peerType {
	case ids.PeerTypeUser:
		accessHash, err := tc.ScopedStore.GetAccessHash(ctx, peerType, id)
		if err != nil {
			return err
		}
		err = deleteAllHistory(ctx, func() (*tg.MessagesAffectedHistory, error) {
			return tc.client.API().MessagesDeleteHistory(ctx, &tg.MessagesDeleteHistoryRequest{
				Peer:   &tg.InputPeerUser{UserID: id, AccessHash: accessHash},
				Revoke: chat.Content.DeleteForEveryone,
			})
		})
		if err != nil {
			return tc.humaniseSendError(err)
		}
	case ids.PeerTypeChat:
		if chat.Content.DeleteForEveryone {
			result, err := tc.client.API().MessagesDeleteChat(ctx, id)
			if err == nil && !result {
				return fmt.Errorf("failed to delete chat %d", id)
			} else if !tgerr.Is(err, tg.ErrChatAdminRequired) {
				return tc.humaniseSendError(err)
			}
			zerolog.Ctx(ctx).Debug().Msg("Not allowed to delete chat for everyone, leaving instead")
		}
		_, err = tc.client.API().MessagesDeleteChatUser(ctx, &tg.MessagesDeleteChatUserRequest{
			ChatID: id,
			UserID: &tg.InputUserSelf{},
		})
		if err != nil {
			return tc.humaniseSendError(err)
		}
		err = deleteAllHistory(ctx, func() (*tg.MessagesAffectedHistory, error) {
			return tc.client.API().MessagesDeleteHistory(ctx, &tg.MessagesDeleteHistoryRequest{
				Peer: &tg.InputPeerChat{ChatID: id},
			})
		})
		return tc.humaniseSendError(err)
	case ids.PeerTypeChannel:
		accessHash, err := tc.ScopedStore.GetAccessHash(ctx, peerType, id)
		if err != nil {
			return err
		}
		if topicID > 0 {
			if !chat.Content.DeleteForEveryone {
				return wrapUnsupportedError(errors.New("topics can only be deleted for everyone")).
					WithMessage("topics can only be deleted for everyone")
			}
			err = deleteAllHistory(ctx, func() (*tg.MessagesAffectedHistory, error) {
				return tc.client.API().MessagesDeleteTopicHistory(ctx, &tg.MessagesDeleteTopicHistoryRequest{
					Peer: &tg.InputPeerChannel{
						ChannelID:  id,
						AccessHash: accessHash,
					},
					TopMsgID: topicID,
				})
			})
			return tc.humaniseSendError(err)
		}
		inputChannel := &tg.InputChannel{ChannelID: id, AccessHash: accessHash}
		if chat.Content.DeleteForEveryone {
			_, err = tc.client.API().ChannelsDeleteChannel(ctx, inputChannel)
			if !tgerr.Is(err, tg.ErrChatAdminRequired) {
				return tc.humaniseSendError(err)
			}
			zerolog.Ctx(ctx).Debug().Msg("Not allowed to delete channel for everyone, leaving instead")
		}
		_, err = tc.client.API().ChannelsLeaveChannel(ctx, inputChannel)
		return tc.humaniseSendError(err)
	default:
		return fmt.Errorf("unknown peer type %s", peerType)
	}
	return nil
}

func (tc *TelegramClient) HandleMatrixRoomName(ctx context.Context, msg *bridgev2.MatrixRoomName) (bool, error) {
	peerType, id, topicID, err := ids.ParsePortalID(msg.Portal.ID)
	if err != nil {
		return false, err
	}
	if err = tc.clientInitialized.Wait(ctx); err != nil {
		return false, err
	}

	switch peerType {
	case ids.PeerTypeChat:
		_, err = tc.client.API().MessagesEditChatTitle(ctx, &tg.MessagesEditChatTitleRequest{
			ChatID: id,
			Title:  msg.Content.Name,
		})
		if err != nil {
			return false, tc.humaniseSendError(err)
		}
		return true, nil
	case ids.PeerTypeChannel:
		accessHash, err := tc.ScopedStore.GetAccessHash(ctx, peerType, id)
		if err != nil {
			return false, err
		}
		if topicID > 0 {
			_, err = tc.client.API().MessagesEditForumTopic(ctx, &tg.MessagesEditForumTopicRequest{
				Peer: &tg.InputPeerChannel{
					ChannelID:  id,
					AccessHash: accessHash,
				},
				TopicID: topicID,
				Title:   msg.Content.Name,
			})
		} else {
			_, err = tc.client.API().ChannelsEditTitle(ctx, &tg.ChannelsEditTitleRequest{
				Channel: &tg.InputChannel{
					ChannelID:  id,
					AccessHash: accessHash,
				},
				Title: msg.Content.Name,
			})
		}
		if err != nil {
			return false, tc.humaniseSendError(err)
		}
		return true, nil
	default:
		return false, fmt.Errorf("unsupported peer type %s for changing room name", peerType)
	}
}

func (tc *TelegramClient) HandleMatrixRoomTopic(ctx context.Context, msg *bridgev2.MatrixRoomTopic) (bool, error) {
	peerType, _, topicID, err := ids.ParsePortalID(msg.Portal.ID)
	if err != nil {
		return false, err
	}

	if peerType == ids.PeerTypeUser {
		return false, wrapUnsupportedError(errors.New("changing user bio is not supported")).
			WithMessage("changing the topic of a private chat is not supported")
	} else if topicID > 0 {
		return false, wrapUnsupportedError(errors.New("changing group topic description is not supported")).
			WithMessage("changing the topic of a forum topic is not supported")
	}

	if err = tc.clientInitialized.Wait(ctx); err != nil {
		return false, err
	}
	peer, _, err := tc.inputPeerForPortalID(ctx, msg.Portal.ID)
	if err != nil {
		return false, err
	}
	_, err = tc.client.API().MessagesEditChatAbout(ctx, &tg.MessagesEditChatAboutRequest{
		Peer:  peer,
		About: msg.Content.Topic,
	})
	if err != nil && !tg.IsChatAboutNotModified(err) {
		return false, tc.humaniseSendError(err)
	}
	msg.Portal.Topic = msg.Content.Topic
	msg.Portal.TopicSet = true
	return true, nil
}

func (tc *TelegramClient) HandleMatrixRoomAvatar(ctx context.Context, msg *bridgev2.MatrixRoomAvatar) (bool, error) {
	peerType, id, topicID, err := ids.ParsePortalID(msg.Portal.ID)
	if err != nil {
		return false, err
	}

	if peerType == ids.PeerTypeUser {
		return false, wrapUnsupportedError(errors.New("changing user avatar is not supported")).
			WithMessage("changing the avatar of a private chat is not supported")
	} else if topicID > 0 {
		return false, wrapUnsupportedError(errors.New("changing group topic avatar is not supported")).
			WithMessage("changing the avatar of a topic is not supported")
	}
	if err = tc.clientInitialized.Wait(ctx); err != nil {
		return false, err
	}

	var photo tg.InputChatPhotoClass
	if msg.Content.URL == "" {
		photo = &tg.InputChatPhotoEmpty{}
	} else {
		data, err := tc.main.Bridge.Bot.DownloadMedia(ctx, msg.Content.URL, nil)
		if err != nil {
			return false, fmt.Errorf("%w: %w", bridgev2.ErrMediaDownloadFailed, err)
		}
		upload, err := uploader.NewUploader(tc.client.API()).FromBytes(ctx, "avatar.jpg", data)
		if err != nil {
			return false, tc.humaniseSendError(fmt.Errorf("failed to upload avatar: %w", err))
		}
		photo = &tg.InputChatUploadedPhoto{File: upload}
	}

	switch peerType {
	case ids.PeerTypeChat:
		_, err = tc.client.API().MessagesEditChatPhoto(ctx, &tg.MessagesEditChatPhotoRequest{
			ChatID: id,
			Photo:  photo,
		})
		if err != nil {
			return false, tc.humaniseSendError(err)
		}
		// TODO update portal metadata
		return true, nil
	case ids.PeerTypeChannel:
		accessHash, err := tc.ScopedStore.GetAccessHash(ctx, peerType, id)
		if err != nil {
			return false, err
		}
		_, err = tc.client.API().ChannelsEditPhoto(ctx, &tg.ChannelsEditPhotoRequest{
			Channel: &tg.InputChannel{
				ChannelID:  id,
				AccessHash: accessHash,
			},
			Photo: photo,
		})
		if err != nil {
			return false, tc.humaniseSendError(err)
		}
		// TODO update portal metadata
		return true, nil
	default:
		return false, fmt.Errorf("unsupported peer type %s for changing room avatar", peerType)
	}
}

func wrapUnsupportedError(err error) bridgev2.MessageStatus {
	return bridgev2.WrapErrorInStatus(err).
		WithErrorReason(event.MessageStatusUnsupported).
		WithStatus(event.MessageStatusFail).
		WithIsCertain(true).
		WithSendNotice(false)
}

var errSpacePortal = wrapUnsupportedError(errors.New("can't send messages to space portals")).
	WithMessage("messages can't be sent to spaces")

var errInvitePrivacyRestricted = bridgev2.WrapErrorInStatus(errors.New("user's privacy settings don't allow inviting them")).
	WithErrorReason(event.MessageStatusNoPermission).
	WithStatus(event.MessageStatusFail).
	WithIsCertain(true).
	WithMessage("This user's privacy settings don't allow adding them to groups")

func (tc *TelegramClient) HandleMatrixMembership(ctx context.Context, msg *bridgev2.MatrixMembershipChange) (*bridgev2.MatrixMembershipResult, error) {
	if (msg.Type.IsSelf && msg.OrigSender != nil) || msg.Type == bridgev2.ProfileChange {
		return nil, nil
	}
	chatPeerType, chatID, _, err := ids.ParsePortalID(msg.Portal.ID)
	if err != nil {
		return nil, fmt.Errorf("failed to parse portal ID: %w", err)
	}
	var inputChannel *tg.InputChannel
	switch chatPeerType {
	case ids.PeerTypeUser:
		return nil, nil
	case ids.PeerTypeChannel:
		if accessHash, err := tc.ScopedStore.GetAccessHash(ctx, ids.PeerTypeChannel, chatID); err != nil {
			return nil, fmt.Errorf("failed to get access hash for channel: %w", err)
		} else {
			inputChannel = &tg.InputChannel{ChannelID: chatID, AccessHash: accessHash}
		}
	case ids.PeerTypeChat:
		// ok
	default:
		return nil, wrapUnsupportedError(fmt.Errorf("unsupported chat peer type %s for membership changes", chatPeerType))
	}
	var targetPeerType ids.PeerType
	var targetUserID int64
	switch target := msg.Target.(type) {
	case *bridgev2.UserLogin:
		targetPeerType = ids.PeerTypeUser
		targetUserID, err = ids.ParseUserLoginID(target.ID)
	case *bridgev2.Ghost:
		targetPeerType, targetUserID, err = ids.ParseUserID(target.ID)
	default:
		return nil, wrapUnsupportedError(fmt.Errorf("unknown membership target type %T", msg.Target))
	}
	if err != nil {
		return nil, fmt.Errorf("failed to parse target login ID: %w", err)
	}
	targetAccessHash, err := tc.ScopedStore.GetAccessHash(ctx, targetPeerType, targetUserID)
	if err != nil {
		return nil, fmt.Errorf("failed to get access hash for target: %w", err)
	}
	var targetInputPeer tg.InputPeerClass
	var targetInputUser *tg.InputUser
	switch targetPeerType {
	case ids.PeerTypeUser:
		targetInputPeer = &tg.InputPeerUser{UserID: targetUserID, AccessHash: targetAccessHash}
		targetInputUser = &tg.InputUser{UserID: targetUserID, AccessHash: targetAccessHash}
	case ids.PeerTypeChannel:
		targetInputPeer = &tg.InputPeerChannel{ChannelID: targetUserID, AccessHash: targetAccessHash}
	default:
		return nil, wrapUnsupportedError(fmt.Errorf("unsupported target peer type %s for membership changes", targetPeerType))
	}
	if err = tc.clientInitialized.Wait(ctx); err != nil {
		return nil, err
	}
	if chatPeerType == ids.PeerTypeChannel {
		switch msg.Type {
		case bridgev2.Kick, bridgev2.RejectKnock, bridgev2.RevokeInvite, bridgev2.BanLeft, bridgev2.BanJoined, bridgev2.BanInvited, bridgev2.BanKnocked:
			_, err = tc.client.API().ChannelsEditBanned(ctx, &tg.ChannelsEditBannedRequest{
				Channel:      inputChannel,
				Participant:  targetInputPeer,
				BannedRights: tg.ChatBannedRights{ViewMessages: true},
			})
			if err != nil {
				err = tc.humaniseSendError(err)
			} else if msg.Type == bridgev2.Kick {
				// Reset permissions to default (telegram doesn't have a dedicated kick method)
				_, err = tc.client.API().ChannelsEditBanned(ctx, &tg.ChannelsEditBannedRequest{
					Channel:      inputChannel,
					Participant:  targetInputPeer,
					BannedRights: tg.ChatBannedRights{},
				})
				if err != nil {
					err = tc.humaniseSendError(err)
					return nil, fmt.Errorf("failed to unban user to emulate kick: %w", err)
				}
			}
		case bridgev2.Unban:
			_, err = tc.client.API().ChannelsEditBanned(ctx, &tg.ChannelsEditBannedRequest{
				Channel:      inputChannel,
				Participant:  targetInputPeer,
				BannedRights: tg.ChatBannedRights{},
			})
			err = tc.humaniseSendError(err)
		case bridgev2.Invite, bridgev2.AcceptKnock:
			if targetInputUser == nil {
				return nil, wrapUnsupportedError(fmt.Errorf("can't invite non-user peer type %s", targetPeerType))
			} else if tc.metadata.IsBot {
				return nil, wrapUnsupportedError(fmt.Errorf("can't invite users as a bot"))
			}
			var invited *tg.MessagesInvitedUsers
			invited, err = tc.client.API().ChannelsInviteToChannel(ctx, &tg.ChannelsInviteToChannelRequest{
				Channel: inputChannel,
				Users:   []tg.InputUserClass{targetInputUser},
			})
			if err != nil {
				err = tc.humaniseSendError(err)
			} else if len(invited.MissingInvitees) > 0 {
				err = errInvitePrivacyRestricted
			}
		case bridgev2.Join, bridgev2.Knock:
			_, err = tc.client.API().ChannelsJoinChannel(ctx, &tg.ChannelsJoinChannelRequest{Channel: inputChannel})
			err = tc.humaniseSendError(err)
		case bridgev2.Leave, bridgev2.RetractKnock, bridgev2.RejectInvite:
			_, err = tc.client.API().ChannelsLeaveChannel(ctx, inputChannel)
			err = tc.humaniseSendError(err)
		default:
			err = wrapUnsupportedError(fmt.Errorf("unsupported channel membership change type %s -> %s", msg.Type.From, msg.Type.To))
		}
	} else {
		switch msg.Type {
		case bridgev2.Kick, bridgev2.RejectKnock, bridgev2.RevokeInvite, bridgev2.BanLeft, bridgev2.BanJoined, bridgev2.BanInvited, bridgev2.BanKnocked,
			bridgev2.Leave, bridgev2.RetractKnock, bridgev2.RejectInvite:
			_, err = tc.client.API().MessagesDeleteChatUser(ctx, &tg.MessagesDeleteChatUserRequest{
				ChatID: chatID,
				UserID: targetInputUser,
			})
			err = tc.humaniseSendError(err)
		case bridgev2.Invite, bridgev2.AcceptKnock:
			if targetInputUser == nil {
				return nil, wrapUnsupportedError(fmt.Errorf("can't invite non-user peer type %s", targetPeerType))
			} else if tc.metadata.IsBot {
				return nil, wrapUnsupportedError(fmt.Errorf("can't invite users as a bot"))
			}
			var invited *tg.MessagesInvitedUsers
			invited, err = tc.client.API().MessagesAddChatUser(ctx, &tg.MessagesAddChatUserRequest{
				ChatID:   chatID,
				UserID:   targetInputUser,
				FwdLimit: 50,
			})
			if err != nil {
				err = tc.humaniseSendError(err)
			} else if len(invited.MissingInvitees) > 0 {
				err = errInvitePrivacyRestricted
			}
		case bridgev2.Join, bridgev2.Knock:
			// TODO could maybe join if there's a saved invite link in the bridge db?
			fallthrough
		case bridgev2.Unban:
			// There's no way to unban in minigroups
			fallthrough
		default:
			err = wrapUnsupportedError(fmt.Errorf("unsupported minigroup membership change type %s -> %s", msg.Type.From, msg.Type.To))
		}
	}
	return nil, err
}

func (tc *TelegramClient) HandleMatrixBlockUser(ctx context.Context, msg *bridgev2.MatrixBlockUser) error {
	peerType, userID, _, err := ids.ParsePortalID(msg.Portal.ID)
	if err != nil {
		return err
	}
	if peerType != ids.PeerTypeUser {
		return bridgev2.ErrNonDMBlockUser
	}
	if err = tc.clientInitialized.Wait(ctx); err != nil {
		return err
	}
	peer, err := tc.getInputPeerUser(ctx, userID)
	if err != nil {
		return err
	}
	if msg.Content.Block {
		_, err = tc.client.API().ContactsBlock(ctx, &tg.ContactsBlockRequest{ID: peer})
	} else {
		_, err = tc.client.API().ContactsUnblock(ctx, &tg.ContactsUnblockRequest{ID: peer})
	}
	if err != nil {
		return tc.humaniseSendError(err)
	}
	if msg.Content.ReportSpam {
		_, err = tc.client.API().MessagesReportSpam(ctx, peer)
		if err != nil {
			return tc.humaniseSendError(fmt.Errorf("failed to report spam: %w", err))
		}
	}
	return nil
}

func (tc *TelegramClient) HandleMatrixCommandInvocation(ctx context.Context, msg *bridgev2.MatrixMessage) (*bridgev2.MatrixMessageResponse, error) {
	if msg.ButtonPress == nil || msg.Content.MSC4391BotCommand.Command != commandPressButton ||
		!strings.HasPrefix(msg.Content.MSC4604ButtonPress.ButtonID, callbackButtonPrefix) {
		return nil, wrapUnsupportedError(fmt.Errorf("unsupported command invocation"))
	}
	data, err := hex.DecodeString(strings.TrimPrefix(msg.Content.MSC4604ButtonPress.ButtonID, callbackButtonPrefix))
	if err != nil {
		return nil, wrapUnsupportedError(fmt.Errorf("failed to decode button ID: %w", err))
	}
	_, messageID, err := ids.ParseMessageID(msg.ButtonPress.ID)
	if err != nil {
		return nil, err
	}
	peer, _, err := tc.inputPeerForPortalID(ctx, msg.Portal.ID)
	if err != nil {
		return nil, err
	}
	return msg.DoAsync(ctx, func(ctx context.Context) (*bridgev2.AsyncMessageResponse, error) {
		// TODO cache responses and don't re-call if there's a cached response
		res, err := tc.client.API().MessagesGetBotCallbackAnswer(ctx, &tg.MessagesGetBotCallbackAnswerRequest{
			Peer:  peer,
			MsgID: messageID,
			Data:  data,
		})
		if err != nil {
			return nil, tc.humaniseSendError(err)
		}
		if len(res.Message) > 0 {
			_, noticeErr := tc.main.Bridge.Bot.SendMessage(ctx, msg.Portal.MXID, event.EventMessage, &event.Content{
				Parsed: &event.MessageEventContent{
					MsgType: event.MsgNotice,
					Body:    "Button response: " + res.Message,
				},
			}, nil)
			if noticeErr != nil {
				zerolog.Ctx(ctx).Err(noticeErr).Msg("Failed to send notice for command invocation")
			}
		}
		return &bridgev2.AsyncMessageResponse{}, nil
	})
}
