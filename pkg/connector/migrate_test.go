package connector

import (
	"context"
	"fmt"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/rs/zerolog"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.mau.fi/util/dbutil"
	"go.mau.fi/util/exsync"
	"maunium.net/go/mautrix"
	"maunium.net/go/mautrix/bridgev2"
	"maunium.net/go/mautrix/bridgev2/bridgeconfig"
	"maunium.net/go/mautrix/bridgev2/commands"
	"maunium.net/go/mautrix/bridgev2/database"
	_ "maunium.net/go/mautrix/bridgev2/matrix/mxmain"
	"maunium.net/go/mautrix/bridgev2/networkid"
	"maunium.net/go/mautrix/bridgev2/status"
	"maunium.net/go/mautrix/event"
	"maunium.net/go/mautrix/id"

	"go.mau.fi/mautrix-telegram/pkg/connector/ids"
	"go.mau.fi/mautrix-telegram/pkg/connector/store"
	"go.mau.fi/mautrix-telegram/pkg/connector/telegramfmt"
	"go.mau.fi/mautrix-telegram/pkg/gotd/bin"
	"go.mau.fi/mautrix-telegram/pkg/gotd/telegram"
	"go.mau.fi/mautrix-telegram/pkg/gotd/tg"
)

type fakeMatrix struct {
	bridgev2.MatrixConnector
	mu              sync.Mutex
	br              *bridgev2.Bridge
	bot             *fakeMatrixIntent
	createRoomDelay time.Duration
	createdRooms    []id.RoomID
	deletedRooms    []id.RoomID
	tombstonedRooms []id.RoomID
	sentMessages    map[id.RoomID][]*event.MessageEventContent
	members         map[id.RoomID]map[id.UserID]*event.MemberEventContent
	powerLevels     map[id.RoomID]*event.PowerLevelsEventContent
	nextEventNum    atomic.Int64
	nextRoomNum     atomic.Int64
	roomTopics      map[id.RoomID]string
}

func newFakeMatrix(createDelay time.Duration) *fakeMatrix {
	fm := &fakeMatrix{
		createRoomDelay: createDelay,
		sentMessages:    make(map[id.RoomID][]*event.MessageEventContent),
		members:         make(map[id.RoomID]map[id.UserID]*event.MemberEventContent),
		powerLevels:     make(map[id.RoomID]*event.PowerLevelsEventContent),
		roomTopics:      make(map[id.RoomID]string),
	}
	fm.bot = &fakeMatrixIntent{fm: fm, mxid: "@telegrambot:example.com"}
	return fm
}

func (fm *fakeMatrix) Init(br *bridgev2.Bridge)        { fm.br = br }
func (fm *fakeMatrix) Start(ctx context.Context) error { return nil }
func (fm *fakeMatrix) PreStop()                        {}
func (fm *fakeMatrix) Stop()                           {}
func (fm *fakeMatrix) BotIntent() bridgev2.MatrixAPI   { return fm.bot }
func (fm *fakeMatrix) ServerName() string              { return "example.com" }
func (fm *fakeMatrix) GetCapabilities() *bridgev2.MatrixCapabilities {
	return &bridgev2.MatrixCapabilities{AutoJoinInvites: true}
}
func (fm *fakeMatrix) SendBridgeStatus(ctx context.Context, state *status.BridgeState) error {
	return nil
}
func (fm *fakeMatrix) SendMessageStatus(ctx context.Context, st *bridgev2.MessageStatus, evt *bridgev2.MessageStatusEventInfo) {
}
func (fm *fakeMatrix) FormatGhostMXID(userID networkid.UserID) id.UserID {
	return id.UserID(fmt.Sprintf("@telegram_%s:example.com", userID))
}
func (fm *fakeMatrix) ParseGhostMXID(userID id.UserID) (networkid.UserID, bool) {
	var raw string
	if _, err := fmt.Sscanf(string(userID), "@telegram_%s", &raw); err == nil {
		return networkid.UserID(raw), true
	}
	return "", false
}
func (fm *fakeMatrix) GhostIntent(userID networkid.UserID) bridgev2.MatrixAPI {
	return &fakeMatrixIntent{fm: fm, mxid: fm.FormatGhostMXID(userID)}
}
func (fm *fakeMatrix) NewUserIntent(ctx context.Context, userID id.UserID, accessToken string) (bridgev2.MatrixAPI, string, error) {
	return &fakeMatrixIntent{fm: fm, mxid: userID, doublePuppet: true}, accessToken, nil
}
func (fm *fakeMatrix) GetPowerLevels(ctx context.Context, roomID id.RoomID) (*event.PowerLevelsEventContent, error) {
	fm.mu.Lock()
	defer fm.mu.Unlock()
	if pl, ok := fm.powerLevels[roomID]; ok {
		return pl.Clone(), nil
	}
	return &event.PowerLevelsEventContent{
		Users:  map[id.UserID]int{fm.bot.mxid: 9001},
		Events: map[string]int{},
	}, nil
}
func (fm *fakeMatrix) GetMembers(ctx context.Context, roomID id.RoomID) (map[id.UserID]*event.MemberEventContent, error) {
	fm.mu.Lock()
	defer fm.mu.Unlock()
	res := make(map[id.UserID]*event.MemberEventContent)
	for k, v := range fm.members[roomID] {
		cp := *v
		res[k] = &cp
	}
	return res, nil
}
func (fm *fakeMatrix) GetMemberInfo(ctx context.Context, roomID id.RoomID, userID id.UserID) (*event.MemberEventContent, error) {
	fm.mu.Lock()
	defer fm.mu.Unlock()
	if m, ok := fm.members[roomID][userID]; ok {
		cp := *m
		return &cp, nil
	}
	return nil, nil
}
func (fm *fakeMatrix) GenerateDeterministicRoomID(portalKey networkid.PortalKey) id.RoomID {
	return ""
}
func (fm *fakeMatrix) GenerateDeterministicEventID(roomID id.RoomID, portalKey networkid.PortalKey, messageID networkid.MessageID, partID networkid.PartID) id.EventID {
	return ""
}
func (fm *fakeMatrix) GenerateReactionEventID(roomID id.RoomID, targetMessage *database.Message, sender networkid.UserID, emojiID networkid.EmojiID) id.EventID {
	return ""
}

