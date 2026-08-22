package push

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"strconv"
	"sync"
	"time"

	"go.uber.org/zap"
	"golang.org/x/oauth2/jwt"
)

// fcmConcurrency bounds in-flight sends. FCM HTTP v1 removed the multi-token
// endpoint, so a batch of N devices is N requests; without a bound, one noisy room
// could open a request per member.
const fcmConcurrency = 8

// fcmScope is the OAuth scope for the FCM v1 send endpoint.
const fcmScope = "https://www.googleapis.com/auth/firebase.messaging"

// serviceAccount is the subset of a Firebase service-account JSON we need.
type serviceAccount struct {
	ProjectID   string `json:"project_id"`
	ClientEmail string `json:"client_email"`
	PrivateKey  string `json:"private_key"`
	TokenURI    string `json:"token_uri"`
}

// FCMSender delivers to Firebase Cloud Messaging over the HTTP v1 API.
//
// This talks to the REST endpoint directly rather than using firebase.google.com/go:
// that SDK pulls in google.golang.org/api, cloud.google.com/go/* and genproto --
// roughly fifteen modules, none currently in go.sum -- to wrap a single JSON POST.
// golang.org/x/oauth2/jwt is already a dependency and imports nothing new.
type FCMSender struct {
	projectID string
	endpoint  string
	client    *http.Client
	logger    *zap.Logger

	credWarnMu   sync.Mutex
	lastCredWarn time.Time
}

// NewFCMSender loads a Firebase service-account JSON and returns a Sender. It
// performs no network I/O; the first Send fetches an access token.
func NewFCMSender(ctx context.Context, credentialsFile string, logger *zap.Logger) (*FCMSender, error) {
	raw, err := os.ReadFile(credentialsFile)
	if err != nil {
		return nil, fmt.Errorf("read fcm credentials: %w", err)
	}
	var sa serviceAccount
	if err := json.Unmarshal(raw, &sa); err != nil {
		return nil, fmt.Errorf("parse fcm credentials: %w", err)
	}
	if sa.ProjectID == "" || sa.ClientEmail == "" || sa.PrivateKey == "" {
		return nil, fmt.Errorf("fcm credentials missing project_id, client_email or private_key")
	}
	tokenURI := sa.TokenURI
	if tokenURI == "" {
		tokenURI = "https://oauth2.googleapis.com/token"
	}

	cfg := &jwt.Config{
		Email:      sa.ClientEmail,
		PrivateKey: []byte(sa.PrivateKey),
		TokenURL:   tokenURI,
		Scopes:     []string{fcmScope},
	}
	return &FCMSender{
		projectID: sa.ProjectID,
		endpoint:  fmt.Sprintf("https://fcm.googleapis.com/v1/projects/%s/messages:send", sa.ProjectID),
		client:    cfg.Client(ctx),
		logger:    logger,
	}, nil
}

// fcmRequest is the v1 send envelope.
type fcmRequest struct {
	Message fcmMessage `json:"message"`
}

type fcmMessage struct {
	Token   string            `json:"token"`
	Data    map[string]string `json:"data,omitempty"`
	Android *fcmAndroid       `json:"android,omitempty"`
}

type fcmAndroid struct {
	Priority    string `json:"priority,omitempty"`
	TTL         string `json:"ttl,omitempty"`
	CollapseKey string `json:"collapse_key,omitempty"`
}

// fcmError is the error envelope returned by the v1 API.
type fcmError struct {
	Error struct {
		Code    int    `json:"code"`
		Status  string `json:"status"`
		Message string `json:"message"`
		Details []struct {
			Type      string `json:"@type"`
			ErrorCode string `json:"errorCode"`
		} `json:"details"`
	} `json:"error"`
}

