package server

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"regexp"
	"time"

	"github.com/heroiclabs/nakama-common/runtime"
	"github.com/jackc/pgx/v5/pgtype"
	"golang.org/x/crypto/bcrypt"
)

// runtimeTokenHTTPPath lets a game client running EVR-Runtime get a Bearer token pair for the Nakama REST API
// (friends, profile RPCs) with the same credentials its game login already sends: `discordid` and `password`, which
// session_ws.go accepts on the EVR socket. The pair is the one device auth mints (mintDeviceAuthTokenPair), so it
// is refreshed the same way. No server key or HTTP key is needed: the password is the credential.
//
// Request (POST, JSON): {"discord_id": "...", "password": "..."}. Reply: deviceAuthTokenResponse, or 401.
// Attempts are limited per Discord ID (runtimeTokenPerMinute), wrong passwords included.
//
// Most players have no password: they link their headset with the code the login shows. Their game asks with
// {"login_key": "<64 hex digits>"}, a secret made for this run whose SHA-256 its login declared (evr.EVRRuntime.LoginKey).
// While that login is on this server the answer is an access token for its player, with "discord_id" and without a refresh
// token: the login is what it rests on, so the game asks again. 401 when no such login is here (yet).
const runtimeTokenHTTPPath = "/evr/runtime/token"

const (
	runtimeTokenPerMinute   = 6
	runtimeTokenMaxBody     = 1024
	runtimeTokenMaxPassword = 32 // session_ws.go truncates the same way
)

var (
	runtimeTokenDiscordIDPattern = regexp.MustCompile(`^[0-9]{15,20}$`)
	runtimeTokenLoginKeyPattern  = regexp.MustCompile(`^[0-9a-f]{64}$`)
)

var runtimeTokenLimiter = newDeviceAuthRateLimiter(runtimeTokenPerMinute, time.Minute)

var errRuntimeTokenDenied = errors.New("invalid credentials")

// runtimeTokenCheck returns the user id and username for (discordID, password), or errRuntimeTokenDenied.
type runtimeTokenCheck func(ctx context.Context, discordID, password string) (userID, username string, err error)

// runtimeTokenCheckDB checks the password against the account linked to discordID, as session_ws.go does
// (AuthenticateUsername): bcrypt of the stored password, and a disabled account is refused.
func runtimeTokenCheckDB(db *sql.DB) runtimeTokenCheck {
	return func(ctx context.Context, discordID, password string) (string, string, error) {
		userID, err := GetUserIDByDiscordID(ctx, db, discordID)
		if err != nil || userID == "" {
			return "", "", errRuntimeTokenDenied
		}
		var username string
		var hash []byte
		var disabled pgtype.Timestamptz
		row := db.QueryRowContext(ctx, "SELECT username, password, disable_time FROM users WHERE id = $1", userID)
		if err := row.Scan(&username, &hash, &disabled); err != nil {
			return "", "", errRuntimeTokenDenied
		}
		if len(hash) == 0 || (disabled.Valid && disabled.Time.Unix() != 0) {
			return "", "", errRuntimeTokenDenied
		}
		if bcrypt.CompareHashAndPassword(hash, []byte(password)) != nil {
			return "", "", errRuntimeTokenDenied
		}
		return userID, username, nil
	}
}

// runtimeTokenByLogin returns the player of the login that declared loginKey, or errRuntimeTokenDenied.
type runtimeTokenByLogin func(ctx context.Context, loginKey string) (userID, username, discordID string, err error)

// runtimeTokenLoginSession finds the login among this server's sessions. A login that was refused, or is not decided yet,
// has no key (SessionParameters.loginKey). One on a socket that was opened with an impersonation's token gets none: the
// new token would not carry the impersonated_by mark.
func runtimeTokenLoginSession(sessions SessionRegistry) runtimeTokenByLogin {
	return func(_ context.Context, loginKey string) (userID, username, discordID string, err error) {
		sum := sha256.Sum256([]byte(loginKey))
		declared := hex.EncodeToString(sum[:])
		err = errRuntimeTokenDenied
		sessions.Range(func(session Session) bool {
			s, ok := session.(*sessionWS)
			if !ok || s.Vars()["impersonated_by"] != "" {
				return true
			}
			params, ok := LoadParams(s.Context())
			if !ok {
				return true
			}
			// Not loginPayload: a login that is under way has that, and its user, before it is decided.
			login := params.loginKey.Load()
			if login == nil || login.Runtime == nil || login.Runtime.LoginKey != declared || params.loginSession != s || params.profile == nil {
				return true
			}
			if s.UserID().IsNil() || s.UserID().String() != params.profile.ID() || params.profile.IsDisabled() {
				return true
			}
			userID, username, discordID, err = params.profile.ID(), params.profile.Username(), params.profile.DiscordID(), nil
			return false
		})
		return userID, username, discordID, err
	}
}

// runtimeTokenEnabledLogin is byLogin without the players whose account was disabled after they logged in: a login keeps
// the profile it began with.
func runtimeTokenEnabledLogin(byLogin runtimeTokenByLogin, isDisabled accountDisabledCheck) runtimeTokenByLogin {
	return func(ctx context.Context, loginKey string) (userID, username, discordID string, err error) {
		if userID, username, discordID, err = byLogin(ctx, loginKey); err != nil {
			return "", "", "", err
		}
		disabled, err := isDisabled(ctx, userID)
		if err != nil {
			return "", "", "", fmt.Errorf("could not look up the account of the login: %w", err)
		}
		if disabled {
			return "", "", "", errRuntimeTokenDenied
		}
		return userID, username, discordID, nil
	}
}

