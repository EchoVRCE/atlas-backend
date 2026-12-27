package server

import (
	"testing"

	"github.com/bwmarrin/discordgo"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"
)

// A moderator override used to be permanent. /ign is limited to enforcers, so a
// player renames themself through their Discord nickname, and IsOverride kept
// shielding the name from it after the lock was removed.

// syncStoredIGN runs one Discord sync against the stored profile, as a member
// update does, and returns the record that is stored afterwards.
func syncStoredIGN(t *testing.T, f *ignSyncFixture, nick string) GroupInGameName {
	t.Helper()
	profile, err := EVRProfileLoad(f.d.ctx, f.m, ignRebindUserID)
	require.NoError(t, err)
	member := &discordgo.Member{GuildID: "guild-1", Nick: nick, User: &discordgo.User{ID: "discord-1", Username: "tester"}}
	_, err = f.d.syncMembersIGN(f.d.ctx, zap.NewNop(), profile, member, f.group)
	require.NoError(t, err)
	return storedIGN(t, f)
}

func storedIGN(t *testing.T, f *ignSyncFixture) GroupInGameName {
	t.Helper()
	profile, err := EVRProfileLoad(f.d.ctx, f.m, ignRebindUserID)
	require.NoError(t, err)
	return profile.GetGroupIGNData(ignRebindGroupID)
}

func seedIGN(t *testing.T, f *ignSyncFixture, ign GroupInGameName) {
	t.Helper()
	ign.GroupID = ignRebindGroupID
	seedStoredProfile(t, f.m.profileUpdateTestModule, ignRebindUserID, &EVRProfile{
		InGameNames: map[string]GroupInGameName{ignRebindGroupID: ign},
	})
}

// TestUnlockedOverrideFollowsNicknameChange is the reported bug, on the record
// that players who are already stuck have in storage.
func TestUnlockedOverrideFollowsNicknameChange(t *testing.T) {
	f := newIGNSyncFixture(t)
	seedIGN(t, f, GroupInGameName{DisplayName: "ModName", IsOverride: true})

	// The nickname the player already had does not undo the rename.
	require.Equal(t, "ModName", syncStoredIGN(t, f, "OldNick").DisplayName)
	require.Equal(t, "ModName", syncStoredIGN(t, f, "OldNick").DisplayName)

	got := syncStoredIGN(t, f, "NewNick")
	require.Equal(t, "NewNick", got.DisplayName, "the player's own rename must take effect once the name is unlocked")
	require.False(t, got.IsOverride)

	// From here on it is an ordinary name, including back to the first nickname.
	require.Equal(t, "OldNick", syncStoredIGN(t, f, "OldNick").DisplayName)
}

func TestLockedOverrideIgnoresNicknameChanges(t *testing.T) {
	f := newIGNSyncFixture(t)
	locked := GroupInGameName{DisplayName: "ModName", IsOverride: true, IsLocked: true}
	seedIGN(t, f, locked)
	locked.GroupID = ignRebindGroupID

	for _, nick := range []string{"OldNick", "NewNick", "OtherNick"} {
		require.Equal(t, locked, syncStoredIGN(t, f, nick))
	}
	require.Zero(t, f.m.calls(), "a locked name must issue no write")
}

// TestNicknameChosenWhileLockedAppliesAfterUnlock: toggling the lock on the same
// name keeps the Discord name that the override replaced.
func TestNicknameChosenWhileLockedAppliesAfterUnlock(t *testing.T) {
	f := newIGNSyncFixture(t)
	override := func(name, nick string, locked bool) {
		profile, err := EVRProfileLoad(f.d.ctx, f.m, ignRebindUserID)
		require.NoError(t, err)
		profile.SetGroupIGNOverride(ignRebindGroupID, name, nick, locked)
		require.NoError(t, EVRProfileUpdate(f.d.ctx, f.m, ignRebindUserID, profile))
	}

	override("ModName", "OldNick", true)
	require.Equal(t, "ModName", syncStoredIGN(t, f, "NewNick").DisplayName, "still locked")

	override("ModName", "NewNick", false)
	require.Equal(t, "NewNick", syncStoredIGN(t, f, "NewNick").DisplayName)

	// A new override is measured against the nickname at that time.
	override("ModName2", "NewNick", false)
	require.Equal(t, "ModName2", syncStoredIGN(t, f, "NewNick").DisplayName)
	require.Equal(t, "Third", syncStoredIGN(t, f, "Third").DisplayName)
}

// TestNicknameSetToOverrideReleasesIt covers guilds that force the nickname to
// the in-game name: once both agree, any later nickname is the player's choice,
// also the one from before the override.
func TestNicknameSetToOverrideReleasesIt(t *testing.T) {
	f := newIGNSyncFixture(t)
	seedIGN(t, f, GroupInGameName{DisplayName: "ModName", IsOverride: true, OverriddenDiscordName: "OldNick"})

	require.False(t, syncStoredIGN(t, f, "ModName").IsOverride)
	require.Equal(t, "OldNick", syncStoredIGN(t, f, "OldNick").DisplayName)
}

// TestStuckOverrideFollowsFirstNicknameChange: a member update that carries the
// nickname from before the change is enough, with no earlier sync.
func TestStuckOverrideFollowsFirstNicknameChange(t *testing.T) {
	stuck := GroupInGameName{DisplayName: "ModName", IsOverride: true}
	got, changed := stuck.withPreviousDiscordName("OldNick", "NewNick").WithDiscordName("NewNick")
	require.True(t, changed)
	require.Equal(t, GroupInGameName{DisplayName: "NewNick"}, got)

	// A member update that is not about the name does not release it.
	got, _ = stuck.withPreviousDiscordName("OldNick", "OldNick").WithDiscordName("OldNick")
	require.Equal(t, "ModName", got.DisplayName)
	require.True(t, got.IsOverride)

	locked := GroupInGameName{DisplayName: "ModName", IsOverride: true, IsLocked: true}
	got, changed = locked.withPreviousDiscordName("OldNick", "NewNick").WithDiscordName("NewNick")
	require.False(t, changed)
	require.Equal(t, locked, got)
}

// TestUnlockedOverrideSyncKeepsConcurrentLock: a moderator who locks the name
// while the player's rename is being written wins.
func TestUnlockedOverrideSyncKeepsConcurrentLock(t *testing.T) {
	f := newIGNSyncFixture(t)
	seedIGN(t, f, GroupInGameName{DisplayName: "ModName", IsOverride: true, IsLocked: true})
	f.m.conflictsRemaining = 1
	f.caller.InGameNames[ignRebindGroupID] = GroupInGameName{DisplayName: "ModName", IsOverride: true, OverriddenDiscordName: "OldNick"}

	_, err := f.d.syncMembersIGN(f.d.ctx, zap.NewNop(), f.caller, f.member, f.group)
	require.NoError(t, err)
	require.Equal(t, "ModName", storedIGN(t, f).DisplayName)
	require.True(t, storedIGN(t, f).IsLocked)
}
