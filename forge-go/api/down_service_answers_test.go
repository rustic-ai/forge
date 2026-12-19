package api

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"sort"
	"sync"
	"testing"
	"time"

	"github.com/alicebob/miniredis/v2"
	"github.com/nats-io/nats.go"
	"github.com/redis/go-redis/v9"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/rustic-ai/forge/forge-go/messaging"
	"github.com/rustic-ai/forge/forge-go/protocol"
	"github.com/rustic-ai/forge/forge-go/testutil/natstest"
)

const (
	dsaOrg       = "org-1"
	dsaService   = "svc-scholar"
	dsaDependent = "council-chat"
	dsaOther     = "other-chat"
)

// fakeDownServices is a DownServiceSource a test sets.
type fakeDownServices struct {
	mu       sync.Mutex
	leads    bool
	services []DownBoundService
	err      error
}

func (f *fakeDownServices) Leads() bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.leads
}

func (f *fakeDownServices) DownBoundServices(context.Context) ([]DownBoundService, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]DownBoundService{}, f.services...), f.err
}

func (f *fakeDownServices) set(leads bool, services ...DownBoundService) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.leads = leads
	f.services = services
}

// fakeInbox is an in-memory DownServiceInbox.
type fakeInbox struct {
	mu         sync.Mutex
	stored     map[string][]protocol.Message // "ns:topic"
	subs       map[string][]*fakeSub
	removeErr  error
	removed    []uint64
	subscribes int
}

func newFakeInbox() *fakeInbox {
	return &fakeInbox{stored: map[string][]protocol.Message{}, subs: map[string][]*fakeSub{}}
}

type fakeSub struct {
	inbox *fakeInbox
	key   string
	ch    chan messaging.SubMessage
	errCh chan error
	once  sync.Once
}

func (s *fakeSub) Channel() <-chan messaging.SubMessage { return s.ch }
func (s *fakeSub) ErrChannel() <-chan error             { return s.errCh }
func (s *fakeSub) Close() error {
	s.once.Do(func() {
		s.inbox.mu.Lock()
		defer s.inbox.mu.Unlock()
		subs := s.inbox.subs[s.key]
		for i, other := range subs {
			if other == s {
				s.inbox.subs[s.key] = append(subs[:i], subs[i+1:]...)
				break
			}
		}
	})
	return nil
}

func (f *fakeInbox) Subscribe(_ context.Context, namespace string, topics ...string) (messaging.Subscription, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.subscribes++
	key := namespace + ":" + topics[0]
	sub := &fakeSub{inbox: f, key: key, ch: make(chan messaging.SubMessage, 100), errCh: make(chan error, 1)}
	f.subs[key] = append(f.subs[key], sub)
	return sub, nil
}

func (f *fakeInbox) GetMessagesSince(_ context.Context, namespace, topic string, sinceID uint64) ([]protocol.Message, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	since, err := protocol.ParseGemstoneID(sinceID)
	if err != nil {
		return nil, err
	}
	var out []protocol.Message
	for _, m := range f.stored[namespace+":"+topic] {
		g, _ := protocol.ParseGemstoneID(m.ID)
		if g.Timestamp > since.Timestamp {
			out = append(out, m)
		}
	}
	return out, nil
}

func (f *fakeInbox) PublishMessage(_ context.Context, namespace, topic string, msg *protocol.Message) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	bare := topic
	msg.TopicPublishedTo = &bare
	key := namespace + ":" + topic
	f.stored[key] = append(f.stored[key], *msg)
	for _, sub := range f.subs[key] {
		copied := *msg
		sub.ch <- messaging.SubMessage{Topic: key, Message: &copied}
	}
	return nil
}

func (f *fakeInbox) RemoveMessage(_ context.Context, namespace, topic string, msgID uint64) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.removeErr != nil {
		return f.removeErr
	}
	key := namespace + ":" + topic
	kept := f.stored[key][:0]
	for _, m := range f.stored[key] {
		if m.ID != msgID {
			kept = append(kept, m)
		}
	}
	f.stored[key] = kept
	f.removed = append(f.removed, msgID)
	return nil
}

func (f *fakeInbox) messages(namespace, topic string) []protocol.Message {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]protocol.Message{}, f.stored[namespace+":"+topic]...)
}

func (f *fakeInbox) openSubs(namespace, topic string) int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.subs[namespace+":"+topic])
}

