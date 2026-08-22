// Package channels owns the channels table: the text, voice, announcement,
// stage, category, and forum spaces that live inside a guild.
//
// It replaces the channel half of the old rooms package. A row here used to be
// the community, the text channel, and the voice channel at once; migration 024
// renamed rooms to channels and put guilds above them, so this package no longer
// knows anything about community-level concerns (guild settings, bans, invites)
// — those belong to the guilds package.
//
// # Membership is read through channel_members, never guild_members
//
// Migration 024 creates the channel_members view as the single read seam for
// "may this user see this channel". Every membership query in this package goes
// through it. That is not a stylistic preference: T2 rewrites the view body to
// subtract per-channel VIEW_CHANNEL denials, so a query that asks a channel
// question of guild_members directly keeps returning members that the view would
// by then exclude — a silent permission bypass that no compiler catches. The view
// exposes the channel id as room_id, because child tables (messages.room_id,
// room_read_status.room_id) still spell it that way.
//
// # Layering
//
// Repository performs no authorization at all; Service is the only layer that
// reads the caller identity, and it treats channel_members.role ("member" /
// "moderator" / "admin") as the authoritative role signal. Manage-channel
// operations require "admin". Handler is a pure proto translation layer.
//
// Caching is active only when the repository is built with NewRepositoryWithCache.
// The per-user channel-id list is cached under "u:<user>:rooms", a key name that
// must not change: internal/events/hub.go reads it to auto-subscribe a connecting
// client to its channels.
package channels
