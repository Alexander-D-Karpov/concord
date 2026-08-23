package users

import (
	"fmt"
	"net/url"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/Alexander-D-Karpov/concord/internal/common/errors"
	"github.com/google/uuid"
)

// Birthday visibility levels. The zero value on the wire is treated as
// BirthdayPrivate: a profile field must never become more visible by accident.
const (
	// BirthdayPrivate hides the birthday from everyone but its owner. Default.
	BirthdayPrivate = "private"
	// BirthdayFriends shows the birthday only to accepted friends.
	BirthdayFriends = "friends"
	// BirthdayPublic shows the birthday to anyone who can see the profile.
	BirthdayPublic = "public"
)

// Profile field limits. They are enforced at the service layer rather than by
// column widths so that an over-long value is a 400 naming the field, not a
// database error surfacing as a 500.
const (
	// MaxPronounsLength caps the pronouns field. Short by design: it is a label
	// ("she/her", "they/them"), not a second bio.
	MaxPronounsLength = 40
	// MaxCustomStatusLength caps the custom status text.
	MaxCustomStatusLength = 128
	// MaxCustomStatusEmojiLength caps the custom status emoji, which may be a
	// multi-codepoint sequence or a :shortcode: rather than a single rune.
	MaxCustomStatusEmojiLength = 64
	// MaxBioLength caps the bio. The older UpdateProfile RPC never enforced one;
	// UpdateUserProfile does, and applies it to both.
	MaxBioLength = 1024
	// MaxConnectionsPerUser caps linked external accounts per user. A profile is
	// a summary, and an unbounded list is a fan-out amplifier on every read.
	MaxConnectionsPerUser = 25
	// MaxConnectionFieldLength caps a connection's provider, external id and
	// display name.
	MaxConnectionFieldLength = 190
	// MaxConnectionURLLength caps a connection's profile URL.
	MaxConnectionURLLength = 512
	// MaxCustomStatusTTL caps how far in the future a custom status may be set to
	// expire. Nothing sweeps expired rows (see ActiveCustomStatus), so the cap is
	// not about cleanup; it is about not accepting a year-3000 timestamp that a
	// client will later render as garbage.
	MaxCustomStatusTTL = 365 * 24 * time.Hour
)

// Birthday is a month and day with an optional year.
//
// Year is 0 when withheld, and that is the expected case rather than a
// degenerate one: a birthday is a day people celebrate, while a year is an age,
// and an age is sensitive enough that most users will not share it. Modelling it
// as three integers instead of a time.Time is what makes "no year" expressible
// at all -- a date type would force a sentinel year indistinguishable from a
// real one, and once such a sentinel is stored the distinction cannot be
// recovered.
type Birthday struct {
	Month int
	Day   int
	// Year is 0 when the user chose not to share it.
	Year int
}

// HasYear reports whether the user shared a birth year.
func (b Birthday) HasYear() bool { return b.Year != 0 }

// daysInMonth is the maximum legal day per 1-based month. February is 29, not
// 28: leap-day birthdays exist, and rejecting them is a bug their owners notice
// every year.
var daysInMonth = [13]int{0, 31, 29, 31, 30, 31, 30, 31, 31, 30, 31, 30, 31}

// Validate checks that the month/day pair names a day that can exist and that a
// supplied year is plausible. It mirrors the users_birthday_parts_ck constraint
// so a bad value is a 400 rather than a constraint violation.
func (b Birthday) Validate() error {
	if b.Month < 1 || b.Month > 12 {
		return errors.BadRequest("birthday month must be between 1 and 12")
	}
	if b.Day < 1 || b.Day > daysInMonth[b.Month] {
		return errors.BadRequest(fmt.Sprintf("birthday day must be between 1 and %d for month %d", daysInMonth[b.Month], b.Month))
	}
	if b.Year != 0 && (b.Year < 1900 || b.Year > 2200) {
		return errors.BadRequest("birthday year must be between 1900 and 2200, or 0 to withhold it")
	}
	return nil
}

// NormalizeBirthdayVisibility maps a raw visibility string to a known level,
// defaulting to BirthdayPrivate. Unknown input fails closed on purpose: the
// failure mode of guessing wrong here is publishing a date of birth.
func NormalizeBirthdayVisibility(v string) string {
	switch v {
	case BirthdayFriends:
		return BirthdayFriends
	case BirthdayPublic:
		return BirthdayPublic
	default:
		return BirthdayPrivate
	}
}

// CustomStatus is a user's free-text status line.
//
// ExpiresAt is nil for a status that persists until changed. Expiry is applied
// on read; see ActiveCustomStatus.
type CustomStatus struct {
	Text      string
	Emoji     string
	ExpiresAt *time.Time
}

// IsZero reports whether the status carries nothing worth showing.
func (c CustomStatus) IsZero() bool { return c.Text == "" && c.Emoji == "" }

// Connection is one linked external account (Steam, GitHub, Spotify, ...).
//
// This is not the account's login identity: a user has at most one OAuth
// provider/subject pair used to authenticate, and it is never displayed. A
// connection is many-per-user, purely presentational, and individually
// hideable via Visible.
type Connection struct {
	ID          uuid.UUID
	UserID      uuid.UUID
	Provider    string
	ExternalID  string
	DisplayName string
	ProfileURL  string
	// Verified is true only when the server completed a handshake with the
	// provider. Nothing in this package sets it yet; self-asserted links are
	// false, and clients are expected to render the difference.
	Verified bool
	// Visible is honoured on read: hidden connections are dropped from other
	// users' views entirely rather than returned with a flag, so a client bug
	// cannot render what the user hid.
	Visible   bool
	CreatedAt time.Time
}

