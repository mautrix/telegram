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
	"cmp"
	"context"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/rs/zerolog"
	"go.mau.fi/util/exmaps"
	"go.mau.fi/util/exsync"
	"go.mau.fi/zerozap"
	"go.uber.org/zap"
	"go.uber.org/zap/zapcore"
	"golang.org/x/sync/semaphore"
	"maunium.net/go/mautrix/bridgev2"
	"maunium.net/go/mautrix/bridgev2/database"
	"maunium.net/go/mautrix/bridgev2/networkid"
	"maunium.net/go/mautrix/bridgev2/simplevent"
	"maunium.net/go/mautrix/bridgev2/status"

	"go.mau.fi/mautrix-telegram/pkg/connector/ids"
	"go.mau.fi/mautrix-telegram/pkg/connector/matrixfmt"
	"go.mau.fi/mautrix-telegram/pkg/connector/store"
	"go.mau.fi/mautrix-telegram/pkg/connector/telegramfmt"
	"go.mau.fi/mautrix-telegram/pkg/gotd/bin"
	"go.mau.fi/mautrix-telegram/pkg/gotd/pool"
	"go.mau.fi/mautrix-telegram/pkg/gotd/rpc"
	"go.mau.fi/mautrix-telegram/pkg/gotd/telegram"
	"go.mau.fi/mautrix-telegram/pkg/gotd/telegram/auth"
	"go.mau.fi/mautrix-telegram/pkg/gotd/telegram/updates"
	"go.mau.fi/mautrix-telegram/pkg/gotd/tg"
	"go.mau.fi/mautrix-telegram/pkg/gotd/tgerr"
)

var (
	ErrNoAuthKey           = errors.New("user does not have auth key")
	ErrFailToQueueEvent    = errors.New("failed to queue event")
	ErrChatInfoUnavailable = errors.New("failed to get chat info")
)

const (
	accountFrozen status.BridgeStateErrorCode = "tg-account-frozen"

	freezeCheckCooldown   = time.Minute
	freezeRecheckInterval = time.Hour
)

type accountFreezeState struct {
	sinceDate int64
	untilDate int64
	appealURL string
}

func init() {
	status.BridgeStateHumanErrors.Update(status.BridgeStateErrorMap{
		"tg-client-dead":        "Disconnected from Telegram, reconnecting",
		"tg-connectivity-error": "Lost connection to Telegram, reconnecting",
		"tg-unknown-error":      "The Telegram connection failed unexpectedly",
		"tg-logged-out":         "You were logged out of Telegram. Relogin to continue using the bridge.",
		"tg-not-logged-in":      "You're not logged into Telegram. Relogin to continue using the bridge.",
		"tg-user-deactivated":   "Your Telegram account was deleted or banned.",
		accountFrozen:           "Your Telegram account is frozen. Open Telegram to appeal the restriction.",
	})
}

func resultToError(res bridgev2.EventHandlingResult) error {
	if !res.Success {
		if res.Error != nil {
			return fmt.Errorf("%w: %w", ErrFailToQueueEvent, res.Error)
		}
		return ErrFailToQueueEvent
	}
	return nil
}

type TelegramClient struct {
	main              *TelegramConnector
	ScopedStore       *store.ScopedStore
	telegramUserID    int64
	loginID           networkid.UserLoginID
	userID            networkid.UserID
	userLogin         *bridgev2.UserLogin
	metadata          *UserLoginMetadata
	client            *telegram.Client
	resolver          *proxyResolver
	updatesManager    *updates.Manager
	dispatcher        tg.UpdateDispatcher
	clientCtx         context.Context
	clientCancel      context.CancelFunc
	clientDone        *exsync.Event
	clientInitialized *exsync.Event
	mu                sync.Mutex

	appConfigLock sync.Mutex
	appConfig     map[string]any
	appConfigHash int
	appConfigGen  uint64

	availableReactionsLock    sync.Mutex
	availableReactions        exmaps.Set[string]
	availableReactionsHash    int
	availableReactionsFetched time.Time
	availableReactionsList    []string
	isPremiumCache            atomic.Bool
	reactionCapsStale         atomic.Bool

	recentMessageRooms *exsync.RingBuffer[networkid.MessageID, networkid.PortalKey]
	pendingWebPages    *exsync.RingBuffer[networkid.MessageID, *tg.Message]
	chatMigrateSender  *exsync.Map[int64, bridgev2.EventSender]

	telegramFmtParams *telegramfmt.FormatParams
	matrixParser      *matrixfmt.HTMLParser

	cachedContacts     *tg.ContactsContacts
	cachedContactsHash int64
	contactsLock       sync.Mutex
	lastContactReq     time.Time

	resolvePhoneLock sync.Mutex
	lastResolvePhone time.Time

	dcTransferLock     sync.Mutex
	checkingAuth       atomic.Bool
	frozenState        atomic.Pointer[accountFreezeState]
	checkingFreeze     atomic.Bool
	freezePending      atomic.Bool
	freezeSendConn     atomic.Bool
	freezeLastCheck    atomic.Int64
	freezeErrLastCheck atomic.Int64

	fetchMessagesSema *semaphore.Weighted

	topicMembersLock sync.Mutex
	topicMembers     map[int64]cachedChannelMembers

	notifyDefaultsLock    sync.Mutex
	notifyDefaults        map[uint32]*tg.PeerNotifySettings
	notifyDefaultsRetryAt time.Time

	forbiddenSenderChecks *exsync.Map[string, time.Time]

	takeoutLock        sync.Mutex
	takeoutAccepted    *exsync.Event
	stopTakeoutTimer   *time.Timer
	takeoutDialogsOnce sync.Once
	syncChatsLock      sync.Mutex
	isNewLogin         bool

	prevReactionPoll     map[networkid.PortalKey]time.Time
	prevReactionPollLock sync.Mutex

	stickerPacksByName   map[string]*stickerPackCache
	stickerPacksByID     map[int64]*stickerPackCache
	stickerPackCacheLock sync.Mutex
}

