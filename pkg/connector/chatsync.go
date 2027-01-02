package connector

import (
	"context"
	"encoding/json"
	"errors"
	"math/rand/v2"
	"slices"
	"time"

	"github.com/rs/zerolog"
	"go.mau.fi/util/shape"
	"maunium.net/go/mautrix"
	"maunium.net/go/mautrix/bridgev2"
	"maunium.net/go/mautrix/bridgev2/database"
	"maunium.net/go/mautrix/bridgev2/networkid"
	"maunium.net/go/mautrix/bridgev2/simplevent"
	"maunium.net/go/mautrix/bridgev2/status"
	"maunium.net/go/mautrix/event"
	"maunium.net/go/mautrix/id"

	"github.com/beeper/reddit/pkg/redditchat"
)

const (
	syncRateLimitGrace     = time.Minute
	maxSyncRetryDelay      = 5 * time.Minute
	maxRejectedRefreshes   = 6
	blockSyncInterval      = time.Hour
	blockSyncRetryInterval = 15 * time.Minute
)

func syncRetryDelay(minDelay time.Duration, failures int) time.Duration {
	delay := min(minDelay<<min(failures, 10), maxSyncRetryDelay)
	return max(minDelay, delay/2+rand.N(delay/2+1))
}

// runSync is the long-poll loop that translates Reddit-Matrix sync responses
// into bridgev2 RemoteEvents. It exits when the context is cancelled.
func (r *RedditClient) runSync(ctx context.Context, done chan struct{}) {
	r.syncLoopMu.Lock()
	defer r.syncLoopMu.Unlock()
	defer func() {
		r.syncMu.Lock()
		if r.syncDone == done {
			r.syncCancel = nil
			r.syncDone = nil
		}
		close(done)
		r.syncMu.Unlock()
	}()
	if !r.IsLoggedIn() {
		if ended := r.sessionEnded(); ended != nil {
			r.userLogin.BridgeState.Send(*ended)
		}
		return
	}
	log := zerolog.Ctx(ctx)

	timeoutMS := r.main.Config.PollTimeoutMS()
	minBackoff := time.Duration(r.main.Config.ErrorBackoffSeconds()) * time.Second
	var nextBlockSync, rateLimitedSince time.Time
	var failures, rejectedRefreshes int
	var refreshed bool
	backOff := func() bool {
		failures++
		select {
		case <-time.After(syncRetryDelay(minBackoff, failures)):
			return true
		case <-ctx.Done():
			return false
		}
	}

	for {
		if err := ctx.Err(); err != nil {
			return
		}
		r.saveMu.Lock()
		since := r.meta.NextBatch
		if r.meta.RoomStateVersion < 4 {
			since = ""
		}
		r.saveMu.Unlock()
		resp, err := r.remote().Sync(ctx, since, timeoutMS)
		// Reddit sheds sync load with short 429 bursts while the session stays
		// healthy, so only a sustained run of them counts as a disconnect.
		if errors.Is(err, mautrix.MLimitExceeded) {
			if rateLimitedSince.IsZero() {
				rateLimitedSince = time.Now()
			}
			if time.Since(rateLimitedSince) < syncRateLimitGrace {
				log.Debug().Err(err).Msg("Sync rate limited, retrying")
				select {
				case <-time.After(minBackoff):
				case <-ctx.Done():
					return
				}
				continue
			}
		} else {
			rateLimitedSince = time.Time{}
		}
		if err != nil {
			if errors.Is(err, context.Canceled) {
				return
			}
			// An expired chat token may still have a renewable Reddit session.
			if isUnauthorized(err) {
				var refreshErr error
				if !refreshed {
					log.Debug().Err(err).
						Int("rejected_refreshes", rejectedRefreshes).
						Msg("Reddit chat server rejected the chat token, refreshing")
					refreshErr = r.refreshChatToken(ctx)
					if refreshErr == nil {
						refreshed = true
						continue
					}
				} else {
					refreshed = false
					rejectedRefreshes++
					log.Debug().Err(err).
						Int("rejected_refreshes", rejectedRefreshes).
						Msg("Reddit chat server rejected the refreshed chat token")
					if rejectedRefreshes >= maxRejectedRefreshes {
						refreshErr = errRefreshedTokenRejected
					}
				}
				if ctx.Err() != nil {
					return
				}
				if refreshNeedsLogin(refreshErr) {
					log.Warn().Err(refreshErr).Msg("Reddit session requires reauthentication")
					message := "Reddit session expired. Please sign in again."
					if errors.Is(refreshErr, errRefreshAccountMismatch) {
						message = "Reddit session belongs to a different account. Sign in again with the original account."
					}
					state := status.BridgeState{
						StateEvent: status.StateBadCredentials,
						Error:      "reddit-token-refresh-failed",
						Message:    message,
						Info:       map[string]any{"go_error": refreshErr.Error()},
						UserAction: status.UserActionRelogin,
					}
					r.saveSessionEnded(ctx, state)
					r.userLogin.BridgeState.Send(cloneBridgeState(state))
					return
				}
				// Provider outages, edge blocks, rate limits and local save failures
				// retain the existing session and retry through the native poll loop.
				// A refreshed token that is still rejected retries the same way, up to maxRejectedRefreshes.
				if refreshErr != nil {
					err = refreshErr
				}
			}
			withHTTPErrorShape(log.Warn().Err(err), err).Msg("Sync failed, backing off")
			r.userLogin.BridgeState.Send(status.BridgeState{
				StateEvent: status.StateTransientDisconnect,
				Error:      "reddit-sync-error",
				Message:    "Unable to synchronize Reddit chats. Retrying automatically.",
				Info:       map[string]any{"go_error": err.Error()},
			})
			if !backOff() {
				return
			}
			continue
		}
		refreshed, rejectedRefreshes = false, 0

		runBlockSync := func() bool {
			if r.session == nil || !time.Now().After(nextBlockSync) {
				return true
			}
			if blockErr := r.syncBlockedUsers(ctx); blockErr != nil {
				if ctx.Err() != nil {
					return false
				}
				withWireErrorShape(log.Warn().Err(blockErr), blockErr).Msg("Failed to synchronize Reddit block list")
				nextBlockSync = time.Now().Add(blockSyncRetryInterval)
			} else {
				nextBlockSync = time.Now().Add(blockSyncInterval)
			}
			return true
		}

		if since == "" && !runBlockSync() {
			return
		}

		err = r.handleSync(ctx, resp, &roomSnapshots{}, since != "")
		if err != nil {
			if ctx.Err() != nil {
				return
			}
			withHTTPErrorShape(log.Error().Err(err), err).Msg("Failed to process Reddit sync; retaining cursor")
			r.userLogin.BridgeState.Send(status.BridgeState{
				StateEvent: status.StateTransientDisconnect,
				Error:      "reddit-sync-apply-failed",
				Message:    "Unable to synchronize Reddit chat state. Retrying.",
				Info:       map[string]any{"go_error": err.Error()},
			})
			if !backOff() {
				return
			}
			continue
		}
		// All framework event calls have returned. Advance the native token;
		// event delivery and crash safety belong to bridgev2 and its runtime.
		r.saveMu.Lock()
		previousCursor, previousVersion := r.meta.NextBatch, r.meta.RoomStateVersion
		r.meta.NextBatch, r.meta.RoomStateVersion = resp.NextBatch, 4
		err = r.userLogin.Save(ctx)
		if err != nil {
			r.meta.NextBatch, r.meta.RoomStateVersion = previousCursor, previousVersion
		}
		r.saveMu.Unlock()
		if err != nil {
			zerolog.Ctx(ctx).Error().Err(err).Msg("Failed to save user login metadata")
			if !backOff() {
				return
			}
			continue
		}
		failures = 0
		// First successfully processed sync after (re)connect: mark connected.
		if r.userLogin.BridgeState.GetPrevUnsent().StateEvent != status.StateConnected {
			r.userLogin.BridgeState.Send(status.BridgeState{StateEvent: status.StateConnected})
		}
		if since != "" && !runBlockSync() {
			return
		}

	}
}

