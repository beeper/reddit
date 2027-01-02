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

var (
	errMissingChatType          = errors.New("reddit sync is missing chat type; refusing to guess a recipient")
	errUnsupportedChatType      = errors.New("unsupported Reddit chat type")
	errKnownUnsupportedChatType = errors.New("known unsupported Reddit chat type")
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
	lists := [][]*event.Event{joined.State.Events, joined.Timeline.Events}
	if joined.StateAfter != nil {
		lists = append(lists, joined.StateAfter.Events)
	}
	wrapStateErr := func(evt *event.Event, err error) error {
		return unbridgeableWith(err, func(e *zerolog.Event) {
			if evt.ID != "" {
				e.Stringer("state_event_id", evt.ID)
			}
			e.Stringer("event_type", evt.Type).Strs("content_shape", eventContentShape(evt))
		})
	}
	for _, list := range lists {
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

func roomStateTypes(joined *mautrix.SyncJoinedRoom) []string {
	if joined == nil {
		return nil
	}
	types := exmaps.Set[string]{}
	lists := [][]*event.Event{joined.State.Events, joined.Timeline.Events}
	if joined.StateAfter != nil {
		lists = append(lists, joined.StateAfter.Events)
	}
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

func inviteStateTypes(invited *mautrix.SyncInvitedRoom) []string {
	if invited == nil {
		return nil
	}
	types := exmaps.Set[string]{}
	for _, evt := range invited.State.Events {
		if evt != nil && evt.StateKey != nil && evt.Type.Type != "" {
			types.Add(evt.Type.Type)
		}
	}
	if len(types) == 0 {
		return nil
	}
	return shape.Keys(types)
}

func roomEventTypes(events []*event.Event, nonStateOnly bool) []string {
	types := exmaps.Set[string]{}
	for _, evt := range events {
		if evt == nil || evt.Type.Type == "" {
			continue
		}
		if nonStateOnly && evt.StateKey != nil {
			continue
		}
		types.Add(evt.Type.Type)
	}
	if len(types) == 0 {
		return nil
	}
	return shape.Keys(types)
}

func roomTimelineTypes(joined *mautrix.SyncJoinedRoom) []string {
	if joined == nil {
		return nil
	}
	return roomEventTypes(joined.Timeline.Events, true)
}

func roomEphemeralTypes(joined *mautrix.SyncJoinedRoom) []string {
	if joined == nil {
		return nil
	}
	return roomEventTypes(joined.Ephemeral.Events, false)
}

func roomAccountDataTypes(joined *mautrix.SyncJoinedRoom) []string {
	if joined == nil {
		return nil
	}
	return roomEventTypes(joined.AccountData.Events, false)
}

func roomStateEventContentShape(joined *mautrix.SyncJoinedRoom, eventType string) []string {
	if joined == nil {
		return nil
	}
	var latest *event.Event
	lists := [][]*event.Event{joined.State.Events, joined.Timeline.Events}
	if joined.StateAfter != nil {
		lists = append(lists, joined.StateAfter.Events)
	}
	for _, list := range lists {
		for _, evt := range list {
			if evt != nil && evt.StateKey != nil && evt.Type.Type == eventType {
				latest = evt
			}
		}
	}
	return eventContentShape(latest)
}

func roomChatTypeShape(joined *mautrix.SyncJoinedRoom) []string {
	return roomStateEventContentShape(joined, "com.reddit.chat.type")
}

func roomOwnMemberSummary(joined *mautrix.SyncJoinedRoom, ownMXID id.UserID) (string, bool) {
	if joined == nil {
		return "", false
	}
	var latest *event.Event
	lists := [][]*event.Event{joined.State.Events, joined.Timeline.Events}
	if joined.StateAfter != nil {
		lists = append(lists, joined.StateAfter.Events)
	}
	for _, list := range lists {
		for _, evt := range list {
			if evt != nil && evt.StateKey != nil && evt.Type == event.StateMember && *evt.StateKey == string(ownMXID) {
				latest = evt
			}
		}
	}
	if latest == nil {
		return "", false
	}
	data, err := json.Marshal(&latest.Content)
	if err != nil {
		return "", false
	}
	var content event.MemberEventContent
	if err = json.Unmarshal(data, &content); err != nil {
		return "", false
	}
	return string(content.Membership), content.IsDirect
}

func chatTypeChanged(current string, joined *mautrix.SyncJoinedRoom) bool {
	lists := [][]*event.Event{joined.State.Events, joined.Timeline.Events}
	if joined.StateAfter != nil {
		lists = append(lists, joined.StateAfter.Events)
	}
	for _, list := range lists {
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
			if json.Unmarshal(data, &content) == nil && content.Type != current {
				return true
			}
		}
	}
	return false
}

func (r *RedditClient) roomState(ctx context.Context, roomID id.RoomID, joined *mautrix.SyncJoinedRoom) (*RoomState, networkid.PortalKey, error) {
	r.roomMu.Lock()
	defer r.roomMu.Unlock()
	if r.rooms == nil {
		r.rooms = make(map[id.RoomID]*RoomState)
	}
	previous := r.rooms[roomID]
	if previous != nil && previous.Type != "" && !isSupportedChatType(previous.Type) {
		if !chatTypeChanged(previous.Type, joined) {
			return nil, networkid.PortalKey{}, unbridgeable(errKnownUnsupportedChatType)
		}
		delete(r.rooms, roomID)
		previous = nil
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
		r.rooms[roomID] = next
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
func (r *RedditClient) resolveRoomState(ctx context.Context, roomID id.RoomID, joined *mautrix.SyncJoinedRoom, snapshots *roomSnapshots, source string) (*RoomState, networkid.PortalKey, error) {
	state, key, err := r.roomState(ctx, roomID, joined)
	if !errors.Is(err, errMissingChatType) {
		return state, key, err
	}
	full, err := r.fetchRoomSnapshots(ctx, snapshots, []id.RoomID{roomID})
	if err != nil {
		return nil, networkid.PortalKey{}, err
	}
	snapshotBucket := "join"
	snapshot := full.Rooms.Join[roomID]
	if snapshot == nil && full.Rooms.Invite[roomID] == nil {
		return nil, networkid.PortalKey{}, unbridgeableWith(errors.New("reddit did not return the requested conversation state"), func(e *zerolog.Event) {
			e.Str("sync_bucket", source).
				Strs("inc_state_types", roomStateTypes(joined)).
				Strs("inc_timeline_types", roomTimelineTypes(joined)).
				Strs("inc_ephemeral_types", roomEphemeralTypes(joined)).
				Strs("inc_account_data_types", roomAccountDataTypes(joined))
			if snapshots != nil && snapshots.full != nil {
				fullPeek := snapshots.full.Rooms.Peek[roomID]
				e.Bool("in_full_peek", fullPeek != nil).
					Bool("in_full_leave", snapshots.full.Rooms.Leave[roomID] != nil).
					Int("full_join_count", len(snapshots.full.Rooms.Join)).
					Int("full_invite_count", len(snapshots.full.Rooms.Invite)).
					Int("full_peek_count", len(snapshots.full.Rooms.Peek))
				if fullPeek != nil {
					e.Strs("full_peek_state_types", roomStateTypes(fullPeek)).
						Strs("full_peek_chat_type_shape", roomChatTypeShape(fullPeek))
				}
			}
		})
	} else if snapshot == nil {
		snapshotBucket = "invite"
		if snapshot, err = r.inviteSnapshot(full.Rooms.Invite[roomID]); err != nil {
			return nil, networkid.PortalKey{}, unbridgeable(err)
		}
	}
	state, key, err = r.roomState(ctx, roomID, snapshot)
	if errors.Is(err, errMissingChatType) {
		err = unbridgeableWith(err, func(e *zerolog.Event) {
			ownMembership, ownIsDirect := roomOwnMemberSummary(snapshot, userIDToMatrix(r.userID, ""))
			e.Str("sync_bucket", source).
				Str("snapshot_bucket", snapshotBucket).
				Strs("inc_state_types", roomStateTypes(joined)).
				Strs("inc_timeline_types", roomTimelineTypes(joined)).
				Strs("inc_ephemeral_types", roomEphemeralTypes(joined)).
				Strs("chat_type_shape", roomChatTypeShape(snapshot)).
				Strs("state_types", roomStateTypes(snapshot)).
				Strs("create_shape", roomStateEventContentShape(snapshot, event.StateCreate.Type)).
				Str("own_membership", ownMembership).
				Bool("own_is_direct", ownIsDirect)
		})
	}
	return state, key, err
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
