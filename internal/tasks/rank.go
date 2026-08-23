package tasks

import (
	"fmt"
	"strings"
)

// rankDigits is the base-62 alphabet, in ASCII order.
//
// The order is not arbitrary. Ranks are compared by Postgres as TEXT COLLATE "C"
// — that is, byte by byte — so the alphabet has to be ascending in ASCII for the
// database and this package to agree on what "sorted" means. '0'-'9' (0x30),
// 'A'-'Z' (0x41) and 'a'-'z' (0x61) are ascending and contiguous within each
// run, which is exactly that property.
const rankDigits = "0123456789ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz"

// rankBase is the number of distinct digits, i.e. the branching factor of one
// character of a rank.
const rankBase = len(rankDigits)

// maxRankLen is the longest rank this package will produce or accept, matching
// the CHECK on task_columns.rank and task_cards.rank in migration 038.
//
// It is a tripwire, not a budget. Splitting the same gap repeatedly costs about
// one character per six splits, so reaching 128 takes on the order of 700
// consecutive drops into one slot; long before that, a move that would overflow
// triggers a rebalance of the column instead (see Repository.rebalance).
const maxRankLen = 128

// rankDigitValue maps a byte to its base-62 value, or -1 if it is not a digit of
// the alphabet. It is a table rather than a strings.IndexByte so validation of a
// long rank stays linear.
var rankDigitValue = func() [256]int8 {
	var t [256]int8
	for i := range t {
		t[i] = -1
	}
	for v := 0; v < rankBase; v++ {
		t[rankDigits[v]] = int8(v)
	}
	return t
}()

// validRank reports whether r is a well-formed rank: 1..maxRankLen base-62
// digits, not ending in '0'.
//
// The trailing-zero rule is the non-obvious half and it is what makes rankBetween
// total. Lexicographically a string sorts immediately before every string it is a
// prefix of, so there is no value at all between "A" and "A0" — a rank ending in
// '0' manufactures a gap that cannot be subdivided, and the next card dropped
// into it would have nowhere to go. rankBetween never emits one; this function is
// how a value read back from the database (or handed in by a test) is checked to
// be the same kind of value.
func validRank(r string) bool {
	if r == "" || len(r) > maxRankLen {
		return false
	}
	for i := 0; i < len(r); i++ {
		if rankDigitValue[r[i]] < 0 {
			return false
		}
	}
	return r[len(r)-1] != '0'
}

// rankDigitAt returns the base-62 value of r's i-th digit, or 0 past the end.
//
// Padding with 0 rather than stopping is what lets rankBetween treat a rank as an
// infinite fraction: "A" and "A000…" name the same point, and since no rank ends
// in '0' the padding can never collide with a real value.
func rankDigitAt(r string, i int) int {
	if i >= len(r) {
		return 0
	}
	return int(rankDigitValue[r[i]])
}

