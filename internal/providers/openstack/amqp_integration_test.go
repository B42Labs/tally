package openstack

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/testutil"
	amqp091 "github.com/rabbitmq/amqp091-go"
	"github.com/testcontainers/testcontainers-go"
	tcexec "github.com/testcontainers/testcontainers-go/exec"
	"github.com/testcontainers/testcontainers-go/wait"
)

// The broker the tests run against. Every test starts one of its own: the
// collector's queue name is fixed, so two tests on one broker would consume each
// other's notifications.
const (
	brokerImage = "rabbitmq:4-alpine"
	// The broker the quorum gate refuses: the last release before 4.0, which
	// reads a delivery limit of -1 as a limit. The line gets no releases any
	// more, so the image is pinned by its digest.
	oldBrokerImage = "rabbitmq:3.13.7-alpine@sha256:d7af1c87c5f1eda13fcfca06db452bf3aeab6619fc3358b68535c0c02c4e52bc"
	brokerPort     = "5672/tcp"
	// The port is listening well before the broker accepts a connection on it, so
	// the wait is on RabbitMQ's own boot marker instead.
	brokerReadyLog = "Server startup complete"
)

// testTopic is the notification topic the tests bind and publish under, which is
// the collector's default.
const testTopic = "notifications.info"

// sessionEstablished is the message a session logs once it is consuming.
const sessionEstablished = "the AMQP session is established, consuming"

// The consumer's waits, shortened so that a test spends milliseconds where the
// collector spends seconds.
const (
	testMinBackoff  = 50 * time.Millisecond
	testMaxBackoff  = 200 * time.Millisecond
	testPausePoll   = 50 * time.Millisecond
	testInsertRetry = 100 * time.Millisecond
)

// How a test waits for something it cannot be notified of: how often it looks,
// how long it keeps looking, and how often it republishes for a subscriber it
// cannot ask about.
const (
	pollInterval     = 25 * time.Millisecond
	pollDeadline     = 30 * time.Second
	republishInteval = 250 * time.Millisecond
)

// testBufferMax is the outbox bound of a test that is not about backpressure:
// far more than it publishes, so the consumer never pauses.
const testBufferMax = 1000

// The broker account of the section "Create the broker account" in
// docs/how-to/openstack/connect-the-collector.md, repeated here so that a change
// to what the collector does on the broker fails a test and not an operator.
// The read pattern lists the exchanges this test configures, where the page
// lists those of a whole cloud.
const (
	accountUser       = "tally"
	accountPassword   = "documented-account"
	accountConfigure  = `^(tally-notifications|amq\.gen-.*)$`
	accountWrite      = `^(tally-notifications|amq\.gen-.*)$`
	accountRead       = `^(tally-notifications|amq\.gen-.*|nova|openstack|glance)$`
	accountTopicWrite = `^$`
	accountTopicRead  = `^notifications\.info$`
)

// startBroker runs the broker every test but one runs against and returns the
// URL it is reachable under.
func startBroker(t *testing.T) string {
	t.Helper()

	_, url := startBrokerContainer(t, brokerImage)
	return url
}

// startBrokerContainer runs a RabbitMQ container of the given image for the
// test. It returns the container, for a test that runs a command in it, and the
// URL the broker is reachable under.
func startBrokerContainer(t *testing.T, image string) (testcontainers.Container, string) {
	t.Helper()

	ctx := context.Background()
	container, err := testcontainers.Run(ctx, image,
		testcontainers.WithExposedPorts(brokerPort),
		testcontainers.WithWaitStrategy(wait.ForLog(brokerReadyLog)),
	)
	t.Cleanup(func() {
		if err := testcontainers.TerminateContainer(container); err != nil {
			t.Errorf("terminating the broker container: %v", err)
		}
	})
	if err != nil {
		t.Fatalf("starting the broker container: %v", err)
	}

	host, err := container.Host(ctx)
	if err != nil {
		t.Fatalf("reading the container host: %v", err)
	}
	port, err := container.MappedPort(ctx, brokerPort)
	if err != nil {
		t.Fatalf("reading the mapped broker port: %v", err)
	}
	// The guest account is the image's own, and the container is reachable only
	// through its ephemeral host port for the length of one test.
	return container, fmt.Sprintf("amqp://guest:guest@%s/", net.JoinHostPort(host, port.Port()))
}

// rabbitmqctl runs one rabbitmqctl command in the broker's container, which is
// where the how-to has an operator run it, and fails the test when the command
// does.
func rabbitmqctl(t *testing.T, container testcontainers.Container, args ...string) {
	t.Helper()

	code, output, err := container.Exec(t.Context(), append([]string{"rabbitmqctl"}, args...),
		tcexec.Multiplexed())
	if err != nil {
		t.Fatalf("running rabbitmqctl %q: %v", args, err)
	}
	if code != 0 {
		printed, err := io.ReadAll(output)
		if err != nil {
			t.Fatalf("rabbitmqctl %q exited %d, and reading what it printed failed: %v", args, code, err)
		}
		t.Fatalf("rabbitmqctl %q exited %d: %s", args, code, printed)
	}
}

// openChannel connects to the broker the way an OpenStack service would and
// hands back a channel to publish and inspect through.
func openChannel(t *testing.T, url string) *amqp091.Channel {
	t.Helper()

	conn, err := amqp091.Dial(url)
	if err != nil {
		t.Fatalf("dialing the broker at %s: %v", url, err)
	}
	t.Cleanup(func() { _ = conn.Close() })

	channel, err := conn.Channel()
	if err != nil {
		t.Fatalf("opening a channel: %v", err)
	}
	return channel
}

// declareExchanges declares the service exchanges the way the OpenStack services
// declare them, which is what the collector's passive declares then find.
func declareExchanges(t *testing.T, channel *amqp091.Channel, exchanges ...string) {
	t.Helper()

	for _, exchange := range exchanges {
		if err := channel.ExchangeDeclare(exchange, exchangeKind,
			true, false, false, false, nil); err != nil {
			t.Fatalf("declaring the exchange %s: %v", exchange, err)
		}
	}
}

// publish sends one message body to an exchange under the notification topic.
func publish(t *testing.T, channel *amqp091.Channel, exchange string, body []byte) {
	t.Helper()

	if err := channel.PublishWithContext(t.Context(), exchange, testTopic, false, false,
		amqp091.Publishing{ContentType: "application/json", Body: body}); err != nil {
		t.Fatalf("publishing to %s: %v", exchange, err)
	}
}

// publishUntil publishes body every so often until condition holds. It is how a
// test waits for a subscriber it cannot look up on the broker: the dump's queue
// is server-named and exclusive to the dump's own connection, so nothing outside
// it can tell whether the queue is bound yet.
func publishUntil(t *testing.T, channel *amqp091.Channel, exchange string,
	body []byte, why string, condition func() bool,
) {
	t.Helper()

	deadline := time.Now().Add(pollDeadline)
	for time.Now().Before(deadline) {
		publish(t, channel, exchange, body)
		for republished := time.Now().Add(republishInteval); time.Now().Before(republished); {
			if condition() {
				return
			}
			time.Sleep(pollInterval)
		}
	}
	t.Fatalf("timed out after %v waiting until %s", pollDeadline, why)
}

// readyMessages is how many messages the collector's queue holds ready for
// delivery. A message a consumer holds unacknowledged is not one of them, which
// is why a test that reads this as an acknowledgement stops the consumer first:
// an unacknowledged message becomes ready again when its connection closes.
func readyMessages(t *testing.T, channel *amqp091.Channel) int {
	t.Helper()

	queue, err := channel.QueueDeclarePassive(queueName, true, false, false, false, nil)
	if err != nil {
		t.Fatalf("inspecting the queue %s: %v", queueName, err)
	}
	return queue.Messages
}

// abandonDelivery takes the message at the head of the collector's queue and
// closes the connection without acknowledging it, which is what a collector
// that crashed or lost its broker with a delivery in hand is to the broker. It
// waits for the message, because the broker hands a returned one out again a
// moment after the connection that held it is gone.
func abandonDelivery(t *testing.T, url string) {
	t.Helper()

	conn, err := amqp091.Dial(url)
	if err != nil {
		t.Fatalf("dialing the broker at %s: %v", url, err)
	}
	channel, err := conn.Channel()
	if err != nil {
		t.Fatalf("opening a channel: %v", err)
	}
	waitFor(t, "the queue hands out the notification it was returned", func() bool {
		_, ok, err := channel.Get(queueName, false)
		if err != nil {
			t.Fatalf("taking a delivery from %s: %v", queueName, err)
		}
		return ok
	})
	if err := conn.Close(); err != nil {
		t.Fatalf("closing the connection: %v", err)
	}
}

// fixture reads a captured oslo envelope and the message id it carries, which is
// the event id the collector books it under.
func fixture(t *testing.T, name string) ([]byte, string) {
	t.Helper()

	body, err := os.ReadFile(filepath.Join("testdata", "golden", "notifications", name+".json"))
	if err != nil {
		t.Fatalf("reading the notification fixture %s: %v", name, err)
	}
	notification, err := ParseEnvelope(body)
	if err != nil {
		t.Fatalf("parsing the notification fixture %s: %v", name, err)
	}
	return body, notification.MessageID
}

