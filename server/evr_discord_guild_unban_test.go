package server

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"reflect"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/bwmarrin/discordgo"
	"github.com/heroiclabs/nakama-common/api"
	"github.com/heroiclabs/nakama-common/runtime"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"

	"github.com/heroiclabs/nakama/v3/server/evr"
)

// unbanNK adds to the storage double what a ban and its lift ask of the game service.
type unbanNK struct {
	*occTestNakamaModule
	discordIDs map[string]string // user id -> discord id
	readErr    error
}

func (n *unbanNK) StorageRead(ctx context.Context, reads []*runtime.StorageRead) ([]*api.StorageObject, error) {
	if n.readErr != nil {
		return nil, n.readErr
	}
	return n.occTestNakamaModule.StorageRead(ctx, reads)
}

func (n *unbanNK) AccountGetId(_ context.Context, userID string) (*api.Account, error) {
	return &api.Account{CustomId: n.discordIDs[userID], User: &api.User{Id: userID, Username: "user-" + n.discordIDs[userID], Metadata: "{}"}}, nil
}

func (n *unbanNK) GroupUsersKick(context.Context, string, string, []string) error { return nil }

// unbanRig is the bot with two guilds, their moderator, a player, and an account linked to the player's. Its Discord has
// one audit log entry for each kind of action.
type unbanRig struct {
	*DiscordIntegrator
	t                        *testing.T
	nk                       *unbanNK
	groupA, groupB           string
	modID, playerID, otherID string
	registry                 *GuildGroupRegistry

	mu       sync.Mutex
	asked    []string            // the GET requests
	sent     map[string][]string // channel id -> messages
	auditLog map[discordgo.AuditLogAction]discordgo.AuditLogEntry
	noAccess bool          // the bot may not read the audit log
	banHeld  chan struct{} // when set, Discord answers for the ban's audit log only once it is closed
	banAsked chan struct{} // closed when the ban's audit log is asked for
}

const (
	unbanBot    = "2000"
	unbanMod    = "2001"
	unbanPlayer = "2002"
	unbanOther  = "2003"

	unbanStranger = "2004"
)

func (r *unbanRig) RoundTrip(req *http.Request) (*http.Response, error) {
	_, path, _ := strings.Cut(req.URL.Path, "/api/v"+discordgo.APIVersion+"/")
	parts, code, answer := strings.Split(path, "/"), http.StatusOK, any(map[string]string{})
	switch {
	case parts[0] == "channels":
		var m discordgo.MessageSend
		if err := json.NewDecoder(req.Body).Decode(&m); err != nil {
			return nil, err
		}
		r.mu.Lock()
		r.sent[parts[1]] = append(r.sent[parts[1]], m.Content)
		r.mu.Unlock()
	case parts[0] == "users":
		answer = discordgo.User{ID: parts[1], Username: "mod"}
	case parts[len(parts)-1] == "audit-logs":
		n, _ := strconv.Atoi(req.URL.Query().Get("action_type"))
		action := discordgo.AuditLogAction(n)
		if action == discordgo.AuditLogActionMemberBanAdd && r.banHeld != nil {
			close(r.banAsked)
			<-r.banHeld
		}
		answer = discordgo.GuildAuditLog{}
		if e, ok := r.auditLog[action]; ok {
			answer = discordgo.GuildAuditLog{AuditLogEntries: []*discordgo.AuditLogEntry{&e}}
		}
		if r.noAccess {
			code, answer = http.StatusForbidden, map[string]any{"code": 50013, "message": "Missing Permissions"}
		}
	}
	if req.Method == http.MethodGet {
		r.mu.Lock()
		r.asked = append(r.asked, path)
		r.mu.Unlock()
	}
	body, err := json.Marshal(answer)
	return &http.Response{StatusCode: code, Header: http.Header{"Content-Type": {"application/json"}}, Request: req,
		Body: io.NopCloser(strings.NewReader(string(body)))}, err
}