// Profile is the assembled profile surface for one user, already filtered for
// the viewer who asked for it.
//
// Everything the viewer may not see has been removed rather than flagged:
// Birthday is nil when hidden, Connections excludes invisible ones, and the
// self-only fields are empty. A caller therefore cannot leak by forgetting a
// check, because there is nothing left to leak.
type Profile struct {
	User         *User
	Birthday     *Birthday
	CustomStatus *CustomStatus
	Connections  []*Connection
	// Self is true when the profile is being shown to its owner, which is the
	// only case where BirthdayVisibility and StatusPreference are populated.
	Self bool
	// BirthdayVisibility is the owner's setting; empty unless Self.
	BirthdayVisibility string
}

// ActiveCustomStatus returns the user's custom status, or nil when unset or
// expired as of now.
//
// Expiry is applied here, on read, rather than by a background sweeper. An
// expired custom status is unobservable until somebody reads the profile, so a
// ticker would exist only to make a row nobody is looking at match a rule nobody
// can perceive -- while adding a goroutine, a wiring point in the composition
// root, and a per-replica duplicate of that goroutine. Doing it on read is also
// the only variant that stays correct against the repository's five-minute user
// cache, where a row can outlive its own expiry regardless of what the database
// contains.
func (u *User) ActiveCustomStatus(now time.Time) *CustomStatus {
	if u == nil {
		return nil
	}
	if u.CustomStatusText == "" && u.CustomStatusEmoji == "" {
		return nil
	}
	if u.CustomStatusExpiresAt != nil && !u.CustomStatusExpiresAt.After(now) {
		return nil
	}
	return &CustomStatus{
		Text:      u.CustomStatusText,
		Emoji:     u.CustomStatusEmoji,
		ExpiresAt: u.CustomStatusExpiresAt,
	}
}

// BirthdayOf returns the user's birthday, or nil when unset.
func (u *User) BirthdayOf() *Birthday {
	if u == nil || u.BirthdayMonth == nil || u.BirthdayDay == nil {
		return nil
	}
	b := Birthday{Month: int(*u.BirthdayMonth), Day: int(*u.BirthdayDay)}
	if u.BirthdayYear != nil {
		b.Year = int(*u.BirthdayYear)
	}
	return &b
}

// validateProfileText trims and length-checks a free-text profile field,
// returning a BadRequest naming the field when it is too long. Length is counted
// in runes, so a field limit does not silently shrink for non-ASCII users.
func validateProfileText(field, value string, max int) (string, error) {
	value = strings.TrimSpace(value)
	if utf8.RuneCountInString(value) > max {
		return "", errors.BadRequest(fmt.Sprintf("%s must be at most %d characters", field, max))
	}
	return value, nil
}

// connectionProviderOK reports whether p is a plausible provider key. Providers
// are lowercase identifiers so that "GitHub" and "github" cannot become two
// different rows for the same service.
func connectionProviderOK(p string) bool {
	if p == "" || len(p) > MaxConnectionFieldLength {
		return false
	}
	for _, r := range p {
		switch {
		case r >= 'a' && r <= 'z', r >= '0' && r <= '9', r == '_', r == '-', r == '.':
		default:
			return false
		}
	}
	return true
}

// validateProfileURL checks that a user-supplied profile link is an absolute
// http(s) URL.
//
// The scheme check is the point. A connection's URL is rendered as a link by
// every client, and "javascript:" or "data:" in that position is stored XSS
// delivered by the server to everyone who views the profile. Rejecting it at the
// write boundary is the only place a fix applies to all clients at once.
func validateProfileURL(raw string) (string, error) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return "", nil
	}
	if len(raw) > MaxConnectionURLLength {
		return "", errors.BadRequest(fmt.Sprintf("profile_url must be at most %d characters", MaxConnectionURLLength))
	}
	u, err := url.Parse(raw)
	if err != nil {
		return "", errors.BadRequest("profile_url is not a valid URL")
	}
	if u.Scheme != "http" && u.Scheme != "https" {
		return "", errors.BadRequest("profile_url must be an http or https URL")
	}
	if u.Host == "" {
		return "", errors.BadRequest("profile_url must include a host")
	}
	return u.String(), nil
}

// validateConnection normalises and checks a connection submitted by a user,
// returning the cleaned value.
func validateConnection(c *Connection) error {
	c.Provider = strings.ToLower(strings.TrimSpace(c.Provider))
	if !connectionProviderOK(c.Provider) {
		return errors.BadRequest("provider must be a non-empty lowercase identifier (a-z, 0-9, '_', '-', '.')")
	}
	c.ExternalID = strings.TrimSpace(c.ExternalID)
	if c.ExternalID == "" {
		return errors.BadRequest("external_id is required")
	}
	if utf8.RuneCountInString(c.ExternalID) > MaxConnectionFieldLength {
		return errors.BadRequest(fmt.Sprintf("external_id must be at most %d characters", MaxConnectionFieldLength))
	}
	name, err := validateProfileText("display_name", c.DisplayName, MaxConnectionFieldLength)
	if err != nil {
		return err
	}
	c.DisplayName = name
	link, err := validateProfileURL(c.ProfileURL)
	if err != nil {
		return err
	}
	c.ProfileURL = link
	return nil
}