// dsaRequest is a request as an envoy forwards it to the service's inbox, at
// a given time.
func dsaRequest(t *testing.T, at time.Time, seq int, from string, marked bool) protocol.Message {
	t.Helper()
	id, err := protocol.NewGemstoneID(protocol.PriorityNormal, at.UnixMilli(), 3, seq)
	require.NoError(t, err)
	msg := protocol.NewMessageFromGemstoneID(id)
	msg.Format = "app.research.ResearchRequest"
	msg.Payload = json.RawMessage(`{"question":"q"}`)
	saga := "saga-" + from
	msg.Thread = []uint64{11}
	msg.OriginGuildStack = []protocol.GuildStackEntry{{GuildID: from, SagaID: &saga, ReplyExpected: marked}}
	return msg
}

func storeRequest(t *testing.T, ctx context.Context, inbox DownServiceInbox, msg protocol.Message) {
	t.Helper()
	require.NoError(t, inbox.PublishMessage(ctx, dsaOrg, guildInboxTopic(dsaService), &msg))
}

func answersIn(t *testing.T, msgs []protocol.Message) []RemoteRequestFailed {
	t.Helper()
	var out []RemoteRequestFailed
	for _, m := range msgs {
		if m.Format != RemoteRequestFailedFormat {
			continue
		}
		var payload RemoteRequestFailed
		require.NoError(t, json.Unmarshal(m.Payload, &payload))
		out = append(out, payload)
	}
	return out
}

func idsOf(msgs []protocol.Message) []uint64 {
	out := []uint64{}
	for _, m := range msgs {
		out = append(out, m.ID)
	}
	sort.Slice(out, func(i, j int) bool { return out[i] < out[j] })
	return out
}

func downService(reason DownServiceReason, lastStart time.Time) DownBoundService {
	return DownBoundService{
		ServiceID: dsaService, OrganizationID: dsaOrg, Dependents: []string{dsaDependent},
		Reason: reason, LastStartedAt: lastStart,
	}
}

func newTestAnswerer(t *testing.T, source DownServiceSource, inbox DownServiceInbox) *DownServiceAnswerer {
	t.Helper()
	a, err := NewDownServiceAnswerer(source, inbox)
	require.NoError(t, err)
	t.Cleanup(a.stopAll)
	return a
}

func TestDownServiceAnswererAnswersMarkedRequestFromBoundGuild(t *testing.T) {
	ctx := context.Background()
	inbox := newFakeInbox()
	lastStart := time.Now().Add(-time.Hour)
	marked := dsaRequest(t, lastStart.Add(time.Minute), 0, dsaDependent, true)
	unmarked := dsaRequest(t, lastStart.Add(time.Minute), 1, dsaDependent, false)
	unbound := dsaRequest(t, lastStart.Add(time.Minute), 2, dsaOther, true)
	beforeStart := dsaRequest(t, lastStart.Add(-time.Minute), 3, dsaDependent, true)
	for _, m := range []protocol.Message{marked, unmarked, unbound, beforeStart} {
		storeRequest(t, ctx, inbox, m)
	}

	source := &fakeDownServices{}
	source.set(true, downService(DownServiceStopped, lastStart))
	a := newTestAnswerer(t, source, inbox)
	a.pass(ctx)

	answers := inbox.messages(dsaOrg, guildInboxTopic(dsaDependent))
	require.Len(t, answers, 1)
	answer := answers[0]
	assert.Equal(t, RemoteRequestFailedFormat, answer.Format)
	assert.Equal(t, []RemoteRequestFailed{{Reason: "target_down", TargetGuild: dsaService, RequestFormat: marked.Format, Detail: "the service isn't running"}}, answersIn(t, answers))
	require.NotNil(t, answer.InResponseTo)
	assert.Equal(t, marked.ID, *answer.InResponseTo)
	assert.Equal(t, []uint64{11, marked.ID}, answer.Thread)
	assert.Equal(t, marked.OriginGuildStack, answer.OriginGuildStack)
	require.NotNil(t, answer.Sender.ID)
	assert.Equal(t, "forge_runtime", *answer.Sender.ID)
	assert.Empty(t, inbox.messages(dsaOrg, guildInboxTopic(dsaOther)), "an unbound guild's request is not answered")

	assert.Equal(t, idsOf([]protocol.Message{unmarked, unbound, beforeStart}), idsOf(inbox.messages(dsaOrg, guildInboxTopic(dsaService))),
		"only the answered request is taken out of the inbox")

	// Read again: nothing answered twice.
	a.rereadEvery = 0
	a.pass(ctx)
	assert.Len(t, inbox.messages(dsaOrg, guildInboxTopic(dsaDependent)), 1)
}

