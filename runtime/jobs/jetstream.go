package jobs

import (
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"
	"github.com/hibiken/asynq"
	"github.com/nats-io/nats.go"
	"github.com/nats-io/nats.go/jetstream"

	"github.com/appsome/ix/runtime/natsx"
)

// JetStreamConfig says where the tasks are. The client, the server, the scheduler
// and the inspector of a deployment take the same one, and each opens its own
// connection.
type JetStreamConfig struct {
	// NATS says how to reach the server, for example natsx.ConfigFromEnv(). It must
	// be version 2.12 or later, with JetStream.
	NATS natsx.Config
	// Prefix starts every subject, and names the stream: "app.jobs". Deployments that
	// share a NATS need different ones. Required.
	Prefix string
	// Replicas is how many servers of a NATS cluster keep every task. 0 uses 1.
	Replicas int
	// Concurrency caps the tasks a server runs at the same time. 0 uses 10.
	Concurrency int
	// Queues maps queue name to relative weight. nil means {"default": 1}. A queue
	// gets its share of Concurrency, at least 1, for itself: one full of slow tasks
	// does not hold up the others, and an empty one does not lend its share.
	Queues map[string]int

	// For tests; 0 uses the constants.
	ackWait, shutdownTimeout time.Duration
	retryDelay               func(retried int) time.Duration
}

const (
	defaultMaxRetry = 25                  // as Asynq
	archiveFor      = 90 * 24 * time.Hour // as Asynq
	archiveMax      = 10_000              // of a queue, as Asynq
	taskHeader      = "Ix-Task"
	// headroom is what a task can grow after it is accepted: headers with its error,
	// escaped, and its next subject.
	headroom = 16 << 10
)

// taskStream keeps every task of a deployment in one stream, as one message on
//
//	<prefix>.live.<pending, scheduled or retry>.<queue>.<id>
//	<prefix>.done.<archived or completed>.<queue>.<id>
//
// The workers of a queue consume its pending subjects. NATS itself publishes a
// scheduled or retried message on the pending subject at its time, and drops
// archived and completed ones when their time is over. A subject holds one message,
// so writing a task again in the same state replaces it.
type taskStream struct {
	cfg    JetStreamConfig
	conn   *nats.Conn
	js     jetstream.JetStream
	stream jetstream.Stream
	prefix string // with the dot
}

func openTaskStream(ctx context.Context, cfg JetStreamConfig) (*taskStream, error) {
	conn, err := natsx.Connect(ctx, cfg.NATS)
	if err != nil {
		return nil, fmt.Errorf("jobs: %w", err)
	}
	s := &taskStream{cfg: cfg, conn: conn, prefix: cfg.Prefix + "."}
	if s.js, err = jetstream.New(conn); err == nil {
		s.stream, err = s.create(ctx)
	}
	// An older server ignores the setting, and would keep a delayed task forever.
	if err == nil && !s.stream.CachedInfo().Config.AllowMsgSchedules {
		err = fmt.Errorf("NATS %s cannot delay messages, 2.12 or later is required", conn.ConnectedServerVersion())
	}
	if err != nil {
		// A right that the user lacks shows up here only; the request just gets no answer.
		err = errors.Join(err, conn.LastError())
		conn.Close()
		return nil, fmt.Errorf("jobs: stream for prefix %q: %w", cfg.Prefix, err)
	}
	return s, nil
}

// create makes the stream when it is missing.
func (s *taskStream) create(ctx context.Context) (jetstream.Stream, error) {
	return s.js.CreateOrUpdateStream(ctx, jetstream.StreamConfig{
		// A name has no dots. With _ instead, a.b would take the stream of a_b.
		Name:              strings.ReplaceAll(s.cfg.Prefix, ".", "%2E"),
		Subjects:          []string{s.prefix + "*.*.*.*"},
		Retention:         jetstream.WorkQueuePolicy,
		MaxMsgsPerSubject: 1,
		Replicas:          s.cfg.Replicas,
		AllowMsgSchedules: true,
		AllowMsgTTL:       true,
	})
}

// NewJetStreamClient connects, creates the stream when it is missing, and returns a
// Client that enqueues to it. It works like that of NewClient, except:
//
//   - Unique refuses a second task until the first has succeeded or is archived,
//     whatever its ttl. With TaskID the id alone decides.
//   - A task is at most as large as the server allows a message to be, 1 MB by
//     default, less 16 KB.
func NewJetStreamClient(ctx context.Context, cfg JetStreamConfig) (*Client, error) {
	s, err := openTaskStream(ctx, cfg)
	if err != nil {
		return nil, err
	}
	return &Client{inner: s}, nil
}

// Close sends what is on its way and closes the connection.
func (s *taskStream) Close() error {
	natsx.Close(s.conn)
	return nil
}

// background is what works on a stream until Shutdown.
type background struct {
	*taskStream
	running  sync.WaitGroup
	patience time.Duration

	// quit asks everything to end, and abort does not wait any longer.
	quit, abort       context.Context
	quitNow, abortNow context.CancelFunc
}

func newBackground(s *taskStream, cfg JetStreamConfig) *background {
	b := &background{taskStream: s, patience: cmp.Or(cfg.shutdownTimeout, 8*time.Second)} // as Asynq
	b.quit, b.quitNow = context.WithCancel(context.Background())
	b.abort, b.abortNow = context.WithCancel(context.Background())
	return b
}

// Shutdown lets what runs finish for a while, and then ends it.
func (b *background) Shutdown() {
	b.quitNow()
	defer time.AfterFunc(b.patience, b.abortNow).Stop()
	b.running.Wait()
	natsx.Close(b.conn)
}

