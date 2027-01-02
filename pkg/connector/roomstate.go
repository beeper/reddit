package connector

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"

	"github.com/rs/zerolog"
	"go.mau.fi/util/exmaps"
	"go.mau.fi/util/ptr"
	"go.mau.fi/util/shape"
	"maunium.net/go/mautrix"
	"maunium.net/go/mautrix/bridgev2"
	"maunium.net/go/mautrix/bridgev2/database"
	"maunium.net/go/mautrix/bridgev2/networkid"
	"maunium.net/go/mautrix/event"
	"maunium.net/go/mautrix/id"
)

// RoomState is the current projection of Reddit's sync state. Reddit supplies
// state events in the timeline too, and doesn't implement joined_members.
// Persist this projection so incremental syncs don't change a portal's identity.
type RoomState struct {
	Type         string                         `json:"type"`
	Name         *string                        `json:"name,omitempty"`
	Topic        *string                        `json:"topic,omitempty"`
	Members      map[id.UserID]RoomMember       `json:"members"`
	JoinedCount  *int                           `json:"joined_count,omitempty"`
	InvitedCount *int                           `json:"invited_count,omitempty"`
	PowerLevels  *event.PowerLevelsEventContent `json:"power_levels,omitempty"`
}

type RoomMember struct {
	Name       string           `json:"name,omitempty"`
	Membership event.Membership `json:"membership"`
}

const missingChatTypeSentinel = "missing_chat_type"

var (
	errMissingChatType          = errors.New("reddit sync is missing chat type; refusing to guess a recipient")
	errUnsupportedChatType      = errors.New("unsupported Reddit chat type")
	errKnownUnsupportedChatType = errors.New("known unsupported Reddit chat type")
	errDeferredRoomState        = errors.New("reddit room state is still initializing")
)

func isSupportedChatType(chatType string) bool {
	return chatType == "direct" || chatType == "private_group" || chatType == "reddit_titled_direct"
}

func isOneToOneChatType(chatType string) bool {
	return chatType == "direct" || chatType == "reddit_titled_direct"
}

func mergeRoomState(previous *RoomState, joined *mautrix.SyncJoinedRoom) (*RoomState, error) {
	next := &RoomState{Members: make(map[id.UserID]RoomMember)}
	if previous != nil {
		*next = *previous
		next.Members = maps.Clone(previous.Members)
		if next.Members == nil {
			next.Members = make(map[id.UserID]RoomMember)
		}
	}
	wrapStateErr := func(evt *event.Event, err error) error {
		return unbridgeableWith(err, func(e *zerolog.Event) {
			if evt.ID != "" {
				e.Stringer("state_event_id", evt.ID)
			}
			e.Stringer("event_type", evt.Type).Strs("content_shape", eventContentShape(evt))
		})
	}
	for _, list := range roomEventLists(joined) {
		for _, evt := range list {
			if evt == nil || evt.StateKey == nil {
				continue
			}
			data, err := json.Marshal(&evt.Content)
			if err != nil {
				return nil, wrapStateErr(evt, fmt.Errorf("encode room state: %w", err))
			}
			switch evt.Type.Type {
			case "com.reddit.chat.type":
				var content struct {
					Type string `json:"type"`
				}
				if err = json.Unmarshal(data, &content); err != nil {
					return nil, wrapStateErr(evt, err)
				}
				if content.Type == "" {
					continue
				}
				if next.Type != "" && next.Type != content.Type {
					return nil, wrapStateErr(evt, errors.New("reddit chat type changed; portal migration required"))
				}
				next.Type = content.Type
			case "m.room.member":
				var content event.MemberEventContent
				if err = json.Unmarshal(data, &content); err != nil {
					return nil, wrapStateErr(evt, err)
				}
				uid := id.UserID(*evt.StateKey)
				if _, _, err = uid.Parse(); err != nil {
					return nil, wrapStateErr(evt, errors.New("invalid Reddit room member ID"))
				}
				if content.Membership == event.MembershipJoin || content.Membership == event.MembershipInvite {
					member := next.Members[uid]
					member.Membership = content.Membership
					if content.Displayname != "" {
						member.Name = content.Displayname
					}
					next.Members[uid] = member
				} else if content.Membership == event.MembershipLeave || content.Membership == event.MembershipBan {
					delete(next.Members, uid)
				} else {
					return nil, wrapStateErr(evt, errors.New("unsupported Reddit member state"))
				}
			case "m.room.name":
				var content event.RoomNameEventContent
				if err = json.Unmarshal(data, &content); err != nil {
					return nil, wrapStateErr(evt, err)
				}
				next.Name = ptr.Ptr(content.Name)
			case "m.room.topic":
				var content event.TopicEventContent
				if err = json.Unmarshal(data, &content); err != nil {
					return nil, wrapStateErr(evt, err)
				}
				next.Topic = ptr.Ptr(content.Topic)
			case "m.room.power_levels":
				var content event.PowerLevelsEventContent
				if err = json.Unmarshal(data, &content); err != nil {
					return nil, wrapStateErr(evt, err)
				}
				next.PowerLevels = &content
			}
		}
	}
	if joined.Summary.JoinedMemberCount != nil {
		next.JoinedCount = joined.Summary.JoinedMemberCount
	}
	if joined.Summary.InvitedMemberCount != nil {
		next.InvitedCount = joined.Summary.InvitedMemberCount
	}
	return next, nil
}