func TestDownServiceAnswererAnswersEachRequestOnceWhenRemovalFails(t *testing.T) {
	ctx := context.Background()
	inbox := newFakeInbox()
	inbox.removeErr = errors.New("store unavailable")
	lastStart := time.Now().Add(-time.Hour)
	storeRequest(t, ctx, inbox, dsaRequest(t, lastStart.Add(time.Minute), 0, dsaDependent, true))

	source := &fakeDownServices{}
	source.set(true, downService(DownServiceStopped, lastStart))
	a := newTestAnswerer(t, source, inbox)
	a.rereadEvery = 0
	a.pass(ctx)
	a.pass(ctx)
	a.pass(ctx)
	assert.Len(t, inbox.messages(dsaOrg, guildInboxTopic(dsaDependent)), 1)
}

func TestDownServiceAnswererAnswersLiveRequests(t *testing.T) {
	ctx := context.Background()
	inbox := newFakeInbox()
	source := &fakeDownServices{}
	source.set(true, downService(DownServiceCouldNotStart, time.Now().Add(-time.Hour)))
	a := newTestAnswerer(t, source, inbox)
	a.pass(ctx)

	live := dsaRequest(t, time.Now(), 0, dsaDependent, true)
	storeRequest(t, ctx, inbox, live)
	require.Eventually(t, func() bool { return len(inbox.messages(dsaOrg, guildInboxTopic(dsaDependent))) == 1 }, 2*time.Second, 5*time.Millisecond)
	assert.Equal(t, "the service couldn't start", answersIn(t, inbox.messages(dsaOrg, guildInboxTopic(dsaDependent)))[0].Detail)
	require.Eventually(t, func() bool { return len(inbox.messages(dsaOrg, guildInboxTopic(dsaService))) == 0 }, 2*time.Second, 5*time.Millisecond)
}

func TestDownServiceAnswererReasons(t *testing.T) {
	for reason, detail := range map[DownServiceReason]string{
		DownServiceStopped:       "the service isn't running",
		DownServiceCouldNotStart: "the service couldn't start",
		DownServiceDeleted:       "the service was deleted",
	} {
		t.Run(string(reason), func(t *testing.T) {
			ctx := context.Background()
			inbox := newFakeInbox()
			lastStart := time.Now().Add(-time.Hour)
			storeRequest(t, ctx, inbox, dsaRequest(t, lastStart.Add(time.Minute), 0, dsaDependent, true))
			source := &fakeDownServices{}
			source.set(true, downService(reason, lastStart))
			newTestAnswerer(t, source, inbox).pass(ctx)
			answers := answersIn(t, inbox.messages(dsaOrg, guildInboxTopic(dsaDependent)))
			require.Len(t, answers, 1)
			assert.Equal(t, detail, answers[0].Detail)
			assert.Equal(t, "target_down", answers[0].Reason)
		})
	}
}

// A service the source doesn't list (one running, or a crashed one the
// restart loop is starting again) is not answered for.
func TestDownServiceAnswererLeavesServicesNotDown(t *testing.T) {
	ctx := context.Background()
	inbox := newFakeInbox()
	storeRequest(t, ctx, inbox, dsaRequest(t, time.Now(), 0, dsaDependent, true))
	source := &fakeDownServices{}
	source.set(true)
	a := newTestAnswerer(t, source, inbox)
	a.pass(ctx)
	assert.Empty(t, inbox.messages(dsaOrg, guildInboxTopic(dsaDependent)))
	assert.Len(t, inbox.messages(dsaOrg, guildInboxTopic(dsaService)), 1)
	assert.Zero(t, inbox.subscribes)

	// A service no dependent is bound to is not watched either.
	noDependents := downService(DownServiceStopped, time.Time{})
	noDependents.Dependents = nil
	source.set(true, noDependents)
	a.pass(ctx)
	assert.Empty(t, a.watching())
	assert.Empty(t, inbox.messages(dsaOrg, guildInboxTopic(dsaDependent)))
}