type fakeMatrixIntent struct {
	bridgev2.MatrixAPI
	fm           *fakeMatrix
	mxid         id.UserID
	doublePuppet bool
}

func (fi *fakeMatrixIntent) GetMXID() id.UserID   { return fi.mxid }
func (fi *fakeMatrixIntent) IsDoublePuppet() bool { return fi.doublePuppet }
func (fi *fakeMatrixIntent) SetDisplayName(ctx context.Context, name string) error {
	return nil
}
func (fi *fakeMatrixIntent) SetAvatarURL(ctx context.Context, avatarURL id.ContentURIString) error {
	return nil
}
func (fi *fakeMatrixIntent) SetExtraProfileMeta(ctx context.Context, data any) error { return nil }
func (fi *fakeMatrixIntent) SetProfile(ctx context.Context, data any) error          { return nil }
func (fi *fakeMatrixIntent) EnsureJoined(ctx context.Context, roomID id.RoomID, params ...bridgev2.EnsureJoinedParams) error {
	fi.fm.mu.Lock()
	defer fi.fm.mu.Unlock()
	if fi.fm.members[roomID] == nil {
		fi.fm.members[roomID] = make(map[id.UserID]*event.MemberEventContent)
	}
	fi.fm.members[roomID][fi.mxid] = &event.MemberEventContent{Membership: event.MembershipJoin}
	return nil
}
func (fi *fakeMatrixIntent) EnsureInvited(ctx context.Context, roomID id.RoomID, userID id.UserID) error {
	return nil
}
func (fi *fakeMatrixIntent) TagRoom(ctx context.Context, roomID id.RoomID, tag event.RoomTag, isTagged bool) error {
	return nil
}
func (fi *fakeMatrixIntent) MuteRoom(ctx context.Context, roomID id.RoomID, until time.Time) error {
	return nil
}
func (fi *fakeMatrixIntent) MarkRead(ctx context.Context, roomID id.RoomID, eventID id.EventID, ts time.Time) error {
	return nil
}
func (fi *fakeMatrixIntent) MarkUnread(ctx context.Context, roomID id.RoomID, unread bool) error {
	return nil
}
func (fi *fakeMatrixIntent) CreateRoom(ctx context.Context, req *mautrix.ReqCreateRoom) (id.RoomID, error) {
	if fi.fm.createRoomDelay > 0 {
		time.Sleep(fi.fm.createRoomDelay)
	}
	roomID := id.RoomID(fmt.Sprintf("!newroom%d:example.com", fi.fm.nextRoomNum.Add(1)))
	fi.fm.mu.Lock()
	defer fi.fm.mu.Unlock()
	fi.fm.createdRooms = append(fi.fm.createdRooms, roomID)
	members := map[id.UserID]*event.MemberEventContent{
		fi.fm.bot.mxid: {Membership: event.MembershipJoin},
	}
	for _, u := range req.Invite {
		members[u] = &event.MemberEventContent{Membership: event.MembershipJoin}
	}
	for _, u := range req.BeeperInitialMembers {
		members[u] = &event.MemberEventContent{Membership: event.MembershipJoin}
	}
	fi.fm.members[roomID] = members
	if req.PowerLevelOverride != nil {
		fi.fm.powerLevels[roomID] = req.PowerLevelOverride
	}
	for _, st := range req.InitialState {
		if st.Type == event.StateTopic {
			if tc, ok := st.Content.Parsed.(*event.TopicEventContent); ok {
				fi.fm.roomTopics[roomID] = tc.Topic
			}
		}
	}
	return roomID, nil
}
func (fi *fakeMatrixIntent) DeleteRoom(ctx context.Context, roomID id.RoomID, puppetsOnly bool) error {
	fi.fm.mu.Lock()
	defer fi.fm.mu.Unlock()
	fi.fm.deletedRooms = append(fi.fm.deletedRooms, roomID)
	return nil
}
func (fi *fakeMatrixIntent) SendState(ctx context.Context, roomID id.RoomID, eventType event.Type, stateKey string, content *event.Content, ts time.Time) (*mautrix.RespSendEvent, error) {
	evID := id.EventID(fmt.Sprintf("$ev%d", fi.fm.nextEventNum.Add(1)))
	fi.fm.mu.Lock()
	defer fi.fm.mu.Unlock()
	switch eventType {
	case event.StateTombstone:
		fi.fm.tombstonedRooms = append(fi.fm.tombstonedRooms, roomID)
	case event.StateMember:
		if fi.fm.members[roomID] == nil {
			fi.fm.members[roomID] = make(map[id.UserID]*event.MemberEventContent)
		}
		if mc, ok := content.Parsed.(*event.MemberEventContent); ok {
			cp := *mc
			fi.fm.members[roomID][id.UserID(stateKey)] = &cp
		}
	case event.StatePowerLevels:
		if pl, ok := content.Parsed.(*event.PowerLevelsEventContent); ok {
			fi.fm.powerLevels[roomID] = pl
		}
	case event.StateTopic:
		if tc, ok := content.Parsed.(*event.TopicEventContent); ok {
			fi.fm.roomTopics[roomID] = tc.Topic
		}
	}
	return &mautrix.RespSendEvent{EventID: evID}, nil
}
func (fi *fakeMatrixIntent) SendMessage(ctx context.Context, roomID id.RoomID, eventType event.Type, content *event.Content, extra *bridgev2.MatrixSendExtra) (*mautrix.RespSendEvent, error) {
	evID := id.EventID(fmt.Sprintf("$ev%d", fi.fm.nextEventNum.Add(1)))
	fi.fm.mu.Lock()
	defer fi.fm.mu.Unlock()
	if mc, ok := content.Parsed.(*event.MessageEventContent); ok {
		cp := *mc
		fi.fm.sentMessages[roomID] = append(fi.fm.sentMessages[roomID], &cp)
	}
	return &mautrix.RespSendEvent{EventID: evID}, nil
}