// instanceNotification builds a complete nova instance creation under the given
// message id, so that a test can publish several notifications that map to
// distinct events.
func instanceNotification(t *testing.T, messageID string) []byte {
	t.Helper()

	return wrap(t, fmt.Sprintf(`{
		"message_id": %q,
		"event_type": "compute.instance.create.end",
		"timestamp": "2026-03-01 12:00:00.000000",
		"_context_project_id": "9c4a1b2d3e4f5061728394a5b6c7d8e9",
		"payload": {
			"instance_id": %q,
			"tenant_id": "9c4a1b2d3e4f5061728394a5b6c7d8e9",
			"state": "active",
			"vcpus": 2,
			"memory_mb": 2048,
			"root_gb": 20,
			"instance_type": "m1.small"
		}
	}`, messageID, "instance-"+messageID))
}

// paddedNotification is a complete nova instance creation whose flavor name is
// padded to filler bytes, which is how a test grows a delivery body, or the
// event it maps to, past the bound it may not cross.
func paddedNotification(t *testing.T, messageID string, filler int) []byte {
	t.Helper()

	return wrap(t, fmt.Sprintf(`{
		"message_id": %q,
		"event_type": "compute.instance.create.end",
		"timestamp": "2026-03-01 12:00:00.000000",
		"payload": {
			"instance_id": %q,
			"tenant_id": "9c4a1b2d3e4f5061728394a5b6c7d8e9",
			"state": "active",
			"instance_type": %q
		}
	}`, messageID, "instance-"+messageID, strings.Repeat("a", filler)))
}

// testConfig is what a test runs the collector under: its own broker, the
// exchanges it declared, and everything else at the collector's defaults.
func testConfig(url string, exchanges []string, bufferMax int64) Config {
	return Config{
		AMQPURL:         url,
		Exchanges:       exchanges,
		Topics:          []string{testTopic},
		QueueType:       queueTypeQuorum,
		Cloud:           "os-test",
		Prefetch:        10,
		BufferMaxEvents: bufferMax,
	}
}

// startConsumer runs a consumer over buffer until the test ends. The returned
// stop waits for the consumer's loop to return, so a test can end the session
// early and nothing the consumer logs outlives the test.
//
// Every consumer under test records into a Metrics of its own, which is
// returned alongside it: the consume path is the only place that decides which
// counter a delivery lands in, so a suite that ran it with nil metrics would
// pin what a counter does once called but not which one gets called.
func startConsumer(t *testing.T, cfg Config, buffer eventBuffer) (*Consumer, *Metrics, func()) {
	t.Helper()

	return startConsumerWithLogger(t, cfg, buffer, testLogger(t))
}

// startConsumerWithLogger is startConsumer with the logger handed in, for a test
// that reads what the consumer logged.
func startConsumerWithLogger(t *testing.T, cfg Config, buffer eventBuffer, logger *slog.Logger,
) (*Consumer, *Metrics, func()) {
	t.Helper()

	m := freshMetrics(t)
	consumer := NewConsumer(cfg, buffer, m, logger)
	consumer.minBackoff = testMinBackoff
	consumer.maxBackoff = testMaxBackoff
	consumer.pausePoll = testPausePoll
	consumer.insertRetry = testInsertRetry

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		defer close(done)
		if err := consumer.Run(ctx); err != nil {
			t.Errorf("Run() error = %v, want nil", err)
		}
	}()

	stop := sync.OnceFunc(func() {
		cancel()
		<-done
	})
	t.Cleanup(stop)
	return consumer, m, stop
}

// consumedTotal is what the consume path counted for one event type under one
// of its two labelled counters.
func consumedTotal(counter *prometheus.CounterVec, eventType string) float64 {
	return testutil.ToFloat64(counter.WithLabelValues(eventType))
}

// startDump runs a dump into a buffer until the test ends, and waits for it to
// return so that nothing it writes outlives the test.
func startDump(t *testing.T, cfg Config) *syncBuffer {
	t.Helper()

	out := &syncBuffer{}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		defer close(done)
		if err := Dump(ctx, cfg, out, testLogger(t)); err != nil {
			t.Errorf("Dump() error = %v, want nil", err)
		}
	}()
	t.Cleanup(func() {
		cancel()
		<-done
	})
	return out
}

// syncBuffer collects the dump's output, or the log of a test that reads it. The
// writer runs in a goroutine of its own while the test reads, so both go through
// one mutex.
type syncBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *syncBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *syncBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

// failingBuffer is a real outbox behind a stage that refuses every insert until
// it is repaired, which is what a full disk looks like to the consumer.
type failingBuffer struct {
	inner    *Outbox
	failing  atomic.Bool
	failures atomic.Int64
}

func (b *failingBuffer) Insert(ctx context.Context, eventJSON []byte) error {
	if b.failing.Load() {
		b.failures.Add(1)
		return errors.New("the buffer has no space left")
	}
	return b.inner.Insert(ctx, eventJSON)
}

func (b *failingBuffer) Depth() int64 { return b.inner.Depth() }

// testLogger writes the collector's log through the test, so that a failing test
// carries the reconnects and retries that led to it. Every goroutine that logs
// is waited for before the test returns.
func testLogger(t *testing.T) *slog.Logger {
	t.Helper()

	return slog.New(slog.NewTextHandler(testWriter{t: t}, &slog.HandlerOptions{Level: slog.LevelDebug}))
}

// recordingLogger is testLogger with a copy of every line kept for the test to
// read. The copy is the text handler's output, so a test looks for a message
// with strings.Contains on the text as it was logged.
func recordingLogger(t *testing.T) (*slog.Logger, *syncBuffer) {
	t.Helper()

	logs := &syncBuffer{}
	return slog.New(slog.NewTextHandler(io.MultiWriter(testWriter{t: t}, logs),
		&slog.HandlerOptions{Level: slog.LevelDebug})), logs
}

// openConnection dials the broker and keeps the connection until the test ends.
// It is what a test hands a probe or a watcher, which open their channels
// themselves.
func openConnection(t *testing.T, url string) *amqp091.Connection {
	t.Helper()

	conn, err := amqp091.Dial(url)
	if err != nil {
		t.Fatalf("dialing the broker at %s: %v", url, err)
	}
	t.Cleanup(func() { _ = conn.Close() })
	return conn
}

// closedConnection dials the broker and closes the connection again, which is
// what a probe meets once the broker is gone.
func closedConnection(t *testing.T, url string) *amqp091.Connection {
	t.Helper()

	conn, err := amqp091.Dial(url)
	if err != nil {
		t.Fatalf("dialing the broker at %s: %v", url, err)
	}
	if err := conn.Close(); err != nil {
		t.Fatalf("closing the connection: %v", err)
	}
	return conn
}

// startWatcher runs watchExchanges over conn at the test's waits, until it
// returns or the test ends. It hands back what the watcher logged, a channel
// that is closed once the watcher has returned, and the cancel of its context.
func startWatcher(t *testing.T, conn *amqp091.Connection, queue string, missing ...string,
) (*syncBuffer, <-chan struct{}, context.CancelFunc) {
	t.Helper()

	logger, logs := recordingLogger(t)
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		defer close(done)
		watchExchanges(ctx, conn, queue, missing, []string{testTopic}, testMinBackoff, testMaxBackoff, logger)
	}()
	t.Cleanup(func() {
		cancel()
		<-done
	})
	return logs, done, cancel
}

// awaitReturn fails the test when the watcher behind done has not returned
// within pollDeadline. when completes "did not return within 30s ...".
func awaitReturn(t *testing.T, done <-chan struct{}, when string) {
	t.Helper()

	select {
	case <-done:
	case <-time.After(pollDeadline):
		t.Fatalf("watchExchanges() did not return within %v %s", pollDeadline, when)
	}
}

type testWriter struct{ t *testing.T }

func (w testWriter) Write(p []byte) (int, error) {
	w.t.Log(strings.TrimSuffix(string(p), "\n"))
	return len(p), nil
}

// waitFor polls until condition holds, and fails the test naming what it waited
// for when it never does.
func waitFor(t *testing.T, why string, condition func() bool) {
	t.Helper()

	for deadline := time.Now().Add(pollDeadline); time.Now().Before(deadline); {
		if condition() {
			return
		}
		time.Sleep(pollInterval)
	}
	t.Fatalf("timed out after %v waiting until %s", pollDeadline, why)
}

// disconnectedPolls is how often staysDisconnected looks, pollInterval apart:
// several reconnects worth at the test backoffs.
const disconnectedPolls = 20

// staysDisconnected fails the test when the consumer reports itself connected
// during disconnectedPolls looks. why completes "want false ...".
func staysDisconnected(t *testing.T, consumer *Consumer, why string) {
	t.Helper()

	for range disconnectedPolls {
		if consumer.Connected() {
			t.Fatalf("Connected() = true, want false %s", why)
		}
		time.Sleep(pollInterval)
	}
}

// eventID reads the event id of a buffered event.
func eventID(t *testing.T, eventJSON []byte) string {
	t.Helper()

	var stored struct {
		EventID string `json:"event_id"`
	}
	if err := json.Unmarshal(eventJSON, &stored); err != nil {
		t.Fatalf("decoding a buffered event: %v", err)
	}
	return stored.EventID
}