func TestDownServiceAnswererStopsWhenTheServiceRuns(t *testing.T) {
	ctx := context.Background()
	inbox := newFakeInbox()
	source := &fakeDownServices{}
	source.set(true, downService(DownServiceStopped, time.Now().Add(-time.Hour)))
	a := newTestAnswerer(t, source, inbox)
	a.pass(ctx)
	require.Equal(t, []string{dsaService}, a.watching())
	require.Equal(t, 1, inbox.openSubs(dsaOrg, guildInboxTopic(dsaService)))

	source.set(true) // the service runs again
	a.pass(ctx)
	assert.Empty(t, a.watching())
	assert.Zero(t, inbox.openSubs(dsaOrg, guildInboxTopic(dsaService)))

	storeRequest(t, ctx, inbox, dsaRequest(t, time.Now(), 0, dsaDependent, true))
	a.pass(ctx)
	assert.Empty(t, inbox.messages(dsaOrg, guildInboxTopic(dsaDependent)))
}

func TestDownServiceAnswererOnlyOnTheLeader(t *testing.T) {
	ctx := context.Background()
	inbox := newFakeInbox()
	lastStart := time.Now().Add(-time.Hour)
	storeRequest(t, ctx, inbox, dsaRequest(t, lastStart.Add(time.Minute), 0, dsaDependent, true))
	source := &fakeDownServices{}
	source.set(false, downService(DownServiceStopped, lastStart))
	a := newTestAnswerer(t, source, inbox)
	a.pass(ctx)
	assert.Empty(t, inbox.messages(dsaOrg, guildInboxTopic(dsaDependent)))
	assert.Empty(t, a.watching())

	source.set(true, downService(DownServiceStopped, lastStart))
	a.pass(ctx)
	assert.Len(t, inbox.messages(dsaOrg, guildInboxTopic(dsaDependent)), 1)

	source.set(false, downService(DownServiceStopped, lastStart))
	a.pass(ctx)
	assert.Empty(t, a.watching(), "a server that stops leading stops watching")
	assert.Zero(t, inbox.openSubs(dsaOrg, guildInboxTopic(dsaService)))
}

func TestDownServiceAnswererKeepsWatchingWhenListingFails(t *testing.T) {
	ctx := context.Background()
	inbox := newFakeInbox()
	source := &fakeDownServices{}
	source.set(true, downService(DownServiceStopped, time.Now().Add(-time.Hour)))
	a := newTestAnswerer(t, source, inbox)
	a.pass(ctx)
	source.mu.Lock()
	source.err = errors.New("database unavailable")
	source.mu.Unlock()
	a.pass(ctx)
	assert.Equal(t, []string{dsaService}, a.watching())
}

// The golden answer is the one Forge publishes; rustic-ai's suite reads the
// same file (guild-dependencies.md, "Tests the build must have"). Set
// UPDATE_GOLDEN=1 to write it again.
func TestRemoteRequestFailedMatchesGolden(t *testing.T) {
	requestID, err := protocol.NewGemstoneID(protocol.PriorityNormal, 1765000000000, 3, 7)
	require.NoError(t, err)
	request := protocol.NewMessageFromGemstoneID(requestID)
	request.Format = "app.research.ResearchRequest"
	request.Payload = json.RawMessage(`{"question":"What changed?"}`)
	request.Thread = []uint64{requestID.ToInt() - 1}
	saga := "saga-1"
	request.OriginGuildStack = []protocol.GuildStackEntry{{GuildID: dsaDependent, SagaID: &saga, ReplyExpected: true}}

	answerID, err := protocol.NewGemstoneID(protocol.PriorityNormal, 1765000005000, 0, 0)
	require.NoError(t, err)
	answer, err := remoteRequestFailedAnswer(&request, dsaService, dsaDependent, DownServiceStopped, answerID)
	require.NoError(t, err)
	got, err := json.MarshalIndent(answer, "", "  ")
	require.NoError(t, err)

	path := filepath.Join("testdata", "remote_request_failed_golden.json")
	if os.Getenv("UPDATE_GOLDEN") == "1" {
		require.NoError(t, os.WriteFile(path, append(got, '\n'), 0o644))
	}
	want, err := os.ReadFile(path)
	require.NoError(t, err)
	assert.JSONEq(t, string(want), string(got))

	// The fixture is what the contract names.
	var fixture map[string]any
	require.NoError(t, json.Unmarshal(want, &fixture))
	assert.Equal(t, RemoteRequestFailedFormat, fixture["format"])
	assert.Equal(t, map[string]any{"reason": "target_down", "target_guild": dsaService, "request_format": "app.research.ResearchRequest", "detail": "the service isn't running"}, fixture["payload"])
	assert.Equal(t, map[string]any{"id": "forge_runtime", "name": "Forge"}, fixture["sender"])
	assert.Equal(t, "guild_inbox:"+dsaDependent, fixture["topics"])
}

