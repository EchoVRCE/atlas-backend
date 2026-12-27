package server

import (
	"fmt"
	"io"
	"net"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/bwmarrin/discordgo"
	"github.com/gofrs/uuid/v5"
	"github.com/heroiclabs/nakama/v3/server/evr"
	"github.com/stretchr/testify/require"
	"go.uber.org/atomic"
	"go.uber.org/zap"
)

// After a restart every game comes back at once. No more than 16 logins are given back at a time, each game ends with its
// login or with what an unknown login gets, and a game server that registers in the middle of it is served.
func TestRestoreStorm(t *testing.T) {
	withServiceSettings(t, &ServiceSettingsData{RestoreLoginSessions: true})
	const games, atOnce = 300, 16
	rig := newRegistrationRig(t, zap.NewNop())
	xpids, loginIDs := make([]evr.EvrId, games), make([]uuid.UUID, games)
	for i := range games {
		xpids[i] = rig.headsetOf(t, rig.anotherPlayer(t))
		socket := rig.openSocket(t)
		loginIDs[i], _ = socket.logIn(t, xpids[i], loginProfileJSON(questBuild))
		require.NoError(t, socket.conn.Close())
	}

	db, log := logStatements(t, rig.nk.db)
	db.SetMaxOpenConns(80) // a site's pool is as large as its database lets it be
	rig = startRegistrationRig(t, zap.NewNop(), db, rig.guilds, rig.host, rig.guild)
	sockets := make([]*gameSocket, games)
	for i := range games {
		sockets[i] = rig.openSocket(t)
	}
	var (
		mu      sync.Mutex
		looked  = map[string]bool{} // the stored logins that were looked up so far
		busiest int                 // the most logins that were looked up and not done with at one time
	)
	log.onEach(func(s sentStatement) {
		if strings.HasPrefix(s.text, "SELECT") && strings.Contains(s.args, "StoredLogins") {
			mu.Lock()
			looked[s.args] = true
			busiest = max(busiest, len(looked)-int(rig.metrics.count("login_restore")))
			mu.Unlock()
		}
		time.Sleep(2 * time.Millisecond) // a database is not next door
	})

	answers := make([]evr.Symbol, games)
	var wg sync.WaitGroup
	start := make(chan struct{})
	for i := range games {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			if i%2 == 0 {
				sockets[i].send(t, profileRequest(loginIDs[i], xpids[i]))
			} else {
				sockets[i].send(t, findRequest(loginIDs[i], xpids[i]))
			}
			answers[i] = sockets[i].answer(t)
		}()
	}
	began := time.Now()
	close(start)
	require.Eventually(t, func() bool { return rig.metrics.count("login_restore") >= 20 }, 10*time.Second, time.Millisecond)
	done := rig.metrics.count("login_restore")
	const serverID = 0x5EB3_0000_0000_0002
	server := rig.register(t, "", legacyRegistrationFrame(serverID, net.IPv4(192, 168, 1, 5), rig.port))
	require.NotNil(t, server.success, "the game server was not served")
	require.NotNil(t, rig.presence(t, serverID))
	wg.Wait()

	given := 0
	for i, answer := range answers {
		if answer == 0 {
			require.Nil(t, rig.loginSession(loginIDs[i]))
			continue
		}
		require.Equal(t, []evr.Symbol{answerProfile, answerFindRefused}[i%2], answer, "game %d", i)
		require.NotNil(t, rig.loginSession(loginIDs[i]))
		given++
	}
	t.Logf("%d of %d logins given back in %s, at most %d at a time; a game server registered after the first %d", given, games, time.Since(began), busiest, done)
	require.Less(t, done, int64(games), "the game server came after the storm")
	require.EqualValues(t, games, rig.metrics.count("login_restore"))
	require.NotZero(t, given)
	require.NotZero(t, busiest)
	require.LessOrEqual(t, busiest, atOnce)
}

