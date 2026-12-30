package jobs

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/alicebob/miniredis/v2"

	"github.com/appsome/ix/runtime/natsx"
	"github.com/appsome/ix/runtime/natsx/natstest"
)

// backend is one place for tasks, with a client and an inspector.
type backend struct {
	*Client
	*Inspector
	server func(t *testing.T, queues map[string]int) *Server
}

func (b backend) Close() error { return errors.Join(b.Client.Close(), b.Inspector.Close()) }

func redisBackend(t *testing.T) backend {
	cfg := RedisConfig{Addr: miniredis.RunT(t).Addr()}
	return backend{must(NewClient(cfg))(t), must(NewInspector(cfg))(t), func(t *testing.T, queues map[string]int) *Server {
		return must(NewServer(Config{Redis: cfg, Queues: queues}))(t)
	}}
}

func natsBackend(t *testing.T, changes ...func(*JetStreamConfig)) backend {
	cfg := JetStreamConfig{NATS: natsx.Config{URL: natstest.RunServer(t).ClientURL()}, Prefix: "app.jobs"}
	for _, change := range changes {
		change(&cfg)
	}
	ctx := t.Context()
	return backend{must(NewJetStreamClient(ctx, cfg))(t), must(NewJetStreamInspector(ctx, cfg))(t), func(t *testing.T, queues map[string]int) *Server {
		cfg := cfg
		cfg.Queues = queues
		return must(NewJetStreamServer(ctx, cfg))(t)
	}}
}

func must[T any](v T, err error) func(*testing.T) T {
	return func(t *testing.T) T {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
		return v
	}
}

// onBoth runs a test on Redis and on NATS: what it asserts is what a project can
// rely on when it changes from one to the other.
func onBoth(t *testing.T, test func(t *testing.T, b backend)) {
	t.Parallel()
	t.Run("redis", func(t *testing.T) { t.Parallel(); b := redisBackend(t); defer b.Close(); test(t, b) })
	t.Run("nats", func(t *testing.T) { t.Parallel(); b := natsBackend(t); defer b.Close(); test(t, b) })
}

// start runs a server until the end of the test, or until stop.
func start(t *testing.T, s *Server) (stop func()) {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	var wg sync.WaitGroup
	if err := s.Start(ctx, &wg); err != nil {
		t.Fatal(err)
	}
	stop = func() { cancel(); wg.Wait() }
	t.Cleanup(stop)
	return stop
}

func enqueue(t *testing.T, c *Client, taskType, payload string, opts ...Option) *TaskInfo {
	t.Helper()
	info, err := c.Enqueue(t.Context(), NewTask(taskType, []byte(payload)), opts...)
	if err != nil {
		t.Fatalf("enqueue %s: %v", taskType, err)
	}
	return info
}

func eventually(t *testing.T, what string, ok func() bool) {
	t.Helper()
	for end := time.Now().Add(20 * time.Second); !ok(); time.Sleep(20 * time.Millisecond) {
		if time.Now().After(end) {
			t.Fatalf("not after 20 seconds: %s", what)
		}
	}
}

func receive[T any](t *testing.T, what string, from <-chan T) T {
	t.Helper()
	select {
	case v := <-from:
		return v
	case <-time.After(20 * time.Second):
		t.Fatalf("not after 20 seconds: %s", what)
		panic("unreachable")
	}
}

// waitState waits until the task is in a state, and returns what the list says.
func (b backend) waitState(t *testing.T, state State, queue, id string) (task ListedTask) {
	t.Helper()
	eventually(t, fmt.Sprintf("task %s is %s", id, state), func() bool {
		tasks, _ := b.ListTasks(queue, state, 1, 50)
		for _, task = range tasks {
			if task.ID == id {
				return true
			}
		}
		return false
	})
	return task
}

// counts is what the dashboard shows of a queue, without the zeros.
func (b backend) counts(t *testing.T, queue string) string {
	t.Helper()
	queues, err := b.Queues()
	if err != nil {
		t.Fatal(err)
	}
	for _, q := range queues {
		if q.Queue == queue {
			q.Processed, q.Failed = 0, 0 // Redis only
			text, _ := json.Marshal(q)
			var all map[string]any
			_ = json.Unmarshal(text, &all)
			var out []string
			for _, name := range []string{"size", "active", "pending", "scheduled", "retry", "archived", "completed"} {
				if all[name] != 0.0 {
					out = append(out, fmt.Sprintf("%s %v", name, all[name]))
				}
			}
			return strings.Join(out, ", ")
		}
	}
	return "no such queue"
}

