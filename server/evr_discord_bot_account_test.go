package server

import (
	"encoding/json"
	"errors"
	"testing"

	"github.com/gofrs/uuid/v5"
	"github.com/stretchr/testify/require"
)

// At every start the bot asks for its own account and keeps the account's ID in the settings. When it gets none, the
// stored ID stays: with no ID in the settings the guild registry empties, and then nobody can log in.
func TestBotThatGetsNoAccountKeepsTheStoredOne(t *testing.T) {
	stored, another := uuid.Must(uuid.NewV4()).String(), uuid.Must(uuid.NewV4()).String()
	for name, tc := range map[string]struct {
		botID string
		err   error
		want  string
	}{
		"an error":        {"", errors.New("the database is away"), stored},
		"an empty answer": {"", nil, stored},
		"its account":     {stored, nil, stored},
		"another account": {another, nil, another},
	} {
		t.Run(name, func(t *testing.T) {
			withServiceSettings(t, &ServiceSettingsData{DiscordBotUserID: stored})
			nk := &discordTestNK{occTestNakamaModule: newOCCTestNakamaModule(), botID: tc.botID, signInErr: tc.err}
			g := newDiscordTestGateway(t, nk)

			require.Equal(t, tc.want, ServiceSettings().DiscordBotUserID)
			require.Equal(t, tc.want, g.bot.userID)
			kept := g.logs.FilterMessage("Error creating discordbot user, the stored bot user ID stays").Len()
			object := nk.objects[occStorageKey(SystemUserID, ServiceSettingsStorageCollection, ServiceSettingStorageKey)]
			if tc.botID == "" {
				require.Nil(t, object, "the settings were stored: %s", object.GetValue())
				require.Equal(t, 1, kept)
				return
			}
			var saved ServiceSettingsData
			require.NoError(t, json.Unmarshal([]byte(object.GetValue()), &saved))
			require.Equal(t, tc.want, saved.DiscordBotUserID)
			require.Zero(t, kept)
		})
	}
}
