package jobs

import (
	"context"
	"errors"
	"fmt"
	"net"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/nats-io/nats-server/v2/server"
	"github.com/nats-io/nats.go"
	"github.com/nats-io/nats.go/jetstream"

	"github.com/appsome/ix/runtime/natsx"
	"github.com/appsome/ix/runtime/natsx/natstest"
)

// kill cuts a server off from NATS, as if its process died.
func kill(s *Server) { s.inner.(*jetStreamServer).conn.Close() }

func TestJetStream_DelayedTaskIsNeverEarly(t *testing.T) {
	t.Parallel()
	b := natsBackend(t)
	defer b.Close()
	ran := make(chan time.Duration, 10)
	s := b.server(t, nil)
	s.Handle("at", func(_ context.Context, task *Task) error {
		at, err := time.Parse(time.RFC3339Nano, string(task.Payload()))
		ran <- time.Since(at)
		return err
	})
	start(t, s)
	for _, delay := range []time.Duration{-time.Hour, 0, 300 * time.Millisecond, 1700 * time.Millisecond} {
		at := time.Now().Add(delay)
		enqueue(t, b.Client, "at", at.Format(time.RFC3339Nano), ProcessAt(at))
	}
	for range 4 {
		if late := receive(t, "a task", ran); late < 0 || late > 3*time.Second && late < time.Hour {
			t.Errorf("ran %v after its time", late)
		}
	}
}

func TestJetStream_RetriesUntilItWorks(t *testing.T) {
	t.Parallel()
	b := natsBackend(t, func(cfg *JetStreamConfig) {
		cfg.retryDelay = func(retried int) time.Duration { return time.Duration(retried) * time.Millisecond }
	})
	defer b.Close()
	var runs atomic.Int32
	done := make(chan string, 1)
	s := b.server(t, nil)
	s.Handle("flaky", func(_ context.Context, task *Task) error {
		if runs.Add(1) < 3 {
			return errors.New("not yet")
		}
		done <- string(task.Payload())
		return nil
	})
	start(t, s)
	enqueue(t, b.Client, "flaky", "body", MaxRetry(2))
	if got := receive(t, "the third run", done); got != "body" {
		t.Errorf("payload %q", got)
	}
	eventually(t, "nothing is left", func() bool { return b.counts(t, "default") == "" })
}

func TestJetStream_UniqueTaskCanComeAgain(t *testing.T) {
	t.Parallel()
	b := natsBackend(t)
	defer b.Close()
	s := b.server(t, nil)
	s.Handle("sync", func(_ context.Context, task *Task) error {
		if string(task.Payload()) == "bad" {
			return SkipRetry
		}
		return nil
	})
	start(t, s)
	for payload, state := range map[string]State{"bad": StateArchived, "good": StateCompleted} {
		id := ""
		for range 2 {
			id = enqueue(t, b.Client, "sync", payload, Unique(time.Hour), Retention(time.Hour)).ID()
			eventually(t, "nothing is live", func() bool {
				queues := must(b.Queues())(t)
				return queues[0].Size == queues[0].Archived+queues[0].Completed && queues[0].Size > 0
			})
		}
		if tasks := must(b.ListTasks("default", state, 1, 50))(t); len(tasks) != 1 || tasks[0].ID != id {
			t.Errorf("%s: want only the last one: %+v", state, tasks)
		}
	}
}

func TestJetStream_LongTaskKeepsItsWorker(t *testing.T) {
	t.Parallel()
	b := natsBackend(t, func(cfg *JetStreamConfig) { cfg.ackWait = 600 * time.Millisecond })
	defer b.Close()
	var runs atomic.Int32
	s := b.server(t, nil)
	s.Handle("long", func(context.Context, *Task) error {
		runs.Add(1)
		time.Sleep(3 * time.Second)
		return nil
	})
	start(t, s)
	enqueue(t, b.Client, "long", "")
	eventually(t, "it is done", func() bool { return runs.Load() > 0 && b.counts(t, "default") == "" })
	if n := runs.Load(); n != 1 {
		t.Errorf("%d runs", n)
	}
}

