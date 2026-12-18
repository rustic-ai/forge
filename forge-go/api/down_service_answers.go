package api

import (
	"context"
	"encoding/json"
	"log/slog"
	"sync"
	"time"

	"github.com/rustic-ai/forge/forge-go/messaging"
	"github.com/rustic-ai/forge/forge-go/protocol"
)

// Forge answers for a service that is down (guild-dependencies.md, "How a
// dependent finds out", item 1, and "Hosted Forge"). An envoy forwards a
// request by publishing it to the target's inbox, guild_inbox:{guild id} in
// the organization's namespace. When a bound service is stopped, given up on
// or blocked by the restart loop, or deleted, no gateway takes what waits
// there, so the leader answers each marked request from a guild bound to the
// service with RemoteRequestFailed, published to that guild's inbox in reply
// to the request, and takes the request out of the service's inbox.

// RemoteRequestFailedFormat is the format of Forge's answer, the format string
// of rustic-ai's rustic_ai.core.guild.g2g.models.RemoteRequestFailed.
const RemoteRequestFailedFormat = "rustic_ai.core.guild.g2g.models.RemoteRequestFailed"

// RemoteRequestTargetDown is the answer's reason when the service is down.
const RemoteRequestTargetDown = "target_down"

// The sender of Forge's answer: never the gateway's own id, which the
// dependent's inbox would drop as its own message.
const (
	forgeRuntimeSenderID   = "forge_runtime"
	forgeRuntimeSenderName = "Forge"
)

const (
	// downServiceRefreshEvery is how often the answerer reads which bound
	// services are down, and whether this server leads.
	downServiceRefreshEvery = 5 * time.Second
	// downServiceRereadEvery is how often a down service's inbox is read
	// again while it is down.
	downServiceRereadEvery = 30 * time.Second
	// downServiceReadLookBack is how far before the service's last start the
	// inbox is read: a store reads from its bound's next millisecond, and
	// clocks differ between nodes. Requests are answered once by id.
	downServiceReadLookBack = time.Second
)

// guildInboxTopic is a guild's inbox in its organization's namespace.
func guildInboxTopic(guildID string) string { return "guild_inbox:" + guildID }

// DownServiceReason is why a bound service is down.
type DownServiceReason string

const (
	// DownServiceStopped: its owner stopped it, or no manager runs it.
	DownServiceStopped DownServiceReason = "stopped"
	// DownServiceCouldNotStart: the restart loop gave up on it, or a
	// requirement blocks its start.
	DownServiceCouldNotStart DownServiceReason = "could_not_start"
	// DownServiceDeleted: it was deleted.
	DownServiceDeleted DownServiceReason = "deleted"
)

// Detail is the answer's detail for the reason (guild-dependencies.md, item 1).
func (r DownServiceReason) Detail() string {
	switch r {
	case DownServiceCouldNotStart:
		return "the service couldn't start"
	case DownServiceDeleted:
		return "the service was deleted"
	}
	return "the service isn't running"
}

// DownBoundService is a bound service that is down and that a running
// dependent is bound to. A crashed service the restart loop is still starting
// is not one: its gateway takes the waiting requests when it is back.
type DownBoundService struct {
	// ServiceID is the service's guild id.
	ServiceID string
	// OrganizationID is the namespace its inbox lives in.
	OrganizationID string
	// Dependents are the ids of the guilds bound to it, required or optional:
	// only their requests are answered.
	Dependents []string
	// Reason is why it is down.
	Reason DownServiceReason
	// LastStartedAt is when it last started; requests stored since then are
	// answered. Zero reads the whole inbox.
	LastStartedAt time.Time
}

// DownServiceSource is what the answerer reads from the leader: whether this
// server leads now, and the bound services that are down, from the bindings
// table and the managers' state the leader holds.
type DownServiceSource interface {
	Leads() bool
	DownBoundServices(ctx context.Context) ([]DownBoundService, error)
}