// Unbridgeable native data is skipped so it cannot hold the cursor forever.
// Any other failure retries the whole batch.
func (r *RedditClient) handleSync(ctx context.Context, resp *redditchat.SyncResponse, snapshots *roomSnapshots, incremental bool) error {
	r.applyAccountData(resp.AccountData.Events)
	unhidden, err := r.applyHiddenChatData(ctx, resp)
	if err != nil {
		return err
	}
	if incremental {
		if err = r.unhideChatsWithNewMessages(ctx, resp); err != nil {
			return err
		}
	}
	for roomID, joined := range resp.Rooms.Join {
		if r.meta.HiddenRooms[roomID] {
			continue
		}
		if err = skipUnbridgeable(ctx, r.handleRoomUpdate(ctx, roomID, joined, snapshots, incremental), roomID, nil); err != nil {
			return err
		}
	}
	for roomID, invited := range resp.Rooms.Invite {
		if r.meta.HiddenRooms[roomID] {
			continue
		}
		if err = skipUnbridgeable(ctx, r.handleInvitedRoom(ctx, roomID, invited), roomID, nil); err != nil {
			return err
		}
	}
	// Pending requests receive subsequent messages in rooms.peek. Process
	// invitation state first, then use the same queue/backfill path as joined
	// timelines. Membership comes from state, never from the response bucket.
	for roomID, peek := range resp.Rooms.Peek {
		if peek == nil || r.meta.HiddenRooms[roomID] || resp.Rooms.Join[roomID] != nil || resp.Rooms.Leave[roomID] != nil {
			continue
		}
		if len(peek.State.Events)+len(peek.Timeline.Events)+len(peek.Ephemeral.Events) == 0 {
			continue
		}
		if err = skipUnbridgeable(ctx, r.handleRoomUpdate(ctx, roomID, peek, snapshots, incremental), roomID, nil); err != nil {
			return err
		}
	}
	for roomID := range resp.Rooms.Leave {
		if err = r.handleLeftRoom(ctx, roomID); err != nil {
			return err
		}
	}
	if incremental && len(unhidden) > 0 {
		state, err := r.fetchRoomSnapshots(ctx, snapshots, unhidden)
		if err != nil {
			return err
		}
		return r.handleSync(ctx, state, snapshots, false)
	}
	return nil
}