func eventStateTypes(lists ...[]*event.Event) []string {
	types := exmaps.Set[string]{}
	for _, list := range lists {
		for _, evt := range list {
			if evt != nil && evt.StateKey != nil && evt.Type.Type != "" {
				types.Add(evt.Type.Type)
			}
		}
	}
	if len(types) == 0 {
		return nil
	}
	return shape.Keys(types)
}

func roomEventLists(joined *mautrix.SyncJoinedRoom) [][]*event.Event {
	if joined == nil {
		return nil
	}
	lists := [][]*event.Event{joined.State.Events, joined.Timeline.Events}
	if joined.StateAfter != nil {
		lists = append(lists, joined.StateAfter.Events)
	}
	return lists
}

func roomStateTypes(joined *mautrix.SyncJoinedRoom) []string {
	if joined == nil {
		return nil
	}
	return eventStateTypes(roomEventLists(joined)...)
}

func inviteStateTypes(invited *mautrix.SyncInvitedRoom) []string {
	if invited == nil {
		return nil
	}
	return eventStateTypes(invited.State.Events)
}

func roomChatTypeShape(joined *mautrix.SyncJoinedRoom) []string {
	if joined == nil {
		return nil
	}
	var latest *event.Event
	for _, list := range roomEventLists(joined) {
		for _, evt := range list {
			if evt != nil && evt.StateKey != nil && evt.Type.Type == "com.reddit.chat.type" {
				latest = evt
			}
		}
	}
	return eventContentShape(latest)
}

func chatTypeChanged(current string, joined *mautrix.SyncJoinedRoom) bool {
	for _, list := range roomEventLists(joined) {
		for _, evt := range list {
			if evt == nil || evt.StateKey == nil || evt.Type.Type != "com.reddit.chat.type" {
				continue
			}
			data, err := json.Marshal(&evt.Content)
			if err != nil {
				continue
			}
			var content struct {
				Type string `json:"type"`
			}
			if json.Unmarshal(data, &content) == nil && content.Type != "" && content.Type != current {
				return true
			}
		}
	}
	return false
}

func hasPartialRoomState(state *RoomState) bool {
	return len(state.Members) > 0 || state.Name != nil || state.Topic != nil || state.PowerLevels != nil || state.JoinedCount != nil || state.InvitedCount != nil
}

func roomHasStateOrTimeline(joined *mautrix.SyncJoinedRoom) bool {
	return len(joined.State.Events) > 0 || len(joined.Timeline.Events) > 0 ||
		(joined.StateAfter != nil && len(joined.StateAfter.Events) > 0)
}

func roomIsCreateOnly(joined *mautrix.SyncJoinedRoom) bool {
	if joined == nil {
		return false
	}
	for _, evt := range joined.Timeline.Events {
		if evt != nil && evt.StateKey == nil {
			return false
		}
	}
	for _, list := range roomEventLists(joined) {
		for _, evt := range list {
			if evt != nil && evt.StateKey != nil && evt.Type.Type == event.StateCreate.Type {
				return true
			}
		}
	}
	return false
}

func hasNonEmptyContent(evt *event.Event) bool {
	if evt == nil || evt.Unsigned.RedactedBecause != nil {
		return false
	}
	data, err := json.Marshal(&evt.Content)
	if err != nil {
		return false
	}
	var fields map[string]any
	return json.Unmarshal(data, &fields) == nil && len(fields) > 0
}