type migrateTestEnv struct {
	ctx        context.Context
	cancel     context.CancelFunc
	br         *bridgev2.Bridge
	tc         *TelegramClient
	fm         *fakeMatrix
	oldChatID  int64
	newChanID  int64
	accessHash int64
	selfUserID int64
	oldRoomID  id.RoomID

	fullChannelCalls atomic.Int64
}

func newTestMegagroup(id, accessHash int64, title string) *tg.Channel {
	ch := &tg.Channel{
		ID:         id,
		AccessHash: accessHash,
		Title:      title,
		Photo:      &tg.ChatPhotoEmpty{},
	}
	ch.SetMegagroup(true)
	return ch
}

func setupMigrateTestEnv(t *testing.T, createRoomDelay time.Duration, apiHandler func(ctx context.Context, input bin.Encoder, output bin.Decoder) error) *migrateTestEnv {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())

	rawDB, err := dbutil.NewWithDialect(":memory:?_foreign_keys=on", "sqlite3")
	require.NoError(t, err)
	rawDB.RawDB.SetMaxOpenConns(1)

	log := zerolog.Nop()
	fm := newFakeMatrix(createRoomDelay)
	conn := &TelegramConnector{
		Config: TelegramConfig{
			MemberList: MemberListConfig{MaxInitialSync: 20},
		},
	}
	cfg := &bridgeconfig.BridgeConfig{
		CommandPrefix:     "!tg",
		PortalEventBuffer: 64,
		SplitPortals:      true,
	}
	br := bridgev2.NewBridge("telegram", rawDB, log, cfg, fm, conn, func(br *bridgev2.Bridge) bridgev2.CommandProcessor {
		return commands.NewProcessor(br)
	})
	br.BackgroundCtx = ctx

	require.NoError(t, br.DB.Upgrade(ctx))
	conn.Store = store.NewStore(rawDB, dbutil.ZeroLogger(log))
	require.NoError(t, conn.Store.Upgrade(ctx))

	selfUserID := int64(527931722)
	oldChatID := int64(5109854626)
	newChanID := int64(5994970362)
	accessHash := int64(1234567890)

	user, err := br.GetUserByMXID(ctx, "@aspiers:example.com")
	require.NoError(t, err)

	loginID := ids.MakeUserLoginID(selfUserID)
	ul, err := user.NewLogin(ctx, &database.UserLogin{
		ID:         loginID,
		RemoteName: "Adam",
		Metadata:   &UserLoginMetadata{},
	}, nil)
	require.NoError(t, err)

	env := &migrateTestEnv{
		ctx:        ctx,
		cancel:     cancel,
		br:         br,
		fm:         fm,
		oldChatID:  oldChatID,
		newChanID:  newChanID,
		accessHash: accessHash,
		selfUserID: selfUserID,
		oldRoomID:  "!oldroom:example.com",
	}

	mw := telegram.MiddlewareFunc(func(next tg.Invoker) telegram.InvokeFunc {
		return func(ctx context.Context, input bin.Encoder, output bin.Decoder) error {
			if _, ok := input.(*tg.ChannelsGetFullChannelRequest); ok {
				env.fullChannelCalls.Add(1)
			}
			return apiHandler(ctx, input, output)
		}
	})
	tgClient := telegram.NewClient(1, "hash", telegram.Options{
		NoUpdates:   true,
		Middlewares: []telegram.Middleware{mw},
	})

	clientDone := exsync.NewEvent()
	clientInitialized := exsync.NewEvent()
	clientInitialized.Set()

	tc := &TelegramClient{
		main:                      conn,
		ScopedStore:               conn.Store.GetScopedStore(selfUserID),
		telegramUserID:            selfUserID,
		loginID:                   loginID,
		userID:                    ids.MakeUserID(selfUserID),
		userLogin:                 ul,
		metadata:                  ul.Metadata.(*UserLoginMetadata),
		client:                    tgClient,
		clientCtx:                 ctx,
		clientDone:                clientDone,
		clientInitialized:         clientInitialized,
		availableReactionsFetched: time.Now(),
		recentMessageRooms:        exsync.NewRingBuffer[networkid.MessageID, networkid.PortalKey](100),
		pendingWebPages:           exsync.NewRingBuffer[networkid.MessageID, *tg.Message](100),
		chatMigrateSender:         exsync.NewMap[int64, bridgev2.EventSender](),
		notifyDefaults:            make(map[uint32]*tg.PeerNotifySettings),
		telegramFmtParams:         &telegramfmt.FormatParams{},
	}
	ul.Client = tc
	env.tc = tc

	require.NoError(t, tc.ScopedStore.SetAccessHash(ctx, ids.PeerTypeChannel, newChanID, accessHash))
	_, err = br.GetGhostByID(ctx, ids.MakeUserID(5060319436))
	require.NoError(t, err)

	// Seed existing pre-migration basic group portal with 5 members and 5 messages.
	oldKey := tc.makePortalKeyFromID(ids.PeerTypeChat, oldChatID, 0)
	oldPortal, err := br.GetPortalByKey(ctx, oldKey)
	require.NoError(t, err)
	oldPortal.MXID = env.oldRoomID
	oldPortal.Name = "Detof <> Toucan"
	oldPortal.NameSet = true
	require.NoError(t, oldPortal.Save(ctx))
	// Re-fetch to populate portalsByMXID cache cleanly.
	oldPortal, err = br.GetPortalByMXID(ctx, env.oldRoomID)
	require.NoError(t, err)
	require.NotNil(t, oldPortal)

	fm.members[env.oldRoomID] = map[id.UserID]*event.MemberEventContent{
		fm.bot.mxid:                        {Membership: event.MembershipJoin},
		"@aspiers:example.com":             {Membership: event.MembershipJoin},
		"@telegram_5060319436:example.com": {Membership: event.MembershipJoin},
		"@telegram_6024021696:example.com": {Membership: event.MembershipJoin},
		"@telegram_341291385:example.com":  {Membership: event.MembershipJoin},
		"@telegram_5132476736:example.com": {Membership: event.MembershipJoin},
	}
	for i := 1; i <= 5; i++ {
		require.NoError(t, br.DB.Message.Insert(ctx, &database.Message{
			ID:        ids.MakeMessageID(int64(0), i),
			Room:      oldKey,
			SenderID:  ids.MakeUserID(5060319436),
			MXID:      id.EventID(fmt.Sprintf("$premsg%d", i)),
			Timestamp: time.Now().Add(-time.Duration(10-i) * time.Minute),
			Metadata:  &MessageMetadata{},
		}))
	}

	t.Cleanup(func() {
		cancel()
		_ = rawDB.Close()
	})
	return env
}