func newUnbanRig(t *testing.T) *unbanRig {
	t.Helper()
	withServiceSettings(t, &ServiceSettingsData{})
	r := &unbanRig{t: t, groupA: newUserID(), groupB: newUserID(), modID: newUserID(), playerID: newUserID(), otherID: newUserID(),
		sent: map[string][]string{}, banAsked: make(chan struct{}),
		auditLog: map[discordgo.AuditLogAction]discordgo.AuditLogEntry{
			discordgo.AuditLogActionMemberBanAdd:    {TargetID: unbanPlayer, UserID: unbanMod, Reason: "being loud"},
			discordgo.AuditLogActionMemberBanRemove: {TargetID: unbanPlayer, UserID: unbanMod, Reason: "appeal accepted"},
		}}
	r.nk = &unbanNK{occTestNakamaModule: newOCCTestNakamaModule(),
		discordIDs: map[string]string{r.modID: unbanMod, r.playerID: unbanPlayer, r.otherID: unbanOther}}

	ids := &MapOf[string, string]{}
	guilds := map[string]*GuildGroup{}
	for groupID, name := range map[string]string{r.groupA: "A", r.groupB: "B"} {
		guilds[groupID] = seatTestGuildGroup(groupID, "Guild "+name, false)
		guilds[groupID].GuildID, guilds[groupID].AuditChannelID = "guild-"+name, "audit-"+name
		ids.Store("guild-"+name, groupID)
		ids.Store(groupID, "guild-"+name)
	}
	for userID, discordID := range r.nk.discordIDs {
		ids.Store(userID, discordID)
		ids.Store(discordID, userID)
		r.nk.seedObject(userID, LoginStorageCollection, LoginHistoryStorageKey, "{}")
	}
	ids.Store(unbanBot, "")      // the bot has no account here
	ids.Store(unbanStranger, "") // nor has this one
	r.registry = seatTestGuildGroupRegistry(guilds)

	dg, err := discordgo.New("Bot test")
	require.NoError(t, err)
	dg.Client = &http.Client{Transport: r}
	dg.State.User = &discordgo.User{ID: unbanBot}
	r.DiscordIntegrator = &DiscordIntegrator{ctx: context.Background(), logger: zap.NewNop(), nk: r.nk, dg: dg, idcache: ids,
		memberCache: &MapOf[string, cachedMember]{}, guildGroupRegistry: r.registry}
	return r
}

func (r *unbanRig) ban() {
	r.t.Helper()
	require.NoError(r.t, r.handleGuildBanAdd(r.ctx, zap.NewNop(), r.dg, &discordgo.GuildBanAdd{GuildID: "guild-A", User: &discordgo.User{ID: unbanPlayer}}))
}

func (r *unbanRig) unban() error {
	return r.handleGuildBanRemove(r.ctx, zap.NewNop(), r.dg, &discordgo.GuildBanRemove{GuildID: "guild-A", User: &discordgo.User{ID: unbanPlayer}})
}

// gate is the answer of the seat in guild A to the player.
func (r *unbanRig) gate() error {
	return enforceJoinSuspension(r.ctx, zap.NewNop(), r.nk, r.registry, makeLabel(r.groupA, evr.ModeArenaPublic),
		newSeatTestSession(uuidFromString(r.t, r.playerID), []string{r.playerID}))
}

// The bot listens to the lifting of a ban, not only to the ban.
func TestDiscordUnban_TheEventIsHandled(t *testing.T) {
	dg, err := discordgo.New("Bot test")
	require.NoError(t, err)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	(&DiscordIntegrator{ctx: ctx, logger: zap.NewNop(), dg: dg, queueCooldowns: &MapOf[QueueEntry, time.Time]{}, queueCh: make(chan QueueEntry)}).Start()
	handlers := reflect.ValueOf(dg).Elem().FieldByName("handlers")
	for _, event := range []string{"GUILD_BAN_ADD", "GUILD_BAN_REMOVE"} {
		require.True(t, handlers.MapIndex(reflect.ValueOf(event)).IsValid(), event)
	}
}