type roomStateInspection struct {
	explicitType      string
	chatTypeEvent     *event.Event
	hasChannel        bool
	hasSubreddit      bool
	joinRule          string
	historyVisibility string
	createEvent       *event.Event
	hasDirectMember   bool
}

func (i roomStateInspection) unsupportedInferredType() string {
	if i.hasChannel || (i.joinRule != "" && i.joinRule != string(event.JoinRuleInvite)) {
		return "community"
	}
	if i.hasSubreddit {
		return "reddit_modmail"
	}
	return ""
}

func inspectEventLists(lists ...[]*event.Event) roomStateInspection {
	var out roomStateInspection
	for _, list := range lists {
		for _, evt := range list {
			if evt == nil || evt.StateKey == nil {
				continue
			}
			switch evt.Type.Type {
			case "com.reddit.chat.type":
				out.chatTypeEvent = evt
				if data, err := json.Marshal(&evt.Content); err == nil {
					var content struct {
						Type string `json:"type"`
					}
					if json.Unmarshal(data, &content) == nil && content.Type != "" {
						out.explicitType = content.Type
					}
				}
			case "com.reddit.channel":
				if hasNonEmptyContent(evt) {
					out.hasChannel = true
				}
			case "com.reddit.subreddit":
				if hasNonEmptyContent(evt) {
					out.hasSubreddit = true
				}
			case event.StateJoinRules.Type:
				if data, err := json.Marshal(&evt.Content); err == nil {
					var content event.JoinRulesEventContent
					if json.Unmarshal(data, &content) == nil {
						out.joinRule = string(content.JoinRule)
					}
				}
			case event.StateHistoryVisibility.Type:
				if data, err := json.Marshal(&evt.Content); err == nil {
					var content event.HistoryVisibilityEventContent
					if json.Unmarshal(data, &content) == nil {
						out.historyVisibility = string(content.HistoryVisibility)
					}
				}
			case event.StateCreate.Type:
				out.createEvent = evt
			case event.StateMember.Type:
				if data, err := json.Marshal(&evt.Content); err == nil {
					var content event.MemberEventContent
					if json.Unmarshal(data, &content) == nil && content.IsDirect {
						out.hasDirectMember = true
					}
				}
			}
		}
	}
	return out
}

func (r *RedditClient) applyAccountData(events []*event.Event) {
	for _, evt := range events {
		if evt == nil || evt.Type.Type != event.AccountDataDirectChats.Type {
			continue
		}
		data, err := json.Marshal(&evt.Content)
		if err != nil {
			continue
		}
		var content event.DirectChatsEventContent
		if err = json.Unmarshal(data, &content); err != nil {
			continue
		}
		r.setDirectRooms(content, true)
	}
}

func roomClassificationStateChanged(joined *mautrix.SyncJoinedRoom) bool {
	for _, list := range roomEventLists(joined) {
		for _, evt := range list {
			if evt == nil || evt.StateKey == nil {
				continue
			}
			switch evt.Type.Type {
			case "com.reddit.chat.type", "com.reddit.channel", "com.reddit.subreddit",
				event.StateMember.Type, event.StateRoomName.Type, event.StateJoinRules.Type:
				return true
			}
		}
	}
	return false
}

func (r *RedditClient) setDirectRooms(content event.DirectChatsEventContent, overwrite bool) {
	direct := make(map[id.RoomID]bool)
	for _, rooms := range content {
		for _, roomID := range rooms {
			if roomID != "" {
				direct[roomID] = true
			}
		}
	}
	r.roomMu.Lock()
	if overwrite || !r.directLoaded {
		previousDirect := r.directRooms
		r.directRooms = direct
		r.directLoaded = true
		for roomID, state := range r.rooms {
			if state != nil && state.Type == missingChatTypeSentinel && previousDirect[roomID] != direct[roomID] {
				preserved := *state
				preserved.Type = ""
				preserved.Members = maps.Clone(state.Members)
				r.rooms[roomID] = &preserved
			}
		}
	}
	r.roomMu.Unlock()
}

