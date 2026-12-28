package server

import (
	"cmp"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/gofrs/uuid/v5"
	"github.com/heroiclabs/nakama-common/runtime"
	"github.com/heroiclabs/nakama/v3/server/evr"
	"go.uber.org/zap"
)

// Logins that outlive a restart.
//
// The game logs in once. When its login socket drops with no request outstanding it opens a new one without logging in
// again, and goes on naming the login it had, on that socket and on its matching socket (nevr-runtime
// docs/reference/session-router.md, "A lost login session under a silent game", read from the game's own code). A login
// lives in this process's memory, so after a restart every socket that named one was closed, until the game showed
// "service unavailable" and its player started it again.
//
// So a login is stored when it is given out, and given back when a socket names one that this process does not hold: the
// player is put through the login again, by the same functions (processLoginRequest), with what their game sent then. The
// game is told nothing. What the login exchange alone can tell is what is stored; the rest is read again.
//
// The setting RestoreLoginSessions turns this on. While it is off, storeLogin and resumeLogin return before they do anything.

const (
	// StoredLoginCollection holds one object per device, for the last login it was given, owned by the system user, which no
	// client can read or write.
	StoredLoginCollection = "StoredLogins"
	// maxStoredLoginSize is the most bytes that are stored for a login. A game's takes about a thousand; a client can send
	// 128 times that (evr.MaxMessageLength). A login that takes more is not stored.
	maxStoredLoginSize = 4096
	// maxStoredLoginDevices is the most devices that an account whose logins are stored has. A player has a few, but one who
	// logs in with a token links every device id they claim (authenticateSession).
	maxStoredLoginDevices = 32

	defaultStoredLoginAge = 24 * time.Hour
	storedLoginPruneEvery = time.Hour

	// maxLoginRestores is how many logins are given back at once. After a restart every game comes back in the same
	// seconds, each login takes some twenty statements, and the database's connections are everybody's.
	maxLoginRestores = 16
	// defaultLoginRestoreWait is how long one waits for its turn, well inside a socket's pong wait (25 seconds): the socket
	// is not read meanwhile.
	defaultLoginRestoreWait = 10 * time.Second
	// maxFailedLoginLookups is how many logins a socket may name in vain; it is closed then. Not every request that names an
	// unknown login closes its socket by itself, and one login's id tells most of the next one's.
	maxFailedLoginLookups = 3

	// StreamLabelRestoredLogin is the stream of a login that was given back, by the id its game names it by. It is not the
	// login service's, on which a login is found by its user's id too, and that is no secret.
	StreamLabelRestoredLogin = "restoredlogin"
	// StreamLabelLobbyHeldLogin is the stream, by device, of a login that the game's matching socket was given back and whose
	// login socket has not said whose it is yet.
	StreamLabelLobbyHeldLogin = "lobbyheldlogin"
)

// storedLogin is what giving a login back takes that is nowhere but in the login exchange.
type storedLogin struct {
	LoginID       string            `json:"login"` // a keyed hash of it
	CreatedAt     time.Time         `json:"create_time"`
	UserID        string            `json:"user_id"`
	XPID          evr.EvrId         `json:"xpid"`
	ClientIP      string            `json:"client_ip"`
	Authenticated bool              `json:"authenticated,omitempty"` // its socket brought a password or a token
	TokenExpiry   int64             `json:"token_expiry,omitempty"`  // the token's, in Unix seconds
	Password      string            `json:"password_hmac,omitempty"` // a keyed hash of what the account's password is stored as, if it has one
	LoginProfile  *evr.LoginProfile `json:"login_data"`

	// From the login socket's URL (NewSessionWS).
	DisplayName       string   `json:"ign,omitempty"`
	Features          []string `json:"features,omitempty"`
	DisableEncryption bool     `json:"disable_encryption,omitempty"`
	DisableMAC        bool     `json:"disable_mac,omitempty"`
	Verbose           bool     `json:"verbose,omitempty"`

	version string // the stored object's
}

