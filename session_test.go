package main

// Tests for the code that runs while a user is logged in (a token is stored) but has no Discord
// session: before the startup connect assigns one, and after Disconnect. Each guarded path gets a
// test without a session and one with a session, so a guard that refuses everything fails too.

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/bwmarrin/discordgo"
	"github.com/gorilla/mux"
	"github.com/rs/zerolog"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.mau.fi/util/dbutil"
	"gopkg.in/yaml.v3"
	"maunium.net/go/maulogger/v2/maulogadapt"

	"maunium.net/go/mautrix/appservice"
	"maunium.net/go/mautrix/bridge"
	"maunium.net/go/mautrix/bridge/bridgeconfig"
	"maunium.net/go/mautrix/bridge/commands"
	"maunium.net/go/mautrix/event"
	"maunium.net/go/mautrix/id"

	"go.mau.fi/mautrix-discord/config"
	"go.mau.fi/mautrix-discord/database"
)

const (
	testGuildID      = "111111111111111111"
	testChannelID    = "222222222222222222"
	testDiscordID    = "333333333333333333"
	testMessageID    = "444444444444444444"
	testThreadID     = "555555555555555555"
	testNewChannelID = "666666666666666666"
	testUserMXID     = id.UserID("@alice:example.com")
	testPortalRoom   = id.RoomID("!portal:example.com")
	testManageRoom   = id.RoomID("!management:example.com")
	testTargetEvent  = id.EventID("$target")
	testThreadRoot   = id.EventID("$threadroot")

	notConnectedText = "not connected to Discord; try again once connected"
)

// sentEvent is one event the bridge sent through homeserverStub.
type sentEvent struct {
	Type    string
	RoomID  id.RoomID
	Content map[string]any
}

// homeserverStub answers every client-server API request with success and records the events
// the bridge sends.
type homeserverStub struct {
	srv    *httptest.Server
	mu     sync.Mutex
	events []sentEvent
}

