package push

import (
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/x509"
	"encoding/json"
	"encoding/pem"
	"fmt"
	"io"
	"net/http"
	"os"
	"strconv"
	"sync"
	"time"

	"github.com/golang-jwt/jwt/v5"
	"go.uber.org/zap"
	"golang.org/x/net/http2"
)

const (
	apnsProdHost    = "https://api.push.apple.com"
	apnsSandboxHost = "https://api.sandbox.push.apple.com"

	// Apple rejects provider tokens older than one hour and throttles refreshes
	// faster than once every twenty minutes, so refresh in between.
	apnsTokenLifetime = 45 * time.Minute

	apnsConcurrency = 8
)

// APNsSender delivers to Apple Push Notification service over HTTP/2.
//
// Authentication uses a p8 provider key (ES256 JWT) rather than a certificate:
// one key covers every topic and does not expire annually. github.com/golang-jwt/jwt
// is already a dependency, so this adds no module.
type APNsSender struct {
	host   string
	topic  string
	keyID  string
	teamID string
	key    *ecdsa.PrivateKey
	client *http.Client
	logger *zap.Logger

	mu          sync.Mutex
	token       string
	tokenIssued time.Time
}

// APNsConfig is the provider-key material and target topic for APNs.
type APNsConfig struct {
	KeyFile    string // path to the .p8 private key
	KeyID      string // 10-character key identifier
	TeamID     string // 10-character Apple developer team identifier
	Topic      string // the app's bundle identifier
	Production bool   // false targets the sandbox gateway
}

// NewAPNsSender loads the p8 key and returns a Sender. It performs no network I/O.
func NewAPNsSender(cfg APNsConfig, logger *zap.Logger) (*APNsSender, error) {
	if cfg.KeyID == "" || cfg.TeamID == "" || cfg.Topic == "" {
		return nil, fmt.Errorf("apns requires key id, team id and topic")
	}
	raw, err := os.ReadFile(cfg.KeyFile)
	if err != nil {
		return nil, fmt.Errorf("read apns key: %w", err)
	}
	key, err := parseP8(raw)
	if err != nil {
		return nil, err
	}

	// APNs mandates HTTP/2; configure it explicitly rather than relying on the
	// default transport's negotiation.
	transport := &http.Transport{ForceAttemptHTTP2: true}
	if err := http2.ConfigureTransport(transport); err != nil {
		return nil, fmt.Errorf("configure http2 for apns: %w", err)
	}

	host := apnsSandboxHost
	if cfg.Production {
		host = apnsProdHost
	}
	return &APNsSender{
		host:   host,
		topic:  cfg.Topic,
		keyID:  cfg.KeyID,
		teamID: cfg.TeamID,
		key:    key,
		client: &http.Client{Transport: transport, Timeout: 30 * time.Second},
		logger: logger,
	}, nil
}

// parseP8 decodes an unencrypted PKCS#8 EC private key.
func parseP8(raw []byte) (*ecdsa.PrivateKey, error) {
	block, _ := pem.Decode(raw)
	if block == nil {
		return nil, fmt.Errorf("apns key is not PEM encoded")
	}
	parsed, err := x509.ParsePKCS8PrivateKey(block.Bytes)
	if err != nil {
		return nil, fmt.Errorf("parse apns key: %w", err)
	}
	key, ok := parsed.(*ecdsa.PrivateKey)
	if !ok {
		return nil, fmt.Errorf("apns key is %T, want an ECDSA key", parsed)
	}
	return key, nil
}

// providerToken returns a cached ES256 provider token, minting a new one when the
// current one is close to Apple's one-hour ceiling.
func (s *APNsSender) providerToken() (string, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.token != "" && time.Since(s.tokenIssued) < apnsTokenLifetime {
		return s.token, nil
	}

	now := time.Now()
	tok := jwt.NewWithClaims(jwt.SigningMethodES256, jwt.MapClaims{
		"iss": s.teamID,
		"iat": now.Unix(),
	})
	tok.Header["kid"] = s.keyID

	signed, err := tok.SignedString(s.key)
	if err != nil {
		return "", fmt.Errorf("sign apns provider token: %w", err)
	}
	s.token, s.tokenIssued = signed, now
	return signed, nil
}

// apnsPayload is the APNs notification body. Data rides alongside the reserved
// "aps" dictionary as top-level custom keys.
func apnsPayload(m Message) ([]byte, error) {
	payload := map[string]any{}
	for k, v := range m.Data {
		payload[k] = v
	}

	if m.Priority == priorityHigh {
		// A ring must wake the app and be visible, so it is an alert push.
		payload["aps"] = map[string]any{
			"alert":           map[string]any{"loc-key": "INCOMING_CALL"},
			"sound":           "default",
			"mutable-content": 1,
		}
	} else {
		// Chat pushes are silent: the client fetches and renders locally, which
		// keeps message content off Apple's servers.
		payload["aps"] = map[string]any{"content-available": 1}
	}
	return json.Marshal(payload)
}