// StoredLoginAge is how old a login may be when it is given back.
func (g *ServiceSettingsData) StoredLoginAge() time.Duration {
	if g.RestoreLoginSessionsHours <= 0 {
		return defaultStoredLoginAge
	}
	return time.Duration(g.RestoreLoginSessionsHours) * time.Hour
}

// keyedHash is how the database holds what gives somebody a login. A login's id does: the ids are of version 1, and a bare
// hash of one can be searched. The kind keeps the hashes of different things apart, and from the tokens that the same key
// signs.
func (p *EvrPipeline) keyedHash(kind string, secret []byte) string {
	mac := hmac.New(sha256.New, []byte(p.config.GetSession().EncryptionKey))
	mac.Write([]byte("stored login, " + kind + ":"))
	mac.Write(secret)
	return hex.EncodeToString(mac.Sum(nil))
}

// keptLoginProfile is what is stored of what a client says at its login: everything that a login is made from. Its tokens
// are left out, which nothing reads and which are not ours to keep, and its plugin report, which only the line that logs a
// login reads. One entry of a nevr-runtime's report stays: it may be all that tells which runtime the client is.
func keptLoginProfile(said *evr.LoginProfile) *evr.LoginProfile {
	kept := *said
	kept.AccessToken, kept.Nonce = "", ""
	if kept.Runtime != nil {
		declared := *kept.Runtime
		declared.Plugins = nil
		kept.Runtime = &declared
	}
	kept.NevrPlugins = kept.NevrPlugins[:min(len(kept.NevrPlugins), 1)]
	return &kept
}

// storeLogin stores the login that session is about to be given, in the place of the last one of its device. One that
// cannot be stored is given out all the same. One of an impersonated session is not stored: a socket can be given a login
// back without the token it began with, and nothing would tell then that it is an impersonation.
func (p *EvrPipeline) storeLogin(ctx context.Context, logger *zap.Logger, session *sessionWS, params *SessionParameters) {
	if !ServiceSettings().RestoreLoginSessions || session.Vars()["impersonated_by"] != "" {
		return
	}
	params.loginID = session.id
	if err := p.writeStoredLogin(ctx, session, params); err != nil {
		logger.Warn("Failed to store the login; a restart will cost this player their login", zap.Error(err))
	}
}

func (p *EvrPipeline) writeStoredLogin(ctx context.Context, session *sessionWS, params *SessionParameters) error {
	_, password, err := p.deviceAccount(ctx, params.xpID)
	if err != nil {
		return err
	}
	data, err := json.Marshal(&storedLogin{
		LoginID:           p.keyedHash("login", session.id.Bytes()),
		CreatedAt:         time.Now().UTC(),
		UserID:            session.userID.String(),
		XPID:              params.xpID,
		ClientIP:          session.clientIP,
		Authenticated:     params.IsWebsocketAuthenticated || session.expiry != 0, // a password, or a token (its expiry)
		TokenExpiry:       session.expiry,
		Password:          password,
		LoginProfile:      keptLoginProfile(params.loginPayload),
		DisplayName:       params.userDisplayNameOverride,
		Features:          params.supportedFeatures,
		DisableEncryption: params.disableEncryption,
		DisableMAC:        params.disableMAC,
		Verbose:           params.relayOutgoing,
	})
	if err != nil {
		return err
	}
	if devices := len(params.profile.account.GetDevices()); len(data) > maxStoredLoginSize || devices > maxStoredLoginDevices {
		return fmt.Errorf("it takes %d bytes, for one of %d devices", len(data), devices)
	}
	_, err = p.nk.StorageWrite(ctx, []*runtime.StorageWrite{{
		Collection:      StoredLoginCollection,
		Key:             params.xpID.String(),
		UserID:          SystemUserID,
		Value:           string(data),
		PermissionRead:  runtime.STORAGE_PERMISSION_NO_READ,
		PermissionWrite: runtime.STORAGE_PERMISSION_NO_WRITE,
	}})
	return err
}