// storedEventIDs lists the event ids the outbox holds, sorted so that a test
// compares sets rather than the order the consumer happened to buffer in.
func storedEventIDs(t *testing.T, box *Outbox) []string {
	t.Helper()

	ids := []string{}
	for _, row := range readBatch(t, box, 100) {
		ids = append(ids, eventID(t, row.EventJSON))
	}
	slices.Sort(ids)
	return ids
}

// drain reads the outbox the way the sender does and deletes what it read,
// counting every event id it took. It is what lets a paused consumer resume.
func drain(t *testing.T, box *Outbox, taken map[string]int) {
	t.Helper()

	batch := readBatch(t, box, 100)
	for _, row := range batch {
		taken[eventID(t, row.EventJSON)]++
	}
	if err := box.DeleteBatch(context.Background(), batchIDs(batch)); err != nil {
		t.Fatalf("DeleteBatch() error = %v, want nil", err)
	}
}

// dumpLines decodes the dump's output, failing the test on anything that is not
// the one JSON object per line the dump promises.
func dumpLines(t *testing.T, out string) []map[string]any {
	t.Helper()

	lines := []map[string]any{}
	for _, raw := range strings.Split(out, "\n") {
		if raw == "" {
			continue
		}
		var line map[string]any
		if err := json.Unmarshal([]byte(raw), &line); err != nil {
			t.Fatalf("the dump printed %q, want one JSON object per line: %v", raw, err)
		}
		lines = append(lines, line)
	}
	return lines
}

// dumpLineWith is the first dumped line whose member holds want, or nil when no
// line does yet.
func dumpLineWith(t *testing.T, out, member, want string) map[string]any {
	t.Helper()

	for _, line := range dumpLines(t, out) {
		if line[member] == want {
			return line
		}
	}
	return nil
}

// TestConsumerBuffersNotificationsFromEveryDefaultExchange drives the whole
// consume path against a real broker: the four exchanges the collector binds by
// default, one captured notification per service, and the outbox all four have
// to reach before their deliveries are acknowledged.
func TestConsumerBuffersNotificationsFromEveryDefaultExchange(t *testing.T) {
	url := startBroker(t)
	publisher := openChannel(t, url)

	exchanges := []string{"nova", "neutron", "openstack", "glance"}
	fixtures := map[string]string{
		"nova":      "compute-instance-create-end",
		"neutron":   "floatingip-create-end",
		"openstack": "volume-create-end",
		"glance":    "image-upload",
	}
	declareExchanges(t, publisher, exchanges...)

	box := newOutbox(t)
	consumer, m, stop := startConsumer(t, testConfig(url, exchanges, testBufferMax), box)
	waitFor(t, "the consumer is connected", consumer.Connected)

	want := make([]string, 0, len(exchanges))
	for _, exchange := range exchanges {
		body, messageID := fixture(t, fixtures[exchange])
		publish(t, publisher, exchange, body)
		want = append(want, messageID)
	}
	slices.Sort(want)

	waitFor(t, "every published notification is buffered", func() bool {
		return box.Depth() == int64(len(want))
	})
	if got := storedEventIDs(t, box); !slices.Equal(got, want) {
		t.Errorf("buffered event ids = %v, want %v", got, want)
	}
	// Which counter a delivery lands in is decided on this path and nowhere else,
	// so the oslo type of every one of them is asserted where it was recorded.
	for _, eventType := range []string{
		"compute.instance.create.end", "floatingip.create.end", "volume.create.end", "image.upload",
	} {
		if got := consumedTotal(m.consumed, eventType); got != 1 {
			t.Errorf("tally_collector_consumed_total{event_type=%q} = %v, want 1", eventType, got)
		}
	}

	// The acknowledgements only show once the consumer is gone: a message it
	// still holds is not a ready one either way, but one that was never
	// acknowledged becomes ready again when the connection closes.
	stop()
	waitFor(t, "the queue is drained", func() bool { return readyMessages(t, publisher) == 0 })
}

// TestConsumerAcknowledgesWhatItCannotRecord covers the deliveries that produce
// no event, each under the counter it lands in. The two size bounds are the
// reason this matters beyond bookkeeping: without them, a body or an event that
// nothing between the bus and the ingest endpoint bounds is a message the
// collector either dies on before it can acknowledge, or buffers and then
// cannot deliver at any batch size. Either way the broker hands it back forever.
func TestConsumerAcknowledgesWhatItCannotRecord(t *testing.T) {
	url := startBroker(t)
	publisher := openChannel(t, url)
	declareExchanges(t, publisher, "nova")

	box := newOutbox(t)
	consumer, m, stop := startConsumer(t, testConfig(url, []string{"nova"}, testBufferMax), box)
	waitFor(t, "the consumer is connected", consumer.Connected)

	// One channel, so the broker delivers these in the order they are published
	// and the usable one at the end says the five before it were handled.
	publish(t, publisher, "nova", []byte("this is not an oslo envelope"))
	publish(t, publisher, "nova", paddedNotification(t, "11111111-2222-4333-8444-555555555551", bodyMax))
	publish(t, publisher, "nova", paddedNotification(t, "11111111-2222-4333-8444-555555555552", eventMax))
	publish(t, publisher, "nova", wrap(t, `{
		"message_id": "11111111-2222-4333-8444-555555555553",
		"event_type": "compute.instance.reboot.start",
		"timestamp": "2026-03-01 12:00:00.000000",
		"payload": {"instance_id": "instance-1"}
	}`))
	// A backup's create.end that a delete aborted. Its type is one the table
	// claims, and the entry's own rule skips it. The exchange does not matter to
	// the mapping, so it travels on the one this consumer binds.
	aborted, _ := fixture(t, "backup-create-end-aborted")
	publish(t, publisher, "nova", aborted)
	usable := "11111111-2222-4333-8444-555555555554"
	publish(t, publisher, "nova", instanceNotification(t, usable))

	waitFor(t, "the usable notification is buffered", func() bool { return box.Depth() == 1 })
	if got := storedEventIDs(t, box); !slices.Equal(got, []string{usable}) {
		t.Errorf("buffered event ids = %v, want only [%s]", got, usable)
	}

	// The unusable body and the oversized one both fail before there is an event
	// type to label a count with; the oversized event and the type the table does
	// not claim are counted as skipped under the type they arrived as.
	if got := testutil.ToFloat64(m.unparseable); got != 2 {
		t.Errorf("tally_collector_unparseable_total = %v, want the garbage and the oversized body", got)
	}
	if got := consumedTotal(m.skipped, "compute.instance.reboot.start"); got != 1 {
		t.Errorf("tally_collector_skipped_total{event_type=%q} = %v, want 1",
			"compute.instance.reboot.start", got)
	}
	if got := consumedTotal(m.skipped, "backup.create.end"); got != 1 {
		t.Errorf("tally_collector_skipped_total{event_type=%q} = %v, want the aborted backup",
			"backup.create.end", got)
	}
	if got := consumedTotal(m.skipped, "compute.instance.create.end"); got != 1 {
		t.Errorf("tally_collector_skipped_total{event_type=%q} = %v, want the oversized event",
			"compute.instance.create.end", got)
	}
	if got := consumedTotal(m.consumed, "compute.instance.create.end"); got != 1 {
		t.Errorf("tally_collector_consumed_total{event_type=%q} = %v, want only the usable one",
			"compute.instance.create.end", got)
	}

	// None of them is requeued: a delivery that fails the way these do fails the
	// same way on every redelivery, so it would sit in front of every message
	// behind it for as long as the collector runs.
	stop()
	waitFor(t, "the queue is drained", func() bool { return readyMessages(t, publisher) == 0 })
}

// TestConsumerSkipsTheShareNotificationsTheTableLeavesOut covers the manila
// types the mapping table has no entry for: the four .start halves and the
// used bytes some drivers send. Each is acknowledged and counted as skipped
// under the type it arrived as, on the exchange manila publishes on.
func TestConsumerSkipsTheShareNotificationsTheTableLeavesOut(t *testing.T) {
	url := startBroker(t)
	publisher := openChannel(t, url)
	declareExchanges(t, publisher, "openstack")

	box := newOutbox(t)
	consumer, m, stop := startConsumer(t, testConfig(url, []string{"openstack"}, testBufferMax), box)
	waitFor(t, "the consumer is connected", consumer.Connected)

	// One channel, so the broker delivers these in the order they are published
	// and the booked create at the end says the five before it were handled.
	unmapped := []string{
		"share.create.start", "share.delete.start", "share.extend.start", "share.shrink.start",
		"share.consumed.size",
	}
	for i, eventType := range unmapped {
		publish(t, publisher, "openstack", wrap(t, fmt.Sprintf(`{
			"message_id": "41111111-2222-4333-8444-55555555555%d",
			"event_type": %q,
			"timestamp": "2026-03-01 12:00:00.000000",
			"_context_project_id": "9c4a1b2d3e4f5061728394a5b6c7d8e9",
			"payload": {
				"share_id": "3f2a1b0c-9d8e-4f7a-b6c5-d4e3f2a1b0c9",
				"project_id": "9c4a1b2d3e4f5061728394a5b6c7d8e9",
				"size": 100,
				"share_type": "default"
			}
		}`, i, eventType)))
	}
	booked, messageID := fixture(t, "share-create-end")
	publish(t, publisher, "openstack", booked)

	waitFor(t, "the share's create is buffered", func() bool { return box.Depth() == 1 })
	if got := storedEventIDs(t, box); !slices.Equal(got, []string{messageID}) {
		t.Errorf("buffered event ids = %v, want only [%s]", got, messageID)
	}
	for _, eventType := range unmapped {
		if got := consumedTotal(m.skipped, eventType); got != 1 {
			t.Errorf("tally_collector_skipped_total{event_type=%q} = %v, want 1", eventType, got)
		}
		if got := consumedTotal(m.consumed, eventType); got != 0 {
			t.Errorf("tally_collector_consumed_total{event_type=%q} = %v, want 0", eventType, got)
		}
	}
	if got := consumedTotal(m.consumed, "share.create.end"); got != 1 {
		t.Errorf("tally_collector_consumed_total{event_type=%q} = %v, want 1", "share.create.end", got)
	}

	stop()
	waitFor(t, "the queue is drained", func() bool { return readyMessages(t, publisher) == 0 })
}