// A new process knows no guild for its first second or so. No login is given back in that time, or its player would be put
// into the default guild for good and be refused all the same. The login is given back once the guilds are read, to a game
// that asked before as well.
func TestRestoreBeforeTheGuildsAreRead(t *testing.T) {
	withServiceSettings(t, &ServiceSettingsData{RestoreLoginSessions: true})
	rig := newRegistrationRig(t, zap.NewNop())
	db := rig.nk.db
	_, err := db.Exec("INSERT INTO groups (id, creator_id, name, lang_tag, state, edge_count, max_count) VALUES ($1, $2, $3, $4, 0, 1, 1000) ON CONFLICT DO NOTHING",
		DefaultGuildGroupID, rig.host, "default guild "+rig.host.String(), GuildGroupLangTag)
	require.NoError(t, err)
	t.Cleanup(func() {
		_, _ = db.Exec("DELETE FROM group_edge WHERE source_id = $1 OR destination_id = $1", DefaultGuildGroupID)
		_, _ = db.Exec("DELETE FROM groups WHERE id = $1", DefaultGuildGroupID)
	})
	requireNotInDefaultGuild := func() {
		t.Helper()
		var n int
		require.NoError(t, db.QueryRow("SELECT count(*) FROM group_edge WHERE source_id = $1 AND destination_id = $2", rig.host, DefaultGuildGroupID).Scan(&n))
		require.Zero(t, n, "the player was put into the default guild")
	}
	xpid := rig.linkedHeadset(t)
	loginID, _ := rig.openSocket(t).logIn(t, xpid, loginProfileJSON(questBuild))
	guild := rig.guilds.Get(rig.guild.String())
	restart := func() {
		rig = rig.restart(t)
		// What the backend uses beside to put a player into a guild, and to have Discord asked for their guilds later.
		rig.nk.router = &DummyMessageRouter{}
		rig.evr.discordCache.nk, rig.evr.discordCache.queueCh = rig.nk, make(chan QueueEntry, 1)
		rig.evr.discordCache.queueCooldowns = &MapOf[QueueEntry, time.Time]{}
	}

	rig.guilds = &GuildGroupRegistry{guildGroups: atomic.NewPointer(&map[string]*GuildGroup{}), inheritanceMap: atomic.NewPointer(&map[string][]string{})}
	restart()
	rig.evr.loginRestoreWait = 200 * time.Millisecond
	for _, request := range []evr.Message{profileRequest(loginID, xpid), findRequest(loginID, xpid)} {
		socket := rig.openSocket(t)
		socket.send(t, request)
		require.Zero(t, socket.answer(t), "%T was answered", request)
		requireNotInDefaultGuild()
		require.Equal(t, "starting", rig.lastRestore())
	}

	rig.evr.loginRestoreWait = 10 * time.Second
	time.AfterFunc(300*time.Millisecond, func() { rig.guilds.Add(guild) })
	socket := rig.openSocket(t)
	socket.send(t, profileRequest(loginID, xpid))
	require.Equal(t, answerProfile, socket.answer(t))
	requireNotInDefaultGuild()

	// A guild that is known, but not the player's.
	rig.guilds = &GuildGroupRegistry{guildGroups: atomic.NewPointer(&map[string]*GuildGroup{}), inheritanceMap: atomic.NewPointer(&map[string][]string{})}
	other, err := CreateGroup(t.Context(), zap.NewNop(), db, rig.host, rig.host, "other-"+rig.host.String(), GuildGroupLangTag, "", "", `{"guild_id":"100000000000000009"}`, true, 100)
	require.NoError(t, err)
	_, err = db.Exec("DELETE FROM group_edge WHERE source_id = $1 OR destination_id = $1", other.Id)
	require.NoError(t, err)
	gg, err := NewGuildGroup(other, &GuildGroupState{GroupID: other.Id})
	require.NoError(t, err)
	rig.guilds.Add(gg)
	restart()
	socket = rig.openSocket(t)
	socket.send(t, profileRequest(loginID, xpid))
	require.Zero(t, socket.answer(t))
	require.Equal(t, "login_refused", rig.lastRestore())
	requireNotInDefaultGuild()
}

