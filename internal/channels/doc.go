// Package channels owns the channels table: the text, voice, announcement,
// stage, category, and forum spaces that live inside a guild.
//
// It replaces the channel half of the old rooms package. A row here used to be
// the community, the text channel, and the voice channel at once; migration 024
// renamed rooms to channels and put guilds above them, so this package no longer
// knows anything about community-level concerns (guild settings, bans, invites)
// — those belong to the guilds package.
//
// # channel_members is a membership seam, not an access-control boundary
//
// The channel_members view answers one question: is this user in the guild that
// owns this channel. Migration 028 rebuilt it without its role column and
// deliberately did NOT teach it to subtract VIEW_CHANNEL denials — expressing the
// resolution order (@everyone, then role overwrites, then the member overwrite) in
// SQL would be a second implementation of a rule internal/permissions already
// owns, and two implementations of one authorization rule drift.
//
// So the view is used for enumeration (who should be told about this channel,
// whose cached channel list needs dropping) and never as an answer to "may they".
// It exposes the channel id as room_id, because child tables (messages.room_id,
// room_read_status.room_id) still spell it that way.
//
// # Authorization
//
// Repository performs no authorization at all. Service is the only layer that
// reads the caller identity, and every decision it makes runs through a
// perms.Checker installed with SetPermissionChecker:
//
//	GetChannel, ListChannels                              VIEW_CHANNEL (per channel)
//	CreateChannel, UpdateChannel, DeleteChannel,
//	ReorderChannels, SetChannelSlowMode                   MANAGE_CHANNELS (guild-wide)
//	AttachVoiceServer                                     MANAGE_VOICE_SERVER
//
// ListChannels filters per channel rather than gating the whole list, which is
// what actually keeps a private channel out of a sidebar. A Service with no
// checker installed refuses everything; treating an unwired checker as
// "unrestricted" would publish every private channel in the deployment without a
// single failing request to notice it by.
//
// Creating and deleting a channel both change which overwrites exist, so both bump
// the guild's permission-cache epoch after the write commits.
//
// Handler is a pure proto translation layer.
//
// Caching is active only when the repository is built with NewRepositoryWithCache.
// The per-user channel-id list is cached under "u:<user>:rooms", a key name that
// must not change: internal/events/hub.go reads it to auto-subscribe a connecting
// client to its channels.
package channels