// TestConsumerRecoversWhenTheExchangeAppearsLater covers the deployment where
// the collector starts before any service it collects has published anything:
// none of the configured exchanges exists, so there is nothing to bind, the
// session fails, and the consumer retries until one of them is there.
func TestConsumerRecoversWhenTheExchangeAppearsLater(t *testing.T) {
	url := startBroker(t)
	box := newOutbox(t)
	consumer, _, _ := startConsumer(t, testConfig(url, []string{"nova"}, testBufferMax), box)

	// The consumer must not report itself connected while the exchange it is
	// configured for does not exist.
	staysDisconnected(t, consumer, "while the exchange is missing")
	if depth := box.Depth(); depth != 0 {
		t.Fatalf("Depth() = %d, want 0 while the exchange is missing", depth)
	}

	publisher := openChannel(t, url)
	declareExchanges(t, publisher, "nova")
	waitFor(t, "the consumer connects once the exchange exists", consumer.Connected)

	body, messageID := fixture(t, "compute-instance-create-end")
	publish(t, publisher, "nova", body)

	waitFor(t, "the recovered consumer buffers the notification", func() bool {
		return box.Depth() == 1
	})
	if got := storedEventIDs(t, box); !slices.Equal(got, []string{messageID}) {
		t.Errorf("buffered event ids = %v, want [%s]", got, messageID)
	}

	// An empty list is the same case with nothing to wait for: no exchange will
	// ever appear, so every session fails and says which variable to fill.
	t.Run("with no exchange configured", func(t *testing.T) {
		logger, logs := recordingLogger(t)
		consumer, _, stop := startConsumerWithLogger(t, testConfig(url, nil, testBufferMax), newOutbox(t), logger)

		const want = "none of the exchanges in TALLY_OSC_EXCHANGES exists on the broker: []"
		waitFor(t, "the session error names the empty list", func() bool {
			return strings.Contains(logs.String(), want)
		})
		staysDisconnected(t, consumer, "with no exchange configured")
		stop()
	})
}

// TestConsumerSkipsAMissingExchangeAndBindsItLater covers the fresh cloud: nova
// publishes already and glance has not sent its first notification, so its
// exchange does not exist yet. The collector collects from nova meanwhile and
// binds glance once it is there.
func TestConsumerSkipsAMissingExchangeAndBindsItLater(t *testing.T) {
	url := startBroker(t)
	publisher := openChannel(t, url)
	declareExchanges(t, publisher, "nova")

	box := newOutbox(t)
	logger, logs := recordingLogger(t)
	consumer, _, _ := startConsumerWithLogger(t,
		testConfig(url, []string{"nova", "glance"}, testBufferMax), box, logger)
	waitFor(t, "the consumer is connected while glance is missing", consumer.Connected)

	novaBody, novaID := fixture(t, "compute-instance-create-end")
	publish(t, publisher, "nova", novaBody)
	waitFor(t, "the nova notification is buffered while glance is missing", func() bool {
		return slices.Contains(storedEventIDs(t, box), novaID)
	})

	const skipped = "exchanges are missing on the broker"
	var warning string
	var sessions []string
	for _, line := range strings.Split(logs.String(), "\n") {
		if strings.Contains(line, skipped) {
			warning = line
		}
		if strings.Contains(line, sessionEstablished) {
			sessions = append(sessions, line)
		}
	}
	if !strings.Contains(warning, "glance") {
		t.Errorf("the log line holding %q = %q, want it to name glance", skipped, warning)
	}

	// The session line names what the queue was bound to when the session began,
	// which is nova alone: the warning above is where the skipped exchange is
	// named. The buffered notification is what says the line is written, because
	// the consumer reports itself connected one statement before it logs.
	if len(sessions) != 1 {
		t.Fatalf("%d log lines hold %q, want 1:\n%s", len(sessions), sessionEstablished, logs.String())
	}
	for _, want := range []string{"level=INFO", "queue=" + queueName, "exchanges=[nova]", "topics=[" + testTopic + "]"} {
		if !strings.Contains(sessions[0], want) {
			t.Errorf("the log line holding %q = %q, want it to carry %s", sessionEstablished, sessions[0], want)
		}
	}
	if strings.Contains(sessions[0], "glance") {
		t.Errorf("the log line holding %q = %q, want it to leave the skipped glance out",
			sessionEstablished, sessions[0])
	}

	// The notification is published until it is buffered, because the bind follows
	// the watcher's next probe and whatever is published before it reaches no
	// queue. Each republish after the bind is buffered, which is why the assertion
	// is that the outbox holds this event and not how often.
	declareExchanges(t, publisher, "glance")
	glanceBody, glanceID := fixture(t, "image-upload")
	publishUntil(t, publisher, "glance", glanceBody, "the glance notification is buffered", func() bool {
		return slices.Contains(storedEventIDs(t, box), glanceID)
	})
	waitFor(t, "the bind is logged", func() bool {
		return strings.Contains(logs.String(), "an exchange appeared on the broker, bound it")
	})
	// The bind is the watcher's and belongs to the session that skipped glance,
	// so it logs no second session line.
	if got := strings.Count(logs.String(), sessionEstablished); got != 1 {
		t.Errorf("%q is logged %d times after the later bind, want 1", sessionEstablished, got)
	}
}

// TestConsumerRequiresEveryExchangeWhenToldTo covers the switch that keeps the
// stop: with RequireExchanges one missing exchange fails the session before it
// declares anything, and the consumer connects once the exchange exists.
func TestConsumerRequiresEveryExchangeWhenToldTo(t *testing.T) {
	url := startBroker(t)
	publisher := openChannel(t, url)
	declareExchanges(t, publisher, "nova")

	cfg := testConfig(url, []string{"nova", "glance"}, testBufferMax)
	cfg.RequireExchanges = true
	box := newOutbox(t)
	logger, logs := recordingLogger(t)
	consumer, _, _ := startConsumerWithLogger(t, cfg, box, logger)

	const want = "the exchange glance does not exist on the broker, and TALLY_OSC_REQUIRE_EXCHANGES requires it"
	waitFor(t, "the session error names the exchange and the variable", func() bool {
		return strings.Contains(logs.String(), want)
	})
	staysDisconnected(t, consumer, "while a required exchange is missing")
	// A session that fails before it consumes logs no session line.
	if strings.Contains(logs.String(), sessionEstablished) {
		t.Errorf("the log holds %q while a required exchange is missing:\n%s", sessionEstablished, logs.String())
	}

	// The refused session left the broker as it found it. The declare runs on a
	// channel opened for it alone, because the 404 closes that channel.
	_, err := openChannel(t, url).QueueDeclarePassive(queueName, true, false, false, false, nil)
	var refused *amqp091.Error
	if !errors.As(err, &refused) || refused.Code != amqp091.NotFound {
		t.Fatalf("a passive declare of %s returned %v, want a 404: a refused session declares no queue",
			queueName, err)
	}

	declareExchanges(t, publisher, "glance")
	waitFor(t, "the consumer connects once every exchange exists", consumer.Connected)
	waitFor(t, "the session that consumes logs its line", func() bool {
		return strings.Contains(logs.String(), sessionEstablished)
	})

	body, messageID := fixture(t, "compute-instance-create-end")
	publish(t, publisher, "nova", body)
	waitFor(t, "the nova notification is buffered", func() bool { return box.Depth() == 1 })
	if got := storedEventIDs(t, box); !slices.Equal(got, []string{messageID}) {
		t.Errorf("buffered event ids = %v, want [%s]", got, messageID)
	}
}

// TestConsumerLogsEverySessionItEstablishes covers the reconnect as the log
// shows it: a deleted queue ends the session, and the session that follows
// declares the queue again and logs a line of its own.
func TestConsumerLogsEverySessionItEstablishes(t *testing.T) {
	url := startBroker(t)
	publisher := openChannel(t, url)
	declareExchanges(t, publisher, "nova")

	logger, logs := recordingLogger(t)
	consumer, _, _ := startConsumerWithLogger(t,
		testConfig(url, []string{"nova"}, testBufferMax), newOutbox(t), logger)
	waitFor(t, "the consumer is connected", consumer.Connected)

	if _, err := publisher.QueueDelete(queueName, false, false, false); err != nil {
		t.Fatalf("deleting the queue %s: %v", queueName, err)
	}
	waitFor(t, "the ended session and the one after it are logged", func() bool {
		logged := logs.String()
		return strings.Contains(logged, "the broker stopped delivering") &&
			strings.Count(logged, sessionEstablished) == 2
	})
}