func encodeResp(t *testing.T, resp bin.Encoder, output bin.Decoder) error {
	t.Helper()
	var buf bin.Buffer
	if err := resp.Encode(&buf); err != nil {
		return err
	}
	return output.Decode(&buf)
}

func defaultMigratedAPIHandler(t *testing.T, oldChatID, newChanID, accessHash, selfUserID int64) func(context.Context, bin.Encoder, bin.Decoder) error {
	return func(ctx context.Context, input bin.Encoder, output bin.Decoder) error {
		switch req := input.(type) {
		case *tg.ChannelsGetFullChannelRequest:
			ch := newTestMegagroup(newChanID, accessHash, "Detof <> Toucan")
			oldChat := &tg.Chat{
				ID:          oldChatID,
				Title:       "Detof <> Toucan",
				Photo:       &tg.ChatPhotoEmpty{},
				Deactivated: true,
			}
			oldChat.SetMigratedTo(&tg.InputChannel{ChannelID: newChanID, AccessHash: accessHash})
			full := &tg.ChannelFull{
				ID:        newChanID,
				ChatPhoto: &tg.PhotoEmpty{},
			}
			full.SetCanViewParticipants(true)
			full.SetParticipantsCount(5)
			full.SetMigratedFromChatID(oldChatID)
			full.SetMigratedFromMaxID(6)
			return encodeResp(t, &tg.MessagesChatFull{
				FullChat: full,
				Chats:    []tg.ChatClass{ch, oldChat},
			}, output)
		case *tg.ChannelsGetParticipantsRequest:
			switch req.Filter.(type) {
			case *tg.ChannelParticipantsRecent:
				// Exact PLAT-42680 condition: Telegram only returns 3 of the 5 members right after migration.
				return encodeResp(t, &tg.ChannelsChannelParticipants{
					Count: 3,
					Participants: []tg.ChannelParticipantClass{
						&tg.ChannelParticipantCreator{UserID: 5060319436},
						&tg.ChannelParticipantAdmin{UserID: selfUserID, AdminRights: tg.ChatAdminRights{InviteUsers: true}},
						&tg.ChannelParticipant{UserID: 6024021696},
					},
				}, output)
			case *tg.ChannelParticipantsAdmins:
				return encodeResp(t, &tg.ChannelsChannelParticipants{
					Count: 2,
					Participants: []tg.ChannelParticipantClass{
						&tg.ChannelParticipantCreator{UserID: 5060319436},
						&tg.ChannelParticipantAdmin{UserID: selfUserID, AdminRights: tg.ChatAdminRights{InviteUsers: true}},
					},
				}, output)
			}
		case *tg.AccountGetNotifySettingsRequest:
			return encodeResp(t, &tg.PeerNotifySettings{}, output)
		case *tg.MessagesGetHistoryRequest:
			return encodeResp(t, &tg.MessagesChannelMessages{}, output)
		}
		return fmt.Errorf("unexpected Telegram RPC in test: %T", input)
	}
}

