// Package users manages user profiles, handles, OAuth lookup, avatars, banners,
// connected accounts, status, and in-process presence.
//
// It follows the repository/service/handler split with an optional cached
// repository, and the avatar path runs an image-processing pipeline.
// PresenceManager keeps online/idle/away/offline state in an in-memory map (not
// Redis), so presence is per-process and lost on restart; status changes are
// broadcast, only when the effective status actually changes, to the user's
// friends and their shared rooms.
//
// # Status, and the one rule
//
// A user has a stored *preference* (online, idle-capable, dnd, invisible,
// offline) and a live *presence* (online, idle, away, offline). What another
// user may see is neither of those: it is EffectiveStatus(preference, presence),
// and that function is the only place the two are allowed to be combined.
//
// Invisible is a real state -- an invisible user stays connected and keeps
// receiving everything while rendering as offline to everybody else -- and it is
// stored as the pair (users.status = 'offline', users.invisible = TRUE) rather
// than as a fourth string value. That is not normalisation taste: several
// packages outside this one hand-roll their own `JOIN users` and return
// users.status without decorating it, so the column must only ever contain a
// value that is correct to render as-is. See migration 041 and
// Repository.UpdateStatus.
//
// Presence fan-out is additionally suppressed for invisible users, because the
// timing of otherwise-identical "offline" events would reconstruct exactly the
// activity the mode hides; only an explicit preference change is announced. See
// PresenceManager.broadcastStatus.
//
// # Profile
//
// Birthdays are three columns (month, day, optional year), never a date, so that
// sharing a day without disclosing an age is representable rather than encoded
// as a sentinel. Custom statuses expire on read rather than by a sweeper.
// Connections are many-per-user and individually hideable, and are a different
// thing from the single OAuth pair used to log in.
package users
