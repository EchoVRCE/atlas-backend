package server

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/json"
	"errors"
	"math/big"
	"strings"
	"sync"
	"time"

	"github.com/heroiclabs/nakama-common/runtime"
	"github.com/jackc/pgx/v5/pgtype"
	"golang.org/x/time/rate"
)

const (
	DeviceAuthCollection = "DeviceAuth"
	DeviceAuthCodesKey   = "pendingCodes"
	DeviceAuthCodeExpiry = 5 * time.Minute

	// deviceAuthCodeLength is the number of characters in a device auth code.
	// Codes carry no separator.
	deviceAuthCodeLength = 4
	// deviceAuthCodeAlphabet excludes homoglyphs (0/O, 1/I/L, B/8).
	deviceAuthCodeAlphabet = "ACDEFGHJKMNPRSTUXYZ2345679"
	// deviceAuthCodeMaxAttempts bounds retries when a generated code collides
	// with a pending one.
	deviceAuthCodeMaxAttempts = 100

	// deviceAuthVerifyPerMinute caps device/auth/verify calls per user.
	deviceAuthVerifyPerMinute = 10

	// deviceAuthPollMissesPerMinute caps, per polling address and per code, the
	// device/auth/poll calls that name no code of the polling address.
	deviceAuthPollMissesPerMinute = 10
)

// deviceAuthMu serialises the load-modify-store cycles on the single storage
// object that holds every pending code, so two concurrent calls cannot both
// consume one code or overwrite each other's update. It is process-local.
var deviceAuthMu sync.Mutex

// deviceAuthVerifyLimiter limits device/auth/verify attempts per user. Wrong
// codes count: the limit is what makes a 4-character code hard to guess.
var deviceAuthVerifyLimiter = newDeviceAuthRateLimiter(deviceAuthVerifyPerMinute, time.Minute)

// deviceAuthPollAddressMisses and deviceAuthPollCodeMisses limit the misses of
// device/auth/poll: an unknown code, a code another address asked for, a code
// stored without an address. An address past its limit gets no answer until it
// refills, which keeps a code hard to guess for somebody behind the asker's own
// address. A code past its limit is refused to everybody but its asker, so a
// stranger cannot burn it; unknown codes are counted alike, so the refusal does
// not tell that a code exists.
var (
	deviceAuthPollAddressMisses = newDeviceAuthRateLimiter(deviceAuthPollMissesPerMinute, time.Minute)
	deviceAuthPollCodeMisses    = newDeviceAuthRateLimiter(deviceAuthPollMissesPerMinute, time.Minute)
)

// deviceAuthRateLimiter is a per-key token bucket (golang.org/x/time/rate, as
// used elsewhere in the EVR code) allowing `burst` events per `per`.
type deviceAuthRateLimiter struct {
	mu       sync.Mutex
	burst    int
	per      time.Duration
	limiters map[string]*rate.Limiter
}

func newDeviceAuthRateLimiter(burst int, per time.Duration) *deviceAuthRateLimiter {
	return &deviceAuthRateLimiter{burst: burst, per: per, limiters: make(map[string]*rate.Limiter)}
}

// allow reports whether key may make another attempt at time now.
func (l *deviceAuthRateLimiter) allow(key string, now time.Time) bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	// Drop buckets that have fully refilled; they are indistinguishable from new ones.
	if len(l.limiters) > 1024 {
		for k, lim := range l.limiters {
			if lim.TokensAt(now) >= float64(l.burst) {
				delete(l.limiters, k)
			}
		}
	}
	lim, ok := l.limiters[key]
	if !ok {
		lim = rate.NewLimiter(rate.Every(l.per/time.Duration(l.burst)), l.burst)
		l.limiters[key] = lim
	}
	return lim.AllowN(now, 1)
}

