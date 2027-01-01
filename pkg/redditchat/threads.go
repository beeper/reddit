package redditchat

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"strconv"
	"strings"

	"github.com/rs/zerolog"
	"go.mau.fi/util/shape"
	"maunium.net/go/mautrix"
	"maunium.net/go/mautrix/event"
	"maunium.net/go/mautrix/id"
)

type sequencedEvents struct {
	Events []json.RawMessage `json:"events"`
}

func parseSequencedEvent(raw json.RawMessage) (*event.Event, string, error) {
	var sequence struct {
		ID string `json:"seq_id"`
	}
	var evt event.Event
	if err := json.Unmarshal(raw, &sequence); err != nil {
		return nil, "", err
	}
	if err := json.Unmarshal(raw, &evt); err != nil {
		return nil, "", err
	}
	return &evt, sequence.ID, nil
}

// ThreadMessages follows the sequenced /events contract used by Reddit Chat.
// The ordinary Matrix /relations endpoint returns no thread replies. Resolve
// the stable event ID to a native sequence, then paginate its child stream.
func (c *Client) ThreadMessages(ctx context.Context, room id.RoomID, root id.EventID, from string, limit int) (*mautrix.RespMessages, error) {
	if room == "" || root == "" {
		return nil, errors.New("thread history requires a room and root")
	}
	if limit <= 0 {
		limit = 100
	}
	limit = min(limit, 100)
	query := map[string]string{"event_id": string(root), "dir": "b", "before": "1", "after": "1"}
	var contextEvents sequencedEvents
	_, err := c.Matrix.MakeRequest(ctx, http.MethodGet, c.Matrix.BuildURLWithQuery(mautrix.ClientURLPath{"v3", "rooms", room, "events"}, query), nil, &contextEvents)
	if err != nil {
		return nil, err
	}
	parent := ""
	for _, raw := range contextEvents.Events {
		evt, sequence, err := parseSequencedEvent(raw)
		if err != nil {
			zerolog.Ctx(ctx).Warn().Err(err).
				Stringer("room_id", room).
				Stringer("root_event_id", root).
				Strs("event_shape", shape.JSON(raw, 3)).
				Msg("Failed to decode Reddit thread root context event")
			return nil, err
		}
		if evt.ID != root {
			continue
		}
		if parent != "" || (evt.RoomID != "" && evt.RoomID != room) {
			reason := "duplicate_root"
			if evt.RoomID != "" && evt.RoomID != room {
				reason = "room_mismatch"
			}
			zerolog.Ctx(ctx).Warn().
				Stringer("room_id", room).
				Stringer("root_event_id", root).
				Str("reason", reason).
				Strs("event_shape", shape.JSON(raw, 3)).
				Msg("Reddit thread root has conflicting identity")
			return nil, errors.New("thread root has conflicting identity")
		}
		if _, err = strconv.ParseUint(sequence, 10, 64); err != nil {
			zerolog.Ctx(ctx).Warn().
				Stringer("room_id", room).
				Stringer("root_event_id", root).
				Str("reason", "invalid_sequence").
				Bool("has_seq_id", sequence != "").
				Strs("event_shape", shape.JSON(raw, 3)).
				Msg("Reddit thread root has invalid native sequence")
			return nil, errors.New("thread root has an invalid native sequence")
		}
		parent = sequence
	}
	if parent == "" {
		logEvt := zerolog.Ctx(ctx).Warn().
			Stringer("room_id", room).
			Stringer("root_event_id", root).
			Int("events_returned", len(contextEvents.Events))
		if len(contextEvents.Events) > 0 {
			logEvt = logEvt.Strs("first_event_shape", shape.JSON(contextEvents.Events[0], 2))
		}
		logEvt.Msg("Reddit thread root not returned in context")
		return nil, errors.New("thread root was not returned by Reddit")
	}
	query = map[string]string{"parent": parent, "dir": "b", "before": strconv.Itoa(limit)}
	var boundary uint64
	if from != "" {
		boundary, err = strconv.ParseUint(from, 10, 64)
		if err != nil {
			return nil, errors.New("invalid thread history cursor")
		}
		query["seq"], query["before"], query["after"] = from, strconv.Itoa(limit-1), "0"
	}
	var page sequencedEvents
	_, err = c.Matrix.MakeRequest(ctx, http.MethodGet, c.Matrix.BuildURLWithQuery(mautrix.ClientURLPath{"v3", "rooms", room, "events"}, query), nil, &page)
	if err != nil {
		return nil, err
	}
	result := &mautrix.RespMessages{Start: from}
	var oldest uint64
	for i, raw := range page.Events {
		evt, sequence, err := parseSequencedEvent(raw)
		if err != nil {
			zerolog.Ctx(ctx).Warn().Err(err).
				Stringer("room_id", room).
				Stringer("root_event_id", root).
				Strs("event_shape", shape.JSON(raw, 3)).
				Msg("Failed to decode Reddit thread history event")
			return nil, err
		}
		child, ok := strings.CutPrefix(sequence, parent+".")
		seq, parseErr := strconv.ParseUint(child, 10, 64)
		if !ok || parseErr != nil || (from != "" && seq > boundary) || (evt.RoomID != "" && evt.RoomID != room) {
			reason := "room_mismatch"
			switch {
			case !ok:
				reason = "missing_parent_prefix"
			case parseErr != nil:
				reason = "invalid_child_sequence"
			case from != "" && seq > boundary:
				reason = "sequence_out_of_range"
			}
			zerolog.Ctx(ctx).Warn().
				Stringer("room_id", room).
				Stringer("root_event_id", root).
				Str("reason", reason).
				Strs("event_shape", shape.JSON(raw, 3)).
				Msg("Reddit thread history event is outside requested stream")
			return nil, errors.New("thread history event is outside the requested stream")
		}
		if i == 0 || seq < oldest {
			oldest = seq
		}
		result.Chunk = append(result.Chunk, evt)
	}
	// Reddit's native client continues at the preceding sequence, including on
	// short pages. Sequence zero is the explicit beginning of the child stream.
	if len(page.Events) > 0 && oldest > 0 {
		result.End = strconv.FormatUint(oldest-1, 10)
	}
	return result, nil
}