// deviceAccount is the account that a device is linked to, "" for none, and a keyed hash of what that account's password is
// stored as, "" if it has none: it tells whether the password is still the same, and nothing of the password.
func (p *EvrPipeline) deviceAccount(ctx context.Context, device evr.EvrId) (userID, password string, err error) {
	var stored []byte
	err = p.db.QueryRowContext(ctx, "SELECT u.id, u.password FROM user_device d JOIN users u ON u.id = d.user_id WHERE d.id = $1", device.String()).Scan(&userID, &stored)
	if errors.Is(err, sql.ErrNoRows) {
		return "", "", nil
	}
	if len(stored) != 0 {
		password = p.keyedHash("password", stored)
	}
	return userID, password, err
}

// dropStoredLogin deletes a stored login that can never be given back again. The device's next login, should there be one by
// now, stays.
func (p *EvrPipeline) dropStoredLogin(ctx context.Context, logger *zap.Logger, login *storedLogin) {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer cancel()
	if err := p.nk.StorageDelete(ctx, []*runtime.StorageDelete{{
		Collection: StoredLoginCollection, Key: login.XPID.String(), UserID: SystemUserID, Version: login.version,
	}}); err != nil {
		logger.Warn("Failed to delete a stored login", zap.Error(err))
	}
}

// startStoredLoginPrune deletes the logins that are too old to be given back, now and every hour. No login triggers it and
// the setting does not stop it: what was stored before RestoreLoginSessions was turned off goes the same way.
func (p *EvrPipeline) startStoredLoginPrune(ctx context.Context) {
	go func() {
		ticker := time.NewTicker(storedLoginPruneEvery)
		defer ticker.Stop()
		for {
			if _, err := p.db.ExecContext(ctx, "DELETE FROM storage WHERE collection = $1 AND user_id = $2 AND update_time < $3",
				StoredLoginCollection, SystemUserID, time.Now().Add(-ServiceSettings().StoredLoginAge())); err != nil {
				p.logger.Warn("Failed to prune the stored logins", zap.Error(err))
			}
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
			}
		}
	}()
}

// forgetStoredLogins deletes the stored logins of a player's devices: a moderator ended their login, and they are out until
// their game logs in again. DisconnectUserID calls it before it looks for the player's sessions, so that a game that comes
// back at once is given nothing, and after it closed a login session, whose login may have been stored in between.
func forgetStoredLogins(ctx context.Context, nk runtime.NakamaModule, userID string) {
	_nk, ok := nk.(*RuntimeGoNakamaModule)
	if !ok || !ServiceSettings().RestoreLoginSessions {
		return
	}
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer cancel()
	if _, err := _nk.db.ExecContext(ctx, "DELETE FROM storage WHERE collection = $1 AND user_id = $2 AND key IN (SELECT id FROM user_device WHERE user_id = $3)",
		StoredLoginCollection, SystemUserID, userID); err != nil {
		_nk.logger.Warn("Failed to forget the stored logins of a player", zap.String("uid", userID), zap.Error(err))
	}
}

// endedMeanwhile is whether a moderator ended a login while a session was being given it. The session is tracked by now. So
// either DisconnectUserID finds it there, or it deleted the stored login before.
func (p *EvrPipeline) endedMeanwhile(ctx context.Context, logger *zap.Logger, loginID uuid.UUID, device evr.EvrId) bool {
	if login, err := p.readStoredLogin(ctx, loginID, device); err == nil && login != nil {
		return false
	}
	p.countLoginRestore("ended")
	logger.Info("Login not given back", zap.String("reason", "ended"))
	return true
}

// sessionHolding is the session that holds a login that was given back, uuid.Nil for none: by the id the login's game
// names it by (StreamLabelRestoredLogin) or by its device (StreamLabelLobbyHeldLogin).
func sessionHolding(tracker Tracker, label string, subject uuid.UUID) uuid.UUID {
	if tracker == nil || subject.IsNil() {
		return uuid.Nil
	}
	if ids := tracker.ListLocalSessionIDByStream(PresenceStream{Mode: StreamModeService, Subject: subject, Label: label}); len(ids) > 0 {
		return ids[0]
	}
	return uuid.Nil
}

