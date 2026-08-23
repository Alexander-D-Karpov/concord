// Package emoji owns Concord's emoji vocabulary: what a reaction is allowed to
// be, and how a guild's custom images are referenced from message content.
//
// Before this package existed, message_reactions.emoji was a bare TEXT column
// written straight from the request. Any string of any length was a "reaction",
// and there was no registry of custom images at all.
//
// # Layout
//
//   - validate.go — Validate: the single definition of a legal reaction value.
//     Pure, no I/O.
//   - scan.go — finding :name: shortcodes in content and rewriting them to the
//     stored <:name:id> form. Pure, no I/O.
//   - repository.go — SQL over custom_emojis and message_custom_emojis.
//   - service.go — upload, delete, listing, permission gates, and the
//     send-time resolution entry point.
//   - handler.go — proto ⇄ domain for the FeaturesService RPCs.
//
// # Reaction encoding
//
// One TEXT column, two canonical forms: the literal unicode grapheme, or
// "custom:<uuid>". Splitting the column into emoji_id + emoji_name was rejected
// because it turns the existing UNIQUE(message_id, user_id, emoji) identity into
// a nullable two-column key and touches every reaction query and aggregation.
//
// # Resolution happens at SEND time
//
// ":tada:" is rewritten to "<:tada:UUID>" in the stored content, and the emoji
// ids used are recorded in message_custom_emojis. Read-time resolution was
// rejected: it costs a guild-wide emoji lookup on every message fetch, and a
// message forwarded into another guild would silently change appearance.
//
// The consequence to be aware of is that deleting an emoji leaves a dangling
// "<:tada:UUID>" in historical content. That is the intended trade: the name is
// carried alongside the id precisely so a client can fall back to rendering
// ":tada:" when the row is gone.
//
// # Why this package does not import internal/messaging/mentions
//
// Both packages have to ignore the same spans of a message — fenced code,
// inline code, block quotes, backslash escapes — and the masking here
// deliberately mirrors mentions.maskNonMentionable rather than importing it.
// mentions.Parser does database work, so importing the package to reach one
// unexported helper would drag a pgx dependency into what is otherwise a pure
// leaf that internal/chat can use on its hot send path. scan_test.go pins the
// two implementations to the same behaviour with a shared corpus.
//
// # Why the two syntaxes cannot collide
//
// A mention is introduced by '@' and an emoji shortcode by ':', and neither
// character may appear in the other's name class. More importantly the rewritten
// form <:name:UUID> contains no '@', so resolution can never manufacture a
// mention, and an @handle contains no ':', so it can never be eaten by a
// shortcode. TestRewriteCannotForgeMention asserts this rather than assuming it.
package emoji