// A player whom a guild bans and unbans in Discord can play there again. The void says who lifted the ban and why, the
// guild's audit channel is told, and the record that players can read no longer lists the suspension.
func TestDiscordUnban_LetsThePlayerBackIn(t *testing.T) {
	r := newUnbanRig(t)
	r.ban()
	require.Error(t, r.gate())
	record := loadJournal(r.ctx, t, r.nk, r.playerID).GroupRecords(r.groupA)[0]

	require.NoError(t, r.unban())
	require.NoError(t, r.gate())

	void, ok := loadJournal(r.ctx, t, r.nk, r.playerID).GetVoid(r.groupA, record.ID)
	require.True(t, ok)
	require.Equal(t, r.modID, void.AuthorID)
	require.Equal(t, unbanMod, void.AuthorDiscordID)
	require.Equal(t, "Discord ban lifted by <@"+unbanMod+">: appeal accepted", void.Notes)

	require.Equal(t, []string{fmt.Sprintf("Voided the game suspension of <@%s>: Discord ban lifted by <@%s>: appeal accepted. It was issued <t:%d:R>: `%s`",
		unbanPlayer, unbanMod, record.CreatedAt.Unix(), guildBanEnforcementNotice)}, r.sent["audit-A"])
	require.Empty(t, r.sent["audit-B"])

	profile := NewSuspensionProfile(r.playerID)
	require.NoError(t, StorableRead(r.ctx, r.nk, r.playerID, profile, false))
	require.Empty(t, profile.Suspensions)

	require.NoError(t, r.unban(), "a second time there is nothing to lift")
	require.Len(t, r.sent["audit-A"], 1)
}

// Nothing but this guild's own record of a Discord ban is voided.
func TestDiscordUnban_VoidsNothingElse(t *testing.T) {
	r := newUnbanRig(t)
	note := fmt.Sprintf("Discord guild ban (banned by <@%s>)", unbanMod)

	player := NewGuildEnforcementJournal(r.playerID)
	add := func(j *GuildEnforcementJournal, groupID, notice, notes string) string {
		return j.AddRecord(groupID, r.modID, unbanMod, notice, notes, false, false, LifetimeSuspensionDuration).ID
	}
	banned := add(player, r.groupA, guildBanEnforcementNotice, note)
	bannedBefore := add(player, r.groupA, guildBanEnforcementNotice, note+": being loud")
	expired := add(player, r.groupA, guildBanEnforcementNotice, note)
	player.GetRecord(r.groupA, expired).Expiry = time.Now().Add(-time.Hour)
	kept := map[string]string{
		add(player, r.groupA, "being loud", "a moderator's"):                                            r.groupA,
		add(player, r.groupA, guildBanEnforcementNotice, "a moderator's, with the same words"):          r.groupA,
		add(player, r.groupA, "30 days for being loud", note+", which a moderator then made their own"): r.groupA,
		add(player, r.groupB, guildBanEnforcementNotice, note):                                          r.groupB,
		expired: r.groupA,
	}
	require.NoError(t, SyncJournalAndProfile(r.ctx, r.nk, r.playerID, player))
	other := NewGuildEnforcementJournal(r.otherID)
	add(other, r.groupA, guildBanEnforcementNotice, note)
	require.NoError(t, SyncJournalAndProfile(r.ctx, r.nk, r.otherID, other))
	// Guild A inherits from guild B, so the ban there counts here too, and still does after.
	inheritance := map[string][]string{r.groupB: {r.groupA}}
	r.registry.inheritanceMap.Store(&inheritance)

	require.NoError(t, r.unban())

	after := loadJournal(r.ctx, t, r.nk, r.playerID)
	require.True(t, after.IsVoid(r.groupA, banned))
	require.True(t, after.IsVoid(r.groupA, bannedBefore))
	for recordID, groupID := range kept {
		require.False(t, after.IsVoid(groupID, recordID))
		require.False(t, after.IsVoid(r.groupA, recordID))
	}
	require.Empty(t, loadJournal(r.ctx, t, r.nk, r.otherID).VoidsByRecordIDByGroupID)
	require.Error(t, r.gate())
}