func TestJetStream_WorkerDies(t *testing.T) {
	t.Parallel()
	b := natsBackend(t, func(cfg *JetStreamConfig) { cfg.ackWait, cfg.shutdownTimeout = 600*time.Millisecond, time.Second })
	defer b.Close()
	hang := func(started chan string) HandlerFunc {
		return func(ctx context.Context, task *Task) error {
			started <- task.Type()
			<-ctx.Done()
			return ctx.Err()
		}
	}
	first := make(chan string, 2)
	dies := b.server(t, nil)
	dies.Handle("once", hang(first))
	dies.Handle("never", hang(first))
	start(t, dies)
	once := enqueue(t, b.Client, "once", "", MaxRetry(1), Retention(time.Hour)).ID()
	never := enqueue(t, b.Client, "never", "", MaxRetry(0)).ID()
	receive(t, "a task", first)
	receive(t, "a task", first)
	kill(dies)

	second := b.server(t, nil)
	second.Handle("once", func(context.Context, *Task) error { return nil })
	second.Handle("never", func(context.Context, *Task) error { t.Error("ran twice, with no retry allowed"); return nil })
	start(t, second)
	if task := b.waitState(t, StateCompleted, "default", once); task.Retried != 1 {
		t.Errorf("the lost run does not count: %+v", task)
	}
	if task := b.waitState(t, StateArchived, "default", never); !strings.Contains(task.LastErr, "worker died") || task.Retried != 0 {
		t.Errorf("%+v", task)
	}
}

func TestJetStream_ShutdownGivesRunningTasksBack(t *testing.T) {
	t.Parallel()
	b := natsBackend(t, func(cfg *JetStreamConfig) { cfg.shutdownTimeout = time.Second })
	defer b.Close()
	started := make(chan bool, 2)
	s := b.server(t, nil)
	s.Handle("short", func(ctx context.Context, _ *Task) error {
		started <- true
		time.Sleep(500 * time.Millisecond)
		return ctx.Err()
	})
	s.Handle("long", func(ctx context.Context, _ *Task) error {
		started <- true
		<-ctx.Done()
		return nil
	})
	stop := start(t, s)
	short := enqueue(t, b.Client, "short", "", MaxRetry(0), Retention(time.Hour)).ID()
	long := enqueue(t, b.Client, "long", "body", MaxRetry(0)).ID()
	receive(t, "a task", started)
	receive(t, "a task", started)
	stop()

	b.waitState(t, StateCompleted, "default", short)
	if task := b.waitState(t, StatePending, "default", long); task.Retried != 0 || string(task.Payload) != "body" {
		t.Errorf("%+v", task)
	}
	// At once, not when NATS gives up on the first server.
	got := make(chan bool, 1)
	next := b.server(t, nil)
	next.Handle("long", func(context.Context, *Task) error { got <- true; return nil })
	begin := time.Now()
	start(t, next)
	receive(t, "the task on the next server", got)
	if d := time.Since(begin); d > 5*time.Second {
		t.Errorf("after %v", d)
	}
}

func TestJetStream_ConcurrencyIsShared(t *testing.T) {
	t.Parallel()
	b := natsBackend(t, func(cfg *JetStreamConfig) { cfg.Concurrency = 4 })
	defer b.Close()
	var mu sync.Mutex
	now, most := map[string]int{}, map[string]int{}
	s := b.server(t, map[string]int{"fast": 3, "slow": 1})
	s.Handle("work", func(_ context.Context, task *Task) error {
		queue := string(task.Payload())
		mu.Lock()
		now[queue]++
		most[queue] = max(most[queue], now[queue])
		mu.Unlock()
		time.Sleep(100 * time.Millisecond)
		mu.Lock()
		now[queue]--
		mu.Unlock()
		return nil
	})
	for range 12 {
		enqueue(t, b.Client, "work", "fast", Queue("fast"))
		enqueue(t, b.Client, "work", "slow", Queue("slow"))
	}
	start(t, s)
	eventually(t, "all is done", func() bool { return b.counts(t, "fast") == "" && b.counts(t, "slow") == "" })
	mu.Lock()
	defer mu.Unlock()
	if most["fast"] != 3 || most["slow"] != 1 {
		t.Errorf("most at the same time: %v", most)
	}
}