// TestConsumerStopsWhileAnExchangeIsStillMissing covers the shutdown of a
// session whose watcher is still running: the session cancels it, closes the
// connection under it, and waits for it, and none of the three may hang.
func TestConsumerStopsWhileAnExchangeIsStillMissing(t *testing.T) {
	url := startBroker(t)
	declareExchanges(t, openChannel(t, url), "nova")

	consumer, _, stop := startConsumer(t,
		testConfig(url, []string{"nova", "glance"}, testBufferMax), newOutbox(t))
	waitFor(t, "the consumer is connected while glance is missing", consumer.Connected)

	// A stop that hangs keeps this goroutine and the cleanup startConsumer
	// registered waiting on the same call, so the test then ends at its timeout.
	stopped := make(chan struct{})
	go func() {
		defer close(stopped)
		stop()
	}()
	select {
	case <-stopped:
	case <-time.After(pollDeadline):
		t.Fatalf("stop() did not return within %v while glance was still missing", pollDeadline)
	}
}

// TestDumpSkipsAMissingExchangeAndBindsItLater is the same fresh cloud seen
// through the dump, whose watcher binds the dump's own exclusive queue.
func TestDumpSkipsAMissingExchangeAndBindsItLater(t *testing.T) {
	url := startBroker(t)
	publisher := openChannel(t, url)
	declareExchanges(t, publisher, "nova")

	out := startDump(t, testConfig(url, []string{"nova", "glance"}, testBufferMax))

	novaBody, novaID := fixture(t, "compute-instance-create-end")
	publishUntil(t, publisher, "nova", novaBody, "the dump prints the nova notification while glance is missing",
		func() bool { return dumpLineWith(t, out.String(), "message_id", novaID) != nil })

	declareExchanges(t, publisher, "glance")
	glanceBody, glanceID := fixture(t, "image-upload")
	publishUntil(t, publisher, "glance", glanceBody, "the dump prints the glance notification",
		func() bool { return dumpLineWith(t, out.String(), "message_id", glanceID) != nil })
	if got := dumpLineWith(t, out.String(), "message_id", glanceID)["exchange"]; got != "glance" {
		t.Errorf("the dumped line's exchange = %v, want %q", got, "glance")
	}
}

// TestExchangeExistsReportsAClosedConnection covers the probe that cannot ask:
// a closed connection is an error and not a missing exchange, so a session that
// lost its broker is not mistaken for one whose exchanges are gone.
func TestExchangeExistsReportsAClosedConnection(t *testing.T) {
	conn := closedConnection(t, startBroker(t))

	exists, err := exchangeExists(conn, "nova")
	if exists {
		t.Error("exchangeExists() = true, want false on a closed connection")
	}
	if err == nil {
		t.Fatal("exchangeExists() error = nil, want an error on a closed connection")
	}
	if prefix := "opening a channel: "; !strings.HasPrefix(err.Error(), prefix) {
		t.Errorf("exchangeExists() error = %q, want it to start with %q", err, prefix)
	}
	if !errors.Is(err, amqp091.ErrClosed) {
		t.Errorf("exchangeExists() error = %v, want it to wrap amqp091.ErrClosed", err)
	}
}

// TestExchangeExistsReportsARefusalThatIsNotA404 covers the probe the broker
// answers with something other than NOT_FOUND. Only a 404 says the exchange is
// missing; any other refusal is an error, so that a session does not skip an
// exchange nobody told it is absent. The empty name is the default exchange,
// and RabbitMQ refuses a declare of it with a 403.
func TestExchangeExistsReportsARefusalThatIsNotA404(t *testing.T) {
	conn := openConnection(t, startBroker(t))

	exists, err := exchangeExists(conn, "")
	if exists {
		t.Error("exchangeExists() = true, want false for a declare the broker refused")
	}
	var refused *amqp091.Error
	if !errors.As(err, &refused) || refused.Code != amqp091.AccessRefused {
		t.Fatalf("exchangeExists() error = %v, want it to wrap the broker's 403", err)
	}
	if prefix := "declaring the exchange : "; !strings.HasPrefix(err.Error(), prefix) {
		t.Errorf("exchangeExists() error = %q, want it to start with %q", err, prefix)
	}
}

// TestWatchExchangesBindsEachExchangeAsItAppearsAndThenReturns covers the fresh
// cloud at the default list, where two exchanges are missing at once: glance and
// openstack each appear with their service's first notification. The watcher
// binds the one that appeared, keeps the other, and returns once that one is
// bound too.
func TestWatchExchangesBindsEachExchangeAsItAppearsAndThenReturns(t *testing.T) {
	url := startBroker(t)
	publisher := openChannel(t, url)
	if _, err := publisher.QueueDeclare(queueName, true, false, false, false, nil); err != nil {
		t.Fatalf("declaring the queue %s: %v", queueName, err)
	}

	logs, done, _ := startWatcher(t, openConnection(t, url), queueName, "glance", "openstack")

	declareExchanges(t, publisher, "glance")
	waitFor(t, "glance is bound", func() bool {
		return strings.Contains(logs.String(), "an exchange appeared on the broker, bound it")
	})

	// A watcher that dropped openstack when it bound glance has returned by now
	// and never binds it, and one that kept glance after binding it never returns.
	declareExchanges(t, publisher, "openstack")
	awaitReturn(t, done, "of the last exchange appearing")

	for exchange, name := range map[string]string{"glance": "image-upload", "openstack": "volume-create-end"} {
		body, _ := fixture(t, name)
		publish(t, publisher, exchange, body)
	}
	waitFor(t, "the queue holds the notification of each exchange", func() bool {
		return readyMessages(t, publisher) == 2
	})
}

// TestWatchExchangesRetriesAProbeThatFailedOnALiveConnection covers the probe
// that cannot ask although the connection stands. The watcher logs the failure,
// keeps the exchange, and binds it once a probe works again.
func TestWatchExchangesRetriesAProbeThatFailedOnALiveConnection(t *testing.T) {
	url := startBroker(t)
	publisher := openChannel(t, url)
	if _, err := publisher.QueueDeclare(queueName, true, false, false, false, nil); err != nil {
		t.Fatalf("declaring the queue %s: %v", queueName, err)
	}
	declareExchanges(t, publisher, "glance")

	// The connection allows one channel and the test holds it, so every probe
	// fails at opening its own while the connection stays up.
	conn, err := amqp091.DialConfig(url, amqp091.Config{ChannelMax: 1})
	if err != nil {
		t.Fatalf("dialing the broker at %s: %v", url, err)
	}
	t.Cleanup(func() { _ = conn.Close() })
	held, err := conn.Channel()
	if err != nil {
		t.Fatalf("opening the connection's one channel: %v", err)
	}

	logs, done, _ := startWatcher(t, conn, queueName, "glance")

	// Two failed probes are two rounds: the watcher kept the exchange after the
	// first and probed it again.
	waitFor(t, "the probe is retried after it failed", func() bool {
		return strings.Count(logs.String(), "probing a missing exchange failed, retrying it") >= 2
	})

	if err := held.Close(); err != nil {
		t.Fatalf("closing the held channel: %v", err)
	}
	awaitReturn(t, done, "of the probe working again")

	body, _ := fixture(t, "image-upload")
	publish(t, publisher, "glance", body)
	waitFor(t, "the queue holds the notification published on glance", func() bool {
		return readyMessages(t, publisher) == 1
	})
}

// TestWatchExchangesKeepsAnExchangeItCouldNotBind covers the bind that fails:
// the exchange exists, the queue to bind does not, and the watcher keeps the
// exchange and retries it until it is told to stop.
func TestWatchExchangesKeepsAnExchangeItCouldNotBind(t *testing.T) {
	url := startBroker(t)
	declareExchanges(t, openChannel(t, url), "nova")

	logs, done, cancel := startWatcher(t, openConnection(t, url), "a-queue-the-broker-does-not-carry", "nova")

	// Two failed binds are two rounds: the watcher kept the exchange after the
	// first and probed it again.
	waitFor(t, "the bind is retried after it failed", func() bool {
		return strings.Count(logs.String(), "binding an exchange that appeared failed, retrying it") >= 2
	})
	select {
	case <-done:
		t.Fatal("watchExchanges() returned although the exchange is not bound and its context is live")
	default:
	}

	cancel()
	awaitReturn(t, done, "of its context being cancelled")
}

// TestWatchExchangesReturnsOnAClosedConnection covers the watcher that outlives
// its connection. It returns on its own, and it logs nothing about it, because
// the session that owns the connection reports the loss.
func TestWatchExchangesReturnsOnAClosedConnection(t *testing.T) {
	logs, done, _ := startWatcher(t, closedConnection(t, startBroker(t)), queueName, "glance")

	awaitReturn(t, done, "on a closed connection")
	for _, unwanted := range []string{
		"probing a missing exchange failed",
		"binding an exchange that appeared failed",
	} {
		if strings.Contains(logs.String(), unwanted) {
			t.Errorf("the log holds %q, want the watcher to return on a closed connection without logging", unwanted)
		}
	}
}

