// Package unfurl fetches a URL and extracts OpenGraph/meta tags to build a link
// preview. (The directory is named linkpreview; the package is unfurl.)
//
// It has two entry points. Service.Unfurl is the synchronous, on-demand one
// behind the Unfurl RPC. Unfurler is the asynchronous one used by the message
// send path: ExtractURLs pulls the links out of a message, Enqueue hands them to
// a bounded worker pool, and the workers persist results through Repository and
// broadcast a MessageEdited event when previews land.
//
// # Never on the request path
//
// Enqueue is a non-blocking channel send that drops the job when the queue is
// full. That is the whole reason the worker pool exists: sending a message must
// never wait on a third-party web server, and the depth of the backlog must not
// be chosen by whoever is sending the messages.
//
// # SSRF
//
// Both entry points share one HTTP client, built in NewService. Its DialContext
// enforces a destination-port allow-list and rejects any resolved IP that is
// loopback, link-local, multicast, private, unspecified, IPv6 unique-local, or
// the 169.254.169.254 cloud metadata address; redirects are capped and limited to
// http(s). There is exactly one such client, and no code path builds another:
// a second dialer is how this protection gets quietly reintroduced as a hole.
//
// The dial policy is injectable only within this package (see dialPolicy), so a
// test can reach an httptest.Server on 127.0.0.1. There is deliberately no
// environment variable for it.
//
// # Caching
//
// Results are cached twice: in Redis by Service.Unfurl, and durably in
// link_preview_cache by the workers, keyed by the SHA-256 of the NormalizeURL
// form rather than the raw string. Normalizing first is what stops the same
// article shared from two places being two entries, and stops anyone inflating
// the cache by appending junk query parameters to one popular link. Failed
// fetches are cached too, briefly, so a dead link mentioned in a hundred messages
// costs one request rather than a hundred.
package unfurl