func TestJetStream_SurvivesARestartOfNATS(t *testing.T) {
	for name, keeps := range map[string]bool{"with its storage": true, "without": false} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			storeDir := t.TempDir()
			first := natstest.RunServer(t, func(o *server.Options) { o.StoreDir = storeDir })
			cfg := JetStreamConfig{NATS: natsx.Config{URL: first.ClientURL()}, Prefix: "app.jobs"}
			client := must(NewJetStreamClient(t.Context(), cfg))(t)
			defer client.Close()
			s := must(NewJetStreamServer(t.Context(), cfg))(t)
			ran := make(chan string, 10)
			s.Handle("x", func(_ context.Context, task *Task) error { ran <- string(task.Payload()); return nil })
			start(t, s)
			enqueue(t, client, "x", "before")
			receive(t, "the task before", ran)
			enqueue(t, client, "x", "delayed", Delay(2*time.Second))

			port := first.Addr().(*net.TCPAddr).Port
			first.Shutdown()
			first.WaitForShutdown()
			natstest.RunServer(t, func(o *server.Options) {
				o.Port = port
				if keeps {
					o.StoreDir = storeDir
				}
			})
			eventually(t, "NATS takes tasks again", func() bool {
				_, err := client.Enqueue(t.Context(), NewTask("x", []byte("after")))
				return err == nil
			})
			got := receive(t, "a task", ran)
			if keeps {
				got += " " + receive(t, "a task", ran)
			}
			if got != "after" && (!keeps || got != "after delayed" && got != "delayed after") {
				t.Errorf("got %s", got)
			}
		})
	}
}

func TestJetStream_PrefixesStayApart(t *testing.T) {
	t.Parallel()
	dot := natsBackend(t, func(cfg *JetStreamConfig) { cfg.Prefix = "a.b" })
	defer dot.Close()
	line := must(NewJetStreamClient(t.Context(), JetStreamConfig{
		NATS:   natsx.Config{URL: dot.Client.inner.(*taskStream).conn.ConnectedUrl()},
		Prefix: "a_b",
	}))(t)
	defer line.Close()
	enqueue(t, dot.Client, "x", "")
	enqueue(t, line, "x", "")
	if c := dot.counts(t, "default"); c != "size 1, pending 1" {
		t.Error(c)
	}
}

func TestJetStream_ManyIdleWorkers(t *testing.T) {
	t.Parallel()
	b := natsBackend(t)
	defer b.Close()
	s := b.server(t, nil)
	defer kill(s)
	consumer := s.inner.(*jetStreamServer).consumers["default"]
	var wg sync.WaitGroup
	for range 600 { // NATS allows 512 when nobody says otherwise
		wg.Go(func() {
			if _, err := consumer.Next(jetstream.FetchMaxWait(2 * time.Second)); !errors.Is(err, nats.ErrTimeout) {
				t.Error(err)
			}
		})
	}
	wg.Wait()
}

func TestJetStream_ArchiveKeepsTheNewest(t *testing.T) {
	t.Parallel()
	b := natsBackend(t)
	defer b.Close()
	stream := b.Client.inner.(*taskStream)
	for i := range archiveMax {
		if _, err := stream.js.PublishAsync(stream.subject(StateArchived, "default", fmt.Sprint(i)), nil, jetstream.WithStallWait(20*time.Second)); err != nil {
			t.Fatal(err)
		}
	}
	<-stream.js.PublishAsyncComplete()
	id := enqueue(t, b.Client, "x", "", Delay(time.Hour)).ID()
	enqueue(t, b.Client, "x", "", Queue("other"), Delay(time.Hour))
	if err := b.ArchiveTask("default", id); err != nil {
		t.Fatal(err)
	}
	if c := b.counts(t, "default") + "; " + b.counts(t, "other"); c != "size 10000, archived 10000; size 1, scheduled 1" {
		t.Error(c)
	}
	if first := must(b.ListTasks("default", StateArchived, 1, 1))(t); first[0].ID != "1" {
		t.Errorf("the oldest is still there: %+v", first[0])
	}
}

// The largest task that is accepted has room for all that is added when it fails.
func TestJetStream_LargestTaskFails(t *testing.T) {
	t.Parallel()
	b := natsBackend(t, func(cfg *JetStreamConfig) {
		cfg.retryDelay = func(int) time.Duration { return time.Millisecond }
	})
	defer b.Close()
	s := b.server(t, nil)
	s.Handle("big", func(context.Context, *Task) error { return errors.New("why" + strings.Repeat("\x00", 2000)) })
	start(t, s)

	stream := b.Client.inner.(*taskStream)
	id := strings.Repeat("x", natsx.MaxSubject-len(stream.subject(StateScheduled, "default", "")))
	payload := make([]byte, stream.conn.MaxPayload()-headroom)
	if _, err := b.Client.Enqueue(t.Context(), NewTask("big", payload), TaskID(id), MaxRetry(1)); err != nil {
		t.Fatal(err)
	}
	if task := b.waitState(t, StateArchived, "default", id); !strings.HasPrefix(task.LastErr, "why") {
		t.Errorf("the archive does not say why: %.80q", task.LastErr)
	}
	if _, err := b.Client.Enqueue(t.Context(), NewTask("big", append(payload, 0))); err == nil || !strings.Contains(err.Error(), "payload") {
		t.Errorf("one byte more: %v", err)
	}
	if _, err := b.Client.Enqueue(t.Context(), NewTask("big", nil), TaskID(id+"x")); err == nil {
		t.Error("an id with one character more is accepted")
	}
}