// TestConsumerRequeuesADeliveryTheOutboxRefused is the reason the acknowledgement
// comes after the commit: an event that was not buffered leaves its notification
// on the broker, and the redelivery is what stores it once the buffer works.
func TestConsumerRequeuesADeliveryTheOutboxRefused(t *testing.T) {
	url := startBroker(t)
	publisher := openChannel(t, url)
	declareExchanges(t, publisher, "nova")

	box := newOutbox(t)
	buffer := &failingBuffer{inner: box}
	buffer.failing.Store(true)

	consumer, _, _ := startConsumer(t, testConfig(url, []string{"nova"}, testBufferMax), buffer)
	waitFor(t, "the consumer is connected", consumer.Connected)

	body, messageID := fixture(t, "compute-instance-create-end")
	publish(t, publisher, "nova", body)

	waitFor(t, "the refused insert was attempted", func() bool {
		return buffer.failures.Load() > 0
	})

	// The error path waits between attempts, so a buffer that refuses everything
	// is retried a handful of times a second rather than as fast as the broker
	// can redeliver. The bound is loose; a hot loop overruns it by orders of
	// magnitude.
	const window = 10 * testInsertRetry
	const maxAttempts = 20
	before := buffer.failures.Load()
	time.Sleep(window)
	if attempts := buffer.failures.Load() - before; attempts > maxAttempts {
		t.Errorf("%d refused inserts in %v, want at most %d: the retry does not wait",
			attempts, window, maxAttempts)
	}

	buffer.failing.Store(false)
	waitFor(t, "the redelivered notification is buffered", func() bool {
		return box.Depth() == 1
	})
	// Once, not once per attempt: the refused inserts stored nothing, and the
	// requeued delivery came back rather than being dropped.
	if got := storedEventIDs(t, box); !slices.Equal(got, []string{messageID}) {
		t.Errorf("buffered event ids = %v, want [%s]", got, messageID)
	}
}

// TestConsumerDeclaresAQuorumQueueThatKeepsEveryRequeuedDelivery covers the
// queue the default declares, a quorum queue, past the point where one would
// drop the notification: from RabbitMQ 4.0 a quorum queue gives a message up
// once it came back more than 20 times, unless its delivery limit is disabled.
//
// The notification comes back in two ways here. The refused inserts are nacks
// with requeue, which is what an outbox on a full disk costs for as long as the
// disk stays full. RabbitMQ 4.3.6 counts none of them towards the limit. What
// it counts is a delivery whose consumer went away without acknowledging it,
// so the test abandons the notification that way as well, and that half is the
// one that fails on a queue declared without the limit disabled.
func TestConsumerDeclaresAQuorumQueueThatKeepsEveryRequeuedDelivery(t *testing.T) {
	url := startBroker(t)
	publisher := openChannel(t, url)
	declareExchanges(t, publisher, "nova")

	box := newOutbox(t)
	buffer := &failingBuffer{inner: box}
	buffer.failing.Store(true)

	cfg := testConfig(url, []string{"nova"}, testBufferMax)
	consumer, _, stop := startConsumer(t, cfg, buffer)
	waitFor(t, "the consumer is connected", consumer.Connected)

	// What proves the type is the declare the broker refuses: one without
	// arguments is not equivalent to the queue the consumer declared. It runs on
	// a channel opened for it alone, because the 406 closes that channel.
	_, err := openChannel(t, url).QueueDeclare(queueName, true, false, false, false, nil)
	var refused *amqp091.Error
	if !errors.As(err, &refused) || refused.Code != amqp091.PreconditionFailed ||
		!strings.Contains(refused.Reason, amqp091.QueueTypeArg) {
		t.Fatalf("declaring %s without arguments returned %v, want a 406 naming %s",
			queueName, err, amqp091.QueueTypeArg)
	}

	body, messageID := fixture(t, "compute-instance-create-end")
	publish(t, publisher, "nova", body)

	// 25 is past the 20 returns a quorum queue allows by default.
	const returns = 25
	waitFor(t, "the insert was refused past the broker's default delivery limit", func() bool {
		return buffer.failures.Load() >= returns
	})

	// The consumer stops while the buffer still refuses, so the notification is
	// on the queue and nowhere else.
	stop()
	for range returns {
		abandonDelivery(t, url)
	}

	buffer.failing.Store(false)
	startConsumer(t, cfg, buffer)
	waitFor(t, "the notification is buffered after every return", func() bool {
		return box.Depth() == 1
	})
	if got := storedEventIDs(t, box); !slices.Equal(got, []string{messageID}) {
		t.Errorf("buffered event ids = %v, want [%s]", got, messageID)
	}
}

// TestConsumerRefusesAQuorumQueueOnAnOlderBroker covers the broker a quorum
// declare must not reach. RabbitMQ before 4.0 reads the delivery limit of -1 as
// a limit, so the queue this collector would declare there loses a notification
// on its first requeue. The session ends at the gate instead, before it has
// declared anything. A collector set to classic passes the gate on the same
// broker, and a delivery its outbox refused comes back from the classic queue.
func TestConsumerRefusesAQuorumQueueOnAnOlderBroker(t *testing.T) {
	_, url := startBrokerContainer(t, oldBrokerImage)
	publisher := openChannel(t, url)
	declareExchanges(t, publisher, "nova")

	cfg := testConfig(url, []string{"nova"}, testBufferMax)
	logger, logs := recordingLogger(t)
	consumer, _, stop := startConsumerWithLogger(t, cfg, newOutbox(t), logger)

	const (
		want   = "TALLY_OSC_QUEUE_TYPE=quorum needs RabbitMQ 4.0 or newer and the broker reports 3.13"
		remedy = "set TALLY_OSC_QUEUE_TYPE=classic for this broker"
	)
	waitFor(t, "the session error names the variable, the broker's version and the setting to use", func() bool {
		return strings.Contains(logs.String(), want) && strings.Contains(logs.String(), remedy)
	})
	staysDisconnected(t, consumer, "on a broker older than RabbitMQ 4.0")

	// The refused session left the broker as it found it. The declare runs on a
	// channel opened for it alone, because the 404 closes that channel.
	_, err := openChannel(t, url).QueueDeclarePassive(queueName, true, false, false, false, nil)
	var refused *amqp091.Error
	if !errors.As(err, &refused) || refused.Code != amqp091.NotFound {
		t.Fatalf("a passive declare of %s returned %v, want a 404: a refused session declares no queue",
			queueName, err)
	}

	// The gate is for a quorum queue alone: classic declares on the same broker,
	// and is the setting a deployment on such a broker runs.
	stop()
	box := newOutbox(t)
	buffer := &failingBuffer{inner: box}
	buffer.failing.Store(true)
	classic := cfg
	classic.QueueType = queueTypeClassic
	unreplicated, _, _ := startConsumer(t, classic, buffer)
	waitFor(t, "a consumer set to classic connects to the older broker", unreplicated.Connected)

	body, messageID := fixture(t, "compute-instance-create-end")
	publish(t, publisher, "nova", body)
	// The refused insert requeues on the classic queue, and the redelivery is
	// what stores the notification once the buffer works.
	waitFor(t, "the refused insert was attempted on the classic queue", func() bool {
		return buffer.failures.Load() > 0
	})
	buffer.failing.Store(false)
	waitFor(t, "the notification is buffered on the older broker", func() bool {
		return box.Depth() == 1
	})
	if got := storedEventIDs(t, box); !slices.Equal(got, []string{messageID}) {
		t.Errorf("buffered event ids = %v, want [%s]", got, messageID)
	}
}

// TestConsumerReportsAQueueOfAnotherType covers the deployment that changes the
// queue type while the queue of the old one exists. The broker refuses the
// declare, the collector says which variable the queue disagrees with and
// deletes nothing, and the operator's delete is what lets the next session
// declare the queue anew.
func TestConsumerReportsAQueueOfAnotherType(t *testing.T) {
	url := startBroker(t)
	publisher := openChannel(t, url)
	declareExchanges(t, publisher, "nova")
	// The queue a collector up to v0.2.0, or one set to classic, left behind.
	if _, err := publisher.QueueDeclare(queueName, true, false, false, false, nil); err != nil {
		t.Fatalf("declaring the queue %s: %v", queueName, err)
	}

	cfg := testConfig(url, []string{"nova"}, testBufferMax)
	box := newOutbox(t)
	logger, logs := recordingLogger(t)
	consumer, _, _ := startConsumerWithLogger(t, cfg, box, logger)

	const want = "the queue exists with other arguments than TALLY_OSC_QUEUE_TYPE=quorum declares"
	waitFor(t, "the session error names the variable and its value", func() bool {
		return strings.Contains(logs.String(), want)
	})
	staysDisconnected(t, consumer, "while the queue exists with another type")

	// The queue and whatever it holds are still there: the collector reports the
	// mismatch and leaves the delete to the operator.
	if _, err := publisher.QueueDeclarePassive(queueName, true, false, false, false, nil); err != nil {
		t.Fatalf("a passive declare of %s returned %v, want the queue the collector found", queueName, err)
	}

	if _, err := publisher.QueueDelete(queueName, false, false, false); err != nil {
		t.Fatalf("deleting the queue %s: %v", queueName, err)
	}
	waitFor(t, "the consumer connects once the queue is deleted", consumer.Connected)

	body, messageID := fixture(t, "compute-instance-create-end")
	publish(t, publisher, "nova", body)
	waitFor(t, "the notification published after the delete is buffered", func() bool {
		return box.Depth() == 1
	})
	if got := storedEventIDs(t, box); !slices.Equal(got, []string{messageID}) {
		t.Errorf("buffered event ids = %v, want [%s]", got, messageID)
	}
}