var (
	_ bridgev2.NetworkAPI                        = (*TelegramClient)(nil)
	_ bridgev2.MatrixSendErrorHandlingNetworkAPI = (*TelegramClient)(nil)
	_ bridgev2.NetworkAPIWithUserID              = (*TelegramClient)(nil)
)

var messageLinkRegex = regexp.MustCompile(`^https?://t(?:elegram)?\.(?:me|dog)/([A-Za-z][A-Za-z0-9_]{3,31}[A-Za-z0-9]|[Cc]/[0-9]{1,20})/([0-9]{1,20})(?:/([0-9]{1,20}))?$`)

func (tc *TelegramConnector) deviceConfig() telegram.DeviceConfig {
	return telegram.DeviceConfig{
		DeviceModel:    tc.Config.DeviceInfo.DeviceModel,
		SystemVersion:  tc.Config.DeviceInfo.SystemVersion,
		AppVersion:     tc.Config.DeviceInfo.AppVersion,
		SystemLangCode: tc.Config.DeviceInfo.SystemLangCode,
		LangCode:       tc.Config.DeviceInfo.LangCode,
	}
}

var zapLevelMap = map[zapcore.Level]zerolog.Level{
	// shifted
	zapcore.DebugLevel: zerolog.TraceLevel,
	zapcore.InfoLevel:  zerolog.DebugLevel,

	// direct mapping
	zapcore.WarnLevel:   zerolog.WarnLevel,
	zapcore.ErrorLevel:  zerolog.ErrorLevel,
	zapcore.DPanicLevel: zerolog.PanicLevel,
	zapcore.PanicLevel:  zerolog.PanicLevel,
	zapcore.FatalLevel:  zerolog.FatalLevel,
}