func newHomeserverStub(t *testing.T) *homeserverStub {
	hs := &homeserverStub{}
	hs.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// PUT /_matrix/client/v3/rooms/{roomID}/send/{eventType}/{txnID}
		parts := strings.Split(r.URL.Path, "/")
		if r.Method == http.MethodPut && len(parts) == 9 && parts[4] == "rooms" && parts[6] == "send" {
			var content map[string]any
			_ = json.NewDecoder(r.Body).Decode(&content)
			hs.mu.Lock()
			hs.events = append(hs.events, sentEvent{Type: parts[7], RoomID: id.RoomID(parts[5]), Content: content})
			hs.mu.Unlock()
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"event_id":"$stub","room_id":"!stub:example.com"}`))
	}))
	t.Cleanup(hs.srv.Close)
	return hs
}

func (hs *homeserverStub) sent() []sentEvent {
	hs.mu.Lock()
	defer hs.mu.Unlock()
	return append([]sentEvent(nil), hs.events...)
}

// notices returns the bodies of the notices the bridge bot sent to roomID, oldest first.
func (hs *homeserverStub) notices(roomID id.RoomID) []string {
	var bodies []string
	for _, evt := range hs.sent() {
		if evt.Type == event.EventMessage.Type && evt.RoomID == roomID && evt.Content["msgtype"] == string(event.MsgNotice) {
			bodies = append(bodies, evt.Content["body"].(string))
		}
	}
	return bodies
}

// statusFor waits for the message status event the bridge sends about eventID. The portal sends
// it from a goroutine, so it can arrive after the handler returns.
func (hs *homeserverStub) statusFor(t *testing.T, eventID id.EventID) map[string]any {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		for _, evt := range hs.sent() {
			if evt.Type != event.BeeperMessageStatus.Type {
				continue
			}
			if rel, ok := evt.Content["m.relates_to"].(map[string]any); ok && rel["event_id"] == eventID.String() {
				return evt.Content
			}
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("no message status event for %s", eventID)
	return nil
}

// discordStub stands in for Discord's REST API on one session. It records every request and
// answers it with respond, or with status when respond is nil. respond runs in the goroutine making
// the request, so it can change the bridge's state between two calls of one operation.
type discordStub struct {
	mu       sync.Mutex
	status   int
	respond  func(r *http.Request) (int, string)
	requests []string
	referers []string
}

func (d *discordStub) RoundTrip(r *http.Request) (*http.Response, error) {
	d.mu.Lock()
	d.requests = append(d.requests, r.Method+" "+r.URL.Path)
	d.referers = append(d.referers, r.Header.Get("Referer"))
	status, respond := d.status, d.respond
	d.mu.Unlock()
	body := ""
	if respond != nil {
		status, body = respond(r)
	} else if status >= 400 {
		body = `{"message":"Missing Access","code":50001}`
	}
	return &http.Response{
		StatusCode: status,
		Status:     fmt.Sprintf("%d %s", status, http.StatusText(status)),
		Header:     http.Header{"Content-Type": {"application/json"}},
		Body:       io.NopCloser(strings.NewReader(body)),
		Request:    r,
	}, nil
}

func (d *discordStub) seen() []string {
	d.mu.Lock()
	defer d.mu.Unlock()
	return append([]string(nil), d.requests...)
}

func (d *discordStub) seenReferers() []string {
	d.mu.Lock()
	defer d.mu.Unlock()
	return append([]string(nil), d.referers...)
}

const (
	botToken  = "Bot test-token"
	userToken = "test-user-token"
)

// newSession returns a session that has never connected (its state has no READY user) and whose
// REST calls go to a discordStub answering with status. A token without the "Bot " prefix makes a
// user-account session.
func newSession(t *testing.T, token string, status int) (*discordgo.Session, *discordStub) {
	t.Helper()
	sess, err := discordgo.New(token)
	require.NoError(t, err)
	stub := &discordStub{status: status}
	sess.Client = &http.Client{Transport: stub}
	return sess, stub
}

type testBridge struct {
	br     *DiscordBridge
	hs     *homeserverStub
	user   *User
	portal *Portal

	// onLog, when set, sees the message of every line the bridge logs, and onQuery every database
	// query, in the goroutine logging or querying.
	onLog   atomic.Pointer[func(msg string)]
	onQuery atomic.Pointer[func(query string)]
}

// queryHook is the test database's query logger: it hands each query to the test bridge's onQuery.
type queryHook struct {
	dbutil.DatabaseLogger
	tb *testBridge
}

func (q queryHook) QueryTiming(_ context.Context, _, query string, _ []interface{}, _ int, _ time.Duration, _ error) {
	if f := q.tb.onQuery.Load(); f != nil {
		(*f)(query)
	}
}

// newTestBridge builds a bridge with the example config, a sqlite database, a homeserver stub, a
// guild and a guild channel portal the bridge has seen before, and a logged-in user (a token is
// stored) with no session.
func newTestBridge(t *testing.T) *testBridge {
	t.Helper()
	tb := &testBridge{}
	zl := zerolog.New(io.Discard).Hook(zerolog.HookFunc(func(_ *zerolog.Event, _ zerolog.Level, msg string) {
		if f := tb.onLog.Load(); f != nil {
			(*f)(msg)
		}
	}))
	br := &DiscordBridge{
		usersByMXID:                 make(map[id.UserID]*User),
		usersByID:                   make(map[string]*User),
		managementRooms:             make(map[id.RoomID]*User),
		portalsByMXID:               make(map[id.RoomID]*Portal),
		portalsByID:                 make(map[database.PortalKey]*Portal),
		threadsByID:                 make(map[string]*Thread),
		threadsByRootMXID:           make(map[id.EventID]*Thread),
		threadsByCreationNoticeMXID: make(map[id.EventID]*Thread),
		guildsByID:                  make(map[string]*Guild),
		guildsByMXID:                make(map[id.RoomID]*Guild),
		puppets:                     make(map[string]*Puppet),
		puppetsByCustomMXID:         make(map[id.UserID]*Puppet),
	}
	br.Bridge = bridge.Bridge{Name: "mautrix-discord", Child: br}
	br.ZLog = &zl
	br.Log = maulogadapt.ZeroAsMau(&zl)
	br.Config = &config.Config{BaseConfig: &br.Bridge.Config}
	require.NoError(t, yaml.Unmarshal([]byte(ExampleConfig), br.Config))
	br.Config.BaseConfig.Bridge = &br.Config.Bridge
	br.Config.Bridge.MessageStatusEvents = true

	hs := newHomeserverStub(t)
	as := appservice.Create()
	as.Registration = &appservice.Registration{AppToken: "as-token", ServerToken: "hs-token", SenderLocalpart: "discordbot"}
	as.HomeserverDomain = "example.com"
	require.NoError(t, as.SetHomeserverURL(hs.srv.URL))
	br.AS = as
	br.Bot = as.BotIntent()

	baseDB, err := dbutil.NewWithDialect(filepath.Join(t.TempDir(), "bridge.db"), "sqlite3")
	require.NoError(t, err)
	t.Cleanup(func() { _ = baseDB.Close() })
	baseDB.Log = queryHook{DatabaseLogger: dbutil.NoopLogger, tb: tb}
	br.DB = database.New(baseDB, br.Log)
	require.NoError(t, br.DB.Upgrade())

	br.CommandProcessor = commands.NewProcessor(&br.Bridge)
	br.RegisterCommands()

	// The bridge sees a guild (and saves it) whenever Discord sends the guild over a session.
	require.NotNil(t, br.GetGuildByID(testGuildID, true))
	dbPortal := br.DB.Portal.New()
	dbPortal.Key = database.NewPortalKey(testChannelID, "")
	dbPortal.MXID = testPortalRoom
	dbPortal.GuildID = testGuildID
	dbPortal.Type = discordgo.ChannelTypeGuildText
	dbPortal.Insert()
	portal := br.GetPortalByMXID(testPortalRoom)
	require.NotNil(t, portal)

	dbUser := br.DB.User.New()
	dbUser.MXID = testUserMXID
	dbUser.DiscordID = testDiscordID
	dbUser.DiscordToken = botToken
	dbUser.ManagementRoom = testManageRoom
	dbUser.Insert()
	user := br.NewUser(dbUser)
	// Admin, so set-relay's room power level check passes without a power levels stub.
	user.PermissionLevel = bridgeconfig.PermissionLevelAdmin
	br.usersByMXID[user.MXID] = user
	br.usersByID[user.DiscordID] = user
	require.True(t, user.IsLoggedIn())
	require.Nil(t, user.Session)

	tb.br, tb.hs, tb.user, tb.portal = br, hs, user, portal
	return tb
}

// command runs text through the bridge's command processor, as a message from the user in roomID
// does, and returns the notices the bot sent in reply. The processor recovers a panicking handler,
// which then sends no reply.
func (tb *testBridge) command(roomID id.RoomID, text string) []string {
	before := len(tb.hs.notices(roomID))
	tb.br.CommandProcessor.Handle(roomID, "$command", tb.user, text, "")
	return tb.hs.notices(roomID)[before:]
}

func TestLiveSession(t *testing.T) {
	user := &User{}
	sess, err := user.liveSession()
	assert.Nil(t, sess)
	assert.True(t, errors.Is(err, ErrNotConnected))
	assert.EqualError(t, err, notConnectedText)

	live, _ := newSession(t, botToken, http.StatusForbidden)
	user.Session = live
	sess, err = user.liveSession()
	assert.NoError(t, err)
	assert.Same(t, live, sess)
}

func TestGuildsBridgeCommand(t *testing.T) {
	t.Run("without a session", func(t *testing.T) {
		tb := newTestBridge(t)
		assert.Equal(t, []string{"Error bridging guild: " + notConnectedText},
			tb.command(testManageRoom, "guilds bridge "+testGuildID))
	})
	t.Run("with a session it reads the guild's state", func(t *testing.T) {
		tb := newTestBridge(t)
		tb.user.Session, _ = newSession(t, botToken, http.StatusForbidden)
		replies := tb.command(testManageRoom, "guilds bridge "+testGuildID)
		require.Len(t, replies, 1)
		assert.Equal(t, fmt.Sprintf("Error bridging guild: guild %s metadata unavailable (the bot may still be connecting to Discord): %v",
			testGuildID, discordgo.ErrStateNotFound), replies[0])
	})
	t.Run("a disconnect partway through doesn't reach the session it started with", func(t *testing.T) {
		tb := newTestBridge(t)
		// A user account, so bridgeGuild ends by subscribing to the guild through its session.
		sess, _ := newSession(t, userToken, http.StatusForbidden)
		require.True(t, sess.IsUser)
		require.NoError(t, sess.State.GuildAdd(&discordgo.Guild{ID: testGuildID, Name: "Test guild"}))
		tb.user.Session = sess
		// Disconnect (Session goes nil) once the guild's space exists, before the subscription.
		disconnect := func(msg string) {
			if strings.HasPrefix(msg, "Matrix room created") {
				tb.user.Session = nil
			}
		}
		tb.onLog.Store(&disconnect)
		assert.Equal(t, []string{"Successfully bridged guild"}, tb.command(testManageRoom, "guilds bridge "+testGuildID))
		assert.Nil(t, tb.user.Session, "the disconnect never happened")
		guild := tb.br.GetGuildByID(testGuildID, false)
		assert.NotEmpty(t, guild.MXID)
		assert.Equal(t, database.GuildBridgeCreateOnMessage, guild.BridgingMode)
	})
	t.Run("with --entire, a disconnect partway through doesn't reach the session it started with", func(t *testing.T) {
		tb := newTestBridge(t)
		sess, stub := newSession(t, botToken, http.StatusForbidden)
		channel := &discordgo.Channel{ID: testNewChannelID, GuildID: testGuildID, Type: discordgo.ChannelTypeGuildText, Name: "general"}
		require.NoError(t, sess.State.GuildAdd(&discordgo.Guild{ID: testGuildID, Name: "Test guild", Channels: []*discordgo.Channel{channel}}))
		tb.user.Session = sess
		// Disconnect once the guild's space exists, before the channel loop checks each channel
		// (channelIsBridgeable) through the session.
		disconnect := func(msg string) {
			if strings.HasPrefix(msg, "Matrix room created") {
				tb.user.Session = nil
			}
		}
		tb.onLog.Store(&disconnect)
		assert.Equal(t, []string{"Successfully bridged guild"}, tb.command(testManageRoom, "guilds bridge "+testGuildID+" --entire"))
		tb.onLog.Store(nil)
		assert.Nil(t, tb.user.Session, "the disconnect never happened")
		// The channel check asked Discord for the user's membership through the session it started with.
		assert.Contains(t, stub.seen(), "GET /api/v9/guilds/"+testGuildID+"/members/"+testDiscordID)
		assert.Equal(t, database.GuildBridgeEverything, tb.br.GetGuildByID(testGuildID, false).BridgingMode)
	})
}

func TestChannelIsBridgeable(t *testing.T) {
	user := newTestBridge(t).user
	guildChannel := &discordgo.Channel{ID: testChannelID, GuildID: testGuildID, Type: discordgo.ChannelTypeGuildText}
	dm := &discordgo.Channel{ID: testChannelID, Type: discordgo.ChannelTypeDM}
	t.Run("without a session a guild channel can't be checked, so isn't bridgeable", func(t *testing.T) {
		require.NotPanics(t, func() { assert.False(t, user.channelIsBridgeable(nil, guildChannel)) })
	})
	t.Run("a DM needs no session", func(t *testing.T) {
		assert.True(t, user.channelIsBridgeable(nil, dm))
	})
	t.Run("with a session it checks through that session", func(t *testing.T) {
		sess, stub := newSession(t, botToken, http.StatusForbidden)
		require.NoError(t, sess.State.GuildAdd(&discordgo.Guild{ID: testGuildID}))
		// The membership lookup fails, so the permissions can't be computed, which counts as bridgeable.
		assert.True(t, user.channelIsBridgeable(sess, guildChannel))
		assert.Equal(t, []string{"GET /api/v9/guilds/" + testGuildID + "/members/" + testDiscordID}, stub.seen())
	})
}

func bridgeGuildOverProvisioning(tb *testBridge) *httptest.ResponseRecorder {
	p := &ProvisioningAPI{bridge: tb.br, log: tb.br.Log}
	r := httptest.NewRequest(http.MethodPost, "/v1/guilds/"+testGuildID, strings.NewReader("{}"))
	r = mux.SetURLVars(r, map[string]string{"guildID": testGuildID})
	r = r.WithContext(context.WithValue(r.Context(), "user", tb.user))
	w := httptest.NewRecorder()
	p.guildsBridge(w, r)
	return w
}

func TestProvisioningBridgeGuild(t *testing.T) {
	for _, tc := range []struct {
		name  string
		token string
	}{
		{"without a session, logged in", botToken},
		// The endpoint doesn't check for a token, so it reaches bridgeGuild logged out too.
		{"without a session, logged out", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			tb := newTestBridge(t)
			tb.user.DiscordToken = tc.token
			w := bridgeGuildOverProvisioning(tb)
			assert.Equal(t, http.StatusConflict, w.Code)
			var resp Error
			require.NoError(t, json.Unmarshal(w.Body.Bytes(), &resp))
			assert.Equal(t, Error{
				Error:   "You're not connected to Discord; try again once connected",
				ErrCode: ErrCodeNotConnected,
			}, resp)
		})
	}
	t.Run("other failures stay internal errors", func(t *testing.T) {
		tb := newTestBridge(t)
		tb.user.Session, _ = newSession(t, botToken, http.StatusForbidden)
		w := bridgeGuildOverProvisioning(tb)
		assert.Equal(t, http.StatusInternalServerError, w.Code)
		var resp Error
		require.NoError(t, json.Unmarshal(w.Body.Bytes(), &resp))
		assert.Equal(t, Error{
			Error:   "Internal error while trying to bridge guild",
			ErrCode: ErrCodeGuildBridgeFailed,
		}, resp)
	})
}

func TestSetRelayCreate(t *testing.T) {
	t.Run("without a session", func(t *testing.T) {
		tb := newTestBridge(t)
		assert.Equal(t, []string{"Failed to create webhook: " + notConnectedText},
			tb.command(testPortalRoom, "set-relay --create"))
	})
	t.Run("with a session it asks Discord", func(t *testing.T) {
		tb := newTestBridge(t)
		var stub *discordStub
		tb.user.Session, stub = newSession(t, botToken, http.StatusForbidden)
		assert.Equal(t, []string{"Failed to check if you have permission to create webhooks"},
			tb.command(testPortalRoom, "set-relay --create"))
		assert.Contains(t, stub.seen(), "GET /api/v9/channels/"+testChannelID)
	})
	t.Run("a disconnect after the permission check doesn't reach the session it started with", func(t *testing.T) {
		tb := newTestBridge(t)
		// A user account, whose requests carry the channel as Referer.
		sess, stub := newSession(t, userToken, 0)
		stub.respond = func(r *http.Request) (int, string) {
			switch r.Method + " " + r.URL.Path {
			case "GET /api/v9/channels/" + testChannelID:
				return http.StatusOK, fmt.Sprintf(`{"id":%q,"guild_id":%q,"type":0}`, testChannelID, testGuildID)
			case "GET /api/v9/guilds/" + testGuildID:
				// The user owns the guild, so may manage webhooks. Disconnect before the webhook.
				tb.user.Session = nil
				return http.StatusOK, fmt.Sprintf(`{"id":%q,"owner_id":%q}`, testGuildID, testDiscordID)
			}
			return http.StatusForbidden, `{"message":"Missing Access","code":50001}`
		}
		tb.user.Session = sess
		replies := tb.command(testPortalRoom, "set-relay --create")
		require.Len(t, replies, 1)
		assert.True(t, strings.HasPrefix(replies[0], "Failed to create webhook: HTTP 403"), replies[0])
		assert.Equal(t, []string{
			"GET /api/v9/channels/" + testChannelID,
			"GET /api/v9/guilds/" + testGuildID,
			"POST /api/v9/channels/" + testChannelID + "/webhooks",
		}, stub.seen())
		referer := fmt.Sprintf("https://discord.com/channels/%s/%s", testGuildID, testChannelID)
		assert.Equal(t, referer, stub.seenReferers()[2])
	})
}

func TestCreatePortal(t *testing.T) {
	t.Run("without a session", func(t *testing.T) {
		tb := newTestBridge(t)
		assert.Equal(t, []string{"Failed to create portal: " + notConnectedText},
			tb.command(testManageRoom, "create-portal "+testChannelID))
	})
	t.Run("with a session it asks Discord", func(t *testing.T) {
		tb := newTestBridge(t)
		var stub *discordStub
		tb.user.Session, stub = newSession(t, botToken, http.StatusForbidden)
		replies := tb.command(testManageRoom, "create-portal "+testChannelID)
		require.Len(t, replies, 1)
		assert.True(t, strings.HasPrefix(replies[0], "Failed to get channel info: HTTP 403"), replies[0])
		assert.Equal(t, []string{"GET /api/v9/channels/" + testChannelID}, stub.seen())
	})
	t.Run("a disconnect after the channel lookup doesn't reach the session it started with", func(t *testing.T) {
		tb := newTestBridge(t)
		sess, stub := newSession(t, botToken, 0)
		require.NoError(t, sess.State.GuildAdd(&discordgo.Guild{ID: testGuildID}))
		stub.respond = func(r *http.Request) (int, string) {
			if r.Method+" "+r.URL.Path == "GET /api/v9/channels/"+testChannelID {
				// Disconnect before the channel check (channelIsBridgeable) reads the session.
				tb.user.Session = nil
				return http.StatusOK, fmt.Sprintf(`{"id":%q,"guild_id":%q,"type":0}`, testChannelID, testGuildID)
			}
			return http.StatusForbidden, `{"message":"Missing Access","code":50001}`
		}
		tb.user.Session = sess
		replies := tb.command(testManageRoom, "create-portal "+testChannelID)
		assert.Nil(t, tb.user.Session, "the disconnect never happened")
		require.Len(t, replies, 1)
		// The test guild bridges nothing yet, so the command stops right after the channel check.
		assert.True(t, strings.HasPrefix(replies[0], "That guild is set to not bridge any messages"), replies[0])
		assert.Equal(t, []string{
			"GET /api/v9/channels/" + testChannelID,
			"GET /api/v9/guilds/" + testGuildID + "/members/" + testDiscordID,
		}, stub.seen())
	})
}

// cachePortalCommand caches a bot command in the test portal, as a search or an earlier lookup
// leaves it.
func cachePortalCommand(tb *testBridge) *discordgo.ApplicationCommand {
	cmd := &discordgo.ApplicationCommand{ID: "666666666666666666", ApplicationID: "777777777777777777", Name: "ping", Description: "Check the bot"}
	tb.portal.commands[cmd.Name] = cmd
	return cmd
}

func TestCommandsSearch(t *testing.T) {
	t.Run("without a session", func(t *testing.T) {
		tb := newTestBridge(t)
		assert.Equal(t, []string{"Error searching for commands: " + notConnectedText},
			tb.command(testPortalRoom, "commands search ping"))
	})
	t.Run("with a session it asks Discord", func(t *testing.T) {
		tb := newTestBridge(t)
		var stub *discordStub
		tb.user.Session, stub = newSession(t, botToken, http.StatusForbidden)
		replies := tb.command(testPortalRoom, "commands search ping")
		require.Len(t, replies, 1)
		assert.True(t, strings.HasPrefix(replies[0], "Error searching for commands: HTTP 403"), replies[0])
		assert.Len(t, stub.seen(), 1)
	})
}

func TestCommandsHelp(t *testing.T) {
	t.Run("without a session, uncached", func(t *testing.T) {
		tb := newTestBridge(t)
		assert.Equal(t, []string{"Error searching for commands: " + notConnectedText},
			tb.command(testPortalRoom, "commands help ping"))
	})
	t.Run("without a session, cached: needs no session", func(t *testing.T) {
		tb := newTestBridge(t)
		cmd := cachePortalCommand(tb)
		replies := tb.command(testPortalRoom, "commands help ping")
		require.Len(t, replies, 1)
		assert.NotContains(t, replies[0], "not connected")
		assert.Contains(t, replies[0], cmd.Description)
	})
	t.Run("with a session, uncached: asks Discord", func(t *testing.T) {
		tb := newTestBridge(t)
		var stub *discordStub
		tb.user.Session, stub = newSession(t, botToken, http.StatusForbidden)
		replies := tb.command(testPortalRoom, "commands help ping")
		require.Len(t, replies, 1)
		assert.True(t, strings.HasPrefix(replies[0], "Error searching for commands: HTTP 403"), replies[0])
		assert.Len(t, stub.seen(), 1)
	})
}

func TestExec(t *testing.T) {
	t.Run("without a session, uncached", func(t *testing.T) {
		tb := newTestBridge(t)
		assert.Equal(t, []string{"Error searching for commands: " + notConnectedText},
			tb.command(testPortalRoom, "exec ping"))
	})
	t.Run("without a session, cached", func(t *testing.T) {
		tb := newTestBridge(t)
		cachePortalCommand(tb)
		assert.Equal(t, []string{"Error sending interaction: " + notConnectedText},
			tb.command(testPortalRoom, "exec ping"))
		assert.Empty(t, tb.user.pendingInteractions)
	})
	t.Run("with a session, cached: sends the interaction", func(t *testing.T) {
		tb := newTestBridge(t)
		cachePortalCommand(tb)
		var stub *discordStub
		tb.user.Session, stub = newSession(t, botToken, http.StatusForbidden)
		replies := tb.command(testPortalRoom, "exec ping")
		require.Len(t, replies, 1)
		assert.True(t, strings.HasPrefix(replies[0], "Error sending interaction: HTTP 403"), replies[0])
		assert.Equal(t, []string{"POST /api/v9/interactions"}, stub.seen())
		assert.Empty(t, tb.user.pendingInteractions)
	})
}

func TestPing(t *testing.T) {
	const tokenNotConnected = "You have a Discord token stored, but are not connected for some reason 🤔"
	withReadyUser := func(sess *discordgo.Session) {
		sess.State.User = &discordgo.User{ID: testDiscordID, Username: "bridgebot"}
	}
	for _, tc := range []struct {
		name            string
		token           string
		session         bool
		ready           bool
		wasDisconnected bool
		want            string
	}{
		{"no session, token stored", botToken, false, false, false, tokenNotConnected},
		{"no session, no token", "", false, false, false, "You're not logged in"},
		// A failed connect leaves its session assigned with no READY user.
		{"session never ready, token stored", botToken, true, false, false, tokenNotConnected},
		{"session never ready, no token", "", true, false, false, "You're not logged in"},
		{"session ready", botToken, true, true, false, "You're logged in as @bridgebot (`" + testDiscordID + "`)"},
		{"session ready, then dropped", botToken, true, true, true, "You're logged in, but the Discord connection seems to be dead 💥"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			tb := newTestBridge(t)
			tb.user.DiscordToken = tc.token
			if tc.session {
				tb.user.Session, _ = newSession(t, botToken, http.StatusForbidden)
				if tc.ready {
					withReadyUser(tb.user.Session)
				}
			}
			tb.user.wasDisconnected = tc.wasDisconnected
			assert.Equal(t, []string{tc.want}, tb.command(testManageRoom, "ping"))
		})
	}
}

// reaction builds a Matrix reaction from the test user in the test portal.
func reaction(eventID, target id.EventID, key string) *event.Event {
	return &event.Event{
		Type:   event.EventReaction,
		ID:     eventID,
		Sender: testUserMXID,
		RoomID: testPortalRoom,
		Content: event.Content{Parsed: &event.ReactionEventContent{
			RelatesTo: event.RelatesTo{Type: event.RelAnnotation, EventID: target, Key: key},
		}},
	}
}

// insertBridgedMessage saves a Discord message bridged to testTargetEvent in the test portal.
func insertBridgedMessage(tb *testBridge) {
	msg := tb.br.DB.Message.New()
	msg.Channel = tb.portal.Key
	msg.DiscordID = testMessageID
	msg.SenderID = "888888888888888888"
	msg.Timestamp = time.Now()
	msg.MXID = testTargetEvent
	msg.Insert()
}

// addThread registers a Discord thread rooted at testThreadRoot in the test portal.
func addThread(tb *testBridge) {
	dbThread := tb.br.DB.Thread.New()
	dbThread.ID = testThreadID
	dbThread.ParentID = testChannelID
	dbThread.RootDiscordID = testMessageID
	dbThread.RootMXID = testThreadRoot
	tb.br.threadsByRootMXID[testThreadRoot] = &Thread{Thread: dbThread, Parent: tb.portal}
}

const threadJoinRequest = "PUT /api/v9/channels/" + testThreadID + "/thread-members/@me"

// The portal handles Matrix reactions on its message loop, which has no recover, so a panic in
// handleMatrixReaction would end the bridge process. These call it directly and require no panic.
func TestMatrixReaction(t *testing.T) {
	t.Run("without a session", func(t *testing.T) {
		tb := newTestBridge(t)
		insertBridgedMessage(tb)
		evt := reaction("$reaction", testTargetEvent, "👍")
		require.NotPanics(t, func() { tb.portal.handleMatrixReaction(tb.user, evt) })
		status := tb.hs.statusFor(t, evt.ID)
		assert.Equal(t, string(event.MessageStatusFail), status["status"])
		assert.Equal(t, errUserNotLoggedIn.Error(), status["error"])
		assert.Nil(t, tb.br.DB.Reaction.GetByMXID(evt.ID))
	})
	t.Run("without a session, joining a thread", func(t *testing.T) {
		tb := newTestBridge(t)
		addThread(tb)
		evt := reaction("$join", testThreadRoot, JoinThreadReaction)
		require.NotPanics(t, func() { tb.portal.handleMatrixReaction(tb.user, evt) })
		status := tb.hs.statusFor(t, evt.ID)
		assert.Equal(t, errUserNotLoggedIn.Error(), status["error"])
	})
	t.Run("with a session it reacts on Discord", func(t *testing.T) {
		tb := newTestBridge(t)
		insertBridgedMessage(tb)
		var stub *discordStub
		tb.user.Session, stub = newSession(t, botToken, http.StatusNoContent)
		evt := reaction("$reaction", testTargetEvent, "👍")
		require.NotPanics(t, func() { tb.portal.handleMatrixReaction(tb.user, evt) })
		assert.Equal(t, []string{"PUT /api/v9/channels/" + testChannelID + "/messages/" + testMessageID + "/reactions/👍/@me"}, stub.seen())
		status := tb.hs.statusFor(t, evt.ID)
		assert.Equal(t, string(event.MessageStatusSuccess), status["status"])
		require.NotNil(t, tb.br.DB.Reaction.GetByMXID(evt.ID))
	})
	t.Run("a disconnect partway through doesn't reach the session it started with", func(t *testing.T) {
		tb := newTestBridge(t)
		insertBridgedMessage(tb)
		var stub *discordStub
		tb.user.Session, stub = newSession(t, botToken, http.StatusNoContent)
		// Disconnect when the handler looks for an earlier copy of this reaction, its last
		// database read before reacting on Discord.
		disconnect := func(query string) {
			if strings.HasPrefix(query, "SELECT") && strings.Contains(query, "FROM reaction") {
				tb.user.Session = nil
			}
		}
		tb.onQuery.Store(&disconnect)
		evt := reaction("$reaction", testTargetEvent, "👍")
		require.NotPanics(t, func() { tb.portal.handleMatrixReaction(tb.user, evt) })
		tb.onQuery.Store(nil)
		assert.Nil(t, tb.user.Session, "the disconnect never happened")
		assert.Equal(t, []string{"PUT /api/v9/channels/" + testChannelID + "/messages/" + testMessageID + "/reactions/👍/@me"}, stub.seen())
	})
	t.Run("with a session, joining a thread joins it on Discord", func(t *testing.T) {
		tb := newTestBridge(t)
		addThread(tb)
		var stub *discordStub
		tb.user.Session, stub = newSession(t, botToken, http.StatusNoContent)
		require.NotPanics(t, func() { tb.portal.handleMatrixReaction(tb.user, reaction("$join", testThreadRoot, JoinThreadReaction)) })
		assert.Equal(t, []string{threadJoinRequest}, stub.seen())
		assert.True(t, tb.user.IsInPortal(testThreadID))
	})
	t.Run("a disconnect before the thread join is caught by the join", func(t *testing.T) {
		tb := newTestBridge(t)
		addThread(tb)
		var stub *discordStub
		tb.user.Session, stub = newSession(t, botToken, http.StatusNoContent)
		// Disconnect when Thread.Join checks whether the user is in the thread already, after
		// handleMatrixReaction's own check.
		disconnect := func(query string) {
			if strings.Contains(query, "FROM user_portal") {
				tb.user.Session = nil
			}
		}
		tb.onQuery.Store(&disconnect)
		require.NotPanics(t, func() { tb.portal.handleMatrixReaction(tb.user, reaction("$join", testThreadRoot, JoinThreadReaction)) })
		tb.onQuery.Store(nil)
		assert.Nil(t, tb.user.Session, "the disconnect never happened")
		assert.Empty(t, stub.seen())
	})
	t.Run("a disconnect partway through a thread join doesn't reach the session it started with", func(t *testing.T) {
		tb := newTestBridge(t)
		addThread(tb)
		// With initial thread backfill on, Join reads the thread's last message before joining.
		tb.br.Config.Bridge.Backfill.Limits.Initial.Thread = 1
		var stub *discordStub
		// The join fails, so no backfill starts: this test is about the join's own session.
		tb.user.Session, stub = newSession(t, botToken, http.StatusForbidden)
		disconnect := func(query string) {
			if strings.Contains(query, "FROM message") && strings.Contains(query, "dc_thread_id=") {
				tb.user.Session = nil
			}
		}
		tb.onQuery.Store(&disconnect)
		require.NotPanics(t, func() { tb.portal.handleMatrixReaction(tb.user, reaction("$join", testThreadRoot, JoinThreadReaction)) })
		tb.onQuery.Store(nil)
		assert.Nil(t, tb.user.Session, "the disconnect never happened")
		assert.Equal(t, []string{threadJoinRequest}, stub.seen())
	})
}

// mautrix-go calls HandleMatrixReadReceipt from the appservice event processor, which recovers a
// panic, so a nil session there costs the receipt rather than the process. These call it directly
// and require no panic all the same.
func TestMatrixReadReceipt(t *testing.T) {
	ackRequest := "POST /api/v9/channels/" + testChannelID + "/messages/" + testMessageID + "/ack"
	t.Run("without a session", func(t *testing.T) {
		tb := newTestBridge(t)
		insertBridgedMessage(tb)
		require.NotPanics(t, func() { tb.portal.HandleMatrixReadReceipt(tb.user, testTargetEvent, event.ReadReceipt{}) })
	})
	t.Run("a disconnect partway through doesn't reach the session it started with", func(t *testing.T) {
		tb := newTestBridge(t)
		insertBridgedMessage(tb)
		// A user account: the bridge sends read receipts only for those.
		sess, stub := newSession(t, userToken, http.StatusOK)
		tb.user.Session = sess
		// Disconnect when the handler looks up the message read, before it checks the account
		// type and sends the receipt.
		disconnect := func(query string) {
			if strings.Contains(query, "FROM message") && strings.Contains(query, "AND mxid=") {
				tb.user.Session = nil
			}
		}
		tb.onQuery.Store(&disconnect)
		require.NotPanics(t, func() { tb.portal.HandleMatrixReadReceipt(tb.user, testTargetEvent, event.ReadReceipt{}) })
		tb.onQuery.Store(nil)
		assert.Nil(t, tb.user.Session, "the disconnect never happened")
		assert.Equal(t, []string{ackRequest}, stub.seen())
	})
	t.Run("a disconnect before the account check doesn't reach the session it started with", func(t *testing.T) {
		tb := newTestBridge(t)
		insertBridgedMessage(tb)
		sess, stub := newSession(t, userToken, http.StatusOK)
		tb.user.Session = sess
		// A receipt in a thread the bridge doesn't know: disconnect while the handler looks it up.
		disconnect := func(query string) {
			if strings.Contains(query, "FROM thread") {
				tb.user.Session = nil
			}
		}
		tb.onQuery.Store(&disconnect)
		receipt := event.ReadReceipt{ThreadID: "$unknownroot"}
		require.NotPanics(t, func() { tb.portal.HandleMatrixReadReceipt(tb.user, testTargetEvent, receipt) })
		tb.onQuery.Store(nil)
		assert.Nil(t, tb.user.Session, "the disconnect never happened")
		assert.Equal(t, []string{ackRequest}, stub.seen())
	})
}