func (r *RedditClient) isDirectRoom(ctx context.Context, roomID id.RoomID) (isDirect, known bool, err error) {
	r.roomMu.RLock()
	loaded := r.directLoaded
	isDirect = r.directRooms[roomID]
	r.roomMu.RUnlock()
	if loaded {
		return isDirect, true, nil
	}
	var content event.DirectChatsEventContent
	err = r.matrix().GetAccountData(ctx, event.AccountDataDirectChats.Type, &content)
	if err != nil {
		if errors.Is(err, mautrix.MNotFound) {
			r.setDirectRooms(nil, false)
			return false, true, nil
		}
		if isPermanentHTTPError(err) {
			return false, false, nil
		}
		return false, false, err
	}
	r.setDirectRooms(content, false)
	r.roomMu.RLock()
	isDirect = r.directRooms[roomID]
	r.roomMu.RUnlock()
	return isDirect, true, nil
}

func (r *RedditClient) cacheUnsupportedRoom(roomID id.RoomID, chatType string, merged *RoomState) {
	r.roomMu.Lock()
	defer r.roomMu.Unlock()
	if r.rooms == nil {
		r.rooms = make(map[id.RoomID]*RoomState)
	}
	if prev := r.rooms[roomID]; prev != nil && isSupportedChatType(prev.Type) {
		return
	}
	if chatType == missingChatTypeSentinel {
		cached := &RoomState{Type: chatType, Members: make(map[id.UserID]RoomMember)}
		src := merged
		if src == nil || !hasPartialRoomState(src) {
			src = r.rooms[roomID]
		}
		if src != nil {
			*cached = *src
			cached.Type = chatType
			cached.Members = maps.Clone(src.Members)
			if cached.Members == nil {
				cached.Members = make(map[id.UserID]RoomMember)
			}
		}
		r.rooms[roomID] = cached
		return
	}
	r.rooms[roomID] = &RoomState{Type: chatType}
}

func (r *RedditClient) commitResolvedRoomState(ctx context.Context, roomID id.RoomID, state *RoomState) (*RoomState, networkid.PortalKey, error) {
	r.roomMu.Lock()
	defer r.roomMu.Unlock()
	if r.rooms == nil {
		r.rooms = make(map[id.RoomID]*RoomState)
	}
	existing, err := r.savedRoomPortal(ctx, roomID)
	if err != nil {
		return nil, networkid.PortalKey{}, err
	}
	if prev := r.rooms[roomID]; prev != nil && isSupportedChatType(prev.Type) {
		key := r.makePortalKey(roomID, isOneToOneChatType(prev.Type))
		if existing != nil && existing.PortalKey != key {
			return nil, key, unbridgeable(errors.New("saved portal ownership does not match Reddit chat type"))
		}
		return prev, key, nil
	}
	key := r.makePortalKey(roomID, isOneToOneChatType(state.Type))
	if existing != nil && existing.PortalKey != key {
		return nil, key, unbridgeable(errors.New("saved portal ownership does not match Reddit chat type"))
	}
	r.rooms[roomID] = state
	return state, key, nil
}

func (r *RedditClient) isOneToOneMembership(members map[id.UserID]RoomMember) bool {
	if len(members) != 2 {
		return false
	}
	_, hasSelf := members[userIDToMatrix(r.userID, "")]
	return hasSelf
}

func countMemberships(members map[id.UserID]RoomMember) (joinedCount, invitedCount int) {
	for _, member := range members {
		if member.Membership == event.MembershipJoin {
			joinedCount++
		} else if member.Membership == event.MembershipInvite {
			invitedCount++
		}
	}
	return joinedCount, invitedCount
}

func combineRoomStateAndMembers(stateEvents, memberEvents []*event.Event) []*event.Event {
	combined := make([]*event.Event, 0, len(stateEvents)+len(memberEvents))
	for _, evt := range stateEvents {
		if evt == nil {
			continue
		}
		if len(memberEvents) > 0 && evt.StateKey != nil && evt.Type.Type == event.StateMember.Type {
			continue
		}
		combined = append(combined, evt)
	}
	combined = append(combined, memberEvents...)
	return combined
}

func prependStateEvents(stateEvents []*event.Event, room *mautrix.SyncJoinedRoom) *mautrix.SyncJoinedRoom {
	copied := *room
	copied.State.Events = make([]*event.Event, 0, len(stateEvents)+len(room.State.Events))
	copied.State.Events = append(copied.State.Events, stateEvents...)
	copied.State.Events = append(copied.State.Events, room.State.Events...)
	return &copied
}

