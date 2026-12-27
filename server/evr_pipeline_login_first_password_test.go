package server

import (
	"cmp"
	"database/sql"
	"testing"

	"github.com/gofrs/uuid/v5"
	"github.com/heroiclabs/nakama/v3/server/evr"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"
	"golang.org/x/crypto/bcrypt"
)

// account is what the database holds of an account: the mail address and the password, which come and go together, and the
// whole row.
func (r *registrationRig) account(t *testing.T, id uuid.UUID) (email sql.NullString, password []byte, row string) {
	t.Helper()
	require.NoError(t, r.nk.db.QueryRow("SELECT email, password, u::text FROM users u WHERE id = $1", id).Scan(&email, &password, &row))
	return email, password, row
}

// The first password of an account comes with a login that is accepted, here from an address that the player has approved:
// the address of the game has it, and from then on it signs in the account.
func TestFirstPasswordComesWithAnAcceptedLogin(t *testing.T) {
	withServiceSettings(t, &ServiceSettingsData{})
	rig := newRegistrationRig(t, zap.NewNop())
	player := rig.player(t, "")
	addABot(t, rig, player)
	refusal(t, logIn(t, rig.dialGame(t, player, rig.key, player.address("first-password")), player.headset)) // it asks for approval
	approveAddress(t, rig, player)

	require.Equal(t, player.id, rig.loggedIn(t, logIn(t, rig.dialGame(t, player, rig.key, player.address("first-password")), player.headset)))
	email, password, _ := rig.account(t, player.id)
	require.Equal(t, player.id.String()+"@null.example.com", email.String)
	require.NoError(t, bcrypt.CompareHashAndPassword(password, []byte("first-password")))

	socket, session := rig.socketWith(t, &loginPlayer{id: player.id, name: player.name, discord: player.discord, password: "first-password"}, byPassword)
	require.Equal(t, player.id, session.UserID(), "it does not sign in the account")
	require.Equal(t, player.id, rig.loggedIn(t, logIn(t, socket.conn, player.headset)))
	refusal(t, logIn(t, rig.dialGame(t, player, rig.key, player.address("second-password")), player.headset))
	_, after, _ := rig.account(t, player.id)
	require.Equal(t, password, after)
}

// A login that brings a password and is refused, for whatever reason and however late, leaves the account as it was, without
// a password, and its socket too. So it is refused again the next time.
func TestRefusedLoginSetsNoPassword(t *testing.T) {
	for _, tc := range refusedLogins {
		if tc.password != "" {
			continue // it has one
		}
		t.Run(tc.why, func(t *testing.T) {
			settings := tc.settings
			withServiceSettings(t, &settings)
			rig := newRegistrationRig(t, zap.NewNop())
			rig.nk.storageIndex = &deniedAddress{}
			player := rig.player(t, "")
			tc.set(t, rig, player)
			_, _, before := rig.account(t, player.id)

			game := cmp.Or(tc.game, loginProfileJSON(pcBuild))
			for _, time := range []string{"the first time", "the second time"} {
				socket := rig.dialGame(t, player, rig.key, player.address("not-the-players"))
				answer := logInWith(t, socket, player.headset, game)
				assert.IsType(t, &evr.LoginFailure{}, answer, time)
				email, password, after := rig.account(t, player.id)
				assert.False(t, email.Valid, "%s: the account has a mail address", time)
				assert.Nil(t, password, "%s: the account has a password", time)
				assert.Equal(t, before, after, "%s: the account was changed", time)
			}
		})
	}
}

// An account that has a password keeps it, whatever password a login brings and by whatever it is signed in.
func TestLoginChangesNoPassword(t *testing.T) {
	withServiceSettings(t, &ServiceSettingsData{})
	rig := newRegistrationRig(t, zap.NewNop())
	player := rig.player(t, "the-players-own")
	_, before, _ := rig.account(t, player.id)
	token, _ := generateTokenWithExpiry(rig.nk.config.GetSession().EncryptionKey, uuid.Must(uuid.NewV4()).String(), 0, player.id.String(), player.name, nil, 1<<40)
	for _, tc := range []struct {
		name, key, password string
		accepted            bool
	}{
		{"its own password", rig.key, "the-players-own", true},
		{"a token and another password", token, "somebody-elses", true},
		{"another password", rig.key, "somebody-elses", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			answer := logIn(t, rig.dialGame(t, player, tc.key, player.address(tc.password)), player.headset)
			if tc.accepted {
				require.Equal(t, player.id, rig.loggedIn(t, answer))
			} else {
				refusal(t, answer)
			}
			_, after, _ := rig.account(t, player.id)
			require.Equal(t, before, after)
		})
	}
}