// DownServiceInbox is the messaging the answerer uses. *messaging.RedisBackend
// and *messaging.NATSBackend are ones.
type DownServiceInbox interface {
	Subscribe(ctx context.Context, namespace string, topics ...string) (messaging.Subscription, error)
	GetMessagesSince(ctx context.Context, namespace, topic string, sinceID uint64) ([]protocol.Message, error)
	PublishMessage(ctx context.Context, namespace, topic string, msg *protocol.Message) error
	messaging.MessageRemover
}

var (
	_ DownServiceInbox = (*messaging.RedisBackend)(nil)
	_ DownServiceInbox = (*messaging.NATSBackend)(nil)
)

// RemoteRequestFailed is the answer's payload, rustic-ai's
// rustic_ai.core.guild.g2g.models.RemoteRequestFailed.
type RemoteRequestFailed struct {
	Reason        string `json:"reason"`
	TargetGuild   string `json:"target_guild"`
	RequestFormat string `json:"request_format"`
	Detail        string `json:"detail"`
}

// DownServiceAnswerer answers, on the leader, the requests waiting in the
// inboxes of bound services that are down.
type DownServiceAnswerer struct {
	source DownServiceSource
	inbox  DownServiceInbox

	refreshEvery time.Duration
	rereadEvery  time.Duration

	genMu sync.Mutex
	gen   *protocol.GemstoneGenerator

	mu      sync.Mutex
	watches map[string]*downServiceWatch
}

// NewDownServiceAnswerer makes an answerer that reads the down services from
// source and answers through inbox.
func NewDownServiceAnswerer(source DownServiceSource, inbox DownServiceInbox) (*DownServiceAnswerer, error) {
	gen, err := protocol.NewGemstoneGenerator(0)
	if err != nil {
		return nil, err
	}
	return &DownServiceAnswerer{
		source:       source,
		inbox:        inbox,
		refreshEvery: downServiceRefreshEvery,
		rereadEvery:  downServiceRereadEvery,
		gen:          gen,
		watches:      map[string]*downServiceWatch{},
	}, nil
}

// Start runs a pass at once and then every few seconds, until ctx ends; a
// new leader starts watching in its first pass.
func (a *DownServiceAnswerer) Start(ctx context.Context) {
	if a == nil || a.source == nil || a.inbox == nil {
		return
	}
	go func() {
		ticker := time.NewTicker(a.refreshEvery)
		defer ticker.Stop()
		defer a.stopAll()
		for {
			a.pass(ctx)
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
			}
		}
	}()
}

// pass watches the inbox of each bound service that is down, stops watching
// the others, and reads again an inbox not read for rereadEvery. A server
// that doesn't lead watches nothing.
func (a *DownServiceAnswerer) pass(ctx context.Context) {
	if ctx.Err() != nil {
		return
	}
	if !a.source.Leads() {
		a.stopAll()
		return
	}
	services, err := a.source.DownBoundServices(ctx)
	if err != nil {
		slog.Warn("down service answers: list down services", "error", err)
		return
	}
	down := map[string]DownBoundService{}
	for _, service := range services {
		if service.ServiceID == "" || len(service.Dependents) == 0 {
			continue
		}
		down[service.ServiceID] = service
	}

	a.mu.Lock()
	var stale []*downServiceWatch
	for id, w := range a.watches {
		if _, ok := down[id]; !ok || w.broken() || w.service().OrganizationID != down[id].OrganizationID {
			stale = append(stale, w)
			delete(a.watches, id)
		}
	}
	a.mu.Unlock()
	for _, w := range stale {
		w.close()
	}

	for id, service := range down {
		a.mu.Lock()
		w := a.watches[id]
		a.mu.Unlock()
		if w == nil {
			w, err = a.watch(ctx, service)
			if err != nil {
				slog.Warn("down service answers: subscribe to inbox", "guild_id", id, "error", err)
				continue
			}
			a.mu.Lock()
			a.watches[id] = w
			a.mu.Unlock()
			// Subscribed first, then read: nothing sent in between is missed.
			w.read(ctx)
			continue
		}
		w.update(service)
		if w.due(a.rereadEvery) {
			w.read(ctx)
		}
	}
}

