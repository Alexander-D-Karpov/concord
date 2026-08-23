// Package stickers owns sticker packs, the stickers in them, and each user's
// library of packs.
//
// Before this package existed the feature was a read-only dead end: migration
// 013 created sticker_packs, stickers and user_sticker_packs and a single
// GetStickerPacks RPC read them, but nothing could create a pack, upload a
// sticker, add one to a library, or put one on a message — neither `messages`
// nor `dm_messages` had a column for it.
//
// # Layout
//
//   - repository.go — SQL over sticker_packs, stickers and user_sticker_packs.
//   - service.go — creation, upload, library membership, permission gates, and
//     the send-time validation entry point.
//   - handler.go — proto ⇄ domain for the FeaturesService RPCs.
//
// # Ownership model
//
// A pack is owned either by a guild (guild_id set) or by the user who created it
// (guild_id NULL). Managing a guild's packs is gated on MANAGE_EXPRESSIONS;
// user-owned packs are managed by their creator. This is additive: every pack
// that existed before migration 031 is user-owned and keeps working.
//
// # Sending
//
// A message carries at most one sticker, as a nullable FK. A join table was
// rejected: one column avoids an extra batch load in every message read path and
// nothing asks for more than one.
//
// ValidateForSend is the authorization seam. It answers "may this user put this
// sticker on a message in this guild" and is the only thing the chat and DM send
// paths need to call — they must not reimplement the library/guild rule.
package stickers