// spent reports whether key has no attempt left at time now; it uses none up.
func (l *deviceAuthRateLimiter) spent(key string, now time.Time) bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	lim, ok := l.limiters[key]
	return ok && lim.TokensAt(now) < 1
}

// DeviceAuthCode represents a pending device authorization code.
type DeviceAuthCode struct {
	Code         string    `json:"code"`
	Status       string    `json:"status"`        // "pending" or "verified"
	Token        string    `json:"token"`         // set when verified
	RefreshToken string    `json:"refresh_token"` // set when verified
	CreatedAt    time.Time `json:"created_at"`
	ExpiresAt    time.Time `json:"expires_at"`
	UserID       string    `json:"user_id,omitempty"`  // set when verified
	Username     string    `json:"username,omitempty"` // set when verified
	// ClientIP is the address that asked for the code, the only one that may poll
	// it. A code stored by a build that did not know this field has none.
	ClientIP string `json:"client_ip,omitempty"`
	// Absolute unix expiries of the two tokens above, set when verified.
	// ExpiresAt is the CODE's 5-minute lifetime and is a different thing --
	// deriving expires_in from it would report five minutes for a one-hour
	// token. Stored so the poll response can state RFC 6749 expires_in rather
	// than making the client decode the JWT or invent a lifetime.
	TokenExpiry        int64 `json:"token_expiry,omitempty"`
	RefreshTokenExpiry int64 `json:"refresh_token_expiry,omitempty"`
}

// loadDeviceAuthCodes loads all pending device auth codes from storage.
func loadDeviceAuthCodes(ctx context.Context, nk runtime.NakamaModule) (map[string]*DeviceAuthCode, error) {
	codes := make(map[string]*DeviceAuthCode)

	objs, err := nk.StorageRead(ctx, []*runtime.StorageRead{
		{
			Collection: DeviceAuthCollection,
			Key:        DeviceAuthCodesKey,
			UserID:     SystemUserID,
		},
	})
	if err != nil {
		return nil, err
	}
	if len(objs) != 0 {
		if err := json.Unmarshal([]byte(objs[0].Value), &codes); err != nil {
			return nil, err
		}
	}

	// Purge expired codes
	now := time.Now()
	changed := false
	for k, c := range codes {
		if now.After(c.ExpiresAt) {
			delete(codes, k)
			changed = true
		}
	}
	if changed {
		_ = storeDeviceAuthCodes(ctx, nk, codes)
	}

	return codes, nil
}

// storeDeviceAuthCodes writes device auth codes to storage.
func storeDeviceAuthCodes(ctx context.Context, nk runtime.NakamaModule, codes map[string]*DeviceAuthCode) error {
	data, err := json.Marshal(codes)
	if err != nil {
		return err
	}
	_, err = nk.StorageWrite(ctx, []*runtime.StorageWrite{
		{
			Collection:      DeviceAuthCollection,
			Key:             DeviceAuthCodesKey,
			UserID:          SystemUserID,
			Value:           string(data),
			PermissionRead:  0,
			PermissionWrite: 0,
		},
	})
	return err
}

// generateDeviceAuthCode generates a deviceAuthCodeLength-character code with
// no separator, drawn from deviceAuthCodeAlphabet.
// Uses crypto/rand for unpredictable codes (this is an authentication token).
func generateDeviceAuthCode() string {
	code := make([]byte, deviceAuthCodeLength)
	for i := range code {
		n, err := rand.Int(rand.Reader, big.NewInt(int64(len(deviceAuthCodeAlphabet))))
		if err != nil {
			panic("crypto/rand failed: " + err.Error())
		}
		code[i] = deviceAuthCodeAlphabet[n.Int64()]
	}
	return string(code)
}

// DeviceAuthRequestRpc generates a new device auth code.
// Public endpoint — no authentication required.
// Returns: { "code": "ABCD", "expires_in": 300 }
func DeviceAuthRequestRpc(ctx context.Context, logger runtime.Logger, db *sql.DB, nk runtime.NakamaModule, payload string) (string, error) {
	return deviceAuthRequest(ctx, logger, nk, generateDeviceAuthCode)
}

