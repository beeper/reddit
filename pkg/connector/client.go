package connector

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"net/url"
	"sync"
	"sync/atomic"
	"time"

	"github.com/rs/zerolog"
	"maunium.net/go/mautrix"
	"maunium.net/go/mautrix/bridgev2"
	"maunium.net/go/mautrix/bridgev2/networkid"
	"maunium.net/go/mautrix/bridgev2/status"
	"maunium.net/go/mautrix/id"

	"github.com/beeper/reddit/pkg/redditchat"
)

type RedditClient struct {
	main      *RedditConnector
	userLogin *bridgev2.UserLogin
	userID    networkid.UserID

	transport      *redditchat.Transport
	avatarClient   *http.Client
	reactionClient *http.Client
	rc             *redditchat.Client
	clientMu       sync.RWMutex
	session        *redditchat.RedditSession
	meta           *UserLoginMetadata

	syncMu     sync.Mutex
	syncCancel context.CancelFunc
	syncDone   chan struct{}
	// syncLoopMu is held by the running sync loop, so a loop started after a
	// timed-out Disconnect waits for the previous one to exit.
	syncLoopMu sync.Mutex

	authRejected atomic.Bool

	saveMu       sync.Mutex
	roomMu       sync.RWMutex
	rooms        map[id.RoomID]*RoomState
	directRooms  map[id.RoomID]bool
	directLoaded bool

	// blockNetMu serializes block-list requests so a refresh snapshot cannot
	// overwrite a newer mutation. blockMu guards only blockedUsers and is never
	// held across I/O, since chat info reads it on the sync path.
	blockNetMu   sync.Mutex
	blockMu      sync.Mutex
	blockedUsers map[networkid.UserID]bool

	typingMu sync.Mutex
	typing   map[networkid.PortalKey][]id.UserID

	avatarMu       sync.Mutex
	avatarURLs     map[networkid.UserID]string
	avatarFetching map[networkid.UserID]bool
	avatarRetryAt  time.Time
}

var _ bridgev2.NetworkAPI = (*RedditClient)(nil)

func NewRedditClient(rc *RedditConnector, login *bridgev2.UserLogin) (*RedditClient, error) {
	meta, ok := login.Metadata.(*UserLoginMetadata)
	if !ok || meta == nil {
		return nil, fmt.Errorf("unexpected login metadata type %T", login.Metadata)
	}
	transport := redditchat.NewTransportWithSettings(rc.httpClientSettings())
	mxClient, err := redditchat.NewWithTransport(meta.Credentials, transport)
	if err != nil {
		return nil, err
	}
	session, err := restoreSession(meta, transport)
	if err != nil {
		// A missing session jar is non-fatal — the user can still chat, they
		// just can't refresh the chat token without re-login. Log and continue.
		session = nil
	}
	client := &RedditClient{
		main:           rc,
		userLogin:      login,
		userID:         makeUserID(id.UserID(meta.Credentials.UserID)),
		transport:      transport,
		avatarClient:   redditchat.NewHTTPClient(nil, 30*time.Second, transport),
		reactionClient: newReactionHTTPClient(transport),
		rc:             mxClient,
		session:        session,
		meta:           meta,
	}
	if meta.SessionEnded != nil {
		client.authRejected.Store(true)
	}
	return client, nil
}

func restoreSession(meta *UserLoginMetadata, transport *redditchat.Transport) (*redditchat.RedditSession, error) {
	if meta.CookiesJSON == "" {
		return nil, errors.New("no cookies in metadata")
	}
	var cookies []*http.Cookie
	if err := json.Unmarshal([]byte(meta.CookiesJSON), &cookies); err != nil {
		return nil, err
	}
	jar, err := redditchat.NewCookieJar()
	if err != nil {
		return nil, err
	}
	httpClient := redditchat.NewHTTPClient(jar, 30*time.Second, transport)
	session, err := redditchat.NewRedditSession(httpClient, "", "")
	if err != nil {
		return nil, err
	}
	session.ClientVersion = meta.ClientVersion
	u, err := url.Parse(session.BaseURL)
	if err != nil {
		return nil, err
	}
	jar.RestoreCookies(u, cookies)
	return session, nil
}

func (r *RedditClient) Connect(ctx context.Context) {
	r.syncMu.Lock()
	defer r.syncMu.Unlock()
	if !r.IsLoggedIn() {
		if ended := r.sessionEnded(); ended != nil {
			r.userLogin.BridgeState.Send(*ended)
			return
		}
		r.userLogin.BridgeState.Send(status.BridgeState{
			StateEvent: status.StateBadCredentials,
			Error:      "reddit-no-auth",
			Message:    "Reddit credentials missing",
		})
		return
	}
	if r.syncCancel != nil {
		return
	}
	r.userLogin.BridgeState.Send(status.BridgeState{StateEvent: status.StateConnecting})
	syncCtx, cancel := context.WithCancel(r.userLogin.Log.WithContext(context.Background()))
	r.syncCancel = cancel
	r.syncDone = make(chan struct{})
	go r.runSync(syncCtx, r.syncDone)
}

func (r *RedditClient) Disconnect() {
	r.syncMu.Lock()
	cancel, done := r.syncCancel, r.syncDone
	r.syncCancel, r.syncDone = nil, nil
	r.syncMu.Unlock()
	if cancel != nil {
		cancel()
	}
	if done != nil {
		select {
		case <-done:
		case <-time.After(5 * time.Second):
		}
	}
	if r.transport != nil {
		r.transport.CloseIdleConnections()
	}
}