func NewTelegramClient(ctx context.Context, tc *TelegramConnector, login *bridgev2.UserLogin) (*TelegramClient, error) {
	telegramUserID, err := ids.ParseUserLoginID(login.ID)
	if err != nil {
		return nil, err
	}

	log := zerolog.Ctx(ctx).With().
		Str("component", "telegram_client").
		Str("user_login_id", string(login.ID)).
		Logger()

	zaplog := zap.New(zerozap.NewWithLevels(log, zapLevelMap))

	client := TelegramClient{
		ScopedStore: tc.Store.GetScopedStore(telegramUserID),

		main:           tc,
		telegramUserID: telegramUserID,
		loginID:        login.ID,
		userID:         networkid.UserID(login.ID),
		userLogin:      login,
		metadata:       login.Metadata.(*UserLoginMetadata),

		takeoutAccepted:   exsync.NewEvent(),
		fetchMessagesSema: semaphore.NewWeighted(1),

		prevReactionPoll:   map[networkid.PortalKey]time.Time{},
		stickerPacksByName: map[string]*stickerPackCache{},
		stickerPacksByID:   map[int64]*stickerPackCache{},

		recentMessageRooms:    exsync.NewRingBuffer[networkid.MessageID, networkid.PortalKey](32),
		pendingWebPages:       exsync.NewRingBuffer[networkid.MessageID, *tg.Message](32),
		notifyDefaults:        map[uint32]*tg.PeerNotifySettings{},
		chatMigrateSender:     exsync.NewMap[int64, bridgev2.EventSender](),
		forbiddenSenderChecks: exsync.NewMap[string, time.Time](),

		clientInitialized: exsync.NewEvent(),
		clientDone:        exsync.NewEvent(),
	}

	if !login.Metadata.(*UserLoginMetadata).Session.HasAuthKey() {
		return &client, nil
	}

	client.dispatcher = tg.NewUpdateDispatcher()
	client.dispatcher.OnFallback(client.onUpdateWrapper)

	client.updatesManager = updates.New(updates.Config{
		OnNotChannelMember: client.onNotChannelMember,
		OnDiffTooLong:      client.onDifferenceTooLong,
		OnDifferenceStuck:  client.onDifferenceStuck,
		OnEntities:         client.onEntitiesWrapper,
		OnChannelTooLong:   client.onChannelTooLong,
		Handler:            client.dispatcher,
		Logger:             zaplog.Named("gaps"),
		Storage:            client.ScopedStore,
		AccessHasher:       client.ScopedStore,
	})
	client.resolver, err = tc.newProxyResolver("connect")
	if err != nil {
		return nil, err
	}
	client.client = telegram.NewClient(tc.Config.APIID, tc.Config.APIHash, telegram.Options{
		CustomSessionStorage: &login.Metadata.(*UserLoginMetadata).Session,
		Logger:               zaplog,
		UpdateHandler:        client.updatesManager,
		Resolver:             client.resolver,
		OnDead:               client.onDead,
		OnSession:            client.onSession,
		OnConnected:          client.onConnected,
		OnTransfer:           client.onTransfer,
		PingCallback:         client.onPing,
		OnAuthError:          client.onAuthError,
		PingTimeout:          time.Duration(tc.Config.Ping.TimeoutSeconds) * time.Second,
		PingInterval:         time.Duration(tc.Config.Ping.IntervalSeconds) * time.Second,
		Device:               tc.deviceConfig(),
		DCList:               tc.Config.DCList(),
		Middlewares: []telegram.Middleware{
			telegram.MiddlewareFunc(func(next tg.Invoker) telegram.InvokeFunc {
				return func(ctx context.Context, input bin.Encoder, output bin.Decoder) error {
					err := next.Invoke(ctx, input, output)
					if tg.IsFrozenMethodInvalid(err) || tg.IsFrozenParticipantMissing(err) {
						client.onFrozenError()
					}
					return err
				}
			}),
		},
	})

	client.telegramFmtParams = &telegramfmt.FormatParams{
		Bridge:              tc.Bridge,
		MakePortalKeyFromID: client.makePortalKeyFromID,
		GetUserInfoByID: func(ctx context.Context, id int64) (telegramfmt.UserInfo, error) {
			ghost, err := tc.Bridge.GetGhostByID(ctx, ids.MakeUserID(id))
			if err != nil {
				return telegramfmt.UserInfo{}, err
			}
			userInfo := telegramfmt.UserInfo{MXID: ghost.Intent.GetMXID(), Name: ghost.Name}
			// FIXME this should look for user logins by ID, not hardcode the current user
			if id == client.telegramUserID {
				userInfo.MXID = client.userLogin.UserMXID
			} else if login := tc.Bridge.GetCachedUserLoginByID(ids.MakeUserLoginID(id)); login != nil {
				userInfo.MXID = login.UserMXID
			}
			return userInfo, nil
		},
		GetUserInfoByUsername: func(ctx context.Context, username string) (telegramfmt.UserInfo, error) {
			if peerType, userID, err := client.main.Store.Username.GetEntityID(ctx, username); err != nil {
				return telegramfmt.UserInfo{}, err
			} else if peerType != ids.PeerTypeUser {
				return telegramfmt.UserInfo{}, fmt.Errorf("unexpected peer type: %s", peerType)
			} else if ghost, err := tc.Bridge.GetGhostByID(ctx, ids.MakeUserID(userID)); err != nil {
				return telegramfmt.UserInfo{}, err
			} else {
				userInfo := telegramfmt.UserInfo{MXID: ghost.Intent.GetMXID(), Name: ghost.Name}
				if ghost.ID == client.userID {
					userInfo.MXID = client.userLogin.UserMXID
				} else if login := tc.Bridge.GetCachedUserLoginByID(ids.MakeUserLoginID(userID)); login != nil {
					userInfo.MXID = login.UserMXID
				}
				return userInfo, nil
			}
		},
		NormalizeURL: func(ctx context.Context, url string) string {
			log := zerolog.Ctx(ctx).With().
				Str("conversion_direction", "to_matrix").
				Str("entity_type", "url").
				Logger()

			if !strings.HasPrefix(url, "https://") && !strings.HasPrefix(url, "http://") && !strings.HasPrefix(url, "ftp://") && !strings.HasPrefix(url, "magnet://") {
				url = "http://" + url
			}

			submatches := messageLinkRegex.FindStringSubmatch(url)
			if len(submatches) == 0 {
				return url
			}
			group := submatches[1]
			msgID, err := strconv.Atoi(submatches[2])
			if err != nil {
				log.Trace().Err(err).Str("url", url).Msg("Failed to parse message/topic ID in t.me link")
				return url
			}
			var topicID int
			if len(submatches) == 4 && submatches[3] != "" {
				lastID, err := strconv.Atoi(submatches[3])
				if err != nil {
					log.Trace().Err(err).Str("url", url).Msg("Failed to parse message ID in t.me link")
					return url
				}
				topicID = msgID
				msgID = lastID
			}
			log = log.With().Str("group", group).Int("topic_id", topicID).Int("msg_id", msgID).Logger()

			var portalKey networkid.PortalKey
			if strings.HasPrefix(group, "C/") || strings.HasPrefix(group, "c/") {
				chatID, err := strconv.ParseInt(submatches[1][2:], 10, 64)
				if err != nil {
					log.Trace().Err(err).Str("url", url).Msg("Failed to parse channel ID in t.me link")
					return url
				}
				portalKey = client.makePortalKeyFromID(ids.PeerTypeChannel, chatID, topicID)
			} else if submatches[1] == "premium" {
				portalKey = client.makePortalKeyFromID(ids.PeerTypeUser, 777000, 0)
			} else if userID, err := strconv.ParseInt(submatches[1], 10, 64); err == nil && userID > 0 {
				portalKey = client.makePortalKeyFromID(ids.PeerTypeUser, userID, 0)
			} else if peerType, peerID, err := client.main.Store.Username.GetEntityID(ctx, submatches[1]); err != nil {
				log.Err(err).Msg("Failed to get entity ID by username")
				return url
			} else if peerType != "" {
				portalKey = client.makePortalKeyFromID(peerType, peerID, topicID)
			} else {
				return url
			}

			portal, err := tc.Bridge.DB.Portal.GetByKey(ctx, portalKey)
			if err != nil {
				log.Err(err).Msg("Failed to get portal referenced by link in text")
				return url
			} else if portal == nil {
				log.Trace().
					Str("url", url).
					Msg("Portal referenced by link not found, using t.me link")
				return url
			}

			message, err := tc.Bridge.DB.Message.GetFirstPartByID(ctx, client.loginID, ids.MakeMessageID(portalKey, msgID))
			if err != nil {
				log.Err(err).Msg("Failed to get message referenced by link in text")
				return url
			} else if message == nil {
				log.Trace().
					Str("url", url).
					Msg("Message referenced by link not found, using t.me link")
				return url
			}

			return portal.MXID.EventURI(message.MXID, tc.Bridge.Matrix.ServerName()).MatrixToURL()
		},
	}
	client.matrixParser = &matrixfmt.HTMLParser{
		Store:       tc.Store,
		Bridge:      tc.Bridge,
		ScopedStore: client.ScopedStore,
	}

	return &client, err
}