func deviceAuthRequest(ctx context.Context, logger runtime.Logger, nk runtime.NakamaModule, generate func() string) (string, error) {
	// Without an address there is nobody to give the answer to (DeviceAuthPollRpc).
	clientIP, _ := ctx.Value(runtime.RUNTIME_CTX_CLIENT_IP).(string)
	if clientIP == "" {
		logger.Error("Device auth code requested without a client address")
		return "", runtime.NewError("internal error", StatusInternalError)
	}

	deviceAuthMu.Lock()
	defer deviceAuthMu.Unlock()

	codes, err := loadDeviceAuthCodes(ctx, nk)
	if err != nil {
		logger.WithField("error", err).Error("Failed to load device auth codes")
		return "", runtime.NewError("internal error", StatusInternalError)
	}

	// Generate a unique code
	var code string
	for i := 0; i < deviceAuthCodeMaxAttempts; i++ {
		candidate := generate()
		if _, exists := codes[candidate]; !exists {
			code = candidate
			break
		}
	}
	if code == "" {
		logger.WithField("pending", len(codes)).Error("Could not generate a unique device auth code")
		return "", runtime.NewError("internal error", StatusInternalError)
	}

	now := time.Now()
	codes[code] = &DeviceAuthCode{
		Code:      code,
		Status:    "pending",
		CreatedAt: now,
		ExpiresAt: now.Add(DeviceAuthCodeExpiry),
		ClientIP:  clientIP,
	}

	if err := storeDeviceAuthCodes(ctx, nk, codes); err != nil {
		logger.WithField("error", err).Error("Failed to store device auth code")
		return "", runtime.NewError("internal error", StatusInternalError)
	}

	logger.Info("Device auth code generated") // not the code: whoever has it can poll for the token

	response, _ := json.Marshal(map[string]interface{}{
		"code":       code,
		"expires_in": int(DeviceAuthCodeExpiry.Seconds()),
	})
	return string(response), nil
}

// DeviceAuthPollRpc polls for the status of a device auth code.
// Public endpoint — no authentication required. A code is answered only to the
// address that asked for it; to any other it is an unknown code, and nothing is
// consumed. Such misses are limited per address and per code.
// Input: { "code": "ABCD" }
// Returns: { "status": "pending" } or { "status": "verified", "access_token": "...", "refresh_token": "..." }
func DeviceAuthPollRpc(ctx context.Context, logger runtime.Logger, db *sql.DB, nk runtime.NakamaModule, payload string) (string, error) {
	if payload == "" {
		return "", runtime.NewError("missing payload", StatusInvalidArgument)
	}

	var request struct {
		Code string `json:"code"`
	}
	if err := json.Unmarshal([]byte(payload), &request); err != nil {
		return "", runtime.NewError("invalid payload", StatusInvalidArgument)
	}

	code := strings.ToUpper(strings.TrimSpace(request.Code))
	if code == "" {
		return "", runtime.NewError("missing code", StatusInvalidArgument)
	}

	clientIP, _ := ctx.Value(runtime.RUNTIME_CTX_CLIENT_IP).(string)
	if deviceAuthPollAddressMisses.spent(clientIP, time.Now()) {
		return "", runtime.NewError("too many attempts, try again later", StatusResourceExhausted)
	}

	deviceAuthMu.Lock()
	defer deviceAuthMu.Unlock()

	codes, err := loadDeviceAuthCodes(ctx, nk)
	if err != nil {
		logger.WithField("error", err).Error("Failed to load device auth codes")
		return "", runtime.NewError("internal error", StatusInternalError)
	}

	entry, exists := codes[code]
	if !exists || entry.ClientIP == "" || entry.ClientIP != clientIP {
		if now := time.Now(); !deviceAuthPollAddressMisses.allow(clientIP, now) || !deviceAuthPollCodeMisses.allow(code, now) {
			return "", runtime.NewError("too many attempts, try again later", StatusResourceExhausted)
		}
		response, _ := json.Marshal(map[string]string{"status": "expired"})
		return string(response), nil
	}

	if time.Now().After(entry.ExpiresAt) {
		delete(codes, code)
		_ = storeDeviceAuthCodes(ctx, nk, codes)
		response, _ := json.Marshal(map[string]string{"status": "expired"})
		return string(response), nil
	}

	if entry.Status == "verified" {
		// Return the token and clean up
		// RFC 6749 §5.1 field names, plus `status` which is this flow's own.
		// `token` is retained and deprecated so deployed clients keep working;
		// nevr-runtime reads it today.
		response, _ := json.Marshal(map[string]interface{}{
			"status":                   "verified",
			"access_token":             entry.Token,
			"token_type":               "Bearer",
			"expires_in":               int(time.Until(time.Unix(entry.TokenExpiry, 0)).Seconds()),
			"refresh_token":            entry.RefreshToken,
			"refresh_token_expires_in": int(time.Until(time.Unix(entry.RefreshTokenExpiry, 0)).Seconds()),
			"user_id":                  entry.UserID,
			"username":                 entry.Username,
			"token":                    entry.Token, // deprecated: use access_token
		})

		// Delete the code — one-time use
		delete(codes, code)
		_ = storeDeviceAuthCodes(ctx, nk, codes)

		return string(response), nil
	}

	// Still pending
	response, _ := json.Marshal(map[string]string{"status": "pending"})
	return string(response), nil
}