// isDevice is whether a request's sender is the device xpID. A device without a platform is an account id alone.
func isDevice(device, xpID evr.EvrId) bool {
	return device == xpID || device.PlatformCode == 0 && device.AccountId != 0 && device.AccountId == xpID.AccountId
}

// loginRestoreLock is which of the locks of loginRestores a device's account id takes. The id is mixed first: it may be
// a Discord id, and the low bits of those are nearly all the same.
func loginRestoreLock(accountID uint64) uint8 {
	return uint8(accountID * 0x9E3779B97F4A7C15 >> 56)
}

// resumeLogin gives a socket without a login the one it names, if this process does not hold it and it may still be given
// back. It reports whether the socket may stay: not when the login was found and its player may no longer log in, nor when
// the socket named too many logins in vain. In every other case the request goes on, to what a request without a login
// always got.
func (p *EvrPipeline) resumeLogin(logger *zap.Logger, session *sessionWS, in evr.Message) bool {
	if !ServiceSettings().RestoreLoginSessions {
		return true
	}
	var (
		loginID uuid.UUID
		device  evr.EvrId // the device the sender says it is
		lobby   bool      // it is the game's matching socket, not its login socket
	)
	switch m := in.(type) {
	case *evr.LoggedInUserProfileRequest:
		loginID, device = m.Session, m.EvrID
	case *evr.UpdateClientProfile:
		loginID, device = m.LoginSessionID, m.XPID
	case *evr.GenericMessage:
		loginID, device = m.Session, evr.EvrId{AccountId: m.AcctId}
	case *evr.RemoteLogSet:
		// It names no login, but it is what a silent login socket carries first. The game writes its whole login state
		// where the platform goes; the platform is the low four bits (nevr-runtime docs/reference/remote-log-set-evrid.md).
		device = evr.EvrId{PlatformCode: m.EvrID.PlatformCode & 0xf, AccountId: m.EvrID.AccountId}
	case evr.LobbySessionRequest:
		loginID, lobby = m.GetLoginSessionID(), true
		if xpi, ok := in.(evr.XPIdentifier); ok {
			device = xpi.GetEvrID()
		}
	default:
		return true
	}
	params, ok := LoadParams(session.Context())
	if !ok || params.loginSession != nil {
		return true
	}
	if !loginID.IsNil() && p.sessionRegistry.Get(loginID) != nil {
		return true // a login of this process
	}

	holder := func() uuid.UUID {
		if loginID.IsNil() {
			return sessionHolding(session.tracker, StreamLabelLobbyHeldLogin, device.UUID())
		}
		return sessionHolding(session.tracker, StreamLabelRestoredLogin, loginID)
	}
	if held := !holder().IsNil(); lobby && held || loginID.IsNil() && !held {
		return true // LobbySession finds a login that is held; a device alone is only looked up among those that wait for it
	}

	// A game's two sockets may name the login at the same moment: the second finds what the first was given.
	deadline := time.Now().Add(cmp.Or(p.loginRestoreWait, defaultLoginRestoreWait))
	lock := &p.loginRestores[loginRestoreLock(device.AccountId)]
	lock.Lock()
	defer lock.Unlock()
	if held := holder(); !held.IsNil() {
		stays := lobby || p.attachLoginSocket(logger, session, held, device) && (loginID.IsNil() || goesOn(session, in))
		return stays && session.maybeResetPingTimer() // it waited too, for the game's other socket
	}
	if loginID.IsNil() {
		return true
	}
	logger = logger.With(zap.String("stored_login", p.keyedHash("login", loginID.Bytes())[:12]), zap.Bool("lobby_socket", lobby))
	if refusal := p.waitForLoginRestore(session.Context(), deadline); refusal != "" {
		return p.refuseLogin(logger, session, refusal) && goesOn(session, in)
	}
	defer func() { <-p.loginRestoreSem }()
	return p.restoreLogin(logger, session, params, loginID, device, lobby) && goesOn(session, in)
}