// Send delivers each message, returning tokens APNs reports as permanently invalid.
func (s *APNsSender) Send(ctx context.Context, msgs []Message) ([]string, error) {
	if len(msgs) == 0 {
		return nil, nil
	}
	token, err := s.providerToken()
	if err != nil {
		return nil, err
	}

	var (
		mu      sync.Mutex
		invalid []string
		wg      sync.WaitGroup
	)
	sem := make(chan struct{}, apnsConcurrency)

	for _, m := range msgs {
		wg.Add(1)
		go func(m Message) {
			defer wg.Done()
			sem <- struct{}{}
			defer func() { <-sem }()

			dead, err := s.sendOne(ctx, token, m)
			if err != nil {
				s.logger.Warn("apns send failed", zap.Error(err))
			}
			if dead {
				mu.Lock()
				invalid = append(invalid, m.Token)
				mu.Unlock()
			}
		}(m)
	}
	wg.Wait()
	return invalid, nil
}

func (s *APNsSender) sendOne(ctx context.Context, providerToken string, m Message) (bool, error) {
	body, err := apnsPayload(m)
	if err != nil {
		return false, err
	}

	const maxAttempts = 3
	for attempt := 1; ; attempt++ {
		dead, retryAfter, err := s.attempt(ctx, providerToken, m, body)
		if err == nil || dead {
			return dead, err
		}
		if attempt >= maxAttempts {
			return false, err
		}
		if !sleepFor(ctx, backoffDelay(attempt, retryAfter)) {
			return false, ctx.Err()
		}
	}
}

// apnsError is the JSON body APNs returns on failure.
type apnsError struct {
	Reason string `json:"reason"`
}

// apnsPermanentReasons are verdicts that mean the token will never work again, so
// the device row should be pruned. Other 4xx reasons indicate a request or config
// fault on our side and must not delete a user's device.
var apnsPermanentReasons = map[string]bool{
	"BadDeviceToken":         true,
	"Unregistered":           true,
	"DeviceTokenNotForTopic": true,
}

func (s *APNsSender) attempt(ctx context.Context, providerToken string, m Message, body []byte) (dead bool, retryAfter time.Duration, err error) {
	url := s.host + "/3/device/" + m.Token
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, url, bytes.NewReader(body))
	if err != nil {
		return false, 0, err
	}
	req.Header.Set("authorization", "bearer "+providerToken)
	req.Header.Set("apns-topic", s.topic)
	req.Header.Set("content-type", "application/json")

	if m.Priority == priorityHigh {
		req.Header.Set("apns-push-type", "alert")
		req.Header.Set("apns-priority", "10")
	} else {
		req.Header.Set("apns-push-type", "background")
		// Apple rejects background pushes sent at priority 10.
		req.Header.Set("apns-priority", "5")
	}
	if m.CollapseKey != "" {
		req.Header.Set("apns-collapse-id", collapseID(m.CollapseKey))
	}
	if m.TTL > 0 {
		req.Header.Set("apns-expiration", strconv.FormatInt(time.Now().Add(m.TTL).Unix(), 10))
	}

	resp, err := s.client.Do(req)
	if err != nil {
		return false, 0, err
	}
	defer func() { _ = resp.Body.Close() }()
	payload, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<16))

	switch {
	case resp.StatusCode == http.StatusOK:
		return false, 0, nil

	case resp.StatusCode == http.StatusGone: // 410: token no longer active
		return true, 0, nil

	case resp.StatusCode == http.StatusTooManyRequests || resp.StatusCode >= 500:
		return false, parseRetryAfter(resp.Header.Get("Retry-After")),
			fmt.Errorf("apns transient %d: %s", resp.StatusCode, truncate(payload))

	case resp.StatusCode >= 400:
		var e apnsError
		if err := json.Unmarshal(payload, &e); err == nil && apnsPermanentReasons[e.Reason] {
			return true, 0, nil
		}
		return false, 0, fmt.Errorf("apns rejected %d: %s", resp.StatusCode, truncate(payload))

	default:
		return false, 0, fmt.Errorf("apns unexpected status %d: %s", resp.StatusCode, truncate(payload))
	}
}

// collapseID clamps a collapse key to the 64-byte apns-collapse-id limit; an
// over-long header is a hard 400 from APNs.
func collapseID(key string) string {
	if len(key) > 64 {
		return key[:64]
	}
	return key
}