func eventContentShape(evt *event.Event) []string {
	if evt == nil {
		return nil
	}
	if len(evt.Content.VeryRaw) > 0 {
		return shape.JSON(evt.Content.VeryRaw, 4)
	}
	if evt.Content.Raw == nil && evt.Content.Parsed == nil {
		return nil
	}
	raw, err := json.Marshal(&evt.Content)
	if err != nil {
		return nil
	}
	return shape.JSON(raw, 4)
}

func skipUnbridgeable(ctx context.Context, err error, roomID id.RoomID, evt *event.Event) error {
	if !isUnbridgeable(err) {
		return err
	}
	level := zerolog.WarnLevel
	if errors.Is(err, errKnownUnsupportedChatType) {
		level = zerolog.DebugLevel
	}
	if logEvt := zerolog.Ctx(ctx).WithLevel(level); logEvt.Enabled() {
		var eventID id.EventID
		logEvt = logEvt.Err(err).Stringer("room_id", roomID)
		if evt != nil {
			eventID = evt.ID
			logEvt = logEvt.Stringer("event_id", eventID).Stringer("event_type", evt.Type).Strs("content_shape", eventContentShape(evt))
		} else {
			logEvt = logEvt.Stringer("event_id", eventID)
		}
		applyUnbridgeableFields(logEvt, err).Msg("Skipping unbridgeable Reddit data")
	}
	return nil
}