// waitForLoginRestore takes one of the slots of loginRestoreSem, or says why it has none by the deadline. It takes none
// before the guilds are read, a second or more after the process asks for them: until then nobody is in a guild.
func (p *EvrPipeline) waitForLoginRestore(ctx context.Context, deadline time.Time) string {
	for p.guildGroupRegistry.Length() == 0 {
		if ctx.Err() != nil || time.Now().After(deadline) {
			return "starting"
		}
		time.Sleep(20 * time.Millisecond)
	}
	select {
	case p.loginRestoreSem <- struct{}{}:
		return ""
	default:
	}
	timer := time.NewTimer(time.Until(deadline))
	defer timer.Stop()
	select {
	case p.loginRestoreSem <- struct{}{}:
		return ""
	case <-timer.C:
	case <-ctx.Done():
	}
	return "busy"
}

// refuseLogin counts a login that a socket named and does not get, and reports whether the socket may stay. The request
// then goes on, to what a request without a login always got. The login stays stored, for when the game names it again.
func (p *EvrPipeline) refuseLogin(logger *zap.Logger, session *sessionWS, reason string) bool {
	p.countLoginRestore(reason)
	logger.Info("Login not given back", zap.String("reason", reason))
	return session.failedLoginLookups < maxFailedLoginLookups
}

// goesOn is whether a request goes on that named a login which its socket was not given. One that only a login can answer
// (evr.LoginIdentifier) does not on a socket that a token signed in: it would be taken for a request of a login, and the
// handlers read the profile that only a login loads.
func goesOn(session *sessionWS, in evr.Message) bool {
	_, needsLogin := in.(evr.LoginIdentifier)
	params, ok := LoadParams(session.Context())
	return !needsLogin || session.UserID().IsNil() || ok && params.profile != nil
}

// readStoredLogin reads the login of a device by its id, nil if the device has none or another one.
func (p *EvrPipeline) readStoredLogin(ctx context.Context, loginID uuid.UUID, device evr.EvrId) (*storedLogin, error) {
	var reads []*runtime.StorageRead
	for platform := evr.STM; platform <= evr.DMO; platform++ {
		if device.PlatformCode == platform || device.PlatformCode == 0 { // without one it is an account id alone (isDevice)
			reads = append(reads, &runtime.StorageRead{
				Collection: StoredLoginCollection, Key: evr.EvrId{PlatformCode: platform, AccountId: device.AccountId}.String(), UserID: SystemUserID,
			})
		}
	}
	objects, err := p.nk.StorageRead(ctx, reads)
	if err != nil {
		return nil, err
	}
	for _, object := range objects {
		login := &storedLogin{}
		if err := json.Unmarshal([]byte(object.GetValue()), login); err != nil {
			return nil, err
		}
		if hmac.Equal([]byte(login.LoginID), []byte(p.keyedHash("login", loginID.Bytes()))) && login.LoginProfile != nil {
			login.version = object.GetVersion()
			return login, nil
		}
	}
	return nil, nil
}