func waitForCondition(t *testing.T, timeout time.Duration, fn func() bool, desc string) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if fn() {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for %s", desc)
}

func assertMigrationPreservedRoom(t *testing.T, env *migrateTestEnv) {
	t.Helper()
	newKey := env.tc.makePortalKeyFromID(ids.PeerTypeChannel, env.newChanID, 0)
	portal, err := env.br.GetExistingPortalByKey(env.ctx, newKey)
	require.NoError(t, err)
	require.NotNil(t, portal, "migrated channel portal must exist")
	assert.Equal(t, env.oldRoomID, portal.MXID, "pre-migration Matrix room must be preserved")

	env.fm.mu.Lock()
	created := append([]id.RoomID(nil), env.fm.createdRooms...)
	deleted := append([]id.RoomID(nil), env.fm.deletedRooms...)
	tombstoned := append([]id.RoomID(nil), env.fm.tombstonedRooms...)
	members := make(map[id.UserID]event.Membership, len(env.fm.members[env.oldRoomID]))
	for u, m := range env.fm.members[env.oldRoomID] {
		members[u] = m.Membership
	}
	env.fm.mu.Unlock()

	assert.Empty(t, created, "must not create a duplicate Matrix room during migration")
	assert.Empty(t, deleted, "must not delete pre-migration Matrix room")
	assert.Empty(t, tombstoned, "must not tombstone pre-migration Matrix room")

	// All 5 original members must remain joined.
	for _, expected := range []id.UserID{
		"@aspiers:example.com",
		"@telegram_5060319436:example.com",
		"@telegram_6024021696:example.com",
		"@telegram_341291385:example.com",
		"@telegram_5132476736:example.com",
	} {
		assert.Equal(t, event.MembershipJoin, members[expected], "member %s must remain joined", expected)
	}

	// All 5 pre-migration messages must still exist on the migrated portal with migrated: prefix.
	var count int
	err = env.br.DB.QueryRow(env.ctx, "SELECT COUNT(*) FROM message WHERE room_id=? AND id LIKE 'migrated:%'", string(newKey.ID)).Scan(&count)
	require.NoError(t, err)
	assert.Equal(t, 5, count, "all 5 pre-migration messages must be preserved and namespaced")
}

// Reproduces the exact PLAT-42680 race: UpdateChannel arrives ~50ms BEFORE MessageActionChatMigrateTo,
// without Chat{MigratedTo} in entities, while CreateRoom takes 100ms.
func TestSupergroupMigration_UpdateChannelBeforeMigrateTo(t *testing.T) {
	var env *migrateTestEnv
	env = setupMigrateTestEnv(t, 100*time.Millisecond, func(ctx context.Context, input bin.Encoder, output bin.Decoder) error {
		return defaultMigratedAPIHandler(t, env.oldChatID, env.newChanID, env.accessHash, env.selfUserID)(ctx, input, output)
	})

	ch := newTestMegagroup(env.newChanID, env.accessHash, "Detof <> Toucan")
	// Packet 1: UpdateChannel arrives BEFORE MessageActionChatMigrateTo, with ONLY Channel in entities.
	err := env.tc.onUpdateChannel(env.ctx, tg.Entities{
		Channels: map[int64]*tg.Channel{env.newChanID: ch},
	}, &tg.UpdateChannel{ChannelID: env.newChanID})
	require.NoError(t, err)

	// Exact PLAT-42680 gap (~50ms) so any unguarded UpdateChannel CreateRoom is already in flight.
	time.Sleep(50 * time.Millisecond)

	// Packet 2: MessageActionChatMigrateTo + MessageActionChannelMigrateFrom + post-migration msg #2.
	migrateToMsg := &tg.MessageService{
		ID:     6,
		PeerID: &tg.PeerChat{ChatID: env.oldChatID},
		Date:   int(time.Now().Unix()),
		Action: &tg.MessageActionChatMigrateTo{ChannelID: env.newChanID},
	}
	migrateToMsg.SetFromID(&tg.PeerUser{UserID: 5060319436})
	require.NoError(t, env.tc.onUpdateNewMessage(env.ctx, tg.Entities{}, &tg.UpdateNewMessage{Message: migrateToMsg}))
	require.NoError(t, env.tc.onUpdateNewMessage(env.ctx, tg.Entities{}, &tg.UpdateNewChannelMessage{
		Message: &tg.MessageService{
			ID:     1,
			PeerID: &tg.PeerChannel{ChannelID: env.newChanID},
			Date:   int(time.Now().Unix()),
			Action: &tg.MessageActionChannelMigrateFrom{Title: "Detof <> Toucan", ChatID: env.oldChatID},
		},
	}))
	postMsg := &tg.Message{
		ID:      2,
		PeerID:  &tg.PeerChannel{ChannelID: env.newChanID},
		Date:    int(time.Now().Unix()),
		Message: "Post-migration hello",
	}
	postMsg.SetFromID(&tg.PeerUser{UserID: 5060319436})
	require.NoError(t, env.tc.onUpdateNewMessage(env.ctx, tg.Entities{
		Channels: map[int64]*tg.Channel{env.newChanID: ch},
	}, &tg.UpdateNewChannelMessage{Message: postMsg}))

	waitForCondition(t, 2*time.Second, func() bool {
		env.fm.mu.Lock()
		defer env.fm.mu.Unlock()
		for _, m := range env.fm.sentMessages[env.oldRoomID] {
			if m.Body == "Post-migration hello" {
				return true
			}
		}
		return len(env.fm.deletedRooms) > 0
	}, "post-migration message or room deletion")

	// Give any async tombstone goroutine a moment if the bug occurred.
	time.Sleep(50 * time.Millisecond)
	assertMigrationPreservedRoom(t, env)
}