// DeviceAuthVerifyRpc verifies a device auth code.
// Requires authentication — the calling user's identity is used to generate the token.
// Input: { "code": "ABCD" }
// Returns: { "status": "ok" }
//
// Limited to deviceAuthVerifyPerMinute attempts per user per minute; wrong
// codes count.
//
// Refused for an impersonated session, as in device/auth/issue: the code would
// get a pair without the impersonated_by mark, for 30 days.
func DeviceAuthVerifyRpc(ctx context.Context, logger runtime.Logger, db *sql.DB, nk runtime.NakamaModule, payload string) (string, error) {
	if err := refuseDisabledCaller(ctx, logger, db); err != nil {
		return "", err
	}
	lookup := func(ctx context.Context, userID string) (string, error) {
		return GetDiscordIDByUserID(ctx, db, userID)
	}
	return deviceAuthVerify(ctx, logger, nk, lookup, deviceAuthVerifyLimiter, payload)
}

func deviceAuthVerify(ctx context.Context, logger runtime.Logger, nk runtime.NakamaModule, lookupDiscordID discordIDLookup, limiter *deviceAuthRateLimiter, payload string) (string, error) {
	// Get the authenticated user's ID
	userID, ok := ctx.Value(runtime.RUNTIME_CTX_USER_ID).(string)
	if !ok || userID == "" {
		return "", runtime.NewError("authentication required", StatusUnauthenticated)
	}
	username, _ := ctx.Value(runtime.RUNTIME_CTX_USERNAME).(string)

	vars, _ := ctx.Value(runtime.RUNTIME_CTX_VARS).(map[string]string)
	if vars["impersonated_by"] != "" {
		return "", runtime.NewError("an impersonated session cannot approve a device code", StatusPermissionDenied)
	}

	// Every attempt counts, including malformed and wrong codes.
	if !limiter.allow(userID, time.Now()) {
		return "", runtime.NewError("too many attempts, try again later", StatusResourceExhausted)
	}

	if payload == "" {
		return "", runtime.NewError("missing payload", StatusInvalidArgument)
	}

	var request struct {
		Code string `json:"code"`
	}
	if err := json.Unmarshal([]byte(payload), &request); err != nil {
		return "", runtime.NewError("invalid payload", StatusInvalidArgument)
	}

	code := strings.ToUpper(strings.TrimSpace(request.Code))
	if len(code) != deviceAuthCodeLength {
		return "", runtime.NewError("invalid code format", StatusInvalidArgument)
	}

	deviceAuthMu.Lock()
	defer deviceAuthMu.Unlock()

	codes, err := loadDeviceAuthCodes(ctx, nk)
	if err != nil {
		logger.WithField("error", err).Error("Failed to load device auth codes")
		return "", runtime.NewError("internal error", StatusInternalError)
	}

	entry, exists := codes[code]
	if !exists || time.Now().After(entry.ExpiresAt) {
		if exists {
			delete(codes, code)
			_ = storeDeviceAuthCodes(ctx, nk, codes)
		}
		return "", runtime.NewError("code expired or not found", StatusNotFound)
	}

	if entry.Status != "pending" {
		return "", runtime.NewError("code already used", StatusInvalidArgument)
	}

	// Look up discord ID for token vars
	discordID, err := lookupDiscordID(ctx, userID)
	if err != nil {
		logger.WithFields(map[string]interface{}{"user_id": userID, "error": err}).Warn("Could not look up discord ID for user")
		discordID = ""
	}

	pair, err := mintDeviceAuthTokenPair(nk, userID, username, discordID)
	if err != nil {
		logger.WithField("error", err).Error("Failed to generate tokens for device auth")
		return "", err
	}
	token, refreshToken, tokenExpiry, refreshExpiry := pair.AccessToken, pair.RefreshToken, pair.AccessExpiry, pair.RefreshExpiry

	// Mark as verified with token
	entry.Status = "verified"
	entry.Token = token
	entry.RefreshToken = refreshToken
	entry.UserID = userID
	entry.Username = username
	entry.TokenExpiry = tokenExpiry
	entry.RefreshTokenExpiry = refreshExpiry

	if err := storeDeviceAuthCodes(ctx, nk, codes); err != nil {
		logger.WithField("error", err).Error("Failed to store verified device auth")
		return "", runtime.NewError("internal error", StatusInternalError)
	}

	logger.WithFields(map[string]interface{}{"username": username, "user_id": userID, "token_expiry": tokenExpiry}).Info("Device auth code verified")

	response, _ := json.Marshal(map[string]string{
		"status":   "ok",
		"username": username,
	})
	return string(response), nil
}