// storedLoginFor is the stored login that session may be given back, or why there is none.
//
// The id is not enough, since one id tells most of the next (version 1). The rest is what the fork takes for proof at a
// login: the device, still linked to the account, and an address that a login is accepted from (authorizeSession): the
// login's own, or one its player has authorized. A login that came with a password or a token is given back at its own
// address only, unless the socket brings them again; with the password it may then come from anywhere, as at a login.
//
// What a login does not outlive ends the stored one, which is deleted then: the device was unlinked, or the account's password
// was changed, set or taken away. A token stands for the socket that brought it until it expires. After that the login goes to
// whoever could log in without that token: a socket with a newer one or with the password, or any if the account has none.
func (p *EvrPipeline) storedLoginFor(ctx context.Context, logger *zap.Logger, session *sessionWS, params *SessionParameters, loginID uuid.UUID, device evr.EvrId) (*storedLogin, string) {
	login, err := p.readStoredLogin(ctx, loginID, device)
	if err != nil {
		return nil, "error"
	}
	if login == nil {
		return nil, "unknown"
	}
	settings := ServiceSettings()
	if time.Since(login.CreatedAt) > settings.StoredLoginAge() {
		return nil, "expired"
	}
	if settings.DisableLoginMessage != "" {
		return nil, "logins_disabled"
	}
	ended := ""
	if userID, password, err := p.deviceAccount(ctx, login.XPID); err != nil {
		return nil, "error"
	} else if userID != login.UserID {
		ended = "account"
	} else if password != login.Password {
		ended = "password"
	}
	if ended != "" {
		p.dropStoredLogin(ctx, logger, login)
		return nil, ended
	}
	if login.TokenExpiry != 0 && time.Now().Unix() >= login.TokenExpiry && login.Password != "" && session.UserID().String() != login.UserID {
		return nil, "token" // it stays stored: the game's other socket may bring a newer token
	}
	anonymous := session.UserID().IsNil()
	if !anonymous && session.UserID().String() != login.UserID {
		return nil, "account"
	}
	if session.clientIP != login.ClientIP && !params.IsWebsocketAuthenticated {
		history := NewLoginHistory(login.UserID)
		if login.Authenticated && anonymous || StorableRead(ctx, p.nk, login.UserID, history, false) != nil || !history.IsAuthorizedIP(session.clientIP) {
			return nil, "address"
		}
	}
	return login, ""
}

// restoreLogin puts the player of a stored login through the login again, on the socket that named it. A matching
// socket then is its own login session, as it is for a client on one connection, until attachLoginSocket.
func (p *EvrPipeline) restoreLogin(logger *zap.Logger, session *sessionWS, params *SessionParameters, loginID uuid.UUID, device evr.EvrId, lobby bool) bool {
	ctx := session.Context()
	login, refusal := p.storedLoginFor(ctx, logger, session, params, loginID, device)
	if refusal != "" {
		session.failedLoginLookups++
		return p.refuseLogin(logger, session, refusal)
	}

	params.loginSession, params.loginID = session, loginID
	params.xpID, params.loginPayload = login.XPID, login.LoginProfile
	params.userDisplayNameOverride, params.supportedFeatures = login.DisplayName, login.Features
	params.disableEncryption, params.disableMAC, params.relayOutgoing = login.DisableEncryption, login.DisableMAC, login.Verbose
	if login.Authenticated && session.UserID().IsNil() {
		// The login's password or token stands for its matching socket too, as it does in LobbySession.
		params.IsWebsocketAuthenticated = true
		session.Lock()
		session.userID = uuid.FromStringOrNil(login.UserID)
		session.Unlock()
	}
	params.restoring = true
	err := p.processLoginRequest(ctx, logger, session, params)
	params.restoring = false
	if err != nil {
		if errors.As(err, new(AccountDisabledError)) {
			p.dropStoredLogin(ctx, logger, login)
		}
		p.countLoginRestore("login_refused")
		logger.Info("Login not given back", zap.String("reason", "login_refused"), zap.Error(err))
		return false
	}

	ops := []*TrackerOp{{Stream: PresenceStream{Mode: StreamModeService, Subject: loginID, Label: StreamLabelRestoredLogin}}}
	if lobby {
		params.lobbySession = session
		ops = append(ops, &TrackerOp{Stream: PresenceStream{Mode: StreamModeService, Subject: params.xpID.UUID(), Label: StreamLabelLobbyHeldLogin}})
	}
	trackLogin(session, ops)
	if p.endedMeanwhile(ctx, logger, loginID, login.XPID) {
		return false
	}
	params.loginKey.Store(params.loginPayload)
	p.countLoginRestore("restored")
	session.logger.Info("Login given back", zap.String("stored_login", p.keyedHash("login", loginID.Bytes())[:12]), zap.Bool("lobby_socket", lobby),
		zap.Duration("login_age", time.Since(login.CreatedAt)))
	go p.rejoinResumedMatch(p.logger, session) // a match that went on without this process
	// Nobody read the socket while it waited for its turn, so no pong moved its read deadline, which may be over by now.
	return session.maybeResetPingTimer()
}