// NewRuntimeTokenHTTPHandler serves runtimeTokenHTTPPath. `check` verifies the credentials, `mint` makes the reply;
// `byLogin` and `mintAccess` do so for a login key.
func NewRuntimeTokenHTTPHandler(logger runtime.Logger, limiter *deviceAuthRateLimiter, check runtimeTokenCheck,
	mint func(userID, username, discordID string) (string, error), byLogin runtimeTokenByLogin,
	mintAccess func(userID, username, discordID string) (string, error)) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		start := time.Now()
		rec := &routeRecorder{ResponseWriter: w}
		message := "runtime token request"
		fields := map[string]interface{}{}
		defer func() { recordRoute(logger, message, r, rec, start, fields) }()

		if r.Method != http.MethodPost {
			rec.Header().Set("Allow", http.MethodPost)
			http.Error(rec, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		body, err := io.ReadAll(io.LimitReader(r.Body, runtimeTokenMaxBody+1))
		if err != nil || len(body) > runtimeTokenMaxBody {
			http.Error(rec, "bad request", http.StatusBadRequest)
			return
		}
		var request struct {
			DiscordID string `json:"discord_id"`
			Password  string `json:"password"`
			LoginKey  string `json:"login_key"`
		}
		answer := func(reply string, err error, userID string) {
			if err != nil {
				message = "runtime token request failed"
				fields["error"] = err.Error()
				http.Error(rec, "internal error", http.StatusInternalServerError)
				return
			}
			fields["user_id"] = userID
			rec.Header().Set("Content-Type", "application/json")
			rec.Header().Set("Cache-Control", "no-store")
			_, _ = rec.Write([]byte(reply))
		}
		if json.Unmarshal(body, &request) == nil && runtimeTokenLoginKeyPattern.MatchString(request.LoginKey) {
			fields["by"] = "login"
			userID, username, discordID, err := byLogin(r.Context(), request.LoginKey)
			if err != nil && !errors.Is(err, errRuntimeTokenDenied) {
				answer("", err, "")
				return
			}
			if err != nil {
				message = "runtime token request denied"
				http.Error(rec, "not logged in", http.StatusUnauthorized)
				return
			}
			if !limiter.allow("login "+userID, time.Now()) {
				message = "runtime token request limited"
				http.Error(rec, "too many attempts, try again later", http.StatusTooManyRequests)
				return
			}
			reply, err := mintAccess(userID, username, discordID)
			answer(reply, err, userID)
			return
		}
		if json.Unmarshal(body, &request) != nil || !runtimeTokenDiscordIDPattern.MatchString(request.DiscordID) ||
			request.Password == "" {
			http.Error(rec, "bad request", http.StatusBadRequest)
			return
		}
		fields["discord_id"] = request.DiscordID
		if !limiter.allow(request.DiscordID, time.Now()) {
			message = "runtime token request limited"
			http.Error(rec, "too many attempts, try again later", http.StatusTooManyRequests)
			return
		}
		password := request.Password
		if len(password) > runtimeTokenMaxPassword {
			password = password[:runtimeTokenMaxPassword]
		}
		userID, username, err := check(r.Context(), request.DiscordID, password)
		if err != nil {
			message = "runtime token request denied"
			http.Error(rec, "invalid credentials", http.StatusUnauthorized)
			return
		}
		reply, err := mint(userID, username, request.DiscordID)
		answer(reply, err, userID)
	}
}

// RegisterRuntimeTokenHTTP registers runtimeTokenHTTPPath (POST) on the runtime's HTTP router.
func RegisterRuntimeTokenHTTP(logger runtime.Logger, db *sql.DB, nk runtime.NakamaModule, initializer runtime.Initializer) error {
	mint := func(userID, username, discordID string) (string, error) {
		pair, err := mintDeviceAuthTokenPair(nk, userID, username, discordID)
		if err != nil {
			return "", err
		}
		return deviceAuthTokenResponse(pair, userID, username), nil
	}
	mintAccess := func(userID, username, discordID string) (string, error) {
		pair, err := mintDeviceAuthTokenPair(nk, userID, username, discordID)
		if err != nil {
			return "", err
		}
		reply, err := json.Marshal(map[string]any{
			"access_token": pair.AccessToken,
			"token_type":   "Bearer",
			"expires_in":   int(time.Until(time.Unix(pair.AccessExpiry, 0)).Seconds()),
			"user_id":      userID,
			"username":     username,
			"discord_id":   discordID,
		})
		return string(reply), err
	}
	byLogin := func(context.Context, string) (string, string, string, error) {
		return "", "", "", errRuntimeTokenDenied
	}
	if goNK, ok := nk.(*RuntimeGoNakamaModule); ok && goNK.sessionRegistry != nil {
		byLogin = runtimeTokenLoginSession(goNK.sessionRegistry)
	}
	byLogin = runtimeTokenEnabledLogin(byLogin, accountDisabledDB(db))
	handler := NewRuntimeTokenHTTPHandler(logger, runtimeTokenLimiter, runtimeTokenCheckDB(db), mint, byLogin, mintAccess)
	return initializer.RegisterHttp(runtimeTokenHTTPPath, handler, http.MethodPost)
}