// Lifetimes of the tokens minted for device-auth-style sessions.
const (
	deviceAuthAccessTokenTTL  = 1 * time.Hour
	deviceAuthRefreshTokenTTL = 30 * 24 * time.Hour
)

// deviceAuthTokenPair is an access token and the long-lived refresh token that
// device/auth/refresh will accept for it.
type deviceAuthTokenPair struct {
	AccessToken   string
	RefreshToken  string
	AccessExpiry  int64 // absolute unix seconds
	RefreshExpiry int64 // absolute unix seconds
}

// mintDeviceAuthTokenPair is the one place that mints a device-auth token pair.
// The refresh token carries vars["refresh"]="true", which is exactly what
// device/auth/refresh requires; a token without it is refused there. Device
// verify, device refresh and device/auth/issue all mint through here so the
// three cannot drift apart.
func mintDeviceAuthTokenPair(nk runtime.NakamaModule, userID, username, discordID string) (*deviceAuthTokenPair, error) {
	return mintImpersonationTokenPair(nk, userID, username, discordID, "", 0)
}

// mintImpersonationTokenPair is mintDeviceAuthTokenPair for a pair that replaces
// one of admin/impersonate: both tokens name impersonatedBy, and neither outlives
// notAfter (unix seconds), the end of the pair it replaces. With impersonatedBy
// empty it is an ordinary pair.
func mintImpersonationTokenPair(nk runtime.NakamaModule, userID, username, discordID, impersonatedBy string, notAfter int64) (*deviceAuthTokenPair, error) {
	accessVars := map[string]string{}
	refreshVars := map[string]string{"refresh": "true"}
	if discordID != "" {
		accessVars["did"] = discordID
		refreshVars["did"] = discordID
	}

	now := time.Now()
	accessExpiry := now.Add(deviceAuthAccessTokenTTL).Unix()
	refreshExpiry := now.Add(deviceAuthRefreshTokenTTL).Unix()
	if impersonatedBy != "" {
		accessVars["impersonated_by"] = impersonatedBy
		refreshVars["impersonated_by"] = impersonatedBy
		accessExpiry, refreshExpiry = min(accessExpiry, notAfter), min(refreshExpiry, notAfter)
	}
	accessToken, _, err := nk.AuthenticateTokenGenerate(userID, username, accessExpiry, accessVars)
	if err != nil {
		return nil, runtime.NewError("failed to generate token", StatusInternalError)
	}
	refreshToken, _, err := nk.AuthenticateTokenGenerate(userID, username, refreshExpiry, refreshVars)
	if err != nil {
		return nil, runtime.NewError("failed to generate refresh token", StatusInternalError)
	}
	return &deviceAuthTokenPair{
		AccessToken:   accessToken,
		RefreshToken:  refreshToken,
		AccessExpiry:  accessExpiry,
		RefreshExpiry: refreshExpiry,
	}, nil
}