func (r *RedditClient) applyHiddenChatData(ctx context.Context, resp *redditchat.SyncResponse) ([]id.RoomID, error) {
	var unhidden []id.RoomID
	// Apply account data before invitations: full native sync includes hidden
	// DMs in both peek and invite. Never mistake a preview for membership.
	for _, rooms := range []map[id.RoomID]*mautrix.SyncJoinedRoom{resp.Rooms.Join, resp.Rooms.Peek} {
		for roomID, room := range rooms {
			if room == nil {
				continue
			}
			for _, evt := range room.AccountData.Events {
				if evt == nil || evt.Type.Type != "com.reddit.hidden_chat" {
					continue
				}
				hidden, err := parseHiddenChat(evt)
				if err != nil {
					zerolog.Ctx(ctx).Warn().Err(err).Stringer("room_id", roomID).Stringer("event_id", evt.ID).Strs("content_shape", eventContentShape(evt)).Msg("Skipping unbridgeable Reddit hidden chat state")
					continue
				}
				if hidden {
					if r.meta.HiddenRooms == nil {
						r.meta.HiddenRooms = make(map[id.RoomID]bool)
					}
					r.meta.HiddenRooms[roomID] = true
					if err = r.handleLeftRoom(ctx, roomID); err != nil {
						return nil, err
					}
				} else {
					delete(r.meta.HiddenRooms, roomID)
					if resp.Rooms.Join[roomID] == nil && resp.Rooms.Invite[roomID] == nil {
						unhidden = append(unhidden, roomID)
					}
				}
			}
		}
	}
	return unhidden, nil
}

// Reddit keeps a hidden chat hidden only until someone sends another message.
func (r *RedditClient) unhideChatsWithNewMessages(ctx context.Context, resp *redditchat.SyncResponse) error {
	for _, rooms := range []map[id.RoomID]*mautrix.SyncJoinedRoom{resp.Rooms.Join, resp.Rooms.Peek} {
		for roomID, room := range rooms {
			// A hide in the same batch may be newer than its messages.
			if room == nil || !r.meta.HiddenRooms[roomID] || slices.ContainsFunc(room.AccountData.Events, isHiddenChatEvent) || !slices.ContainsFunc(room.Timeline.Events, isMessageEvent) {
				continue
			}
			err := r.matrix().SetRoomAccountData(ctx, roomID, "com.reddit.hidden_chat", map[string]bool{"hidden": false})
			if err != nil && !isPermanentHTTPError(err) {
				return wrapRedditError(err)
			} else if err != nil {
				withHTTPErrorShape(zerolog.Ctx(ctx).Warn().Err(err).Stringer("room_id", roomID), err).Msg("Failed to unhide Reddit chat natively")
			}
			delete(r.meta.HiddenRooms, roomID)
		}
	}
	return nil
}

func isMessageEvent(evt *event.Event) bool {
	return evt != nil && (evt.Type == event.EventMessage || evt.Type == event.EventSticker)
}

func isHiddenChatEvent(evt *event.Event) bool {
	return evt != nil && evt.Type.Type == "com.reddit.hidden_chat"
}

func parseHiddenChat(evt *event.Event) (bool, error) {
	var content struct {
		Hidden *bool `json:"hidden"`
	}
	raw, err := json.Marshal(&evt.Content)
	if err != nil {
		return false, err
	}
	if err = json.Unmarshal(raw, &content); err != nil {
		return false, err
	}
	if content.Hidden == nil {
		return false, errors.New("reddit hidden chat state has no hidden flag")
	}
	return *content.Hidden, nil
}

