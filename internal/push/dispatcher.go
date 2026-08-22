package push

import (
	"context"
	"time"

	"github.com/google/uuid"
	"go.uber.org/zap"
)

const (
	priorityHigh   = "high"
	priorityNormal = "normal"
	callTTL        = 30 * time.Second
	queueSize      = 1024
)

// job is one enqueued push for a user.
type job struct {
	userID      uuid.UUID
	data        map[string]string
	priority    string
	collapseKey string
	ttl         time.Duration
}

// Dispatcher enqueues pushes and delivers them asynchronously via a worker so the
// originating RPC never blocks on a push provider. Invalid tokens reported by a
// Sender are pruned from the repository (self-healing).
//
// senders is keyed by device platform. A platform with no registered sender is
// skipped silently, which is what makes partial configuration usable: an operator
// with only FCM credentials still serves Android without iOS registrations
// erroring.
type Dispatcher struct {
	repo    *Repository
	senders map[string]Sender
	logger  *zap.Logger
	queue   chan job
}

// NewDispatcher builds a Dispatcher routing each platform to its Sender. Call Start
// to run the worker.
func NewDispatcher(repo *Repository, senders map[string]Sender, logger *zap.Logger) *Dispatcher {
	return &Dispatcher{repo: repo, senders: senders, logger: logger, queue: make(chan job, queueSize)}
}

// Start runs the delivery worker until ctx is cancelled.
func (d *Dispatcher) Start(ctx context.Context) {
	go func() {
		for {
			select {
			case <-ctx.Done():
				return
			case j := <-d.queue:
				d.deliver(ctx, j)
			}
		}
	}()
}

// enqueue adds a job without blocking; if the queue is full the push is dropped and
// logged (push is best-effort, never backpressure on the caller).
func (d *Dispatcher) enqueue(j job) {
	select {
	case d.queue <- j:
	default:
		d.logger.Warn("push queue full, dropping notification", zap.String("user_id", j.userID.String()))
	}
}

// DispatchChat enqueues a chat/DM/mention push for userID.
func (d *Dispatcher) DispatchChat(userID uuid.UUID, conversationID, messageID, senderID string) {
	d.enqueue(job{userID: userID, data: buildChatData(conversationID, messageID, senderID), priority: priorityNormal, collapseKey: conversationID})
}

// DispatchCall enqueues a high-priority incoming-call ring for userID.
func (d *Dispatcher) DispatchCall(userID uuid.UUID, callID, roomOrDMID, callerID string) {
	d.enqueue(job{userID: userID, data: buildCallData(callID, roomOrDMID, callerID), priority: priorityHigh, ttl: callTTL})
}

// deliver looks up the user's devices, groups them by platform, hands each group to
// the matching Sender, and prunes any tokens a provider reported invalid.
func (d *Dispatcher) deliver(ctx context.Context, j job) {
	devices, err := d.repo.ListByUser(ctx, j.userID)
	if err != nil {
		d.logger.Warn("push device lookup failed", zap.Error(err))
		return
	}
	if len(devices) == 0 {
		return
	}

	byPlatform := make(map[string][]Message, len(d.senders))
	for _, dev := range devices {
		if _, ok := d.senders[dev.Platform]; !ok {
			continue
		}
		byPlatform[dev.Platform] = append(byPlatform[dev.Platform], Message{
			Token: dev.Token, Data: j.data, Priority: j.priority,
			CollapseKey: j.collapseKey, TTL: j.ttl,
		})
	}

	for platform, msgs := range byPlatform {
		invalid, err := d.senders[platform].Send(ctx, msgs)
		if err != nil {
			d.logger.Warn("push send failed", zap.String("platform", platform), zap.Error(err))
		}
		for _, tok := range invalid {
			if err := d.repo.DeleteByToken(ctx, tok); err != nil {
				d.logger.Warn("failed to prune invalid push token", zap.Error(err))
			}
		}
	}
}