// TestConsumerReportsAQuorumQueueWithoutTheDeliveryLimit covers the queue a
// virtual host with default_queue_type quorum gave a collector up to v0.2.0: a
// quorum queue with the broker's own delivery limit. The default declare has to
// be refused over it, or the collector would consume from a queue that drops a
// notification after 20 returns.
func TestConsumerReportsAQuorumQueueWithoutTheDeliveryLimit(t *testing.T) {
	url := startBroker(t)
	publisher := openChannel(t, url)
	declareExchanges(t, publisher, "nova")
	// The type is declared here, where that virtual host filled it in: the queue
	// carries the same arguments either way.
	if _, err := publisher.QueueDeclare(queueName, true, false, false, false,
		amqp091.Table{amqp091.QueueTypeArg: amqp091.QueueTypeQuorum}); err != nil {
		t.Fatalf("declaring the queue %s: %v", queueName, err)
	}

	logger, logs := recordingLogger(t)
	consumer, _, _ := startConsumerWithLogger(t,
		testConfig(url, []string{"nova"}, testBufferMax), newOutbox(t), logger)

	const want = "the queue exists with other arguments than TALLY_OSC_QUEUE_TYPE=quorum declares"
	waitFor(t, "the session error names the variable and its value", func() bool {
		return strings.Contains(logs.String(), want)
	})
	staysDisconnected(t, consumer, "while the queue carries the broker's own delivery limit")
}

// TestConsumerPausesAtTheBufferBoundAndLosesNothing publishes more than the
// outbox may hold. What the bound buys is that the surplus waits on the bus:
// consumption stops at the bound and resumes once the buffer has drained, and
// every notification is stored exactly once across the two.
func TestConsumerPausesAtTheBufferBoundAndLosesNothing(t *testing.T) {
	url := startBroker(t)
	publisher := openChannel(t, url)
	declareExchanges(t, publisher, "nova")

	const bound = 2
	box := newOutbox(t)
	consumer, _, _ := startConsumer(t, testConfig(url, []string{"nova"}, bound), box)
	waitFor(t, "the consumer is connected", consumer.Connected)

	want := make([]string, 0, 5)
	for i := range 5 {
		messageID := fmt.Sprintf("11111111-2222-4333-8444-00000000000%d", i)
		publish(t, publisher, "nova", instanceNotification(t, messageID))
		want = append(want, messageID)
	}
	slices.Sort(want)

	waitFor(t, "the outbox reaches its bound", func() bool { return box.Depth() >= bound })
	// Consumption stops there: the depth holds at the bound for as long as the
	// buffer is full, however many notifications are still waiting on the bus.
	time.Sleep(10 * testPausePoll)
	if depth := box.Depth(); depth > bound {
		t.Fatalf("Depth() = %d, want it to stop at the bound %d", depth, bound)
	}

	// Draining is the sender's job; here it is what lets the consumer resume.
	taken := map[string]int{}
	waitFor(t, "every published notification is buffered", func() bool {
		drain(t, box, taken)
		return len(taken) == len(want)
	})

	got := make([]string, 0, len(taken))
	for id, count := range taken {
		got = append(got, id)
		if count != 1 {
			t.Errorf("event id %s was buffered %d times, want once", id, count)
		}
	}
	slices.Sort(got)
	if !slices.Equal(got, want) {
		t.Errorf("buffered event ids = %v, want %v", got, want)
	}
}

// TestDumpPrintsNotificationsWithoutTakingThemFromTheConsumer runs the dump
// alongside a collector on the same broker. A topic exchange copies each message
// to every bound queue, so the dump reads a copy and the collector's durable
// queue keeps its own.
func TestDumpPrintsNotificationsWithoutTakingThemFromTheConsumer(t *testing.T) {
	url := startBroker(t)
	publisher := openChannel(t, url)
	declareExchanges(t, publisher, "nova")

	box := newOutbox(t)
	cfg := testConfig(url, []string{"nova"}, testBufferMax)
	consumer, _, _ := startConsumer(t, cfg, box)
	out := startDump(t, cfg)
	waitFor(t, "the consumer is connected", consumer.Connected)

	// The notification is published until the dump prints it, because nothing
	// outside the dump can tell when its queue is bound. The collector buffers a
	// copy of each of them, which is why the assertion below is that it stored
	// this event and not how often.
	body, messageID := fixture(t, "compute-instance-create-end")
	publishUntil(t, publisher, "nova", body, "the dump prints the notification", func() bool {
		return dumpLineWith(t, out.String(), "message_id", messageID) != nil
	})

	line := dumpLineWith(t, out.String(), "message_id", messageID)
	for _, member := range []struct{ name, want string }{
		{name: "exchange", want: "nova"},
		{name: "routing_key", want: testTopic},
		{name: "event_type", want: "compute.instance.create.end"},
	} {
		if got := line[member.name]; got != member.want {
			t.Errorf("the dumped line's %s = %v, want %q", member.name, got, member.want)
		}
	}
	if _, ok := line["payload"].(map[string]any); !ok {
		t.Errorf("the dumped line's payload = %v, want the notification's payload", line["payload"])
	}

	waitFor(t, "the collector buffered its own copy", func() bool {
		return slices.Contains(storedEventIDs(t, box), messageID)
	})

	// A payload carries more than the mapping reads. Nova's scheduler
	// notifications hold the request context inside it, Keystone token included,
	// and the dump prints the payload with that member redacted. The collector
	// beside it counts its copy as skipped, because the mapping table carries no
	// entry for the type.
	publishUntil(t, publisher, "nova", wrap(t, schedulerDocument), "the dump prints the scheduler notification", func() bool {
		return dumpLineWith(t, out.String(), "message_id", schedulerMessageID) != nil
	})
	scheduler := dumpLineWith(t, out.String(), "message_id", schedulerMessageID)
	if got := memberAt(scheduler, append(schedulerRequestContext, "auth_token")...); got != "[redacted]" {
		t.Errorf("the dumped line's auth_token = %v, want [redacted]", got)
	}
	if got := memberAt(scheduler, append(schedulerRequestContext, "user")...); got != "u1" {
		t.Errorf("the dumped line's user = %v, want it kept as u1", got)
	}
	if strings.Contains(out.String(), keystoneToken) {
		t.Error("the dump printed the Keystone token the payload carried")
	}

	// A body the parser refuses is printed as a preview. It is what an operator
	// verifying an unknown deployment most needs to see, and the collector
	// acknowledges it rather than requeueing it, so it costs the queue nothing.
	//
	// The preview carries no value of a member secretMember names. The dump's
	// output is a file an operator keeps, and _context_auth_token is the Keystone
	// token of the request that produced the message, valid for hours. Neither
	// the event type nor the payload shape, which is what the dump exists to
	// show, needs it.
	garbage := `{"event_type": "compute.instance.create.end", "_context_auth_token": "` + keystoneToken +
		`", "_context_password": "hunter2", "filler": "` + strings.Repeat("z", previewMax) + `"}`
	redacted := strings.NewReplacer(
		`"`+keystoneToken+`"`, `"[redacted]"`, `"hunter2"`, `"[redacted]"`).Replace(garbage)
	// And what is left of it is cut off after previewMax, because the shape of a
	// message shows in its beginning.
	printed := redacted[:previewMax]
	publishUntil(t, publisher, "nova", []byte(garbage), "the dump prints the unusable body", func() bool {
		return dumpLineWith(t, out.String(), "unparseable", printed) != nil
	})
	if strings.Contains(out.String(), keystoneToken) {
		t.Error("the dump printed the Keystone token the request context carried")
	}
}