func (r *RedditClient) handleRoomUpdate(ctx context.Context, roomID id.RoomID, joined *mautrix.SyncJoinedRoom, snapshots *roomSnapshots, incremental bool) error {
	if joined == nil {
		return unbridgeable(errors.New("reddit sync contains a null room"))
	}
	state, portalKey, err := r.roomState(ctx, roomID, joined)
	if errors.Is(err, errMissingChatType) {
		if !roomHasStateOrTimeline(joined) {
			return nil
		}
		state, portalKey, err = r.resolveMissingRoomState(ctx, roomID, joined, snapshots, incremental && roomIsCreateOnly(joined))
		if errors.Is(err, errDeferredRoomState) {
			zerolog.Ctx(ctx).Debug().Stringer("room_id", roomID).Msg("Deferring newly created Reddit room without chat type")
			return nil
		}
	}
	if err != nil {
		return err
	}

	resync := r.joinedRoomEvent(state, portalKey, joined.Timeline.Limited)
	r.userLogin.QueueRemoteEvent(resync)

	for _, evt := range joined.Timeline.Events {
		if evt == nil {
			continue
		}
		if err = skipUnbridgeable(ctx, r.handleTimelineEvent(ctx, portalKey, evt), roomID, evt); err != nil {
			return err
		}
	}
	r.handleEphemeralEvents(ctx, portalKey, joined.Ephemeral.Events)
	return nil
}

func (r *RedditClient) handleInvitedRoom(ctx context.Context, roomID id.RoomID, invited *mautrix.SyncInvitedRoom) error {
	joined, err := r.inviteSnapshot(invited)
	if err != nil {
		return unbridgeable(err)
	}
	state, key, err := r.roomState(ctx, roomID, joined)
	if errors.Is(err, errMissingChatType) {
		state, key, err = r.resolveInvitedRoomState(ctx, roomID, invited, joined)
	}
	if err != nil {
		return err
	}
	request := r.pendingRequestEvent(state, key)
	// Receiving an invitation must never join the remote room. Only an
	// explicit acceptance or a user reply may cross that boundary.
	r.userLogin.QueueRemoteEvent(request)
	return nil
}

func (r *RedditClient) handleLeftRoom(ctx context.Context, roomID id.RoomID) error {
	portal, err := r.savedRoomPortal(ctx, roomID)
	if err != nil || portal == nil {
		return err
	}
	deletion := &simplevent.ChatDelete{
		EventMeta: simplevent.EventMeta{
			Type:      bridgev2.RemoteEventChatDelete,
			PortalKey: portal.PortalKey,
		},
		OnlyForMe: true,
	}
	r.userLogin.QueueRemoteEvent(deletion)
	return nil
}

func (r *RedditClient) handleTimelineEvent(ctx context.Context, portalKey networkid.PortalKey, evt *event.Event) error {
	if evt.Type == event.EventMessage || evt.Type == event.EventSticker || evt.Type == event.EventReaction || evt.Type == event.EventRedaction {
		if evt.ID == "" || evt.Sender == "" || (evt.RoomID != "" && makePortalID(evt.RoomID) != portalKey.ID) {
			return unbridgeable(errors.New("reddit timeline event has invalid room or event identity"))
		}
		if err := evt.Content.ParseRaw(evt.Type); err != nil && !errors.Is(err, event.ErrContentAlreadyParsed) {
			return unbridgeable(err)
		}
	}
	switch evt.Type {
	case event.EventMessage, event.EventSticker:
		return r.queueMessage(ctx, portalKey, evt)
	case event.EventRedaction:
		return r.queueRedaction(ctx, portalKey, evt)
	case event.EventReaction:
		return r.queueReaction(ctx, portalKey, evt)
	default:
		// Membership, name, avatar changes etc. are picked up by the next
		// ChatResync. Typing/receipts come through ephemeral events.
		if evt.StateKey == nil {
			if e := zerolog.Ctx(ctx).Debug(); e.Enabled() {
				e.Stringer("room_id", portalIDToRoomID(portalKey.ID)).
					Stringer("event_id", evt.ID).
					Stringer("event_type", evt.Type).
					Strs("content_shape", eventContentShape(evt)).
					Msg("Ignoring unhandled Reddit timeline event")
			}
		}
	}
	return nil
}

