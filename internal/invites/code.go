package invites

import (
	"crypto/rand"
	"regexp"
)

const (
	// codeAlphabet is the base62 alphabet invite codes are drawn from. It is a
	// subset of the schema's CHECK constraint (^[A-Za-z0-9_-]{4,32}$), so a
	// generated code always satisfies it.
	codeAlphabet = "0123456789ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz"

	// codeLength is the length of a generated code. 62^8 is ~2.2e14, far too
	// large to enumerate against a rate-limited endpoint.
	codeLength = 8

	// codeMaxAttempts bounds the retries on a primary-key collision. A collision
	// at this keyspace is vanishingly rare; more than a couple in a row means
	// something else is wrong and looping forever would only hide it.
	codeMaxAttempts = 3

	// randRejectLimit is the largest multiple of len(codeAlphabet) that fits in a
	// byte (62*4 = 248). Bytes at or above it are discarded so that the modulo
	// below stays uniform — a biased alphabet shrinks the effective keyspace.
	randRejectLimit = 248
)

// vanityPattern mirrors the schema's CHECK constraint on guild_invites.code. It
// is enforced here as well so a bad vanity URL fails as BadRequest instead of
// surfacing as an opaque constraint violation from Postgres.
var vanityPattern = regexp.MustCompile(`^[A-Za-z0-9_-]{4,32}$`)

// generateCode returns a cryptographically random base62 invite code.
//
// An invite code is a bearer credential: anyone holding it can join the guild.
// It must therefore come from crypto/rand — math/rand is seeded predictably and
// would turn a guild's membership boundary into a guessing game.
func generateCode() (string, error) {
	out := make([]byte, 0, codeLength)
	// Over-read so the common case needs a single syscall; rejection sampling
	// discards a small fraction of the bytes.
	buf := make([]byte, codeLength*2)

	for len(out) < codeLength {
		if _, err := rand.Read(buf); err != nil {
			return "", err
		}
		for _, b := range buf {
			if b >= randRejectLimit {
				continue
			}
			out = append(out, codeAlphabet[int(b)%len(codeAlphabet)])
			if len(out) == codeLength {
				break
			}
		}
	}

	return string(out), nil
}
