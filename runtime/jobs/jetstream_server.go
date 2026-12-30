package jobs

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"log"
	"runtime/debug"
	"strings"
	"time"

	"github.com/hibiken/asynq"
	"github.com/nats-io/nats.go"
	"github.com/nats-io/nats.go/jetstream"

	"github.com/appsome/ix/runtime/natsx"
)

const (
	defaultTimeout = 30 * time.Minute // as Asynq
	// fetchWait is how long a worker waits for a task before it asks again, and so
	// how long an idle server takes to stop. Cutting a request short could lose the
	// task that is on its way.
	fetchWait = 2 * time.Second
)

var (
	errShutdown   = errors.New("the server stops")
	errWorkerLost = errors.New("the worker died, or lost NATS, while it ran the task")
)

// jetStreamServer is what *asynq.Server is to a Server, for tasks in a stream.
type jetStreamServer struct {
	*background
	consumers map[string]jetstream.Consumer // by queue
}

// NewJetStreamServer connects and returns a Server for the tasks in the stream.
// Register handlers before running it. It works like that of NewServer; for the
// difference in Queues see JetStreamConfig. The helpers of Asynq that read a task's
// id or retry count from the context of a handler find nothing.
func NewJetStreamServer(ctx context.Context, cfg JetStreamConfig) (*Server, error) {
	cfg.Concurrency, cfg.Queues = serverDefaults(cfg.Concurrency, cfg.Queues)
	cfg.ackWait = cmp.Or(cfg.ackWait, 30*time.Second)
	if cfg.retryDelay == nil {
		cfg.retryDelay = func(retried int) time.Duration { return asynq.DefaultRetryDelayFunc(retried, nil, nil) }
	}
	stream, err := openTaskStream(ctx, cfg)
	if err != nil {
		return nil, err
	}
	s := &jetStreamServer{newBackground(stream, cfg), map[string]jetstream.Consumer{}}
	for queue := range cfg.Queues {
		if s.consumers[queue], err = s.consumer(ctx, queue); err != nil {
			stream.conn.Close()
			return nil, fmt.Errorf("jobs: consumer of queue %q: %w", queue, err)
		}
	}
	return &Server{inner: s, mux: asynq.NewServeMux()}, nil
}

// consumer makes what the workers of a queue read from when it is missing. Its
// limits are for the workers of all servers together.
func (s *jetStreamServer) consumer(ctx context.Context, queue string) (jetstream.Consumer, error) {
	return s.stream.CreateOrUpdateConsumer(ctx, jetstream.ConsumerConfig{
		Durable:       natsx.Token(queue),
		FilterSubject: s.subject(StatePending, queue, "") + ">",
		AckPolicy:     jetstream.AckExplicitPolicy,
		AckWait:       s.cfg.ackWait,
		MaxAckPending: -1,
		MaxWaiting:    100_000, // idle workers; 512 by default, and NATS cannot change it later
	})
}

// Start runs the workers: every queue has its share of the concurrency.
func (s *jetStreamServer) Start(handler asynq.Handler) error {
	total := 0
	for _, weight := range s.cfg.Queues {
		total += weight
	}
	for queue, weight := range s.cfg.Queues {
		for range max(1, s.cfg.Concurrency*weight/total) {
			s.running.Go(func() { s.work(handler, queue) })
		}
	}
	return nil
}

func (s *jetStreamServer) work(handler asynq.Handler, queue string) {
	for s.quit.Err() == nil {
		msg, err := s.consumers[queue].Next(jetstream.FetchMaxWait(fetchWait))
		if err == nil {
			s.process(handler, queue, msg)
			continue
		}
		if errors.Is(err, nats.ErrTimeout) {
			continue
		}
		if s.conn.IsConnected() { // natsx logs a lost connection
			log.Printf("JOBS001: queue %s: no tasks: %v", queue, err)
		}
		select {
		case <-s.quit.Done():
		case <-time.After(5 * time.Second):
		}
		// NATS may have come back without what it stored.
		if _, err := s.create(s.quit); err == nil {
			_, _ = s.consumer(s.quit, queue)
		}
	}
}

// process runs a task and writes what became of it, before it acknowledges the
// message: a task is never lost, and runs again when the server dies in between.
func (s *jetStreamServer) process(handler asynq.Handler, queue string, msg jetstream.Msg) {
	t := readRecord(msg.Headers())
	id, _ := natsx.ParseToken(msg.Subject()[strings.LastIndex(msg.Subject(), ".")+1:])
	if meta, err := msg.Metadata(); err == nil {
		t.Retried += int(meta.NumDelivered) - 1 // the worker that had it died
	}

	err := errWorkerLost
	if t.Retried <= t.MaxRetry {
		err = s.run(handler, t, msg)
	}

	state := StateCompleted
	switch {
	case err == nil:
	case errors.Is(err, errShutdown):
		state = StatePending
	case errors.Is(err, asynq.SkipRetry) || t.Retried >= t.MaxRetry:
		log.Printf("JOBS002: task %s of type %s in queue %s archived: %v", id, t.Type, queue, err)
		state = StateArchived
		t.Retried, t.LastErr = min(t.Retried, t.MaxRetry), short(err)
	default:
		state = StateRetry
		t.ProcessAt = time.Now().Add(s.cfg.retryDelay(t.Retried))
		t.Retried, t.LastErr = t.Retried+1, short(err)
	}
	if err != nil || t.Retention > 0 {
		if err := s.put(context.Background(), state, queue, id, t, msg.Data()); err != nil {
			log.Printf("JOBS003: task %s of type %s in queue %s cannot be moved to %s, it will run again: %v", id, t.Type, queue, state, err)
			return
		}
	}
	_ = msg.Ack()
}

// short is what the record keeps of an error: headers have a limit.
func short(err error) string {
	text := err.Error()
	return text[:min(len(text), 1024)]
}

// run calls the handler, and holds the task while it works. When the server must end
// it returns errShutdown, and process gives the task back to the queue.
func (s *jetStreamServer) run(handler asynq.Handler, t record, msg jetstream.Msg) error {
	timeout := t.Timeout
	if timeout == 0 && t.Deadline.IsZero() {
		timeout = defaultTimeout
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	if timeout > 0 {
		ctx, cancel = context.WithTimeout(ctx, timeout)
		defer cancel()
	}
	if !t.Deadline.IsZero() {
		ctx, cancel = context.WithDeadline(ctx, t.Deadline)
		defer cancel()
	}
	if ctx.Err() != nil {
		return ctx.Err()
	}

	done := make(chan error, 1)
	go func() {
		defer func() {
			if x := recover(); x != nil {
				log.Printf("JOBS004: task of type %s panicked: %v\n%s", t.Type, x, debug.Stack())
				done <- fmt.Errorf("panic: %v", x)
			}
		}()
		done <- handler.ProcessTask(ctx, asynq.NewTask(t.Type, msg.Data()))
	}()
	hold := time.NewTicker(s.cfg.ackWait / 3)
	defer hold.Stop()
	for {
		select {
		case err := <-done:
			return err
		case <-ctx.Done():
			return ctx.Err()
		case <-s.abort.Done():
			return errShutdown
		case <-hold.C:
			_ = msg.InProgress()
		}
	}
}