// discordIDLookup resolves a Nakama user ID to its Discord ID.
type discordIDLookup func(ctx context.Context, userID string) (string, error)

// accountDisabledCheck reports whether an account must get no token: it is
// disabled, or it does not exist.
type accountDisabledCheck func(ctx context.Context, userID string) (bool, error)

// accountDisabledDB reads the database on every call and keeps nothing, so a
// disabled account is refused from that moment on and after a restart.
func accountDisabledDB(db *sql.DB) accountDisabledCheck {
	return func(ctx context.Context, userID string) (bool, error) {
		var disabled pgtype.Timestamptz
		err := db.QueryRowContext(ctx, "SELECT disable_time FROM users WHERE id = $1", userID).Scan(&disabled)
		if errors.Is(err, sql.ErrNoRows) {
			return true, nil
		}
		if err != nil {
			return false, err
		}
		return disabled.Valid && disabled.Time.Unix() != 0, nil
	}
}

// refuseDisabledCaller returns the error for a caller whose account is disabled.
// The RPCs that turn the caller's access token into new tokens ask it first: an
// access token can still be accepted after the account was disabled.
func refuseDisabledCaller(ctx context.Context, logger runtime.Logger, db *sql.DB) error {
	userID, _ := ctx.Value(runtime.RUNTIME_CTX_USER_ID).(string)
	if userID == "" {
		return runtime.NewError("authentication required", StatusUnauthenticated)
	}
	disabled, err := accountDisabledDB(db)(ctx, userID)
	if err != nil {
		logger.WithFields(map[string]interface{}{"user_id": userID, "error": err}).Error("Could not look up the caller's account")
		return runtime.NewError("internal error", StatusInternalError)
	}
	if disabled {
		logger.WithField("user_id", userID).Info("Token refused: the caller's account is disabled")
		return runtime.NewError("authentication required", StatusUnauthenticated)
	}
	return nil
}