func (tc *TelegramClient) onChannelTooLong(channelID int64) error {
	log := tc.userLogin.Log.With().Str("action", "resync channel after too long").Int64("channel_id", channelID).Logger()
	ctx := log.WithContext(tc.clientCtx)
	topics, err := tc.main.Store.Topic.GetAll(ctx, channelID)
	if err != nil {
		return fmt.Errorf("failed to get topics of channel: %w", err)
	}
	var oldestLastMessageID int
	for _, topicID := range append(topics, 0) {
		msg, err := tc.main.Bridge.DB.Message.GetLastPartAtOrBeforeTime(ctx, tc.makePortalKeyFromID(ids.PeerTypeChannel, channelID, topicID), time.Now())
		if err != nil {
			return fmt.Errorf("failed to get last message of topic %d: %w", topicID, err)
		} else if msg == nil {
			continue
		} else if _, msgID, err := ids.ParseMessageID(msg.ID); err == nil && (oldestLastMessageID == 0 || msgID < oldestLastMessageID) {
			oldestLastMessageID = msgID
		}
	}
	generalKey := tc.makePortalKeyFromID(ids.PeerTypeChannel, channelID, 0)
	generalResync := &simplevent.ChatResync{
		EventMeta: simplevent.EventMeta{
			Type: bridgev2.RemoteEventChatResync,
			LogContext: func(c zerolog.Context) zerolog.Context {
				return c.Str("update", "channel_too_long").Int64("channel_id", channelID)
			},
			PortalKey: generalKey,
		},
		CheckNeedsBackfillFunc: func(ctx context.Context, latestMessage *database.Message) (bool, error) {
			return true, nil
		},
	}
	var isForumGeneral bool
	if len(topics) > 0 {
		generalResync.GetChatInfoFunc = tc.GetChatInfo
	} else if portal, err := tc.main.Bridge.GetExistingPortalByKey(ctx, generalKey); err != nil {
		return fmt.Errorf("failed to get #General portal: %w", err)
	} else if portal != nil && portal.Metadata.(*PortalMetadata).IsForumGeneral {
		isForumGeneral = true
		generalResync.GetChatInfoFunc = tc.GetChatInfo
	}
	if err = resultToError(tc.main.Bridge.QueueRemoteEvent(tc.userLogin, generalResync)); err != nil {
		return err
	}
	if err := tc.syncChannelReadState(ctx, channelID); err != nil {
		log.Err(err).Msg("Failed to sync channel read state after too long")
	}
	if (len(topics) == 0 && !isForumGeneral) || tc.metadata.IsBot {
		return nil
	}
	peer, _, err := tc.inputPeerForPortalID(ctx, generalKey.ID)
	if err != nil {
		log.Err(err).Msg("Failed to get input peer to sync forum topics")
	} else if err = tc.syncForumTopics(ctx, peer.(*tg.InputPeerChannel), oldestLastMessageID, tgerr.FloodWaitWithMaxDuration(5*time.Second)); tgerr.Is(err, "CHANNEL_FORUM_MISSING") {
		log.Debug().Msg("Channel is no longer a forum, not syncing topics")
	} else if err != nil {
		log.Err(err).Msg("Failed to sync forum topics")
	}
	return nil
}