func (r *RedditClient) roomState(ctx context.Context, roomID id.RoomID, joined *mautrix.SyncJoinedRoom) (*RoomState, networkid.PortalKey, error) {
	r.roomMu.Lock()
	defer r.roomMu.Unlock()
	if r.rooms == nil {
		r.rooms = make(map[id.RoomID]*RoomState)
	}
	previous := r.rooms[roomID]
	if previous != nil && previous.Type != "" && !isSupportedChatType(previous.Type) {
		if previous.Type == missingChatTypeSentinel {
			if !roomClassificationStateChanged(joined) {
				return nil, networkid.PortalKey{}, unbridgeable(errKnownUnsupportedChatType)
			}
			preserved := *previous
			preserved.Type = ""
			preserved.Members = maps.Clone(previous.Members)
			previous = &preserved
			delete(r.rooms, roomID)
		} else {
			if !chatTypeChanged(previous.Type, joined) {
				return nil, networkid.PortalKey{}, unbridgeable(errKnownUnsupportedChatType)
			}
			previous = nil
			delete(r.rooms, roomID)
		}
	}
	existing, err := r.savedRoomPortal(ctx, roomID)
	if err != nil {
		return nil, networkid.PortalKey{}, err
	}
	if previous == nil && existing != nil {
		if meta, ok := existing.Metadata.(*PortalMetadata); ok && meta != nil {
			previous = meta.State
		}
	}
	next, err := mergeRoomState(previous, joined)
	if err != nil {
		return nil, networkid.PortalKey{}, unbridgeableWith(err, func(e *zerolog.Event) {
			e.Strs("state_types", roomStateTypes(joined))
		})
	}
	if next.Type == "" {
		// Reddit can send a new chat's members before its type.
		if hasPartialRoomState(next) {
			r.rooms[roomID] = next
		}
		return nil, networkid.PortalKey{}, unbridgeable(errMissingChatType)
	} else if !isSupportedChatType(next.Type) {
		r.rooms[roomID] = &RoomState{Type: next.Type}
		return nil, networkid.PortalKey{}, unbridgeableWith(fmt.Errorf("%w %q", errUnsupportedChatType, next.Type), func(e *zerolog.Event) {
			e.Str("chat_type", next.Type).
				Strs("content_shape", roomChatTypeShape(joined)).
				Strs("state_types", roomStateTypes(joined))
		})
	}
	key := r.makePortalKey(roomID, isOneToOneChatType(next.Type))
	if existing != nil && existing.PortalKey != key {
		return nil, key, unbridgeable(errors.New("saved portal ownership does not match Reddit chat type"))
	}
	r.rooms[roomID] = next
	return next, key, nil
}

// DMs and split groups belong to this login; ordinary groups have an empty
// receiver. Only the latter may fall back to a shared persisted projection.
// Reading the SDK database also makes reload independent of its portal cache.
func (r *RedditClient) savedRoomPortal(ctx context.Context, roomID id.RoomID) (*database.Portal, error) {
	key := networkid.PortalKey{ID: makePortalID(roomID), Receiver: r.userLogin.ID}
	portal, err := r.main.Bridge.DB.Portal.GetByKey(ctx, key)
	if err != nil || portal != nil || r.main.Bridge.Config.SplitPortals {
		return portal, err
	}
	key.Receiver = ""
	return r.main.Bridge.DB.Portal.GetByKey(ctx, key)
}

// A portal row can exist without saved state, e.g. after a failed resync, and
// incremental syncs omit the chat type. Fetch the snapshot outside roomMu.
func (r *RedditClient) resolveRoomState(ctx context.Context, roomID id.RoomID, joined *mautrix.SyncJoinedRoom, snapshots *roomSnapshots) (*RoomState, networkid.PortalKey, error) {
	state, key, err := r.roomState(ctx, roomID, joined)
	if !errors.Is(err, errMissingChatType) {
		return state, key, err
	}
	return r.resolveMissingRoomState(ctx, roomID, joined, snapshots, false)
}