func (r *RedditClient) IsLoggedIn() bool {
	client := r.remote()
	return client != nil && client.Mautrix().AccessToken != "" && !r.authRejected.Load()
}

func (r *RedditClient) IsThisUser(ctx context.Context, userID networkid.UserID) bool {
	return r.userID == userID
}

func (r *RedditClient) LogoutRemote(ctx context.Context) {
	// Stop syncing first so a 401 after logout can't refresh the token again.
	r.Disconnect()
	if !r.IsLoggedIn() {
		return
	}
	if _, err := r.remote().Mautrix().Logout(ctx); err != nil {
		zerolog.Ctx(ctx).Warn().Err(err).Msg("Failed to log out of Reddit Matrix homeserver")
	}
	if r.transport != nil {
		r.transport.CloseIdleConnections()
	}
}

func cloneBridgeState(state status.BridgeState) status.BridgeState {
	state.Info = maps.Clone(state.Info)
	return state
}

func (r *RedditClient) sessionEnded() *status.BridgeState {
	r.saveMu.Lock()
	defer r.saveMu.Unlock()
	if r.meta == nil || r.meta.SessionEnded == nil {
		return nil
	}
	ended := cloneBridgeState(*r.meta.SessionEnded)
	return &ended
}

func (r *RedditClient) saveSessionEnded(ctx context.Context, state status.BridgeState) {
	stored := cloneBridgeState(state)
	saveCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer cancel()
	r.saveMu.Lock()
	defer r.saveMu.Unlock()
	if r.meta != nil {
		r.meta.SessionEnded = &stored
	}
	r.authRejected.Store(true)
	if r.meta == nil {
		return
	}
	if err := r.userLogin.Save(saveCtx); err != nil {
		zerolog.Ctx(ctx).Error().Err(err).Msg("Failed to save ended Reddit session state")
	}
}

var errRefreshAccountMismatch = errors.New("reddit session belongs to a different account; sign in again with the original account")

var errRefreshedTokenRejected = errors.New("reddit chat server keeps rejecting freshly minted chat tokens")

// refreshChatToken re-mints the Reddit Matrix access token using the saved
// Reddit session cookies. Called on 401 from the Matrix homeserver.
func (r *RedditClient) refreshChatToken(ctx context.Context) error {
	if r.session == nil {
		return redditchat.ErrSessionUnavailable
	}
	token, creds, err := redditchat.CredentialsFromRedditSession(ctx, r.session)
	if err != nil {
		return err
	}
	r.saveMu.Lock()
	expectedUserID := r.meta.Credentials.UserID
	expectedDeviceID := r.meta.Credentials.DeviceID
	r.saveMu.Unlock()
	if creds.UserID != expectedUserID || makeUserLoginID(id.UserID(creds.UserID)) != r.userLogin.ID {
		return errRefreshAccountMismatch
	}
	deviceResolved := creds.DeviceID != ""
	if !deviceResolved {
		creds.DeviceID = expectedDeviceID
	}
	newClient, err := redditchat.NewWithTransport(creds, r.transport)
	if err != nil {
		return err
	}
	cookies, err := serializeCookies(r.session)
	if err != nil {
		return fmt.Errorf("serialize refreshed Reddit session: %w", err)
	}
	r.saveMu.Lock()
	previousCreds, previousExpiry, previousCookies := r.meta.Credentials, r.meta.ChatTokenExpiry, r.meta.CookiesJSON
	r.meta.Credentials, r.meta.ChatTokenExpiry, r.meta.CookiesJSON = creds, token.Expires, cookies
	err = r.userLogin.Save(ctx)
	if err != nil {
		r.meta.Credentials, r.meta.ChatTokenExpiry, r.meta.CookiesJSON = previousCreds, previousExpiry, previousCookies
		r.saveMu.Unlock()
		zerolog.Ctx(ctx).Error().Err(err).Msg("Failed to save user login metadata")
		return fmt.Errorf("save refreshed Reddit session: %w", err)
	}
	r.saveMu.Unlock()
	r.clientMu.Lock()
	r.rc = newClient
	r.clientMu.Unlock()
	zerolog.Ctx(ctx).Debug().
		Bool("token_changed", creds.AccessToken != previousCreds.AccessToken).
		Bool("device_resolved", deviceResolved).
		Int64("expires", token.Expires).
		Int64("previous_expires", previousExpiry).
		Msg("Refreshed Reddit chat token")
	return nil
}

func refreshNeedsLogin(err error) bool {
	var httpErr *redditchat.LoginHTTPError
	return errors.Is(err, redditchat.ErrSessionUnavailable) || errors.Is(err, errRefreshAccountMismatch) || errors.Is(err, errRefreshedTokenRejected) ||
		(errors.As(err, &httpErr) && httpErr.StatusCode == http.StatusUnauthorized)
}

func (r *RedditClient) matrix() *mautrix.Client {
	return r.remote().Mautrix()
}

// A refreshed client is published as one immutable object. In-flight requests
// may finish on the old token; later requests always see the new client.
func (r *RedditClient) remote() *redditchat.Client {
	r.clientMu.RLock()
	defer r.clientMu.RUnlock()
	return r.rc
}