func (tc *TelegramClient) onDead() {
	prevState := tc.userLogin.BridgeState.GetPrev().StateEvent
	if slices.Contains([]status.BridgeStateEvent{
		status.StateTransientDisconnect,
		status.StateBadCredentials,
		status.StateLoggedOut,
		status.StateUnknownError,
	}, prevState) {
		tc.userLogin.Log.Warn().
			Str("prev_state", string(prevState)).
			Msg("client is dead, not sending transient disconnect, because already in an error state")
		return
	}
	tc.userLogin.BridgeState.Send(status.BridgeState{
		StateEvent: status.StateTransientDisconnect,
		Error:      "tg-client-dead",
	})
}

func (tc *TelegramClient) sendBadCredentialsOrUnknownError(err error) {
	if errors.Is(err, ErrNoAuthKey) {
		tc.userLogin.BridgeState.Send(status.BridgeState{
			StateEvent: status.StateBadCredentials,
			Error:      "tg-not-logged-in",
			UserAction: status.UserActionRelogin,
		})
	} else if auth.IsUnauthorized(err) {
		errorCode := status.BridgeStateErrorCode("tg-logged-out")
		if tgerr.Is(err, "USER_DEACTIVATED", "USER_DEACTIVATED_BAN") {
			errorCode = "tg-user-deactivated"
		}
		tc.userLogin.BridgeState.Send(status.BridgeState{
			StateEvent: status.StateBadCredentials,
			Error:      errorCode,
			UserAction: status.UserActionRelogin,
			Info: map[string]any{
				"go_error": err.Error(),
			},
		})
	} else {
		tc.userLogin.BridgeState.Send(status.BridgeState{
			StateEvent: status.StateUnknownError,
			Error:      "tg-unknown-error",
			Info: map[string]any{
				"go_error": err.Error(),
			},
		})
	}
}

func (tc *TelegramClient) onPing() {
	if tc.isFrozen() {
		if time.Now().Unix()-tc.freezeLastCheck.Load() >= int64(freezeRecheckInterval.Seconds()) {
			tc.triggerFreezeRefresh(false)
		}
		return
	}
	prev := tc.userLogin.BridgeState.GetPrev()
	if prev.StateEvent == status.StateConnected || prev.Error == updateHandlerStuck || prev.Error == getDifferenceStuck {
		return
	}
	if !tc.checkingAuth.CompareAndSwap(false, true) {
		return
	}
	tc.userLogin.Log.Debug().Msg("Got ping while not connected, checking auth")
	go tc.checkAuthAfterPing(tc.clientCtx)
}

func (tc *TelegramClient) checkAuthAfterPing(clientCtx context.Context) {
	defer tc.checkingAuth.Store(false)
	ctx, cancel := context.WithTimeout(tc.userLogin.Log.WithContext(tc.main.Bridge.BackgroundCtx), 1*time.Minute)
	defer cancel()

	me, err := tc.client.Self(ctx)
	if clientCtx != nil && clientCtx.Err() != nil {
		return
	} else if auth.IsUnauthorized(err) {
		tc.onAuthError(err)
	} else if errors.Is(err, syscall.EPIPE) ||
		errors.Is(err, pool.ErrConnDead) ||
		errors.Is(err, rpc.ErrEngineClosed) ||
		errors.Is(err, &rpc.RetryLimitReachedErr{}) ||
		errors.Is(err, context.Canceled) ||
		errors.Is(err, context.DeadlineExceeded) {
		// Connectivity error — connection died during the Self() call.
		// Keep as transient; gotd's backoff will reconnect.
		if tc.userLogin.BridgeState.GetPrev().StateEvent == status.StateConnected {
			return
		}
		tc.userLogin.BridgeState.Send(status.BridgeState{
			StateEvent: status.StateTransientDisconnect,
			Error:      "tg-connectivity-error",
			Info: map[string]any{
				"go_error": err.Error(),
			},
		})
	} else if err != nil {
		tc.sendBadCredentialsOrUnknownError(err)
	} else {
		tc.onConnected(me)
	}
}

func (tc *TelegramConnector) userToRemoteProfile(
	self *tg.User,
	ghost *bridgev2.Ghost,
	prevState *status.RemoteProfile,
) (profile status.RemoteProfile, name string) {
	profile.Username = primaryUsername(self.Username, self.Usernames)
	profile.Name = tc.Config.FormatDisplayname(self.FirstName, self.LastName, profile.Username, self.Deleted, self.ID)
	if self.Phone != "" {
		profile.Phone = "+" + strings.TrimPrefix(self.Phone, "+")
	} else if prevState != nil {
		profile.Phone = prevState.Phone
	}
	if ghost != nil {
		profile.Avatar = ghost.AvatarMXC
	} else if prevState != nil {
		profile.Avatar = prevState.Avatar
	}
	name = cmp.Or(profile.Username, profile.Phone, profile.Name)
	return
}

func (tc *TelegramClient) updateRemoteProfile(ctx context.Context, self *tg.User, ghost *bridgev2.Ghost) bool {
	newProfile, newName := tc.main.userToRemoteProfile(self, ghost, &tc.userLogin.RemoteProfile)
	if tc.userLogin.RemoteProfile != newProfile || tc.userLogin.RemoteName != newName {
		tc.userLogin.RemoteProfile = newProfile
		tc.userLogin.RemoteName = newName
		err := tc.userLogin.Save(ctx)
		if err != nil {
			tc.userLogin.Log.Err(err).Msg("Failed to save user login after profile update")
		}
		return true
	}
	return false
}