// Let bridgev2 choose the catch-up anchor and run FetchMessages, as Slack does.
func (r *RedditClient) joinedRoomEvent(state *RoomState, key networkid.PortalKey, limited bool) *simplevent.ChatResync {
	info := r.chatInfoFromState(state)
	return &simplevent.ChatResync{
		EventMeta: simplevent.EventMeta{Type: bridgev2.RemoteEventChatResync, PortalKey: key, CreatePortal: true},
		GetChatInfoFunc: func(ctx context.Context, _ *bridgev2.Portal) (*bridgev2.ChatInfo, error) {
			// Account block state may change while this room snapshot is queued.
			return r.addMemberAvatars(ctx, r.chatInfoFromState(state)), nil
		},
		CheckNeedsBackfillFunc: func(_ context.Context, latest *database.Message) (bool, error) {
			return info.CanBackfill && (limited || latest == nil), nil
		},
	}
}

func (r *RedditClient) queueMessage(ctx context.Context, key networkid.PortalKey, evt *event.Event) error {
	if evt.Unsigned.RedactedBecause != nil {
		removal, err := r.convertDeletedEvent(key, evt)
		if err != nil {
			return unbridgeable(err)
		}
		r.userLogin.QueueRemoteEvent(removal)
		return nil
	}
	r.userLogin.QueueRemoteEvent(&simplevent.Message[*event.Event]{
		EventMeta: simplevent.EventMeta{
			Type: bridgev2.RemoteEventMessage, PortalKey: key,
			Sender: r.makeSender(evt.Sender), CreatePortal: true,
			Timestamp: time.UnixMilli(evt.Timestamp), StreamOrder: evt.Timestamp,
		},
		ID: makeMessageID(evt.ID), TransactionID: networkid.TransactionID(evt.Unsigned.TransactionID),
		Data: evt,
		ConvertMessageFunc: func(ctx context.Context, portal *bridgev2.Portal, intent bridgev2.MatrixAPI, data *event.Event) (*bridgev2.ConvertedMessage, error) {
			converted, err := r.convertMessage(ctx, portal, intent, data)
			if isUnbridgeable(err) {
				logEvt := zerolog.Ctx(ctx).Warn().Err(err).
					Stringer("event_id", data.ID).
					Stringer("event_type", data.Type).
					Strs("content_shape", eventContentShape(data))
				applyUnbridgeableFields(logEvt, err).Msg("Failed to convert Reddit message")
			}
			return converted, err
		},
	})
	return nil
}

func (r *RedditClient) queueRedaction(ctx context.Context, key networkid.PortalKey, evt *event.Event) error {
	removal, err := r.convertRedaction(ctx, key, evt)
	if err != nil {
		return err
	}
	r.userLogin.QueueRemoteEvent(removal)
	return nil
}

func (r *RedditClient) queueReaction(ctx context.Context, key networkid.PortalKey, evt *event.Event) error {
	if evt.Unsigned.RedactedBecause != nil {
		// Old sync responses may retain the original reaction content.
		removal, err := r.convertDeletedEvent(key, evt)
		if err != nil {
			return unbridgeable(err)
		}
		r.userLogin.QueueRemoteEvent(removal)
		return nil
	}
	reaction, err := r.convertReaction(ctx, key, evt)
	if err != nil {
		return err
	}
	r.userLogin.QueueRemoteEvent(reaction)
	return nil
}

const redditDMPreset = "reddit_dm"

// isUnauthorized detects M_UNKNOWN_TOKEN responses so the sync loop can
// trigger a chat-token refresh.
func isUnauthorized(err error) bool {
	var httpErr mautrix.HTTPError
	if !errors.As(err, &httpErr) {
		return false
	}
	if httpErr.Response != nil && httpErr.Response.StatusCode == 401 {
		return true
	}
	if httpErr.RespError != nil {
		return httpErr.RespError.ErrCode == "M_UNKNOWN_TOKEN" || httpErr.RespError.ErrCode == "M_MISSING_TOKEN"
	}
	return false
}