func (r *RedditClient) resolveMissingRoomState(ctx context.Context, roomID id.RoomID, joined *mautrix.SyncJoinedRoom, snapshots *roomSnapshots, deferCreateOnly bool) (*RoomState, networkid.PortalKey, error) {
	stateEvents, err := r.remote().RoomState(ctx, roomID)
	if err != nil {
		if isPermanentHTTPError(err) {
			return nil, networkid.PortalKey{}, unbridgeableWith(err, func(e *zerolog.Event) {
				withHTTPErrorShape(e, err)
			})
		}
		return nil, networkid.PortalKey{}, err
	}
	if len(stateEvents) == 0 {
		return r.resolveFromSyncSnapshot(ctx, roomID, nil, joined, snapshots)
	}
	meta := inspectEventLists(stateEvents)
	if meta.explicitType != "" && !isSupportedChatType(meta.explicitType) {
		r.cacheUnsupportedRoom(roomID, meta.explicitType, nil)
		return nil, networkid.PortalKey{}, unbridgeableWith(fmt.Errorf("%w %q", errUnsupportedChatType, meta.explicitType), func(e *zerolog.Event) {
			e.Str("chat_type", meta.explicitType).
				Strs("content_shape", eventContentShape(meta.chatTypeEvent)).
				Strs("state_types", eventStateTypes(stateEvents))
		})
	}
	if meta.explicitType == "" {
		if unsupported := meta.unsupportedInferredType(); unsupported != "" {
			r.cacheUnsupportedRoom(roomID, unsupported, nil)
			return nil, networkid.PortalKey{}, unbridgeableWith(fmt.Errorf("%w %q", errUnsupportedChatType, unsupported), func(e *zerolog.Event) {
				e.Str("chat_type", unsupported)
				if meta.joinRule != "" {
					e.Str("join_rule", meta.joinRule)
				}
				e.Strs("state_types", eventStateTypes(stateEvents))
			})
		}
		if deferCreateOnly {
			return nil, networkid.PortalKey{}, errDeferredRoomState
		}
	}
	memberEvents, err := r.remote().RoomMembers(ctx, roomID)
	if err != nil {
		if errors.Is(err, mautrix.MForbidden) {
			return r.resolveFromSyncSnapshot(ctx, roomID, stateEvents, joined, snapshots)
		}
		if isPermanentHTTPError(err) {
			return nil, networkid.PortalKey{}, unbridgeableWith(err, func(e *zerolog.Event) {
				withHTTPErrorShape(e, err)
			})
		}
		return nil, networkid.PortalKey{}, err
	}
	snapshot := &mautrix.SyncJoinedRoom{
		State: mautrix.SyncEventsList{Events: combineRoomStateAndMembers(stateEvents, memberEvents)},
	}
	return r.finalizeResolvedRoomState(ctx, roomID, snapshot, joined, len(memberEvents) > 0, meta.hasDirectMember, true)
}

func (r *RedditClient) resolveFromSyncSnapshot(ctx context.Context, roomID id.RoomID, stateEvents []*event.Event, joined *mautrix.SyncJoinedRoom, snapshots *roomSnapshots) (*RoomState, networkid.PortalKey, error) {
	full, err := r.fetchRoomSnapshots(ctx, snapshots, []id.RoomID{roomID})
	if err != nil {
		return nil, networkid.PortalKey{}, err
	}
	var snapshot *mautrix.SyncJoinedRoom
	allowGroupFallback := false
	if full.Rooms.Join[roomID] != nil {
		snapshot = prependStateEvents(stateEvents, full.Rooms.Join[roomID])
		allowGroupFallback = true
	} else if full.Rooms.Invite[roomID] != nil {
		invited := &mautrix.SyncInvitedRoom{
			State: mautrix.SyncEventsList{
				Events: make([]*event.Event, 0, len(stateEvents)+len(full.Rooms.Invite[roomID].State.Events)),
			},
		}
		invited.State.Events = append(invited.State.Events, stateEvents...)
		invited.State.Events = append(invited.State.Events, full.Rooms.Invite[roomID].State.Events...)
		snapshot, err = r.inviteSnapshot(invited)
		if err != nil {
			return nil, networkid.PortalKey{}, unbridgeable(err)
		}
		if peek := full.Rooms.Peek[roomID]; peek != nil && snapshot.Summary.JoinedMemberCount == nil {
			snapshot.Summary = peek.Summary
		}
	} else if full.Rooms.Peek[roomID] != nil {
		snapshot = prependStateEvents(stateEvents, full.Rooms.Peek[roomID])
	} else {
		return nil, networkid.PortalKey{}, unbridgeableWith(errors.New("reddit did not return the requested conversation state"), func(e *zerolog.Event) {
			e.Strs("state_types", eventStateTypes(stateEvents))
		})
	}
	return r.finalizeResolvedRoomState(ctx, roomID, snapshot, joined, false, false, allowGroupFallback)
}