// deviceAuthTokenResponse renders a token pair as the RFC 6749 §5.1 body shared
// by device/auth/refresh and device/auth/issue.
//
// `expires_in` is SECONDS FROM NOW, not an absolute time -- without it a
// client has to decode the JWT or invent a lifetime, and nevr-runtime
// currently invents 30 days for the refresh token
// (nevr-runtime plugins/common/include/auth_token_refresh.h:88). A client
// guessing at a server's expiry policy is a defect waiting for the policy
// to change.
//
// `token` is retained, deprecated, so deployed clients keep working.
func deviceAuthTokenResponse(pair *deviceAuthTokenPair, userID, username string) string {
	response, _ := json.Marshal(map[string]interface{}{
		"access_token":             pair.AccessToken,
		"token_type":               "Bearer",
		"expires_in":               int(time.Until(time.Unix(pair.AccessExpiry, 0)).Seconds()),
		"refresh_token":            pair.RefreshToken,
		"refresh_token_expires_in": int(time.Until(time.Unix(pair.RefreshExpiry, 0)).Seconds()),
		"user_id":                  userID,
		"username":                 username,
		"token":                    pair.AccessToken, // deprecated: use access_token
	})
	return string(response)
}

// DeviceAuthRefreshRpc validates a device-auth refresh token (by JWT signature,
// NOT session cache) and issues a new token pair. This survives Nakama restarts
// because it only checks the JWT itself, not the in-memory session cache.
// Whether the account is disabled is read from the database each time.
func DeviceAuthRefreshRpc(ctx context.Context, logger runtime.Logger, db *sql.DB, nk runtime.NakamaModule, payload string) (string, error) {
	config := nk.(*RuntimeGoNakamaModule).config
	encryptionKey := []byte(config.GetSession().EncryptionKey)
	lookup := func(ctx context.Context, userID string) (string, error) {
		return GetDiscordIDByUserID(ctx, db, userID)
	}
	return deviceAuthRefresh(ctx, logger, nk, encryptionKey, lookup, accountDisabledDB(db), payload)
}

func deviceAuthRefresh(ctx context.Context, logger runtime.Logger, nk runtime.NakamaModule, encryptionKey []byte, lookupDiscordID discordIDLookup, isDisabled accountDisabledCheck, payload string) (string, error) {
	if payload == "" {
		return "", runtime.NewError("missing payload", StatusInvalidArgument)
	}

	// RFC 6749 §6 names this field `refresh_token`. This RPC originally took
	// `token`, which is why nevr-runtime sends that; both are accepted so no
	// deployed client breaks, and `refresh_token` is preferred when both are
	// present. New clients SHALL send `refresh_token`.
	var request struct {
		RefreshToken string `json:"refresh_token"`
		Token        string `json:"token"` // deprecated: pre-RFC field name
	}
	if err := json.Unmarshal([]byte(payload), &request); err != nil {
		return "", runtime.NewError("invalid payload: refresh_token required", StatusInvalidArgument)
	}
	refreshToken := request.RefreshToken
	if refreshToken == "" {
		refreshToken = request.Token
	}
	if refreshToken == "" {
		return "", runtime.NewError("invalid payload: refresh_token required", StatusInvalidArgument)
	}

	// Validate the refresh token JWT directly (signature + expiry)
	userID, username, tokenVars, exp, _, _, ok := parseToken(encryptionKey, refreshToken)
	if !ok {
		return "", runtime.NewError("invalid or expired refresh token", StatusUnauthenticated)
	}
	if userID.IsNil() || exp <= time.Now().UTC().Unix() {
		return "", runtime.NewError("refresh token expired", StatusUnauthenticated)
	}
	if tokenVars["refresh"] != "true" {
		return "", runtime.NewError("not a refresh token", StatusInvalidArgument)
	}

	// The token outlives the account's right to it: a disabled account gets the answer of an invalid token. An
	// impersonation is the account's and the developer's who asked for it.
	holders := []string{userID.String()}
	impersonatedBy := tokenVars["impersonated_by"]
	if impersonatedBy != "" {
		holders = append(holders, impersonatedBy)
	}
	for _, holder := range holders {
		if disabled, err := isDisabled(ctx, holder); err != nil {
			logger.WithFields(map[string]interface{}{"user_id": holder, "error": err}).Error("Could not look up the account for refresh")
			return "", runtime.NewError("internal error", StatusInternalError)
		} else if disabled {
			logger.WithField("user_id", holder).Info("Device auth refresh refused: the account is disabled")
			return "", runtime.NewError("invalid or expired refresh token", StatusUnauthenticated)
		}
	}

	// Look up discord ID for new token vars
	discordID, err := lookupDiscordID(ctx, userID.String())
	if err != nil {
		logger.WithField("error", err).Warn("Could not look up discord ID for refresh")
		discordID = ""
	}

	pair, err := mintImpersonationTokenPair(nk, userID.String(), username, discordID, impersonatedBy, exp)
	if err != nil {
		return "", err
	}

	logger.WithFields(map[string]interface{}{"username": username, "user_id": userID.String()}).Info("Device auth token refreshed")
	return deviceAuthTokenResponse(pair, userID.String(), username), nil
}