// rankBetween returns a rank strictly greater than prev and strictly less than
// next. An empty prev means "before every rank" and an empty next means "after
// every rank", so rankBetween("", "") is the rank of the first item in an empty
// container.
//
// # How it works
//
// A rank is read as a base-62 fraction: "V" is 31/62, "0V" is 31/3844, and prev
// is conceptually padded with zeroes forever. The function walks the two
// fractions digit by digit looking for the first position where a digit fits
// strictly between them, and emits the midpoint there. When no digit fits it
// copies prev's digit and descends, which is why the result can be one character
// longer than its neighbours — and only ever one.
//
// Once next's digit is exactly one above prev's, everything below that position
// is already bounded by next, so next stops constraining the search: the walk
// continues against prev alone. That is what `boundedAbove` tracks. Without it
// the loop would compare against digits of next that no longer bound anything and
// could run off its end.
//
// # Errors
//
// It fails rather than guesses when prev >= next, when either input is not a
// well-formed rank, or when the result would exceed maxRankLen. Every one of
// those means the caller's view of the container is wrong, and a rank that
// silently sorts into the wrong place is a corrupted board that nobody notices
// until much later.
func rankBetween(prev, next string) (string, error) {
	if prev != "" && !validRank(prev) {
		return "", fmt.Errorf("tasks: malformed rank %q", prev)
	}
	if next != "" && !validRank(next) {
		return "", fmt.Errorf("tasks: malformed rank %q", next)
	}
	if prev != "" && next != "" && prev >= next {
		return "", fmt.Errorf("tasks: ranks out of order: %q >= %q", prev, next)
	}

	var out strings.Builder
	boundedAbove := next != ""

	for i := 0; ; i++ {
		if i >= maxRankLen {
			return "", fmt.Errorf("tasks: rank between %q and %q exceeds %d digits", prev, next, maxRankLen)
		}

		lo := rankDigitAt(prev, i)
		hi := rankBase
		if boundedAbove {
			if i < len(next) {
				hi = rankDigitAt(next, i)
			} else {
				// prev has matched next digit for digit and outrun it, which can
				// only happen if prev >= next — already rejected above, and
				// impossible for stored ranks because none ends in '0'.
				return "", fmt.Errorf("tasks: rank between %q and %q is not derivable", prev, next)
			}
		}

		if hi-lo > 1 {
			out.WriteByte(rankDigits[lo+(hi-lo)/2])
			break
		}

		// No room at this position. Take prev's digit and look one level deeper.
		// If next was exactly one above, everything from here down is below next
		// no matter what we append, so next has stopped mattering.
		if hi == lo+1 {
			boundedAbove = false
		}
		out.WriteByte(rankDigits[lo])
	}

	r := out.String()

	// The arithmetic above is easy to get subtly wrong and its mistakes are
	// silent: a rank that sorts to the wrong side reorders somebody's board
	// weeks later with no error anywhere. Verifying the postcondition costs two
	// string compares and converts that class of bug into a failed request.
	if !validRank(r) || r <= prev || (next != "" && r >= next) {
		return "", fmt.Errorf("tasks: generated rank %q is not between %q and %q", r, prev, next)
	}
	return r, nil
}

// rankAfter returns a rank greater than every existing one, for appending.
func rankAfter(prev string) (string, error) { return rankBetween(prev, "") }

// rankSpread returns n strictly ascending ranks spaced evenly across the base-62
// space, used to rebalance a container whose ranks have grown too long.
//
// The width is chosen so the space holds at least twice as many slots as there
// are items. The slack is what lets a value that would end in '0' be nudged up by
// one and still stay below its successor, and it leaves room for future
// insertions between any two of the results without immediately growing a digit
// again.
func rankSpread(n int) ([]string, error) {
	if n <= 0 {
		return nil, nil
	}

	// Eight digits is 62^8 ≈ 2.2e14 slots, which is both far more items than a
	// column can hold and comfortably clear of int overflow — the arithmetic
	// below is done in plain ints.
	const maxSpreadWidth = 8

	width, capacity := 1, rankBase
	for capacity < 2*(n+1) {
		if width == maxSpreadWidth {
			return nil, fmt.Errorf("tasks: cannot spread %d ranks within %d digits", n, maxSpreadWidth)
		}
		width++
		capacity *= rankBase
	}

	step := capacity / (n + 1)
	out := make([]string, n)
	for i := 0; i < n; i++ {
		v := (i + 1) * step
		// A value whose last digit is 0 would produce an unsplittable rank; step
		// is at least 2, so bumping by one stays strictly below the next slot.
		if v%rankBase == 0 {
			v++
		}
		out[i] = encodeRank(v, width)
	}
	return out, nil
}

// encodeRank renders v as exactly width base-62 digits, most significant first.
// Leading zeroes are fine — only a trailing zero is forbidden.
func encodeRank(v, width int) string {
	buf := make([]byte, width)
	for i := width - 1; i >= 0; i-- {
		buf[i] = rankDigits[v%rankBase]
		v /= rankBase
	}
	return string(buf)
}