func TestTaskRunsOnceAndIsGone(t *testing.T) {
	onBoth(t, func(t *testing.T, b backend) {
		got := make(chan string, 10)
		s := b.server(t, map[string]int{"default": 1, "mail.out": 3, "off": 0})
		s.Handle("greet", func(_ context.Context, task *Task) error {
			got <- task.Type() + " " + string(task.Payload())
			return nil
		})
		enqueue(t, b.Client, "greet:now", "\x00\xff early") // before a server runs, for a handler of a prefix
		if c := b.counts(t, "default"); c != "size 1, pending 1" {
			t.Errorf("before: %s", c)
		}
		stop := start(t, s)
		if g := receive(t, "the first task", got); g != "greet:now \x00\xff early" {
			t.Errorf("got %q", g)
		}
		info := enqueue(t, b.Client, "greet", "late", Queue("mail.out"), TaskID("import:42.a b/ü"))
		if g := receive(t, "the second task", got); g != "greet late" {
			t.Errorf("got %q", g)
		}
		if info.Queue() != "mail.out" || info.ID() != "import:42.a b/ü" {
			t.Errorf("receipt says %q %q", info.Queue(), info.ID())
		}
		eventually(t, "both queues are empty", func() bool {
			return b.counts(t, "default") == "" && b.counts(t, "mail.out") == ""
		})

		enqueue(t, b.Client, "greet", "", Queue("off"))
		time.Sleep(300 * time.Millisecond)
		stop()
		if c := b.counts(t, "off"); c != "size 1, pending 1" || len(got) != 0 {
			t.Errorf("a queue of weight 0 has %s, and %d tasks ran", c, len(got))
		}
	})
}

func TestFailedTask(t *testing.T) {
	onBoth(t, func(t *testing.T, b backend) {
		fail := errors.New("no route")
		ran := make(chan string, 10)
		s := b.server(t, nil)
		s.Handle("fail", func(_ context.Context, task *Task) error {
			ran <- string(task.Payload())
			return fail
		})
		s.Handle("hopeless", func(context.Context, *Task) error { return fmt.Errorf("bad input: %w", SkipRetry) })
		s.Handle("panic", func(context.Context, *Task) error { panic("oh") })
		s.Handle("slow", func(ctx context.Context, _ *Task) error {
			<-ctx.Done()
			time.Sleep(time.Second) // does not listen
			return nil
		})
		s.Handle("late", func(context.Context, *Task) error {
			t.Error("a task ran after its deadline")
			return nil
		})
		start(t, s)

		for _, test := range []struct {
			taskType string
			opts     []Option
			state    State
			lastErr  string
			retried  int
		}{
			{"fail", []Option{MaxRetry(3)}, StateRetry, "no route", 1},
			{"fail", []Option{MaxRetry(0)}, StateArchived, "no route", 0},
			{"hopeless", nil, StateArchived, "bad input", 0},
			{"panic", []Option{MaxRetry(0)}, StateArchived, "oh", 0},
			{"slow", []Option{MaxRetry(0), Timeout(time.Second)}, StateArchived, "deadline exceeded", 0},
			{"late", []Option{MaxRetry(0), Deadline(time.Now().Add(-time.Second))}, StateArchived, "deadline exceeded", 0},
			{"unknown", nil, StateRetry, "handler not found", 1},
		} {
			info := enqueue(t, b.Client, test.taskType, "body", test.opts...)
			task := b.waitState(t, test.state, "default", info.ID())
			if !strings.Contains(task.LastErr, test.lastErr) || task.Retried != test.retried || task.Type != test.taskType || string(task.Payload) != "body" {
				t.Errorf("%s: %+v", test.taskType, task)
			}
			if test.state == StateRetry && (task.NextProcAt == nil || time.Until(*task.NextProcAt) < time.Second) {
				t.Errorf("%s: next at %v", test.taskType, task.NextProcAt)
			}
		}

		// An operator runs it again, and then gives up.
		for len(ran) > 0 {
			<-ran
		}
		id := enqueue(t, b.Client, "fail", "again", MaxRetry(1)).ID()
		b.waitState(t, StateRetry, "default", id)
		if err := b.RunTask("default", id); err != nil {
			t.Fatal(err)
		}
		if task := b.waitState(t, StateArchived, "default", id); len(ran) != 2 || task.Retried != 1 {
			t.Errorf("%d runs, %+v", len(ran), task)
		}
		if err := b.DeleteTask("default", id); err != nil {
			t.Fatal(err)
		}
		if err := b.RunTask("default", id); err == nil {
			t.Error("a deleted task can run")
		}
	})
}