// Backends: the same behavior on Redis and NATS stores.

func runDownServiceBackendScenario(t *testing.T, inbox DownServiceInbox) {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	lastStart := time.Now().Add(-10 * time.Minute)
	beforeAnswerer := dsaRequest(t, time.Now().Add(-time.Minute), 0, dsaDependent, true)
	unmarked := dsaRequest(t, time.Now().Add(-time.Minute), 1, dsaDependent, false)
	unbound := dsaRequest(t, time.Now().Add(-time.Minute), 2, dsaOther, true)
	for _, m := range []protocol.Message{beforeAnswerer, unmarked, unbound} {
		storeRequest(t, ctx, inbox, m)
	}

	source := &fakeDownServices{}
	source.set(true, downService(DownServiceStopped, lastStart))
	a, err := NewDownServiceAnswerer(source, inbox)
	require.NoError(t, err)
	a.refreshEvery = 20 * time.Millisecond
	a.Start(ctx)

	answers := func() []protocol.Message {
		msgs, err := inbox.GetMessagesSince(ctx, dsaOrg, guildInboxTopic(dsaDependent), 0)
		require.NoError(t, err)
		return msgs
	}
	inService := func() []uint64 {
		msgs, err := inbox.GetMessagesSince(ctx, dsaOrg, guildInboxTopic(dsaService), 0)
		require.NoError(t, err)
		return idsOf(msgs)
	}

	require.Eventually(t, func() bool { return len(answers()) == 1 }, 5*time.Second, 20*time.Millisecond)
	first := answers()[0]
	require.NotNil(t, first.InResponseTo)
	assert.Equal(t, beforeAnswerer.ID, *first.InResponseTo)
	assert.Equal(t, []RemoteRequestFailed{{Reason: "target_down", TargetGuild: dsaService, RequestFormat: beforeAnswerer.Format, Detail: "the service isn't running"}}, answersIn(t, answers()))
	require.Eventually(t, func() bool { return len(inService()) == 2 }, 5*time.Second, 20*time.Millisecond)
	assert.Equal(t, idsOf([]protocol.Message{unmarked, unbound}), inService())

	// A request sent while it watches.
	live := dsaRequest(t, time.Now(), 0, dsaDependent, true)
	storeRequest(t, ctx, inbox, live)
	require.Eventually(t, func() bool { return len(answers()) == 2 }, 5*time.Second, 20*time.Millisecond)
	require.Eventually(t, func() bool { return len(inService()) == 2 }, 5*time.Second, 20*time.Millisecond)

	// Several more passes answer nothing twice, and leave the others alone.
	time.Sleep(150 * time.Millisecond)
	assert.Len(t, answers(), 2)
	msgs, err := inbox.GetMessagesSince(ctx, dsaOrg, guildInboxTopic(dsaOther), 0)
	require.NoError(t, err)
	assert.Empty(t, msgs)

	// The service runs again: a new request waits for its gateway.
	source.set(true)
	require.Eventually(t, func() bool { return len(a.watching()) == 0 }, 5*time.Second, 10*time.Millisecond)
	waiting := dsaRequest(t, time.Now(), 1, dsaDependent, true)
	storeRequest(t, ctx, inbox, waiting)
	time.Sleep(150 * time.Millisecond)
	assert.Len(t, answers(), 2)
	assert.Contains(t, inService(), waiting.ID)
}

func TestDownServiceAnswererRedis(t *testing.T) {
	mr := miniredis.RunT(t)
	rdb := redis.NewClient(&redis.Options{Addr: mr.Addr()})
	t.Cleanup(func() { _ = rdb.Close() })
	runDownServiceBackendScenario(t, messaging.NewRedisBackend(rdb))
}

func TestDownServiceAnswererNATS(t *testing.T) {
	s := natstest.StartServer(t)
	nc, err := nats.Connect(s.ClientURL())
	require.NoError(t, err)
	t.Cleanup(nc.Close)
	backend, err := messaging.NewNATSBackend(nc)
	require.NoError(t, err)
	runDownServiceBackendScenario(t, backend)
}