func TestSupergroupMigration_ChannelMessageBeforeMigrateTo(t *testing.T) {
	var env *migrateTestEnv
	env = setupMigrateTestEnv(t, 100*time.Millisecond, func(ctx context.Context, input bin.Encoder, output bin.Decoder) error {
		return defaultMigratedAPIHandler(t, env.oldChatID, env.newChanID, env.accessHash, env.selfUserID)(ctx, input, output)
	})

	ch := newTestMegagroup(env.newChanID, env.accessHash, "Detof <> Toucan")
	earlyMsg := &tg.Message{
		ID:      2,
		PeerID:  &tg.PeerChannel{ChannelID: env.newChanID},
		Date:    int(time.Now().Unix()),
		Message: "Early channel message",
	}
	earlyMsg.SetFromID(&tg.PeerUser{UserID: 5060319436})
	require.NoError(t, env.tc.onUpdateNewMessage(env.ctx, tg.Entities{
		Channels: map[int64]*tg.Channel{env.newChanID: ch},
	}, &tg.UpdateNewChannelMessage{Message: earlyMsg}))

	time.Sleep(50 * time.Millisecond)
	migrateToMsg := &tg.MessageService{
		ID:     6,
		PeerID: &tg.PeerChat{ChatID: env.oldChatID},
		Date:   int(time.Now().Unix()),
		Action: &tg.MessageActionChatMigrateTo{ChannelID: env.newChanID},
	}
	migrateToMsg.SetFromID(&tg.PeerUser{UserID: 5060319436})
	require.NoError(t, env.tc.onUpdateNewMessage(env.ctx, tg.Entities{}, &tg.UpdateNewMessage{Message: migrateToMsg}))

	waitForCondition(t, 2*time.Second, func() bool {
		env.fm.mu.Lock()
		defer env.fm.mu.Unlock()
		for _, m := range env.fm.sentMessages[env.oldRoomID] {
			if m.Body == "Early channel message" {
				return true
			}
		}
		return len(env.fm.deletedRooms) > 0
	}, "early channel message")

	time.Sleep(50 * time.Millisecond)
	assertMigrationPreservedRoom(t, env)
}

func TestSupergroupMigration_EntitiesBeforeUpdateChannel(t *testing.T) {
	var env *migrateTestEnv
	env = setupMigrateTestEnv(t, 100*time.Millisecond, func(ctx context.Context, input bin.Encoder, output bin.Decoder) error {
		return defaultMigratedAPIHandler(t, env.oldChatID, env.newChanID, env.accessHash, env.selfUserID)(ctx, input, output)
	})

	ch := newTestMegagroup(env.newChanID, env.accessHash, "Detof <> Toucan")
	oldChat := &tg.Chat{
		ID:          env.oldChatID,
		Title:       "Detof <> Toucan",
		Photo:       &tg.ChatPhotoEmpty{},
		Deactivated: true,
	}
	oldChat.SetMigratedTo(&tg.InputChannel{ChannelID: env.newChanID, AccessHash: env.accessHash})

	require.NoError(t, env.tc.onEntities(env.ctx, nil, []tg.ChatClass{oldChat, ch}))
	require.NoError(t, env.tc.onUpdateChannel(env.ctx, tg.Entities{
		Channels: map[int64]*tg.Channel{env.newChanID: ch},
	}, &tg.UpdateChannel{ChannelID: env.newChanID}))

	time.Sleep(50 * time.Millisecond)
	assertMigrationPreservedRoom(t, env)
	assert.Equal(t, int64(1), env.fullChannelCalls.Load(), "should fetch full channel only once via migrateChat")
}

func TestSupergroupMigration_DialogSyncChannelWithoutChat(t *testing.T) {
	var env *migrateTestEnv
	env = setupMigrateTestEnv(t, 100*time.Millisecond, func(ctx context.Context, input bin.Encoder, output bin.Decoder) error {
		return defaultMigratedAPIHandler(t, env.oldChatID, env.newChanID, env.accessHash, env.selfUserID)(ctx, input, output)
	})

	ch := newTestMegagroup(env.newChanID, env.accessHash, "Detof <> Toucan")
	msg := &tg.Message{ID: 2, PeerID: &tg.PeerChannel{ChannelID: env.newChanID}, Date: int(time.Now().Unix()), Message: "hello"}
	dialogs := &tg.MessagesDialogs{
		Dialogs:  []tg.DialogClass{&tg.Dialog{Peer: &tg.PeerChannel{ChannelID: env.newChanID}, TopMessage: 2}},
		Chats:    []tg.ChatClass{ch},
		Messages: []tg.MessageClass{msg},
	}
	require.NoError(t, env.tc.handleDialogs(env.ctx, dialogs.Dialogs, dialogs, -1, false))
	time.Sleep(150 * time.Millisecond)
	assertMigrationPreservedRoom(t, env)
}