func TestJetStreamInspector_ActiveAndPending(t *testing.T) {
	t.Parallel()
	b := natsBackend(t, func(cfg *JetStreamConfig) { cfg.Concurrency = 1 })
	defer b.Close()
	started, finish := make(chan string), make(chan bool)
	s := b.server(t, nil)
	s.Handle("x", func(_ context.Context, task *Task) error {
		started <- string(task.Payload())
		<-finish
		return nil
	})
	for _, id := range []string{"a", "b", "c"} {
		enqueue(t, b.Client, "x", id, TaskID(id))
	}
	start(t, s)
	receive(t, "the first task", started)
	for state, want := range map[State]string{StateActive: "a", StatePending: "bc"} {
		ids := ""
		for _, task := range must(b.ListTasks("default", state, 1, 50))(t) {
			ids += task.ID
		}
		if ids != want {
			t.Errorf("%s: %s", state, ids)
		}
	}
	if err := b.DeleteTask("default", "b"); err != nil { // waits behind the active one
		t.Error(err)
	}
	finish <- true
	if got := receive(t, "the next task", started); got != "c" {
		t.Errorf("%s runs after a, and b is deleted", got)
	}
	finish <- true
}

// late is a stream in which the time of a task comes just before it is deleted.
type late struct{ jetstream.Stream }

func (l late) DeleteMsg(ctx context.Context, seq uint64) error {
	_ = l.Stream.DeleteMsg(ctx, seq)
	return l.Stream.DeleteMsg(ctx, seq)
}

func TestJetStreamInspector_TaskBecomesDue(t *testing.T) {
	t.Parallel()
	b := natsBackend(t)
	defer b.Close()
	stream := *b.Client.inner.(*taskStream)
	stream.stream = late{stream.stream}
	i := jetStreamInspector{&stream}
	id := func() string { return enqueue(t, b.Client, "x", "", Delay(time.Hour)).ID() }
	if err := i.RunTask("default", id()); err != nil {
		t.Errorf("it runs, as asked: %v", err)
	}
	if err := i.DeleteTask("default", id()); err == nil {
		t.Error("it runs, and the operator believes that it is deleted")
	}
	if err := i.ArchiveTask("default", id()); err == nil {
		t.Error("it runs, and the operator believes that it is archived")
	}
}

func TestJetStreamScheduler_ReplicasFireOnce(t *testing.T) {
	t.Parallel()
	b := natsBackend(t)
	defer b.Close()
	cfg := JetStreamConfig{NATS: natsx.Config{URL: b.Client.inner.(*taskStream).conn.ConnectedUrl()}, Prefix: "app.jobs"}
	var ids []string
	for replica := range 3 {
		if replica == 2 {
			time.Sleep(time.Second) // starts at an odd second, and the others at an even one
		}
		s := must(NewJetStreamScheduler(t.Context(), cfg))(t)
		task := NewTask("tick", []byte("body"))
		id := must(s.Register("@every 2s", task, Queue("cron"), MaxRetry(3)))(t)
		never := must(s.Register("0 0 30 2 *", task))(t)
		stuck := must(s.Register("@every 2s", task, Queue("stuck"), Unique(time.Hour)))(t)
		if _, err := s.Register("every day", task); err == nil {
			t.Error("not a schedule, and accepted")
		}
		ids = append(ids, id)
		if id == never || id == stuck || id != ids[0] {
			t.Errorf("ids: %v, and %s and %s for other entries", ids, never, stuck)
		}
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		var wg sync.WaitGroup
		if err := s.Start(ctx, &wg); err != nil {
			t.Fatal(err)
		}
		defer func() { cancel(); wg.Wait() }()
	}
	begin := time.Now()
	before := len(must(b.ListTasks("cron", StatePending, 1, 50))(t))
	time.Sleep(4200 * time.Millisecond)
	queued := must(b.ListTasks("cron", StatePending, 1, 50))(t)
	took := time.Since(begin)
	if n := len(queued) - before; n < 2 || n > int(took/(2*time.Second))+1 {
		t.Errorf("%d tasks in %v", n, took)
	}
	if len(queued) > 0 && (queued[0].Type != "tick" || string(queued[0].Payload) != "body" || queued[0].MaxRetry != 3) {
		t.Errorf("%+v", queued[0])
	}
	if c := b.counts(t, "stuck"); c != "size 1, pending 1" {
		t.Errorf("a unique entry whose task is not done: %s", c)
	}
	if c := b.counts(t, "default"); c != "no such queue" {
		t.Errorf("30 February came: %s", c)
	}
}