// stopAll stops watching every inbox.
func (a *DownServiceAnswerer) stopAll() {
	a.mu.Lock()
	watches := a.watches
	a.watches = map[string]*downServiceWatch{}
	a.mu.Unlock()
	for _, w := range watches {
		w.close()
	}
}

// watching lists the services whose inboxes are watched.
func (a *DownServiceAnswerer) watching() []string {
	a.mu.Lock()
	defer a.mu.Unlock()
	out := make([]string, 0, len(a.watches))
	for id := range a.watches {
		out = append(out, id)
	}
	return out
}

func (a *DownServiceAnswerer) nextID() (protocol.GemstoneID, error) {
	a.genMu.Lock()
	defer a.genMu.Unlock()
	return a.gen.Generate(protocol.PriorityNormal)
}

// watch subscribes to a down service's inbox and answers what arrives there.
func (a *DownServiceAnswerer) watch(ctx context.Context, service DownBoundService) (*downServiceWatch, error) {
	watchCtx, cancel := context.WithCancel(ctx)
	sub, err := a.inbox.Subscribe(watchCtx, service.OrganizationID, guildInboxTopic(service.ServiceID))
	if err != nil {
		cancel()
		return nil, err
	}
	w := &downServiceWatch{
		answerer: a,
		sub:      sub,
		cancel:   cancel,
		done:     make(chan struct{}),
		answered: map[uint64]bool{},
		current:  service,
	}
	go w.run(watchCtx)
	return w, nil
}

// downServiceWatch is one down service's inbox being watched.
type downServiceWatch struct {
	answerer *DownServiceAnswerer
	sub      messaging.Subscription
	cancel   context.CancelFunc
	done     chan struct{}

	// handling serializes answering, so a request seen live and in a read at
	// once is answered once.
	handling sync.Mutex
	answered map[uint64]bool

	mu       sync.Mutex
	current  DownBoundService
	lastRead time.Time
	failed   bool
}

func (w *downServiceWatch) service() DownBoundService {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.current
}

func (w *downServiceWatch) update(service DownBoundService) {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.current = service
}

func (w *downServiceWatch) broken() bool {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.failed
}

func (w *downServiceWatch) due(every time.Duration) bool {
	w.mu.Lock()
	defer w.mu.Unlock()
	return time.Since(w.lastRead) >= every
}

func (w *downServiceWatch) run(ctx context.Context) {
	defer close(w.done)
	for {
		select {
		case <-ctx.Done():
			return
		case err := <-w.sub.ErrChannel():
			slog.Warn("down service answers: inbox subscription ended", "guild_id", w.service().ServiceID, "error", err)
			w.mu.Lock()
			w.failed = true
			w.mu.Unlock()
			return
		case sm, ok := <-w.sub.Channel():
			if !ok {
				w.mu.Lock()
				w.failed = true
				w.mu.Unlock()
				return
			}
			if sm.Message != nil {
				w.handle(ctx, sm.Message)
			}
		}
	}
}

func (w *downServiceWatch) close() {
	w.cancel()
	_ = w.sub.Close()
	<-w.done
}

// read answers the requests stored in the inbox since shortly before the
// service's last start.
func (w *downServiceWatch) read(ctx context.Context) {
	service := w.service()
	w.mu.Lock()
	w.lastRead = time.Now()
	w.mu.Unlock()
	msgs, err := w.answerer.inbox.GetMessagesSince(ctx, service.OrganizationID, guildInboxTopic(service.ServiceID), downServiceReadBound(service.LastStartedAt))
	if err != nil {
		slog.Warn("down service answers: read inbox", "guild_id", service.ServiceID, "error", err)
		return
	}
	for index := range msgs {
		if ctx.Err() != nil {
			return
		}
		w.handle(ctx, &msgs[index])
	}
}

