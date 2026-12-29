package main

import (
	"encoding/json"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"maunium.net/go/mautrix/id"
)

const (
	testCreator = id.UserID("@_discord_bot_puppet:example.com")
	testBot     = id.UserID("@discordbot:example.com")
)

// synapseCreateRoomPowerLevels mimics how Synapse's createRoom builds the
// initial m.room.power_levels content for a room version before 12
// (synapse/handlers/room.py, _send_events_for_new_room): its defaults, the
// private_chat preset's override, then a SHALLOW dict update with the
// request's power_level_content_override. It works on the JSON the bridge
// actually sends.
func synapseCreateRoomPowerLevels(t *testing.T, override any) map[string]any {
	t.Helper()
	content := map[string]any{
		"users":          map[string]any{testCreator.String(): float64(100)},
		"users_default":  float64(0),
		"events_default": float64(0),
		"state_default":  float64(50),
		"ban":            float64(50),
		"kick":           float64(50),
		"redact":         float64(50),
		"invite":         float64(0), // private_chat preset
		"historical":     float64(100),
		"events": map[string]any{
			"m.room.name":               float64(50),
			"m.room.power_levels":       float64(100),
			"m.room.history_visibility": float64(100),
			"m.room.canonical_alias":    float64(50),
			"m.room.avatar":             float64(50),
			"m.room.tombstone":          float64(100),
			"m.room.server_acl":         float64(100),
			"m.room.encryption":         float64(100),
		},
	}
	raw, err := json.Marshal(override)
	require.NoError(t, err)
	var decoded map[string]any
	require.NoError(t, json.Unmarshal(raw, &decoded))
	for k, v := range decoded { // power_level_content.update(override)
		content[k] = v
	}
	return content
}

// stateLevel is the power level needed to send a state event of evtType.
func stateLevel(t *testing.T, content map[string]any, evtType string) float64 {
	t.Helper()
	if events, ok := content["events"].(map[string]any); ok {
		if level, ok := events[evtType]; ok {
			return level.(float64)
		}
	}
	return content["state_default"].(float64)
}

func TestVoicePortalPowerLevelsKeepAdminOnlyEvents(t *testing.T) {
	override := portalPowerLevelOverride(testCreator, testBot, nil, true)
	require.NotNil(t, override)
	effective := synapseCreateRoomPowerLevels(t, override)

	for _, evtType := range []string{
		"m.room.power_levels",
		"m.room.history_visibility",
		"m.room.server_acl",
		"m.room.encryption",
		"m.room.tombstone",
	} {
		assert.Equal(t, float64(100), stateLevel(t, effective, evtType), evtType)
	}
	for _, evtType := range []string{"m.room.name", "m.room.avatar", "m.room.canonical_alias"} {
		assert.Equal(t, float64(50), stateLevel(t, effective, evtType), evtType)
	}
	assert.Equal(t, float64(0), stateLevel(t, effective, "org.matrix.msc3401.call.member"))
	// Call objects (opaque state key) stay at state_default.
	assert.Equal(t, float64(50), stateLevel(t, effective, "org.matrix.msc3401.call"))
	// Nothing but users and events is overridden.
	assert.Equal(t, float64(50), effective["state_default"])
	assert.Equal(t, float64(50), effective["kick"])
	assert.Equal(t, float64(0), effective["invite"])
	assert.Equal(t, map[string]any{testCreator.String(): float64(100), testBot.String(): float64(100)}, effective["users"])
}

func TestVoicePortalPowerLevelsWithExtraUsers(t *testing.T) {
	extra := map[id.UserID]int{"@mod:example.com": 50}
	override := portalPowerLevelOverride(testCreator, testBot, extra, true)
	require.NotNil(t, override)
	effective := synapseCreateRoomPowerLevels(t, override)

	assert.Equal(t, float64(100), stateLevel(t, effective, "m.room.power_levels"))
	assert.Equal(t, float64(0), stateLevel(t, effective, "org.matrix.msc3401.call.member"))
	assert.Equal(t, map[string]any{
		testCreator.String(): float64(100),
		testBot.String():     float64(100),
		"@mod:example.com":   float64(50),
	}, effective["users"])
}

func TestTextPortalPowerLevelOverride(t *testing.T) {
	assert.Nil(t, portalPowerLevelOverride(testCreator, testBot, nil, false))

	extra := map[id.UserID]int{"@mod:example.com": 50}
	override := portalPowerLevelOverride(testCreator, testBot, extra, false)
	require.NotNil(t, override)
	raw, err := json.Marshal(override)
	require.NoError(t, err)
	var decoded map[string]any
	require.NoError(t, json.Unmarshal(raw, &decoded))
	assert.NotContains(t, decoded, "events", "text portals must keep the homeserver's events map")
	assert.Equal(t, []string{"users"}, keys(decoded))
}

func keys(m map[string]any) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	return out
}