// refusing is a NATS that refuses the first messages.
type refusing struct {
	jetstream.JetStream
	left int
}

func (r *refusing) PublishMsg(ctx context.Context, msg *nats.Msg, opts ...jetstream.PublishOpt) (*jetstream.PubAck, error) {
	if r.left--; r.left >= 0 {
		return nil, &jetstream.APIError{ErrorCode: 10158, Description: "duplicate message id is in process"}
	}
	return r.JetStream.PublishMsg(ctx, msg, opts...)
}

func TestJetStreamScheduler_TriesAgain(t *testing.T) {
	t.Parallel()
	b := natsBackend(t)
	defer b.Close()
	stream := *b.Client.inner.(*taskStream)
	stream.js = &refusing{stream.js, 1}
	s := &jetStreamScheduler{background: newBackground(&stream, JetStreamConfig{})}
	for range 2 {
		if err := s.fire("entry", time.Now().Truncate(time.Hour), NewTask("tick", nil).inner, nil); err != nil {
			t.Error(err)
		}
	}
	if c := b.counts(t, "default"); c != "size 1, pending 1" {
		t.Errorf("one tick: %s", c)
	}

	// The task of the last tick still waits: that is no reason to try for a minute.
	unique := asynqOpts([]Option{Unique(time.Hour), Queue("unique")})
	begin := time.Now()
	for tick := range 2 {
		if err := s.fire("entry", time.Unix(int64(tick), 0), NewTask("tick", nil).inner, unique); err != nil {
			t.Error(err)
		}
	}
	if took := time.Since(begin); took > 900*time.Millisecond {
		t.Errorf("after %v", took)
	}
}

func TestJetStream_BadConfig(t *testing.T) {
	t.Parallel()
	url := natstest.RunServer(t).ClientURL()
	noJetStream := natstest.RunServer(t, func(o *server.Options) { o.JetStream = false }).ClientURL()
	for name, cfg := range map[string]JetStreamConfig{
		"no prefix":    {NATS: natsx.Config{URL: url}},
		"a wildcard":   {NATS: natsx.Config{URL: url}, Prefix: "app.>"},
		"a star":       {NATS: natsx.Config{URL: url}, Prefix: "app.*"},
		"no JetStream": {NATS: natsx.Config{URL: noJetStream}, Prefix: "app.jobs"},
	} {
		if _, err := NewJetStreamServer(t.Context(), cfg); err == nil || !strings.HasPrefix(err.Error(), "jobs: ") {
			t.Errorf("%s: %v", name, err)
		}
	}
	// An operator has to learn which right is missing.
	limited := natstest.RunServer(t, func(o *server.Options) {
		o.Users = []*server.User{{Username: "app", Password: "test", Permissions: &server.Permissions{
			Publish: &server.SubjectPermission{Allow: []string{"app.jobs.>"}},
		}}}
	})
	ctx, cancel := context.WithTimeout(t.Context(), time.Second)
	defer cancel()
	_, err := NewJetStreamClient(ctx, JetStreamConfig{NATS: natsx.Config{URL: strings.Replace(limited.ClientURL(), "//", "//app:test@", 1)}, Prefix: "app.jobs"})
	if err == nil || !strings.Contains(err.Error(), "$JS.API") {
		t.Errorf("a user without the JetStream API: %v", err)
	}

	client := must(NewJetStreamClient(t.Context(), JetStreamConfig{NATS: natsx.Config{URL: url}, Prefix: "app.jobs"}))(t)
	defer client.Close()
	for name, opt := range map[string]Option{"id": TaskID(strings.Repeat("x", 3000)), "queue": Queue(strings.Repeat("x", 3000))} {
		if _, err := client.Enqueue(t.Context(), NewTask("x", nil), opt); err == nil {
			t.Errorf("a %s that is too long is accepted", name)
		}
	}
	if _, err := client.Enqueue(t.Context(), NewTask("x", make([]byte, 2<<20))); err == nil {
		t.Error("a payload that is too large is accepted")
	}
	enqueue(t, client, "x", "the connection is fine")
}