// DeviceAuthIssueRpc (device/auth/issue) exchanges the caller's authenticated
// session for a device-auth token pair, so a session that did not come from
// device login can refresh through device/auth/refresh.
//
// Why it exists: the built-in POST /v2/account/authenticate/custom (how the web
// app signs Discord users in) returns a refresh token that device/auth/refresh
// refuses -- it lacks vars["refresh"]=="true" -- and that the built-in refresh
// expires after session.refresh_token_expiry_sec (3600s by default). Nakama's
// after-authenticate hook cannot substitute for this: it receives the same
// *api.Session that is returned, but it fires for every custom-auth login
// (Steam, Apple, ...) and cannot tell a Discord login from those. The caller
// asks for this explicitly instead.
//
// Refused for callers whose session is itself a refresh token (it is not an
// access credential) or an impersonation (issuing would launder the 8-hour
// impersonation cap into 30 days).
//
// Request payload: none ("" or "{}"). Response: same body as device/auth/refresh.
func DeviceAuthIssueRpc(ctx context.Context, logger runtime.Logger, db *sql.DB, nk runtime.NakamaModule, payload string) (string, error) {
	if err := refuseDisabledCaller(ctx, logger, db); err != nil {
		return "", err
	}
	lookup := func(ctx context.Context, userID string) (string, error) {
		return GetDiscordIDByUserID(ctx, db, userID)
	}
	return deviceAuthIssue(ctx, logger, nk, lookup)
}

func deviceAuthIssue(ctx context.Context, logger runtime.Logger, nk runtime.NakamaModule, lookupDiscordID discordIDLookup) (string, error) {
	userID, ok := ctx.Value(runtime.RUNTIME_CTX_USER_ID).(string)
	if !ok || userID == "" {
		return "", runtime.NewError("authentication required", StatusUnauthenticated)
	}
	username, _ := ctx.Value(runtime.RUNTIME_CTX_USERNAME).(string)

	vars, _ := ctx.Value(runtime.RUNTIME_CTX_VARS).(map[string]string)
	if vars["refresh"] == "true" {
		return "", runtime.NewError("a refresh token cannot be exchanged for a session", StatusPermissionDenied)
	}
	if vars["impersonated_by"] != "" {
		return "", runtime.NewError("impersonated sessions cannot be made refreshable", StatusPermissionDenied)
	}

	discordID, err := lookupDiscordID(ctx, userID)
	if err != nil {
		logger.WithFields(map[string]interface{}{"user_id": userID, "error": err}).Warn("Could not look up discord ID for user")
		discordID = ""
	}

	pair, err := mintDeviceAuthTokenPair(nk, userID, username, discordID)
	if err != nil {
		logger.WithField("error", err).Error("Failed to generate tokens for device auth issue")
		return "", err
	}

	logger.WithFields(map[string]interface{}{"username": username, "user_id": userID}).Info("Device auth token pair issued")
	return deviceAuthTokenResponse(pair, userID, username), nil
}

// Status codes are defined in evr_runtime_rpc.go:
// StatusInvalidArgument, StatusNotFound, StatusUnauthenticated, StatusInternalError
