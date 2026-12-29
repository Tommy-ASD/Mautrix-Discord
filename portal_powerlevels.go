package main

import (
	"maunium.net/go/mautrix/event"
	"maunium.net/go/mautrix/id"
)

// callMemberEventType is the MatrixRTC membership state event (MSC3401).
const callMemberEventType = "org.matrix.msc3401.call.member"

// voiceRoomEventLevels returns the complete `events` map sent in
// power_level_content_override when creating a voice or stage portal.
//
// It has to be complete: Synapse applies power_level_content_override with a
// shallow dict update, so an `events` key in the override replaces the whole
// default `events` map rather than adding to it. Sending only call.member would
// drop m.room.power_levels, history visibility, server ACL, encryption and
// tombstone from PL 100 to state_default (50), letting any moderator rewrite
// the room's power levels. So the homeserver's own defaults are restated here
// (Synapse's createRoom defaults for room versions before 12; Continuwuity
// re-inserts the same admin-only levels itself), plus the one voice-specific
// entry. Because the map is replaced wholesale, any `events` map from Synapse's
// default_power_level_content_override config is also replaced in voice portals.
//
// The list mirrors the `events` defaults in Synapse's
// synapse/handlers/room.py (_send_events_for_new_room, develop branch,
// checked 2026-12-29). Re-sync it if Synapse adds an admin-only default.
func voiceRoomEventLevels() map[string]int {
	return map[string]int{
		event.StatePowerLevels.Type:       100,
		event.StateHistoryVisibility.Type: 100,
		event.StateServerACL.Type:         100,
		event.StateEncryption.Type:        100,
		event.StateTombstone.Type:         100,
		event.StateRoomName.Type:          50,
		event.StateRoomAvatar.Type:        50,
		event.StateCanonicalAlias.Type:    50,

		// MatrixRTC clients and bridge puppets join at PL 0 and must be able
		// to publish their own call.member state, so it is dropped from
		// state_default (50) to 0, as MatrixRTC clients do when they create a
		// call room. The map is set directly because SetEventLevel elides
		// values equal to the (mis-detected) default for an unknown event type.
		//
		// This does NOT confine each member to their own membership. The
		// homeserver only checks state-key ownership for keys that start with
		// '@', and MatrixRTC clients (matrix-js-sdk, so Hearth and Element
		// Call) and, by default, Ember's puppets use per-device keys of the form
		// "_@user:server_DEVICE_m.call", which do not. In a room version 11
		// call room, any joined member can therefore overwrite or clear
		// anyone's call membership. Clients take identity from the event's
		// sender, so this allows call-roster griefing and spoofing, not
		// impersonation. It is a limitation of MatrixRTC in v11 rooms that
		// only a room version with owned state keys (MSC3757/MSC3779) removes.
		//
		// org.matrix.msc3401.call (an opaque call-id state key) is not listed,
		// so it stays at state_default and a PL-0 member can't create or
		// clobber call objects.
		callMemberEventType: 0,
	}
}

// portalPowerLevelOverride builds the power_level_content_override for a
// portal's createRoom request, or returns nil when the homeserver defaults
// should be used unchanged (no extra_power_levels and not a voice channel).
func portalPowerLevelOverride(creator, bot id.UserID, extra map[id.UserID]int, isVoiceChannel bool) *event.PowerLevelsEventContent {
	if len(extra) == 0 && !isVoiceChannel {
		return nil
	}
	plOverride := &event.PowerLevelsEventContent{
		Users: make(map[id.UserID]int, len(extra)+2),
	}
	// Must include the room creator (intent) and bridge bot, otherwise
	// Synapse rejects the request with "users did not contain <creator>".
	plOverride.Users[creator] = 100
	plOverride.Users[bot] = 100
	for userID, level := range extra {
		plOverride.Users[userID] = level
	}
	if isVoiceChannel {
		plOverride.Events = voiceRoomEventLevels()
	}
	return plOverride
}