// TestConsumerAndDumpRunUnderTheDocumentedPermissions runs both modes under the
// account the how-to has an operator create. It is the fresh cloud again: nova
// and cinder publish, and glance is in the account's read pattern and not on
// the broker yet. Everything the collector does on the broker has to fit the
// three patterns and the topic permission, and what the topic permission exists
// to refuse has to be refused.
func TestConsumerAndDumpRunUnderTheDocumentedPermissions(t *testing.T) {
	// The constants are a copy of the page, so the page is held to them: an edit
	// to its commands that this test does not follow fails here.
	page, err := os.ReadFile("../../../docs/how-to/openstack/connect-the-collector.md")
	if err != nil {
		t.Fatalf("reading the how-to: %v", err)
	}
	for _, want := range []string{
		"rabbitmqctl add_user " + accountUser + " ",
		"'" + accountConfigure + "' \\\n     '" + accountWrite + "' \\\n",
		"'" + accountTopicWrite + "' '" + accountTopicRead + "'",
	} {
		if !strings.Contains(string(page), want) {
			t.Errorf("the how-to does not carry %q, so this test runs under another account than the page creates", want)
		}
	}

	container, url := startBrokerContainer(t, brokerImage)
	publisher := openChannel(t, url)
	declareExchanges(t, publisher, "nova", "openstack")

	rabbitmqctl(t, container, "add_user", accountUser, accountPassword)
	rabbitmqctl(t, container, "set_permissions", "-p", "/", accountUser,
		accountConfigure, accountWrite, accountRead)
	for _, exchange := range []string{"nova", "openstack"} {
		rabbitmqctl(t, container, "set_topic_permissions", "-p", "/", accountUser, exchange,
			accountTopicWrite, accountTopicRead)
	}
	accountURL := strings.Replace(url, "guest:guest@", accountUser+":"+accountPassword+"@", 1)

	cfg := testConfig(accountURL, []string{"nova", "openstack", "glance"}, testBufferMax)
	box := newOutbox(t)
	logger, logs := recordingLogger(t)
	consumer, _, stop := startConsumerWithLogger(t, cfg, box, logger)
	waitFor(t, "the consumer connects as the documented account", consumer.Connected)

	// The probe of glance has to come back as a 404 and not as a 403, or the
	// session would have failed instead of skipping the exchange.
	const skipped = "exchanges are missing on the broker"
	if !slices.ContainsFunc(strings.Split(logs.String(), "\n"), func(line string) bool {
		return strings.Contains(line, skipped) && strings.Contains(line, "glance")
	}) {
		t.Errorf("the log holds no line with %q that names glance", skipped)
	}

	novaBody, novaID := fixture(t, "compute-instance-create-end")
	publish(t, publisher, "nova", novaBody)
	waitFor(t, "the nova notification is buffered", func() bool {
		return slices.Contains(storedEventIDs(t, box), novaID)
	})

	// The dump declares a server-named queue, which is the amq.gen- alternative
	// of the patterns.
	out := startDump(t, cfg)
	volumeBody, volumeID := fixture(t, "volume-create-end")
	publishUntil(t, publisher, "openstack", volumeBody, "the dump prints the volume notification",
		func() bool { return dumpLineWith(t, out.String(), "message_id", volumeID) != nil })
	if got := dumpLineWith(t, out.String(), "message_id", volumeID)["exchange"]; got != "openstack" {
		t.Errorf("the dumped line's exchange = %v, want %q", got, "openstack")
	}

	// Read permission on a topic exchange allows a binding under any routing key,
	// and the service exchanges carry RPC as well. The topic permission is what
	// keeps the account to the notification topic.
	err = openChannel(t, accountURL).QueueBind(queueName, "#", "nova", false, nil)
	var refused *amqp091.Error
	if !errors.As(err, &refused) || refused.Code != amqp091.AccessRefused {
		t.Fatalf("binding %s to # on nova as %s returned %v, want a 403", queueName, accountUser, err)
	}

	// The classic declare has to fit the same account. A queue keeps its type, so
	// the quorum one goes first, as the how-to has an operator do it.
	stop()
	if _, err := publisher.QueueDelete(queueName, false, false, false); err != nil {
		t.Fatalf("deleting the queue %s: %v", queueName, err)
	}
	classic := cfg
	classic.QueueType = queueTypeClassic
	unreplicated, _, _ := startConsumer(t, classic, box)
	waitFor(t, "the consumer declares the queue without a type as the documented account", unreplicated.Connected)
}

// projectNotification is a keystone project notification of eventType. An empty
// resourceInfo leaves the member out, which is a notification that names no
// project.
func projectNotification(t *testing.T, messageID, eventType, resourceInfo string) []byte {
	t.Helper()

	payload := `{"typeURI": "http://schemas.dmtf.org/cloud/audit/1.0/event", "outcome": "success"}`
	if resourceInfo != "" {
		payload = fmt.Sprintf(`{"typeURI": "http://schemas.dmtf.org/cloud/audit/1.0/event", `+
			`"outcome": "success", "resource_info": %q}`, resourceInfo)
	}
	return wrap(t, fmt.Sprintf(`{
		"message_id": %q,
		"event_type": %q,
		"timestamp": "2026-03-01 12:00:00.000000",
		"payload": %s
	}`, messageID, eventType, payload))
}

// refreshServer is a Reporting API that records the project every refresh
// request names and answers with the status the test sets, 200 unless told
// otherwise.
type refreshServer struct {
	*httptest.Server
	status atomic.Int32

	mu       sync.Mutex
	projects []string
}

func newRefreshServer(t *testing.T) *refreshServer {
	t.Helper()

	s := &refreshServer{}
	s.status.Store(http.StatusOK)
	s.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			ExternalID string `json:"external_id"`
		}
		if r.URL.Path == projectRefreshPath && json.NewDecoder(r.Body).Decode(&body) == nil {
			s.mu.Lock()
			s.projects = append(s.projects, body.ExternalID)
			s.mu.Unlock()
		}
		w.WriteHeader(int(s.status.Load()))
	}))
	t.Cleanup(s.Close)
	return s
}

// asked is every project the server was asked to refresh, in order.
func (s *refreshServer) asked() []string {
	s.mu.Lock()
	defer s.mu.Unlock()

	return slices.Clone(s.projects)
}

func TestConsumerPassesProjectNotificationsOn(t *testing.T) {
	url := startBroker(t)
	publisher := openChannel(t, url)
	declareExchanges(t, publisher, "nova", "keystone")
	server := newRefreshServer(t)

	refreshingConfig := func(on bool) Config {
		cfg := testConfig(url, []string{"nova", "keystone"}, testBufferMax)
		cfg.ReportingURL = server.URL
		cfg.Token = testToken
		cfg.RefreshProjects = on
		return cfg
	}

	t.Run("passes a created or updated project on and acknowledges it", func(t *testing.T) {
		box := newOutbox(t)
		consumer, m, stop := startConsumer(t, refreshingConfig(true), box)
		waitFor(t, "the consumer is connected", consumer.Connected)

		publish(t, publisher, "keystone", projectNotification(t,
			"21111111-2222-4333-8444-555555555551", "identity.project.created", "p-1"))
		waitFor(t, "the refresh of p-1 is asked for", func() bool { return len(server.asked()) == 1 })

		// One channel, so the broker delivers these in the order they are
		// published, and the instance at the end says the four before it were
		// handled.
		server.status.Store(http.StatusInternalServerError)
		publish(t, publisher, "keystone", projectNotification(t,
			"21111111-2222-4333-8444-555555555552", "identity.project.deleted", "p-2"))
		publish(t, publisher, "keystone", projectNotification(t,
			"21111111-2222-4333-8444-555555555553", "identity.project.updated", ""))
		publish(t, publisher, "keystone", projectNotification(t,
			"21111111-2222-4333-8444-555555555554", "identity.project.updated", "p-3"))
		publish(t, publisher, "nova", instanceNotification(t, "21111111-2222-4333-8444-555555555555"))
		waitFor(t, "the instance is buffered", func() bool { return box.Depth() == 1 })

		if got, want := server.asked(), []string{"p-1", "p-3"}; !slices.Equal(got, want) {
			t.Errorf("the refreshes asked for = %v, want %v", got, want)
		}
		for eventType, want := range map[string]float64{
			"identity.project.created": 0,
			"identity.project.deleted": 1,
			"identity.project.updated": 1,
		} {
			if got := consumedTotal(m.skipped, eventType); got != want {
				t.Errorf("tally_collector_skipped_total{event_type=%q} = %v, want %v", eventType, got, want)
			}
			if got := consumedTotal(m.consumed, eventType); got != 0 {
				t.Errorf("tally_collector_consumed_total{event_type=%q} = %v, want 0", eventType, got)
			}
		}
		for outcome, want := range map[string]float64{refreshOutcomeRefreshed: 1, refreshOutcomeFailed: 1} {
			if got := refreshes(m, outcome); got != want {
				t.Errorf("tally_collector_project_refreshes_total{outcome=%q} = %v, want %v", outcome, got, want)
			}
		}

		// The refresh the server answered 500 is acknowledged all the same: the
		// next sync registers what it missed.
		stop()
		waitFor(t, "the queue is drained", func() bool { return readyMessages(t, publisher) == 0 })
	})

	t.Run("skips them while the switch is off", func(t *testing.T) {
		server.status.Store(http.StatusOK)
		before := len(server.asked())
		box := newOutbox(t)
		consumer, m, stop := startConsumer(t, refreshingConfig(false), box)
		waitFor(t, "the consumer is connected", consumer.Connected)

		publish(t, publisher, "keystone", projectNotification(t,
			"31111111-2222-4333-8444-555555555551", "identity.project.created", "p-9"))
		publish(t, publisher, "nova", instanceNotification(t, "31111111-2222-4333-8444-555555555552"))
		waitFor(t, "the instance is buffered", func() bool { return box.Depth() == 1 })

		if got := consumedTotal(m.skipped, "identity.project.created"); got != 1 {
			t.Errorf("tally_collector_skipped_total{event_type=%q} = %v, want 1", "identity.project.created", got)
		}
		if got := server.asked()[before:]; len(got) != 0 {
			t.Errorf("the refreshes asked for = %v, want none", got)
		}

		stop()
		waitFor(t, "the queue is drained", func() bool { return readyMessages(t, publisher) == 0 })
	})
}