func TestSupergroupMigration_NewNonMigratedHiddenParticipants(t *testing.T) {
	brandNewChanID := int64(777777777)
	brandNewHash := int64(987654321)
	var recentCalled atomic.Bool

	env := setupMigrateTestEnv(t, 0, func(ctx context.Context, input bin.Encoder, output bin.Decoder) error {
		switch req := input.(type) {
		case *tg.ChannelsGetFullChannelRequest:
			ch := newTestMegagroup(brandNewChanID, brandNewHash, "Private Supergroup")
			full := &tg.ChannelFull{
				ID:        brandNewChanID,
				About:     "Hidden members welcome",
				ChatPhoto: &tg.PhotoEmpty{},
			}
			full.SetParticipantsHidden(true)
			return encodeResp(t, &tg.MessagesChatFull{
				FullChat: full,
				Chats:    []tg.ChatClass{ch},
			}, output)
		case *tg.ChannelsGetParticipantsRequest:
			switch req.Filter.(type) {
			case *tg.ChannelParticipantsRecent:
				recentCalled.Store(true)
				return fmt.Errorf("CHAT_ADMIN_REQUIRED")
			case *tg.ChannelParticipantsAdmins:
				return encodeResp(t, &tg.ChannelsChannelParticipants{
					Count: 1,
					Participants: []tg.ChannelParticipantClass{
						&tg.ChannelParticipantCreator{UserID: 5060319436},
					},
				}, output)
			}
		case *tg.AccountGetNotifySettingsRequest:
			return encodeResp(t, &tg.PeerNotifySettings{}, output)
		}
		return fmt.Errorf("unexpected RPC: %T", input)
	})

	ch := newTestMegagroup(brandNewChanID, brandNewHash, "Private Supergroup")
	require.NoError(t, env.tc.onUpdateChannel(env.ctx, tg.Entities{
		Channels: map[int64]*tg.Channel{brandNewChanID: ch},
	}, &tg.UpdateChannel{ChannelID: brandNewChanID}))

	waitForCondition(t, 2*time.Second, func() bool {
		env.fm.mu.Lock()
		defer env.fm.mu.Unlock()
		return len(env.fm.createdRooms) == 1
	}, "brand-new supergroup room creation")

	assert.False(t, recentCalled.Load(), "must respect ChannelFull.ParticipantsHidden and skip ChannelParticipantsRecent")
	env.fm.mu.Lock()
	newRoom := env.fm.createdRooms[0]
	topic := env.fm.roomTopics[newRoom]
	env.fm.mu.Unlock()
	assert.Equal(t, "Hidden members welcome", topic)
}

func TestSupergroupMigration_DialogSyncChannelBeforeChatInSameBatch(t *testing.T) {
	var env *migrateTestEnv
	env = setupMigrateTestEnv(t, 100*time.Millisecond, func(ctx context.Context, input bin.Encoder, output bin.Decoder) error {
		return defaultMigratedAPIHandler(t, env.oldChatID, env.newChanID, env.accessHash, env.selfUserID)(ctx, input, output)
	})

	ch := newTestMegagroup(env.newChanID, env.accessHash, "Detof <> Toucan")
	oldChat := &tg.Chat{
		ID:          env.oldChatID,
		Title:       "Detof <> Toucan",
		Photo:       &tg.ChatPhotoEmpty{},
		Deactivated: true,
	}
	oldChat.SetMigratedTo(&tg.InputChannel{ChannelID: env.newChanID, AccessHash: env.accessHash})
	msg := &tg.Message{ID: 2, PeerID: &tg.PeerChannel{ChannelID: env.newChanID}, Date: int(time.Now().Unix()), Message: "hello"}
	dialogs := &tg.MessagesDialogs{
		Dialogs: []tg.DialogClass{
			&tg.Dialog{Peer: &tg.PeerChannel{ChannelID: env.newChanID}, TopMessage: 2},
			&tg.Dialog{Peer: &tg.PeerChat{ChatID: env.oldChatID}, TopMessage: 6},
		},
		Chats:    []tg.ChatClass{ch, oldChat},
		Messages: []tg.MessageClass{msg},
	}
	require.NoError(t, env.tc.handleDialogs(env.ctx, dialogs.Dialogs, dialogs, -1, true))
	time.Sleep(150 * time.Millisecond)
	assertMigrationPreservedRoom(t, env)
}