func (tc *TelegramClient) isFrozen() bool {
	return tc.frozenState.Load() != nil
}

func parseFreezeState(cfg map[string]any) *accountFreezeState {
	if cfg == nil {
		return nil
	}
	since, _ := cfg["freeze_since_date"].(float64)
	if since <= 0 {
		return nil
	}
	until, _ := cfg["freeze_until_date"].(float64)
	appealURL, _ := cfg["freeze_appeal_url"].(string)
	return &accountFreezeState{
		sinceDate: int64(since),
		untilDate: int64(until),
		appealURL: appealURL,
	}
}

func frozenBridgeState(fs accountFreezeState) status.BridgeState {
	info := map[string]any{
		"freeze_since_date": fs.sinceDate,
	}
	if fs.untilDate > 0 {
		info["freeze_until_date"] = fs.untilDate
	}
	if fs.appealURL != "" {
		info["freeze_appeal_url"] = fs.appealURL
	}
	return status.BridgeState{
		StateEvent: status.StateBadCredentials,
		Error:      accountFrozen,
		UserAction: status.UserActionOpenNative,
		Info:       info,
	}
}

func (tc *TelegramClient) sendConnectedOrFrozenState(info map[string]any) {
	if fs := tc.frozenState.Load(); fs != nil {
		tc.userLogin.BridgeState.Send(frozenBridgeState(*fs))
		return
	}
	tc.userLogin.BridgeState.Send(status.BridgeState{
		StateEvent: status.StateConnected,
		Info:       info,
	})
}

func (tc *TelegramClient) sendConnectedOnConnect() {
	if !tc.metadata.Session.HasAuthKey() {
		return
	}
	prev := tc.userLogin.BridgeState.GetPrevUnsent()
	if prev.Error == updateHandlerStuck || prev.Error == getDifferenceStuck {
		return
	}
	tc.sendConnectedOrFrozenState(nil)
}

func (tc *TelegramClient) onFrozenError() {
	if tc.metadata.IsBot {
		return
	}
	if tc.isFrozen() && tc.userLogin.BridgeState.GetPrevUnsent().Error == accountFrozen {
		return
	}
	now := time.Now().Unix()
	prev := tc.freezeErrLastCheck.Load()
	if now-prev < int64(freezeCheckCooldown.Seconds()) || !tc.freezeErrLastCheck.CompareAndSwap(prev, now) {
		return
	}
	tc.triggerFreezeRefresh(false)
}

func (tc *TelegramClient) triggerFreezeRefresh(sendConnected bool) {
	if tc.metadata.IsBot || tc.clientCtx == nil || tc.clientCtx.Err() != nil {
		return
	}
	if sendConnected {
		tc.freezeSendConn.Store(true)
	}
	tc.freezePending.Store(true)
	if !tc.checkingFreeze.CompareAndSwap(false, true) {
		return
	}
	clientCtx := tc.clientCtx
	go func() {
		for {
			for clientCtx.Err() == nil && tc.freezePending.Swap(false) {
				tc.refreshFreezeState(clientCtx, tc.freezeSendConn.Swap(false))
			}
			tc.checkingFreeze.Store(false)
			if clientCtx.Err() != nil || !tc.freezePending.Load() || !tc.checkingFreeze.CompareAndSwap(false, true) {
				return
			}
		}
	}()
}

func (tc *TelegramClient) refreshFreezeState(clientCtx context.Context, sendConnected bool) {
	if tc.metadata.IsBot || clientCtx == nil || clientCtx.Err() != nil {
		return
	}
	tc.freezeLastCheck.Store(time.Now().Unix())
	ctx, cancel := context.WithTimeout(tc.userLogin.Log.WithContext(clientCtx), 30*time.Second)
	defer cancel()

	cfg, err := tc.getAppConfig(ctx, true)
	if clientCtx.Err() != nil || auth.IsUnauthorized(err) || !tc.metadata.Session.HasAuthKey() {
		return
	}
	if err != nil {
		tc.userLogin.Log.Warn().Err(err).Msg("Failed to fetch app config to check freeze state")
		if sendConnected {
			tc.sendConnectedOnConnect()
		}
		return
	}
	tc.applyFreezeState(clientCtx, parseFreezeState(cfg), sendConnected)
}

