package main

import (
	"errors"

	"github.com/bwmarrin/discordgo"
)

// channelIsBridgeable reports whether channel may be bridged: a DM always, a guild text, news,
// voice or stage channel when sess's user can view it. The guild check reads sess's state and may
// ask Discord through it, so a caller holding a session passes that one. If the permissions can't
// be computed (the membership lookup fails, say), the channel counts as bridgeable, as before. Only
// a missing session (nil) makes a guild channel not bridgeable: there is nothing to check with.
func (user *User) channelIsBridgeable(sess *discordgo.Session, channel *discordgo.Channel) bool {
	switch channel.Type {
	case discordgo.ChannelTypeGuildText, discordgo.ChannelTypeGuildNews,
		discordgo.ChannelTypeGuildVoice, discordgo.ChannelTypeGuildStageVoice:
		// allowed — voice/stage channels are bridged as MatrixRTC call rooms;
		// their text-in-voice chat bridges like any other channel
	case discordgo.ChannelTypeDM, discordgo.ChannelTypeGroupDM:
		// DMs are always bridgeable, no need for permission checks
		return true
	default:
		// everything else is not allowed
		return false
	}

	log := user.log.With().Str("guild_id", channel.GuildID).Str("channel_id", channel.ID).Logger()
	if sess == nil {
		log.Debug().Msg("No Discord session to check permissions in channel with, so it isn't bridgeable")
		return false
	}

	member, err := sess.State.Member(channel.GuildID, user.DiscordID)
	if errors.Is(err, discordgo.ErrStateNotFound) {
		log.Debug().Msg("Fetching own membership in guild to check roles")
		member, err = sess.GuildMember(channel.GuildID, user.DiscordID)
		if err != nil {
			log.Warn().Err(err).Msg("Failed to get own membership in guild from server")
		} else {
			err = sess.State.MemberAdd(member)
			if err != nil {
				log.Warn().Err(err).Msg("Failed to add own membership in guild to cache")
			}
		}
	} else if err != nil {
		log.Warn().Err(err).Msg("Failed to get own membership in guild from cache")
	}
	err = sess.State.ChannelAdd(channel)
	if err != nil {
		log.Warn().Err(err).Msg("Failed to add channel to cache")
	}
	perms, err := sess.State.UserChannelPermissions(user.DiscordID, channel.ID)
	if err != nil {
		log.Warn().Err(err).Msg("Failed to get permissions in channel to determine if it's bridgeable")
		return true
	}
	log.Debug().
		Int64("permissions", perms).
		Bool("view_channel", perms&discordgo.PermissionViewChannel > 0).
		Msg("Computed permissions in channel")
	return perms&discordgo.PermissionViewChannel > 0
}