// Send delivers each message, returning tokens FCM reports as permanently invalid.
// A per-message failure never aborts the batch: push is best-effort.
func (s *FCMSender) Send(ctx context.Context, msgs []Message) ([]string, error) {
	if len(msgs) == 0 {
		return nil, nil
	}

	var (
		mu      sync.Mutex
		invalid []string
		wg      sync.WaitGroup
	)
	sem := make(chan struct{}, fcmConcurrency)

	for _, m := range msgs {
		wg.Add(1)
		go func(m Message) {
			defer wg.Done()
			sem <- struct{}{}
			defer func() { <-sem }()

			dead, err := s.sendOne(ctx, m)
			if err != nil {
				s.logger.Warn("fcm send failed", zap.Error(err))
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

// sendOne posts a single message, retrying transient failures. It reports whether
// the token is permanently invalid and should be pruned.
func (s *FCMSender) sendOne(ctx context.Context, m Message) (invalidToken bool, err error) {
	body, err := json.Marshal(fcmRequest{Message: fcmMessage{
		Token:   m.Token,
		Data:    m.Data,
		Android: androidConfig(m),
	}})
	if err != nil {
		return false, err
	}

	const maxAttempts = 3
	for attempt := 1; ; attempt++ {
		dead, retryAfter, err := s.attempt(ctx, body)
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

// attempt performs one HTTP round trip. It returns dead=true when the token should
// be pruned, and a non-nil error when the caller may retry.
func (s *FCMSender) attempt(ctx context.Context, body []byte) (dead bool, retryAfter time.Duration, err error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, s.endpoint, bytes.NewReader(body))
	if err != nil {
		return false, 0, err
	}
	req.Header.Set("Content-Type", "application/json")

	resp, err := s.client.Do(req)
	if err != nil {
		return false, 0, err
	}
	defer func() { _ = resp.Body.Close() }()
	payload, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<16))

	switch {
	case resp.StatusCode == http.StatusOK:
		return false, 0, nil

	case resp.StatusCode == http.StatusNotFound:
		return true, 0, nil

	case resp.StatusCode == http.StatusBadRequest:
		// INVALID_ARGUMENT is also returned for a malformed payload, which is our
		// bug and not the token's fault, so only prune when FCM names the token.
		if isUnregistered(payload) {
			return true, 0, nil
		}
		return false, 0, fmt.Errorf("fcm rejected message: %s", truncate(payload))

	case resp.StatusCode == http.StatusUnauthorized || resp.StatusCode == http.StatusForbidden:
		// The token source refreshes itself, so this is a credential/config fault.
		// Rate-limit the log so a bad key does not flood at message volume.
		s.warnCredentials(resp.StatusCode, payload)
		return false, 0, nil

	case resp.StatusCode == http.StatusTooManyRequests || resp.StatusCode >= 500:
		return false, parseRetryAfter(resp.Header.Get("Retry-After")), fmt.Errorf("fcm transient %d", resp.StatusCode)

	default:
		return false, 0, fmt.Errorf("fcm unexpected status %d: %s", resp.StatusCode, truncate(payload))
	}
}

// isUnregistered reports whether an error body identifies the device token itself as
// the problem, rather than the request. A 400 INVALID_ARGUMENT is also returned for
// a payload we built wrong, which is our bug, so pruning requires either an explicit
// UNREGISTERED code or FCM naming the token field.
func isUnregistered(payload []byte) bool {
	var e fcmError
	if err := json.Unmarshal(payload, &e); err == nil {
		for _, d := range e.Error.Details {
			if d.ErrorCode == "UNREGISTERED" {
				return true
			}
		}
	}
	return bytes.Contains(payload, []byte("message.token"))
}

// androidConfig maps the transport-agnostic delivery hints onto FCM's Android block.
func androidConfig(m Message) *fcmAndroid {
	cfg := &fcmAndroid{CollapseKey: m.CollapseKey}
	if m.Priority == priorityHigh {
		cfg.Priority = "high"
	} else {
		cfg.Priority = "normal"
	}
	if m.TTL > 0 {
		cfg.TTL = strconv.FormatInt(int64(m.TTL.Seconds()), 10) + "s"
	}
	if cfg.Priority == "" && cfg.TTL == "" && cfg.CollapseKey == "" {
		return nil
	}
	return cfg
}

// warnCredentials logs a credential fault at most once a minute.
func (s *FCMSender) warnCredentials(status int, payload []byte) {
	s.credWarnMu.Lock()
	defer s.credWarnMu.Unlock()
	if time.Since(s.lastCredWarn) < time.Minute {
		return
	}
	s.lastCredWarn = time.Now()
	s.logger.Error("fcm credentials rejected; pushes are being dropped",
		zap.Int("status", status), zap.String("response", truncate(payload)))
}