// A Discord ban that a moderator has edited is that moderator's sentence: "unbanned in Discord, but suspended in the game for
// 30 days". Here only its end was changed, so the notice and the note still read as the ban's.
func TestDiscordUnban_AnEditedBanStays(t *testing.T) {
	seenAgain := func(r *unbanRig) error {
		return r.handleMemberAdd(zap.NewNop(), r.dg, &discordgo.GuildMemberAdd{Member: &discordgo.Member{
			GuildID: "guild-A", User: &discordgo.User{ID: unbanPlayer}, JoinedAt: time.Now().Add(time.Hour)}})
	}
	for name, lift := range map[string]func(*unbanRig) error{"unban": (*unbanRig).unban, "member again": seenAgain} {
		for _, edited := range []bool{true, false} {
			t.Run(fmt.Sprintf("%s, edited %t", name, edited), func(t *testing.T) {
				r := newUnbanRig(t)
				r.ban()
				if edited {
					journal := loadJournal(r.ctx, t, r.nk, r.playerID)
					record := journal.GroupRecords(r.groupA)[0]
					journal.EditRecord(r.groupA, record.ID, r.modID, unbanMod, time.Now().Add(30*24*time.Hour), record.UserNoticeText, record.AuditorNotes, record.AllowPrivateLobbies)
					require.NoError(t, SyncJournalAndProfile(r.ctx, r.nk, r.playerID, journal))
				}
				require.NoError(t, lift(r))
				require.Equal(t, edited, r.gate() != nil)
				require.Equal(t, edited, len(loadJournal(r.ctx, t, r.nk, r.playerID).VoidsByRecordIDByGroupID) == 0)
			})
		}
	}
}

// The unban of someone who has no account here changes nothing and asks Discord nothing.
func TestDiscordUnban_OfAStranger(t *testing.T) {
	r := newUnbanRig(t)
	writes := r.nk.writeAttempts
	require.NoError(t, r.handleGuildBanRemove(r.ctx, zap.NewNop(), r.dg, &discordgo.GuildBanRemove{GuildID: "guild-A", User: &discordgo.User{ID: unbanStranger}}))
	require.Empty(t, r.asked)
	require.Empty(t, r.sent)
	require.Equal(t, writes, r.nk.writeAttempts)
}

// The ban is lifted also when Discord does not say who did it. The bot is named then.
func TestDiscordUnban_WithoutTheAuditLog(t *testing.T) {
	for name, set := range map[string]func(*unbanRig){
		"not readable":            func(r *unbanRig) { r.noAccess = true },
		"the entry is not in yet": func(r *unbanRig) { delete(r.auditLog, discordgo.AuditLogActionMemberBanRemove) },
		"the entry is another one": func(r *unbanRig) {
			r.auditLog[discordgo.AuditLogActionMemberBanRemove] = discordgo.AuditLogEntry{TargetID: unbanOther, UserID: unbanMod}
		},
	} {
		t.Run(name, func(t *testing.T) {
			r := newUnbanRig(t)
			r.ban()
			set(r)
			require.NoError(t, r.unban())
			require.NoError(t, r.gate())
			voids := loadJournal(r.ctx, t, r.nk, r.playerID).GroupVoids(r.groupA)
			require.Len(t, voids, 1)
			for _, void := range voids {
				require.Equal(t, unbanBot, void.AuthorDiscordID)
				require.Equal(t, "Discord ban lifted, Discord does not say by whom", void.Notes)
			}
			require.Len(t, r.sent["audit-A"], 1)
			require.Contains(t, r.sent["audit-A"][0], "Voided the game suspension of <@"+unbanPlayer+">: Discord ban lifted, Discord does not say by whom. ")
		})
	}
}