func (tc *TelegramClient) applyFreezeState(clientCtx context.Context, newState *accountFreezeState, sendConnected bool) {
	if clientCtx == nil || clientCtx.Err() != nil || !tc.metadata.Session.HasAuthKey() {
		return
	}
	oldState := tc.frozenState.Swap(newState)
	if newState != nil {
		changed := oldState == nil || *oldState != *newState
		if changed || sendConnected || tc.userLogin.BridgeState.GetPrevUnsent().Error != accountFrozen {
			tc.userLogin.BridgeState.Send(frozenBridgeState(*newState))
		}
		return
	}
	if oldState != nil {
		tc.userLogin.Log.Info().Msg("Telegram account freeze cleared")
		tc.userLogin.BridgeState.Send(status.BridgeState{
			StateEvent: status.StateConnected,
			Info: map[string]any{
				"update_reason": "account unfrozen",
			},
		})
		tc.notifyDefaultsLock.Lock()
		tc.notifyDefaultsRetryAt = time.Time{}
		tc.notifyDefaultsLock.Unlock()
		go tc.loadNotifyDefaults(tc.userLogin.Log.WithContext(clientCtx))
		if tc.reactionCapsStale.CompareAndSwap(true, false) {
			go tc.resendCapabilities(tc.userLogin.Log.WithContext(clientCtx))
		}
		return
	}
	if sendConnected {
		tc.sendConnectedOnConnect()
	}
}

func (tc *TelegramClient) loadNotifyDefaults(ctx context.Context) {
	if tc.metadata.IsBot || tc.isFrozen() {
		return
	}
	for _, scope := range []tg.InputNotifyPeerClass{&tg.InputNotifyUsers{}, &tg.InputNotifyChats{}, &tg.InputNotifyBroadcasts{}} {
		if tc.getNotifyDefaults(ctx, scope) == nil && tc.isFrozen() {
			return
		}
	}
}

func (tc *TelegramClient) onConnected(self *tg.User) {
	log := tc.userLogin.Log
	ctx := log.WithContext(tc.main.Bridge.BackgroundCtx)
	ghost, err := tc.main.Bridge.GetGhostByID(ctx, tc.userID)
	if err != nil {
		log.Err(err).Msg("Failed to get own ghost")
	} else if wrapped, err := tc.wrapUserInfo(ctx, self, ghost); err != nil {
		log.Err(err).Msg("Failed to wrap own user info")
	} else {
		ghost.UpdateInfo(ctx, wrapped)
	}

	tc.updateRemoteProfile(ctx, self, ghost)
	if tc.metadata.IsBot {
		tc.userLogin.BridgeState.Send(status.BridgeState{StateEvent: status.StateConnected})
		return
	}
	tc.triggerFreezeRefresh(true)
}

func (tc *TelegramClient) onTransfer(ctx context.Context, _ *telegram.Client, fn func(context.Context) error) error {
	tc.userLogin.Log.Trace().Msg("Doing DC auth transfer")
	tc.dcTransferLock.Lock()
	defer tc.dcTransferLock.Unlock()
	return fn(ctx)
}

func (tc *TelegramClient) onSession() {
	tc.userLogin.Log.Debug().Msg("Got session created event")
}

func (tc *TelegramClient) onAuthError(err error) {
	tc.sendBadCredentialsOrUnknownError(err)
	tc.metadata.ResetOnLogout()
	go func() {
		tc.Disconnect()
		if err := tc.userLogin.Save(context.Background()); err != nil {
			tc.main.Bridge.Log.Err(err).Msg("failed to save user login")
		}
	}()
}

func (tc *TelegramClient) Connect(ctx context.Context) {
	tc.mu.Lock()
	defer tc.mu.Unlock()

	log := zerolog.Ctx(ctx)
	if !tc.metadata.Session.HasAuthKey() {
		log.Warn().Msg("user does not have an auth key, sending bad credentials state")
		tc.sendBadCredentialsOrUnknownError(ErrNoAuthKey)
		return
	}

	tc.userLogin.BridgeState.Send(status.BridgeState{StateEvent: status.StateConnecting})

	log.Info().Msg("Connecting client")

	// Add a cancellation layer we can use for explicit Disconnect

	ctx, cancel := context.WithCancel(ctx)
	tc.clientCtx = ctx
	tc.clientCancel = cancel
	tc.frozenState.Store(nil)
	tc.freezeLastCheck.Store(0)
	tc.freezeErrLastCheck.Store(0)
	tc.clientDone.Clear()
	tc.clientInitialized.Clear()
	tc.resolver.reset()
	go tc.runInBackground(ctx)
}

