package tasks

import (
	"sort"
	"strings"
	"testing"
)

// TestRankBetweenOrders is the property the whole ordering scheme rests on: the
// generated rank sorts strictly between its neighbours, as a byte string, which
// is how Postgres compares it under COLLATE "C".
func TestRankBetweenOrders(t *testing.T) {
	cases := []struct{ prev, next string }{
		{"", ""},
		{"", "V"},
		{"V", ""},
		{"A", "B"},
		{"A", "z"},
		{"z", ""},
		{"", "1"},
		{"0V", "0k"},
		{"A0V", "A1"},
		{"zzzz", ""},
		{"09", "0A"},
		{"Zz", "a1"},
	}
	for _, c := range cases {
		got, err := rankBetween(c.prev, c.next)
		if err != nil {
			t.Fatalf("rankBetween(%q, %q): %v", c.prev, c.next, err)
		}
		if !validRank(got) {
			t.Fatalf("rankBetween(%q, %q) = %q, which is not a valid rank", c.prev, c.next, got)
		}
		if c.prev != "" && c.prev >= got {
			t.Fatalf("rankBetween(%q, %q) = %q, not greater than prev", c.prev, c.next, got)
		}
		if c.next != "" && got >= c.next {
			t.Fatalf("rankBetween(%q, %q) = %q, not less than next", c.prev, c.next, got)
		}
	}
}

// TestRankBetweenRejectsBadInput checks that the generator fails loudly instead
// of inventing a rank. A silently wrong rank reorders a board with no error
// anywhere, which is the failure mode worth paying an error return for.
func TestRankBetweenRejectsBadInput(t *testing.T) {
	cases := []struct{ prev, next, why string }{
		{"B", "A", "prev after next"},
		{"A", "A", "prev equal to next"},
		{"A0", "B", "prev ends in zero"},
		{"A", "B0", "next ends in zero"},
		{"A!", "B", "prev is not base-62"},
		{strings.Repeat("z", maxRankLen+1), "", "prev is too long"},
	}
	for _, c := range cases {
		if got, err := rankBetween(c.prev, c.next); err == nil {
			t.Fatalf("%s: rankBetween(%q, %q) = %q, want an error", c.why, c.prev, c.next, got)
		}
	}
}

// TestRankBetweenRepeatedSplitStaysOrdered hammers the same gap the way a user
// who always drags to the top of a column does, and checks the sequence stays
// strictly descending and bounded in length. This is the growth behaviour the
// 128-character CHECK and the rebalance path are sized against.
func TestRankBetweenRepeatedSplitStaysOrdered(t *testing.T) {
	next, err := rankBetween("", "")
	if err != nil {
		t.Fatalf("first rank: %v", err)
	}

	const drops = 200
	for i := 0; i < drops; i++ {
		r, err := rankBetween("", next)
		if err != nil {
			t.Fatalf("drop %d onto %q: %v", i, next, err)
		}
		if r >= next {
			t.Fatalf("drop %d: %q does not sort before %q", i, r, next)
		}
		next = r
	}
	if len(next) > maxRankLen {
		t.Fatalf("after %d drops the rank is %d characters, over the %d limit", drops, len(next), maxRankLen)
	}
	// Growth should be gentle: roughly a character every six drops. Well under a
	// character per drop is the property that makes the rebalance path cold.
	if len(next) > drops/4 {
		t.Fatalf("after %d drops the rank grew to %d characters, faster than expected", drops, len(next))
	}
}

// TestRankSpreadAscending checks that a rebalance produces strictly ascending,
// well-formed ranks with room left between them.
func TestRankSpreadAscending(t *testing.T) {
	for _, n := range []int{1, 2, 5, 61, 62, 63, 500, 5000} {
		ranks, err := rankSpread(n)
		if err != nil {
			t.Fatalf("rankSpread(%d): %v", n, err)
		}
		if len(ranks) != n {
			t.Fatalf("rankSpread(%d) returned %d ranks", n, len(ranks))
		}
		if !sort.SliceIsSorted(ranks, func(i, j int) bool { return ranks[i] < ranks[j] }) {
			t.Fatalf("rankSpread(%d) is not sorted", n)
		}
		for i, r := range ranks {
			if !validRank(r) {
				t.Fatalf("rankSpread(%d)[%d] = %q is not a valid rank", n, i, r)
			}
			if i > 0 && ranks[i-1] == r {
				t.Fatalf("rankSpread(%d) repeats %q", n, r)
			}
			// Every adjacent pair must still be splittable, or the rebalance has
			// bought nothing.
			if i > 0 {
				if _, err := rankBetween(ranks[i-1], r); err != nil {
					t.Fatalf("rankSpread(%d): no room between %q and %q: %v", n, ranks[i-1], r, err)
				}
			}
		}
	}
}

// TestAppendRanksAscending checks the chained-append path used when a column's
// cards are moved wholesale onto the end of another.
func TestAppendRanksAscending(t *testing.T) {
	ranks, err := appendRanks("V", 50)
	if err != nil {
		t.Fatalf("appendRanks: %v", err)
	}
	prev := "V"
	for i, r := range ranks {
		if !validRank(r) {
			t.Fatalf("appendRanks[%d] = %q is not a valid rank", i, r)
		}
		if r <= prev {
			t.Fatalf("appendRanks[%d] = %q does not sort after %q", i, r, prev)
		}
		prev = r
	}
}