func TestSupergroupMigration_ConcurrentUpdateChannelAndMigrateTo(t *testing.T) {
	var env *migrateTestEnv
	env = setupMigrateTestEnv(t, 100*time.Millisecond, func(ctx context.Context, input bin.Encoder, output bin.Decoder) error {
		return defaultMigratedAPIHandler(t, env.oldChatID, env.newChanID, env.accessHash, env.selfUserID)(ctx, input, output)
	})

	ch := newTestMegagroup(env.newChanID, env.accessHash, "Detof <> Toucan")
	migrateToMsg := &tg.MessageService{
		ID:     6,
		PeerID: &tg.PeerChat{ChatID: env.oldChatID},
		Date:   int(time.Now().Unix()),
		Action: &tg.MessageActionChatMigrateTo{ChannelID: env.newChanID},
	}
	migrateToMsg.SetFromID(&tg.PeerUser{UserID: 5060319436})

	var wg sync.WaitGroup
	wg.Add(2)
	go func() {
		defer wg.Done()
		assert.NoError(t, env.tc.onUpdateChannel(env.ctx, tg.Entities{
			Channels: map[int64]*tg.Channel{env.newChanID: ch},
		}, &tg.UpdateChannel{ChannelID: env.newChanID}))
	}()
	go func() {
		defer wg.Done()
		assert.NoError(t, env.tc.onUpdateNewMessage(env.ctx, tg.Entities{}, &tg.UpdateNewMessage{Message: migrateToMsg}))
	}()
	wg.Wait()
	time.Sleep(150 * time.Millisecond)
	assertMigrationPreservedRoom(t, env)
}

func TestSupergroupMigration_EntitiesWithTrailingPeerChatMessages(t *testing.T) {
	var env *migrateTestEnv
	env = setupMigrateTestEnv(t, 100*time.Millisecond, func(ctx context.Context, input bin.Encoder, output bin.Decoder) error {
		return defaultMigratedAPIHandler(t, env.oldChatID, env.newChanID, env.accessHash, env.selfUserID)(ctx, input, output)
	})

	ch := newTestMegagroup(env.newChanID, env.accessHash, "Detof <> Toucan")
	oldChat := &tg.Chat{
		ID:          env.oldChatID,
		Title:       "Detof <> Toucan",
		Photo:       &tg.ChatPhotoEmpty{},
		Deactivated: true,
	}
	oldChat.SetMigratedTo(&tg.InputChannel{ChannelID: env.newChanID, AccessHash: env.accessHash})

	// gotd runs OnEntities before dispatching the batch's updates (e.g. getDifference after downtime).
	require.NoError(t, env.tc.onEntities(env.ctx, nil, []tg.ChatClass{oldChat, ch}))

	ents := tg.Entities{
		Chats:    map[int64]*tg.Chat{env.oldChatID: oldChat},
		Channels: map[int64]*tg.Channel{env.newChanID: ch},
	}

	// Trailing pre-migration PeerChat messages from the same batch, plus a duplicate delivery of msg #6.
	for _, spec := range []struct {
		id   int
		body string
	}{
		{6, "Last basic-group message 1"},
		{6, "Last basic-group message 1"},
		{7, "Last basic-group message 2"},
	} {
		msg := &tg.Message{
			ID:      spec.id,
			PeerID:  &tg.PeerChat{ChatID: env.oldChatID},
			Date:    int(time.Now().Unix()),
			Message: spec.body,
		}
		msg.SetFromID(&tg.PeerUser{UserID: 5060319436})
		require.NoError(t, env.tc.onUpdateNewMessage(env.ctx, ents, &tg.UpdateNewMessage{Message: msg}))
	}

	migrateToMsg := &tg.MessageService{
		ID:     8,
		PeerID: &tg.PeerChat{ChatID: env.oldChatID},
		Date:   int(time.Now().Unix()),
		Action: &tg.MessageActionChatMigrateTo{ChannelID: env.newChanID},
	}
	migrateToMsg.SetFromID(&tg.PeerUser{UserID: 5060319436})
	require.NoError(t, env.tc.onUpdateNewMessage(env.ctx, ents, &tg.UpdateNewMessage{Message: migrateToMsg}))

	waitForCondition(t, 2*time.Second, func() bool {
		env.fm.mu.Lock()
		defer env.fm.mu.Unlock()
		for _, m := range env.fm.sentMessages[env.oldRoomID] {
			if m.Body == "Last basic-group message 2" {
				return true
			}
		}
		return len(env.fm.createdRooms) > 0
	}, "trailing pre-migration messages in preserved room")

	time.Sleep(50 * time.Millisecond)

	env.fm.mu.Lock()
	var bodies []string
	for _, m := range env.fm.sentMessages[env.oldRoomID] {
		bodies = append(bodies, m.Body)
	}
	created := append([]id.RoomID(nil), env.fm.createdRooms...)
	deleted := append([]id.RoomID(nil), env.fm.deletedRooms...)
	env.fm.mu.Unlock()

	assert.Empty(t, created, "trailing PeerChat messages must not create a duplicate basic-group room")
	assert.Empty(t, deleted, "must not delete preserved room")
	assert.Equal(t, []string{"Last basic-group message 1", "Last basic-group message 2"}, bodies, "trailing messages must be bridged once into the preserved room")

	newKey := env.tc.makePortalKeyFromID(ids.PeerTypeChannel, env.newChanID, 0)
	var count int
	err := env.br.DB.QueryRow(env.ctx, "SELECT COUNT(*) FROM message WHERE room_id=? AND id LIKE 'migrated:%'", string(newKey.ID)).Scan(&count)
	require.NoError(t, err)
	assert.Equal(t, 7, count, "all 5 earlier + 2 trailing pre-migration messages must be namespaced on the migrated portal")
}