// A ban that is lifted at once, as one that only deletes someone's messages: the ban's handler is still asking for the audit
// log when the unban comes.
func TestDiscordUnban_WhileTheBanIsStillHandled(t *testing.T) {
	r := newUnbanRig(t)
	r.banHeld = make(chan struct{})
	var handlers sync.WaitGroup
	handlers.Add(2)
	go func() {
		defer handlers.Done()
		_ = r.handleGuildBanAdd(r.ctx, zap.NewNop(), r.dg, &discordgo.GuildBanAdd{GuildID: "guild-A", User: &discordgo.User{ID: unbanPlayer}})
	}()
	<-r.banAsked
	go func() {
		defer handlers.Done()
		_ = r.unban()
	}()
	time.Sleep(50 * time.Millisecond) // the unban's handler gets as far as it can
	close(r.banHeld)
	handlers.Wait()

	require.Len(t, loadJournal(r.ctx, t, r.nk, r.playerID).GroupRecords(r.groupA), 1)
	require.NoError(t, r.gate())
}

// A journal that cannot be read is left as it is.
func TestDiscordUnban_UnreadableJournalIsNotWritten(t *testing.T) {
	r := newUnbanRig(t)
	r.ban()
	r.nk.readErr = errors.New("storage unavailable")
	writes := r.nk.writeAttempts
	require.Error(t, r.unban())
	require.Equal(t, writes, r.nk.writeAttempts)
	r.nk.readErr = nil
	require.Error(t, r.gate())
}

// Who is in the Discord server is not banned there. So a ban whose lifting the bot did not see is lifted when the player is
// seen as a member who joined after it, and Discord is asked nothing for that.
func TestDiscordUnban_SeenAsAMemberAgain(t *testing.T) {
	for _, tt := range []struct {
		name   string
		joined time.Duration // after the ban
		unset  bool
		want   bool
	}{
		{"joined after the ban", time.Hour, false, true},
		{"joined before the ban", -time.Hour, false, false},
		{"not known when", 0, true, false},
	} {
		t.Run(tt.name, func(t *testing.T) {
			r := newUnbanRig(t)
			r.ban()
			r.asked = nil
			member := &discordgo.Member{GuildID: "guild-A", User: &discordgo.User{ID: unbanPlayer}, JoinedAt: time.Now().Add(tt.joined)}
			if tt.unset {
				member.JoinedAt = time.Time{}
			}
			require.NoError(t, r.handleMemberAdd(zap.NewNop(), r.dg, &discordgo.GuildMemberAdd{Member: member}))
			require.Equal(t, tt.want, r.gate() == nil)
			require.Empty(t, r.asked)
		})
	}
}

// The same on the two occasions on which a member's roles are synchronized.
func TestDiscordUnban_SeenAsAMemberAgainInARoleSync(t *testing.T) {
	for name, sync := range map[string]func(*memberUpdateFixture) error{
		"member update": func(f *memberUpdateFixture) error { return f.d.handleMemberUpdate(zap.NewNop(), nil, f.event) },
		"queued sync": func(f *memberUpdateFixture) error {
			f.m.account.User.Metadata = f.m.objects[occStorageKey(memberWriteUserID, StorageCollectionEVRProfile, StorageKeyEVRProfile)].Value
			f.d.memberCache.Store(memberWriteGuildID+":"+memberWriteDiscordID, cachedMember{member: f.event.Member, expiresAt: time.Now().Add(time.Hour)})
			return f.d.syncMember(context.Background(), zap.NewNop(), memberWriteDiscordID, memberWriteGuildID, false)
		},
	} {
		for _, joinedAfter := range []bool{true, false} {
			t.Run(fmt.Sprintf("%s, joined after the ban %t", name, joinedAfter), func(t *testing.T) {
				f := newMemberUpdateFixture(t, memberWriteOtherID)
				ctx := context.Background()
				require.NoError(t, f.d.writeGuildBanEnforcement(ctx, zap.NewNop(), memberWriteGroupID, memberWriteUserID, "", "", "Discord guild ban (banned by <@1>)"))
				f.event.Member.JoinedAt = time.Now().Add(-time.Hour)
				if joinedAfter {
					f.event.Member.JoinedAt = time.Now().Add(time.Hour)
				}
				require.NoError(t, sync(f))
				voids := loadJournal(ctx, t, f.m, memberWriteUserID).GroupVoids(memberWriteGroupID)
				require.Equal(t, joinedAfter, len(voids) == 1)
			})
		}
	}
}