// record travels in a header of the task's message, beside the payload.
type record struct {
	Type      string        `json:"type"`
	MaxRetry  int           `json:"maxRetry"`
	Timeout   time.Duration `json:"timeout,omitempty"`
	Deadline  time.Time     `json:"deadline,omitzero"`
	Retention time.Duration `json:"retention,omitempty"`
	ProcessAt time.Time     `json:"processAt,omitzero"`
	Retried   int           `json:"retried,omitempty"`
	LastErr   string        `json:"lastErr,omitempty"`
}

// readRecord returns an empty record for a message that no client wrote: a task
// without a type, which has no handler and ends in the archive.
func readRecord(header nats.Header) (t record) {
	_ = json.Unmarshal([]byte(header.Get(taskHeader)), &t)
	return t
}

func (s *taskStream) subject(state State, queue, id string) string {
	group := "live"
	if state == StateArchived || state == StateCompleted {
		group = "done"
	}
	return s.prefix + group + "." + string(state) + "." + natsx.Token(queue) + "." + natsx.Token(id)
}

// EnqueueContext takes Asynq's types, so that Client works with both.
func (s *taskStream) EnqueueContext(ctx context.Context, task *asynq.Task, opts ...asynq.Option) (*asynq.TaskInfo, error) {
	return s.enqueue(ctx, task, opts)
}

func (s *taskStream) enqueue(ctx context.Context, task *asynq.Task, opts []asynq.Option, publish ...jetstream.PublishOpt) (*asynq.TaskInfo, error) {
	t := record{Type: task.Type(), MaxRetry: defaultMaxRetry}
	queue, id := "default", ""
	named, unique := false, false
	for _, o := range opts {
		switch v := o.Value(); o.Type() {
		case asynq.QueueOpt:
			queue = v.(string)
		case asynq.MaxRetryOpt:
			t.MaxRetry = v.(int)
		case asynq.TimeoutOpt:
			t.Timeout = v.(time.Duration)
		case asynq.DeadlineOpt:
			t.Deadline = v.(time.Time)
		case asynq.ProcessInOpt:
			t.ProcessAt = time.Now().Add(v.(time.Duration))
		case asynq.ProcessAtOpt:
			t.ProcessAt = v.(time.Time)
		case asynq.RetentionOpt:
			t.Retention = v.(time.Duration)
		case asynq.TaskIDOpt:
			id, named = v.(string), true
		case asynq.UniqueOpt:
			unique = true
		}
	}
	if t.Type == "" {
		return nil, errors.New("the task has no type")
	}
	if most := s.conn.MaxPayload() - headroom; int64(len(task.Payload())) > most {
		return nil, fmt.Errorf("the payload has %d bytes, and NATS takes %d", len(task.Payload()), most)
	}
	// No other message may be on these subjects. As with Asynq, an id is taken until
	// its task is gone, and a unique task can come again when the last one failed.
	taken := ""
	switch {
	case named:
		taken = "*.*."
	case unique:
		taken = "live.*."
		id = digest(t.Type, string(task.Payload()))
	default:
		id = uuid.NewString()
	}
	// No state has a longer subject than scheduled.
	if queue == "" || id == "" || len(s.subject(StateScheduled, queue, id)) > natsx.MaxSubject {
		return nil, fmt.Errorf("queue %q or task id %q is empty or too long", queue, id)
	}
	if taken != "" {
		taken = s.prefix + taken + natsx.Token(queue) + "." + natsx.Token(id)
		publish = append(publish, jetstream.WithExpectLastSequenceForSubject(0, taken))
	}
	state := StatePending
	if t.ProcessAt.After(time.Now()) {
		state = StateScheduled
	}
	if err := s.put(ctx, state, queue, id, t, task.Payload(), publish...); err != nil {
		return nil, err
	}
	return &asynq.TaskInfo{ID: id, Queue: queue}, nil
}

// digest is a name for what the parts say. %q keeps them apart, and keeps bytes
// that are not text.
func digest(parts ...string) string {
	return fmt.Sprintf("%x", sha256.Sum256(fmt.Appendf(nil, "%q", parts)))[:32]
}

// put writes a task in a state, and returns when the stream has it.
func (s *taskStream) put(ctx context.Context, state State, queue, id string, t record, payload []byte, opts ...jetstream.PublishOpt) error {
	msg := nats.NewMsg(s.subject(state, queue, id))
	head, err := json.Marshal(t)
	if err != nil {
		return err
	}
	msg.Header.Set(taskHeader, string(head))
	msg.Data = payload

	switch state {
	case StateScheduled, StateRetry:
		// NATS knows whole seconds only. Round up: a task is never early.
		at := t.ProcessAt.Add(time.Second - 1).Truncate(time.Second)
		opts = append(opts, jetstream.WithScheduleAt(at), jetstream.WithScheduleTarget(s.subject(StatePending, queue, id)))
	case StateArchived:
		opts = append(opts, jetstream.WithMsgTTL(archiveFor))
	case StateCompleted:
		opts = append(opts, jetstream.WithMsgTTL(max(t.Retention, time.Second)))
	}
	_, err = s.js.PublishMsg(ctx, msg, opts...)
	var refused *jetstream.APIError
	if errors.As(err, &refused) && (refused.ErrorCode == jetstream.JSErrCodeStreamWrongLastSequence || refused.ErrorCode == jetstream.JSErrCodeStreamWrongLastSequenceConstant) {
		return ErrDuplicateTask
	}
	if err == nil && state == StateArchived {
		// The oldest make room. If this fails, the next archived task does it.
		_ = s.stream.Purge(ctx, jetstream.WithPurgeSubject(s.subject(state, queue, "")+">"), jetstream.WithPurgeKeep(archiveMax))
	}
	return err
}