func (tc *TelegramClient) runInBackground(ctx context.Context) {
	log := zerolog.Ctx(ctx)
	err := tc.client.Run(ctx, func(ctx context.Context) error {
		tc.notifyDefaultsLock.Lock()
		clear(tc.notifyDefaults)
		tc.notifyDefaultsRetryAt = time.Time{}
		tc.notifyDefaultsLock.Unlock()
		tc.loadNotifyDefaults(ctx)
		tc.clientInitialized.Set()
		if tc.reactionCapsStale.CompareAndSwap(true, false) {
			go tc.resendCapabilities(ctx)
		}
		// If takeout dialog sync is enabled, we assume it'll resume from a getTakeoutID call.
		// If not, resume dialog sync manually here.
		if !tc.isNewLogin && !tc.main.Config.Takeout.DialogSync && !tc.metadata.IsBot {
			go func() {
				if err := tc.syncChats(log.WithContext(tc.clientCtx), 0, false, false); err != nil {
					log.Err(err).Msg("Failed to resume chat sync")
				}
			}()
		}
		log.Info().Msg("Client running, starting updates")
		err := tc.updatesManager.Run(ctx, tc.client.API(), tc.telegramUserID, updates.AuthOptions{
			IsBot: tc.metadata.IsBot,
		})
		if err != nil && !errors.Is(err, ctx.Err()) {
			log.Warn().Err(err).AnErr("ctx_err", ctx.Err()).Msg("Update manager exited with error")
		} else {
			log.Info().AnErr("ctx_err", ctx.Err()).Msg("Update manager exited without error")
		}
		return err
	})
	tc.clientDone.Set()
	tc.clientInitialized.Set()
	if err != nil {
		log.Err(err).AnErr("ctx_err", ctx.Err()).Msg("Client exited with error")
		tc.sendBadCredentialsOrUnknownError(err)
	} else if ctx.Err() == nil {
		log.Warn().Msg("Client exited unexpectedly")
		tc.sendBadCredentialsOrUnknownError(fmt.Errorf("unexpectedly disconnected from Telegram"))
	} else {
		log.Debug().AnErr("ctx_err", ctx.Err()).Msg("Client exited without error")
	}
}

func (tc *TelegramClient) Disconnect() {
	tc.mu.Lock()
	defer tc.mu.Unlock()

	tc.userLogin.Log.Debug().Msg("Disconnecting client")

	if tc.clientCancel != nil {
		tc.clientCancel()
		tc.userLogin.Log.Debug().Msg("Waiting for client disconnection")
		<-tc.clientDone.GetChan()
	}

	tc.userLogin.Log.Info().Msg("Disconnect complete")
}

func (tc *TelegramClient) IsLoggedIn() bool {
	// TODO use less hacky check than context cancellation
	return tc != nil && tc.client != nil &&
		tc.clientInitialized.IsSet() && !tc.clientDone.IsSet() &&
		tc.metadata.Session.HasAuthKey()
}

func (tc *TelegramClient) GetUserID() networkid.UserID {
	if tc == nil {
		return ""
	}
	return tc.userID
}

func (tc *TelegramClient) LogoutRemote(ctx context.Context) {
	log := zerolog.Ctx(ctx).With().
		Str("action", "logout_remote").
		Int64("user_id", tc.telegramUserID).
		Logger()

	log.Info().Msg("Logging out and disconnecting")

	if tc.metadata.Session.HasAuthKey() {
		log.Info().Msg("User has an auth key, logging out")

		// logging out is best effort, we want to logout even if we can't call the endpoint
		ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
		defer cancel()

		var err error
		if tc.IsLoggedIn() {
			_, err = tc.client.API().AuthLogOut(ctx)
		} else {
			err = tc.logoutWithNewClient(ctx)
		}
		if err != nil {
			log.Err(err).Msg("failed to logout on Telegram")
		}
	}

	tc.Disconnect()

	log.Info().Msg("Deleting user state")

	err := tc.ScopedStore.DeleteUserState(ctx)
	if err != nil {
		log.Err(err).Msg("failed to delete user state")
	}

	err = tc.ScopedStore.DeleteChannelStateForUser(ctx)
	if err != nil {
		log.Err(err).Msg("failed to delete channel state for user")
	}

	err = tc.ScopedStore.DeleteAccessHashesForUser(ctx)
	if err != nil {
		log.Err(err).Msg("failed to delete access hashes for user")
	}

	log.Info().Msg("Logged out and deleted user state")
}

func (tc *TelegramClient) logoutWithNewClient(ctx context.Context) error {
	client := telegram.NewClient(tc.main.Config.APIID, tc.main.Config.APIHash, telegram.Options{
		CustomSessionStorage: &tc.metadata.Session,
		Logger:               zap.New(zerozap.NewWithLevels(*zerolog.Ctx(ctx), zapLevelMap)),
		Resolver:             tc.resolver,
		Device:               tc.main.deviceConfig(),
		NoUpdates:            true,
		DCList:               tc.main.Config.DCList(),
	})
	return client.Run(ctx, func(ctx context.Context) error {
		_, err := client.API().AuthLogOut(ctx)
		return err
	})
}

func (tc *TelegramClient) IsThisUser(ctx context.Context, userID networkid.UserID) bool {
	return userID == networkid.UserID(tc.userLogin.ID)
}

func (tc *TelegramClient) mySender() bridgev2.EventSender {
	return bridgev2.EventSender{
		IsFromMe:    true,
		SenderLogin: tc.loginID,
		Sender:      tc.userID,
	}
}

func (tc *TelegramClient) senderForUserID(userID int64) bridgev2.EventSender {
	return bridgev2.EventSender{
		IsFromMe:    userID == tc.telegramUserID,
		SenderLogin: ids.MakeUserLoginID(userID),
		Sender:      ids.MakeUserID(userID),
	}
}

func (tc *TelegramClient) FillBridgeState(state status.BridgeState) status.BridgeState {
	if state.Info == nil {
		state.Info = make(map[string]any)
	}
	state.Info["is_bot"] = tc.metadata.IsBot
	state.Info["login_method"] = tc.metadata.LoginMethod
	return state
}