// loginStreams are the streams a login session is found on: those of initializeSession, and the id its game names it by.
func loginStreams(session *sessionWS, loginID uuid.UUID) []*TrackerOp {
	return []*TrackerOp{
		{Stream: PresenceStream{Mode: StreamModeService, Subject: session.userID, Label: StreamLabelLoginService}},
		{Stream: PresenceStream{Mode: StreamModeService, Subject: session.id, Label: StreamLabelLoginService}},
		{Stream: PresenceStream{Mode: StreamModeNotifications, Subject: session.userID}},
		{Stream: PresenceStream{Mode: StreamModeStatus, Subject: session.userID}},
		{Stream: PresenceStream{Mode: StreamModeService, Subject: loginID, Label: StreamLabelRestoredLogin}},
	}
}

func trackLogin(session *sessionWS, ops []*TrackerOp) {
	for _, op := range ops {
		op.Meta = PresenceMeta{Format: session.format, Username: session.Username()}
	}
	session.tracker.TrackMulti(session.Context(), session.id, ops, session.userID)
}

// attachLoginSocket gives a login that the game's matching socket was given back its login socket, once that one says
// whose it is. The two then stand as after a login on the one and LobbySession on the other. It reports whether the socket
// may stay.
func (p *EvrPipeline) attachLoginSocket(logger *zap.Logger, session *sessionWS, holder uuid.UUID, device evr.EvrId) bool {
	lobby, ok := p.sessionRegistry.Get(holder).(*sessionWS)
	if !ok {
		return true
	}
	params, ok := LoadParams(lobby.Context())
	if !ok || params.loginSession != lobby || params.lobbySession != lobby {
		return true // it has its login socket
	}
	// The same proof as in storedLoginFor, against the socket that gave it. Where a password or a token was given, by the
	// login or by the matching socket, only one that gives it too is the login socket. (A socket's token is known by its
	// expiry; IsWebsocketAuthenticated is not set for one.)
	sameCaller := session.clientIP == lobby.clientIP && !params.IsWebsocketAuthenticated && lobby.expiry == 0
	if userID := session.UserID(); !userID.IsNil() {
		sameCaller = userID == lobby.UserID()
	}
	if !sameCaller || !isDevice(device, params.xpID) {
		p.countLoginRestore("login_socket_refused")
		return true
	}

	if err := Secondary(session, lobby, false, false); err != nil {
		logger.Warn("Failed to attach the login socket", zap.Error(err))
		return true
	}
	params.loginSession = session
	session.statusRegistry.Follow(session.id, map[uuid.UUID]struct{}{session.userID: {}})
	trackLogin(session, loginStreams(session, params.loginID))
	session.statusTracked.Store(lobby.statusTracked.Swap(false))

	streams := []*PresenceStream{{Mode: StreamModeService, Subject: params.xpID.UUID(), Label: StreamLabelLobbyHeldLogin}}
	for _, op := range loginStreams(lobby, params.loginID) {
		streams = append(streams, &op.Stream)
	}
	lobby.tracker.UntrackMulti(lobby.id, streams, lobby.userID)
	go func(login context.Context) {
		<-login.Done()
		lobby.Close("echovr login session closed", runtime.PresenceReasonDisconnect)
	}(session.Context())
	if p.endedMeanwhile(session.Context(), logger, params.loginID, params.xpID) {
		return false
	}
	p.countLoginRestore("login_socket")
	session.logger.Info("Login socket attached to the login its matching socket was given back")
	return true
}

// countLoginRestore counts what became of a login that a socket named and this process did not hold.
func (p *EvrPipeline) countLoginRestore(result string) {
	p.nk.metrics.CustomCounter("login_restore", map[string]string{"result": result}, 1)
}