// downServiceReadBound is the id a read of the inbox starts after: shortly
// before the service's last start.
func downServiceReadBound(lastStarted time.Time) uint64 {
	if lastStarted.IsZero() {
		return 0
	}
	ms := lastStarted.Add(-downServiceReadLookBack).UnixMilli()
	if ms <= protocol.EPOCH {
		return 0
	}
	id, err := protocol.NewGemstoneID(protocol.PriorityUrgent, ms, 0, 0)
	if err != nil {
		return 0
	}
	return id.ToInt()
}

// downServiceRequester is the guild waiting for an answer to a request: the
// top of its origin guild stack, when that entry is marked as expecting one.
func downServiceRequester(request *protocol.Message) (string, bool) {
	if len(request.OriginGuildStack) == 0 {
		return "", false
	}
	top := request.OriginGuildStack[len(request.OriginGuildStack)-1]
	if !top.ReplyExpected || top.GuildID == "" {
		return "", false
	}
	return top.GuildID, true
}

// handle answers one request once, if it is marked and from a guild bound
// to the service, and takes it out of the inbox. Anything else stays.
func (w *downServiceWatch) handle(ctx context.Context, request *protocol.Message) {
	w.handling.Lock()
	defer w.handling.Unlock()
	if w.answered[request.ID] {
		return
	}
	service := w.service()
	requester, ok := downServiceRequester(request)
	if !ok || requester == service.ServiceID {
		return
	}
	bound := false
	for _, dependent := range service.Dependents {
		if dependent == requester {
			bound = true
			break
		}
	}
	if !bound {
		return
	}
	id, err := w.answerer.nextID()
	if err != nil {
		slog.Warn("down service answers: make an id", "guild_id", service.ServiceID, "error", err)
		return
	}
	answer, err := remoteRequestFailedAnswer(request, service.ServiceID, requester, service.Reason, id)
	if err != nil {
		slog.Warn("down service answers: build answer", "guild_id", service.ServiceID, "request_id", request.ID, "error", err)
		return
	}
	if err := w.answerer.inbox.PublishMessage(ctx, service.OrganizationID, guildInboxTopic(requester), &answer); err != nil {
		slog.Warn("down service answers: publish answer", "guild_id", service.ServiceID, "dependent", requester, "request_id", request.ID, "error", err)
		return
	}
	w.answered[request.ID] = true
	slog.Info("down service answers: answered a request", "guild_id", service.ServiceID, "dependent", requester, "request_id", request.ID, "reason", string(service.Reason))
	if err := w.answerer.inbox.RemoveMessage(ctx, service.OrganizationID, guildInboxTopic(service.ServiceID), request.ID); err != nil {
		slog.Warn("down service answers: remove answered request", "guild_id", service.ServiceID, "request_id", request.ID, "error", err)
	}
}

// remoteRequestFailedAnswer is Forge's answer to a request for a down
// service, as the service's gateway would publish an answer: to the
// requester's inbox, in reply to the request and on its thread, with the
// request's origin guild stack unchanged, sent as forge_runtime.
func remoteRequestFailedAnswer(request *protocol.Message, serviceID, requester string, reason DownServiceReason, id protocol.GemstoneID) (protocol.Message, error) {
	payload, err := json.Marshal(RemoteRequestFailed{
		Reason:        RemoteRequestTargetDown,
		TargetGuild:   serviceID,
		RequestFormat: request.Format,
		Detail:        reason.Detail(),
	})
	if err != nil {
		return protocol.Message{}, err
	}
	answer := protocol.NewMessageFromGemstoneID(id)
	topic := guildInboxTopic(requester)
	answer.Topics = protocol.TopicsFromString(topic)
	answer.TopicPublishedTo = &topic
	senderID, senderName := forgeRuntimeSenderID, forgeRuntimeSenderName
	answer.Sender = protocol.AgentTag{ID: &senderID, Name: &senderName}
	answer.Format = RemoteRequestFailedFormat
	answer.Payload = payload
	answer.OriginGuildStack = append([]protocol.GuildStackEntry{}, request.OriginGuildStack...)
	inResponseTo := request.ID
	answer.InResponseTo = &inResponseTo
	answer.Thread = append(append([]uint64{}, request.Thread...), request.ID)
	return answer, nil
}