func (r *RedditClient) resolveInvitedRoomState(ctx context.Context, roomID id.RoomID, invited *mautrix.SyncInvitedRoom, joined *mautrix.SyncJoinedRoom) (*RoomState, networkid.PortalKey, error) {
	stateEvents, err := r.remote().RoomState(ctx, roomID)
	if err != nil {
		if isPermanentHTTPError(err) {
			return nil, networkid.PortalKey{}, unbridgeableWith(err, func(e *zerolog.Event) {
				withHTTPErrorShape(e, err)
				e.Strs("state_types", inviteStateTypes(invited))
			})
		}
		return nil, networkid.PortalKey{}, err
	}
	if len(stateEvents) == 0 {
		return nil, networkid.PortalKey{}, unbridgeableWith(errMissingChatType, func(e *zerolog.Event) {
			e.Strs("state_types", inviteStateTypes(invited))
		})
	}
	combined := prependStateEvents(stateEvents, joined)
	return r.finalizeResolvedRoomState(ctx, roomID, combined, joined, false, false, false)
}

func (r *RedditClient) finalizeResolvedRoomState(ctx context.Context, roomID id.RoomID, snapshot *mautrix.SyncJoinedRoom, triggering *mautrix.SyncJoinedRoom, fromMembers, hadDirectStateMember, allowGroupFallback bool) (*RoomState, networkid.PortalKey, error) {
	merged, err := mergeRoomState(nil, snapshot)
	if err != nil {
		return nil, networkid.PortalKey{}, unbridgeableWith(err, func(e *zerolog.Event) {
			e.Strs("state_types", roomStateTypes(snapshot))
		})
	}
	if fromMembers {
		joinedCount, invitedCount := countMemberships(merged.Members)
		merged.JoinedCount = &joinedCount
		merged.InvitedCount = &invitedCount
	}
	if merged.Type != "" {
		if !isSupportedChatType(merged.Type) {
			r.cacheUnsupportedRoom(roomID, merged.Type, nil)
			return nil, networkid.PortalKey{}, unbridgeableWith(fmt.Errorf("%w %q", errUnsupportedChatType, merged.Type), func(e *zerolog.Event) {
				e.Str("chat_type", merged.Type).
					Strs("content_shape", roomChatTypeShape(snapshot)).
					Strs("state_types", roomStateTypes(snapshot))
			})
		}
		return r.commitResolvedRoomState(ctx, roomID, merged)
	}
	meta := inspectEventLists(roomEventLists(snapshot)...)
	if unsupported := meta.unsupportedInferredType(); unsupported != "" {
		r.cacheUnsupportedRoom(roomID, unsupported, nil)
		return nil, networkid.PortalKey{}, unbridgeableWith(fmt.Errorf("%w %q", errUnsupportedChatType, unsupported), func(e *zerolog.Event) {
			e.Str("chat_type", unsupported)
			if meta.joinRule != "" {
				e.Str("join_rule", meta.joinRule)
			}
			e.Strs("state_types", roomStateTypes(snapshot))
		})
	}
	isDirect := meta.hasDirectMember || hadDirectStateMember
	if !isDirect && triggering != nil {
		isDirect = inspectEventLists(roomEventLists(triggering)...).hasDirectMember
	}
	hasName := merged.Name != nil && *merged.Name != ""
	activeMembers := len(merged.Members)
	directKnown := isDirect
	if meta.joinRule == "" || meta.joinRule == string(event.JoinRuleInvite) {
		if !isDirect {
			inDirect, known, err := r.isDirectRoom(ctx, roomID)
			if err != nil {
				return nil, networkid.PortalKey{}, err
			}
			isDirect, directKnown = inDirect, known
		}
		if isDirect && !hasName && r.isOneToOneMembership(merged.Members) {
			merged.Type = "direct"
			return r.commitResolvedRoomState(ctx, roomID, merged)
		}
		if meta.joinRule == string(event.JoinRuleInvite) && allowGroupFallback && directKnown && !isDirect && activeMembers >= 2 && (hasName || activeMembers >= 3) {
			merged.Type = "private_group"
			return r.commitResolvedRoomState(ctx, roomID, merged)
		}
	}
	if meta.createEvent != nil && directKnown && allowGroupFallback {
		r.cacheUnsupportedRoom(roomID, missingChatTypeSentinel, merged)
	}
	return nil, networkid.PortalKey{}, unbridgeableWith(errMissingChatType, func(e *zerolog.Event) {
		e.Strs("chat_type_shape", roomChatTypeShape(snapshot)).
			Strs("state_types", roomStateTypes(snapshot)).
			Int("member_count", activeMembers).
			Bool("has_name", hasName).
			Bool("is_direct", isDirect)
		if meta.joinRule != "" {
			e.Str("join_rule", meta.joinRule)
		}
		if meta.historyVisibility != "" {
			e.Str("history_visibility", meta.historyVisibility)
		}
		if createShape := eventContentShape(meta.createEvent); len(createShape) > 0 {
			e.Strs("create_shape", createShape)
		}
	})
}