func TestDuplicates(t *testing.T) {
	onBoth(t, func(t *testing.T, b backend) {
		refused := func(when string, task *Task, opts ...Option) {
			t.Helper()
			if _, err := b.Enqueue(t.Context(), task, opts...); !errors.Is(err, ErrDuplicateTask) {
				t.Errorf("%s: %v", when, err)
			}
		}
		// \xff and \xfe are both no text, and still two payloads.
		enqueue(t, b.Client, "sync", "\xff", Unique(time.Hour))
		enqueue(t, b.Client, "sync", "\xfe", Unique(time.Hour))
		enqueue(t, b.Client, "other", "\xff", Unique(time.Hour))
		enqueue(t, b.Client, "sync", "\xff", Unique(time.Hour), Queue("second"))
		enqueue(t, b.Client, "sync", "\xff")
		refused("the same payload waits", NewTask("sync", []byte("\xff")), Unique(time.Hour))

		enqueue(t, b.Client, "import", "", TaskID("import:42"), Delay(time.Hour))
		refused("scheduled", NewTask("import", nil), TaskID("import:42"))
		enqueue(t, b.Client, "later", "x", Unique(time.Hour), Queue("later"), Delay(time.Hour))
		refused("scheduled", NewTask("later", []byte("x")), Unique(time.Hour), Queue("later"))

		running, finish := make(chan bool), make(chan error)
		s := b.server(t, nil)
		wait := func(context.Context, *Task) error { running <- true; return <-finish }
		s.Handle("wait", wait)
		s.Handle("sync", func(context.Context, *Task) error { return nil })
		s.Handle("other", func(context.Context, *Task) error { return nil })
		start(t, s)
		enqueue(t, b.Client, "wait", "", TaskID("one"), MaxRetry(1))
		enqueue(t, b.Client, "wait", "", Unique(time.Hour), Retention(time.Hour))
		receive(t, "the first runs", running)
		receive(t, "the second runs", running)
		refused("running", NewTask("wait", nil), TaskID("one"))
		refused("running", NewTask("wait", []byte("")), Unique(time.Hour))
		if c := b.counts(t, "default"); c != "size 3, active 2, scheduled 1" {
			t.Errorf("while two run: %s", c)
		}
		if err := b.DeleteTask("default", "one"); err == nil {
			t.Error("a running task can be deleted")
		}
		if err := b.ArchiveTask("default", "one"); err == nil {
			t.Error("a running task can be archived")
		}
		finish <- nil
		finish <- nil
		eventually(t, "the id is free again", func() bool {
			_, err := b.Enqueue(t.Context(), NewTask("wait", nil), TaskID("one"), MaxRetry(0))
			return err == nil
		})
		receive(t, "it runs again", running)
		finish <- errors.New("no")
		b.waitState(t, StateArchived, "default", "one")
		refused("archived", NewTask("wait", nil), TaskID("one"))
	})
}

func TestScheduledAndKeptTasks(t *testing.T) {
	onBoth(t, func(t *testing.T, b backend) {
		at := time.Now().Add(time.Hour)
		id := enqueue(t, b.Client, "report", "x", ProcessAt(at), Retention(time.Hour), MaxRetry(7)).ID()
		task := b.waitState(t, StateScheduled, "default", id)
		if task.NextProcAt == nil || task.NextProcAt.Sub(at).Abs() > time.Second || task.MaxRetry != 7 {
			t.Errorf("scheduled: %+v", task)
		}
		if err := b.ArchiveTask("default", id); err != nil {
			t.Fatal(err)
		}
		if c := b.counts(t, "default"); c != "size 1, archived 1" {
			t.Errorf("archived: %s", c)
		}
		if err := b.RunTask("default", id); err != nil {
			t.Fatal(err)
		}
		if err := b.RunTask("default", id); err == nil {
			t.Error("a pending task can be sent again")
		}
		s := b.server(t, nil)
		s.Handle("report", func(context.Context, *Task) error { return nil })
		start(t, s)
		if task := b.waitState(t, StateCompleted, "default", id); task.Type != "report" || string(task.Payload) != "x" {
			t.Errorf("completed: %+v", task)
		}
		if c := b.counts(t, "default"); c != "size 1, completed 1" {
			t.Errorf("completed: %s", c)
		}
	})
}

func TestListTasks_Pages(t *testing.T) {
	onBoth(t, func(t *testing.T, b backend) {
		for i := range 5 {
			enqueue(t, b.Client, "n", "", TaskID(fmt.Sprint(i)), Delay(time.Duration(i+1)*time.Hour))
		}
		var pages []string
		for page := range 4 {
			tasks, err := b.ListTasks("default", StateScheduled, page+1, 2)
			if err != nil {
				t.Fatal(err)
			}
			ids := ""
			for _, task := range tasks {
				ids += task.ID
			}
			pages = append(pages, ids)
		}
		if got := strings.Join(pages, "|"); got != "01|23|4|" {
			t.Errorf("pages %s", got)
		}
		if _, err := b.ListTasks("default", "lost", 1, 2); err == nil {
			t.Error("there is a state called lost")
		}
	})
}

func TestEnqueue_Refuses(t *testing.T) {
	onBoth(t, func(t *testing.T, b backend) {
		for name, test := range map[string]struct {
			taskType string
			opts     []Option
			says     string
		}{
			"no type":  {"", nil, "type"},
			"no id":    {"x", []Option{TaskID("")}, "empty"},
			"no queue": {"x", []Option{Queue("")}, "one or more characters|empty"},
		} {
			_, err := b.Enqueue(t.Context(), NewTask(test.taskType, nil), test.opts...)
			if err == nil || !regexp.MustCompile(test.says).MatchString(err.Error()) {
				t.Errorf("%s: %v", name, err)
			}
		}
	})
}