// nicknames is a Discord on which every player has one nickname; it counts what it is asked.
type nicknames struct {
	nick  string
	asked atomic.Int64
}

func (d *nicknames) RoundTrip(r *http.Request) (*http.Response, error) {
	d.asked.Inc()
	body := fmt.Sprintf(`{"user":{"id":"100000000000000003","username":"user"},"nick":%q,"roles":[]}`, d.nick)
	return &http.Response{StatusCode: http.StatusOK, Header: http.Header{"Content-Type": {"application/json"}}, Body: io.NopCloser(strings.NewReader(body)), Request: r}, nil
}

// Discord is asked for a player's nickname at their login and not when that login is given back; they keep the name the
// login had, which need not be the one their profile was stored with.
func TestRestoreAsksDiscordNothing(t *testing.T) {
	withServiceSettings(t, &ServiceSettingsData{RestoreLoginSessions: true})
	rig := newRegistrationRig(t, zap.NewNop())
	xpid := rig.linkedHeadset(t)
	restartWith := func(discord *nicknames) {
		rig = rig.restart(t)
		dg, err := discordgo.New("Bot none")
		require.NoError(t, err)
		dg.Client = &http.Client{Transport: discord}
		rig.evr.discordCache.dg, rig.evr.discordCache.memberCache = dg, &MapOf[string, cachedMember]{}
		rig.url += "&ign=" // no name of the player's own: the one openSocket adds comes second and is not read
	}
	name := func(loginID uuid.UUID) string {
		return loginParams(t, rig.loginSession(loginID)).profile.GetGroupIGN(rig.guild.String())
	}

	var loginID uuid.UUID
	for _, nick := range []string{"FirstNick", "SecondNick"} {
		discord := &nicknames{nick: nick}
		restartWith(discord)
		loginID, _ = rig.openSocket(t).logIn(t, xpid, loginProfileJSON(questBuild))
		require.NotZero(t, discord.asked.Load(), "the login did not ask")
		require.Equal(t, nick, name(loginID))
	}
	for _, request := range []evr.Message{profileRequest(loginID, xpid), findRequest(loginID, xpid)} {
		discord := &nicknames{nick: "NickSince"}
		restartWith(discord)
		socket := rig.openSocket(t)
		socket.send(t, request)
		require.NotZero(t, socket.answer(t))
		require.Equal(t, "restored", rig.lastRestore())
		require.Zero(t, discord.asked.Load(), "Discord was asked")
		require.Equal(t, "SecondNick", name(loginID))
	}
}

// The address of a login may not be authorized any more. The login is not given back then, and the player is not asked about
// the address on Discord: their next login does that.
func TestRestoreAsksNoApproval(t *testing.T) {
	withServiceSettings(t, &ServiceSettingsData{RestoreLoginSessions: true})
	rig := newRegistrationRig(t, zap.NewNop())
	xpid := rig.linkedHeadset(t)
	loginID, _ := rig.openSocket(t).logIn(t, xpid, loginProfileJSON(questBuild)) // while there is no bot, any address will do
	rig = rig.restart(t)
	discord := &nicknames{}
	dg, err := discordgo.New("Bot none")
	require.NoError(t, err)
	dg.Client = &http.Client{Transport: discord}
	dg.State.User = &discordgo.User{ID: "100000000000000004", Username: "bot"}
	rig.evr.appBot = &DiscordAppBot{dg: dg}
	socket := rig.openSocket(t)
	socket.send(t, profileRequest(loginID, xpid))
	require.Zero(t, socket.answer(t))
	require.Equal(t, "login_refused", rig.lastRestore())
	require.Zero(t, discord.asked.Load(), "Discord was asked")
}