func (r *RedditClient) chatInfoFromState(state *RoomState) *bridgev2.ChatInfo {
	info := &bridgev2.ChatInfo{Name: state.Name, Topic: state.Topic, CanBackfill: true, Type: ptr.Ptr(database.RoomTypeGroupDM)}
	if own, known := state.Members[userIDToMatrix(r.userID, "")]; known {
		request := own.Membership == event.MembershipInvite
		info.MessageRequest = &request
		// Invited DM and group accounts can read /messages and reaction
		// relations without joining. Return the native preview through normal
		// backfill; the request flag and remote membership remain pending.
		info.CanBackfill = !request || isSupportedChatType(state.Type)
	}
	if state.Type == "direct" {
		info.Type = ptr.Ptr(database.RoomTypeDM)
	}
	members := &bridgev2.ChatMemberList{MemberMap: make(bridgev2.ChatMemberMap)}
	if state.Type == "private_group" && state.PowerLevels != nil {
		// The SDK maps native permissions and each member to its Matrix user.
		members.PowerLevels = &bridgev2.PowerLevelOverrides{
			Events: map[event.Type]int{event.StateRoomName: state.PowerLevels.GetEventLevel(event.StateRoomName)},
			Invite: ptr.Ptr(state.PowerLevels.Invite()),
			Kick:   ptr.Ptr(state.PowerLevels.Kick()),
		}
	}
	for mxid, member := range state.Members {
		name := member.Name
		if name == "" {
			name = string(makeUserID(mxid))
		}
		formatted := r.main.Config.FormatDisplayname(DisplaynameParams{Username: stripUserPrefix(name), UserID: string(makeUserID(mxid))})
		membership := member.Membership
		if mxid == userIDToMatrix(r.userID, "") && membership == event.MembershipInvite {
			// The owner must be joined on Beeper to see and accept the request.
			// Native membership remains invite in the saved projection; only the
			// explicit accept handler joins Reddit. The SDK excludes invitations
			// from a new Matrix room's initial member list.
			membership = event.MembershipJoin
		}
		mapped := bridgev2.ChatMember{EventSender: r.makeSender(mxid), Membership: membership, UserInfo: &bridgev2.UserInfo{Name: &formatted}}
		if members.PowerLevels != nil {
			mapped.PowerLevel = ptr.Ptr(state.PowerLevels.GetUserLevel(mxid))
		}
		members.MemberMap.Set(mapped)
		if state.Type == "direct" && makeUserID(mxid) != r.userID {
			members.OtherUserID = makeUserID(mxid)
			if info.Name == nil {
				info.Name = &formatted
			}
		}
	}
	members.TotalMemberCount = len(members.MemberMap)
	if state.JoinedCount != nil && state.InvitedCount != nil {
		members.TotalMemberCount = *state.JoinedCount + *state.InvitedCount
		members.IsFull = members.TotalMemberCount == len(members.MemberMap)
	}
	info.Members = members
	if state.Type == "direct" {
		info.UserBlocked = r.userBlocked(members.OtherUserID)
	}
	info.ExtraUpdates = func(ctx context.Context, portal *bridgev2.Portal) bool {
		meta, ok := portal.Metadata.(*PortalMetadata)
		if !ok || meta == nil {
			meta = &PortalMetadata{}
			portal.Metadata = meta
		}
		meta.State = state
		if state.Type == "direct" {
			meta.Preset = redditDMPreset
		} else {
			meta.Preset = "private_chat"
		}
		return true
	}
	return info
}
