package unfurl

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"net/url"
	"regexp"
	"strings"
)

// MaxURLsPerMessage caps how many links one message may unfurl.
//
// The cap is a spam control, not a display preference: without it a single
// message pasting two hundred links turns one send into two hundred outbound
// HTTP fetches from the server's own network position.
const MaxURLsPerMessage = 5

// urlPattern matches bare http(s) URLs. It deliberately stops at whitespace and
// at the angle brackets used for suppression, leaving trailing punctuation to
// trimTrailingPunct rather than trying to express "a sentence-final period is not
// part of the URL" in the regexp itself.
var urlPattern = regexp.MustCompile(`https?://[^\s<>` + "`" + `]+`)

// fencedBlock matches a ``` fenced code block, including an unterminated one that
// runs to the end of the message -- a client that opens a fence and never closes
// it still renders everything after it as code, so the extractor must agree.
var fencedBlock = regexp.MustCompile("(?s)```.*?(```|$)")

// inlineCode matches a `code span`. Applied after fences so a backtick inside a
// fenced block cannot pair with one outside it.
var inlineCode = regexp.MustCompile("`[^`\n]*`")

// suppressed matches an <angle-bracketed> URL, the conventional "link, but do not
// unfurl it" syntax. The URL is left in the content untouched; it is only hidden
// from the extractor.
var suppressed = regexp.MustCompile(`<https?://[^\s<>]+>`)

// ExtractURLs returns up to MaxURLsPerMessage normalized http(s) URLs from
// content, in first-appearance order and deduplicated by normalized form.
//
// Code is skipped: fenced blocks, inline spans, and <angle-bracketed> URLs are
// blanked before matching, so pasting a URL as an example does not cause the
// server to fetch it. Anything that is not http or https -- javascript:, data:,
// file: -- never matches in the first place.
//
// Deduplication happens on the normalized form, so the same page linked twice
// with different tracking parameters is one fetch, not two.
func ExtractURLs(content string) []string {
	if content == "" {
		return nil
	}

	// Blank rather than delete, so byte offsets stay meaningful if this ever needs
	// to report positions, and so removing a fence cannot glue two URLs together.
	masked := blank(fencedBlock, content)
	masked = blank(inlineCode, masked)
	masked = blank(suppressed, masked)

	var (
		out  []string
		seen = make(map[string]struct{}, MaxURLsPerMessage)
	)
	for _, raw := range urlPattern.FindAllString(masked, -1) {
		normalized, _, err := NormalizeURL(trimTrailingPunct(raw))
		if err != nil {
			continue
		}
		if _, dup := seen[normalized]; dup {
			continue
		}
		seen[normalized] = struct{}{}
		out = append(out, normalized)
		if len(out) == MaxURLsPerMessage {
			break
		}
	}
	return out
}

// blank replaces every match of re with an equal-length run of spaces, preserving
// the length of the input.
func blank(re *regexp.Regexp, s string) string {
	return re.ReplaceAllStringFunc(s, func(m string) string {
		return strings.Repeat(" ", len(m))
	})
}

// trailingPunct is the set of characters stripped from the end of a matched URL.
// They are far more often sentence punctuation than part of the address.
const trailingPunct = `.,;:!?'"`

// trimTrailingPunct removes sentence punctuation from the end of a matched URL and
// drops an unbalanced closing bracket. A URL that genuinely contains balanced
// parentheses -- the Wikipedia case, https://en.wikipedia.org/wiki/Go_(language) --
// keeps them, because the closer is only dropped when there is no opener to match.
func trimTrailingPunct(raw string) string {
	for len(raw) > 0 {
		last := raw[len(raw)-1]
		switch {
		case strings.IndexByte(trailingPunct, last) >= 0:
			raw = raw[:len(raw)-1]
		case last == ')' && strings.Count(raw, "(") < strings.Count(raw, ")"):
			raw = raw[:len(raw)-1]
		case last == ']' && strings.Count(raw, "[") < strings.Count(raw, "]"):
			raw = raw[:len(raw)-1]
		default:
			return raw
		}
	}
	return raw
}

// trackingParams are query parameters stripped during normalization. They identify
// the referrer, never the resource, so two URLs differing only in these point at
// the same page.
var trackingParams = map[string]bool{
	"utm_source":   true,
	"utm_medium":   true,
	"utm_campaign": true,
	"utm_term":     true,
	"utm_content":  true,
	"utm_id":       true,
	"fbclid":       true,
	"gclid":        true,
	"mc_cid":       true,
	"mc_eid":       true,
}

// NormalizeURL canonicalizes raw and returns the canonical form together with its
// cache key, the hex SHA-256 of that form. It rejects anything that is not an
// absolute http(s) URL with a host.
//
// Normalization lowercases the scheme and host, drops the fragment (which the
// server never sends anyway), and strips tracking parameters. The remaining query
// is re-encoded, which sorts it by key.
//
// Keying the cache on the normalized form rather than on the raw string is the
// point of this function. The pre-existing Redis path keys on the raw URL, which
// both fragments the cache -- the same article shared from two places is two
// entries -- and lets anyone inflate it without bound by appending junk query
// strings to one popular link.
func NormalizeURL(raw string) (string, string, error) {
	u, err := url.Parse(strings.TrimSpace(raw))
	if err != nil {
		return "", "", fmt.Errorf("parse url: %w", err)
	}

	scheme := strings.ToLower(u.Scheme)
	if scheme != "http" && scheme != "https" {
		return "", "", fmt.Errorf("unsupported scheme %q", u.Scheme)
	}
	if u.Host == "" {
		return "", "", fmt.Errorf("url has no host")
	}

	u.Scheme = scheme
	u.Host = strings.ToLower(u.Host)
	u.Fragment = ""
	u.RawFragment = ""

	if q := u.Query(); len(q) > 0 {
		for key := range q {
			if trackingParams[strings.ToLower(key)] {
				q.Del(key)
			}
		}
		u.RawQuery = q.Encode()
	}

	normalized := u.String()
	sum := sha256.Sum256([]byte(normalized))
	return normalized, hex.EncodeToString(sum[:]), nil
}
