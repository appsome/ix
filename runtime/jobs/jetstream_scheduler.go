package jobs

import (
	"context"
	"errors"
	"fmt"
	"log"
	"time"

	"github.com/hibiken/asynq"
	"github.com/nats-io/nats.go/jetstream"
	"github.com/robfig/cron/v3"
)

// jetStreamScheduler is what *asynq.Scheduler is to a Scheduler, for tasks in a
// stream.
type jetStreamScheduler struct {
	*background
	started chan struct{}
}

// NewJetStreamScheduler connects and returns a Scheduler for the stream. Every
// replica of the application can run one: at each tick all of them send the task
// with the same message id, and the stream keeps the first.
//
//   - Times are in UTC, as with NewScheduler; CRON_TZ=Europe/Madrid before the
//     schedule changes that.
//   - "@every 15m" runs at :00, :15, :30 and :45, not 15 minutes after the start:
//     replicas start at different times.
//   - A tick is lost when no replica runs then, or none reaches NATS within a minute.
//   - An entry registered twice, with the same schedule, task and options, is one.
func NewJetStreamScheduler(ctx context.Context, cfg JetStreamConfig) (*Scheduler, error) {
	stream, err := openTaskStream(ctx, cfg)
	if err != nil {
		return nil, err
	}
	return &Scheduler{inner: &jetStreamScheduler{newBackground(stream, cfg), make(chan struct{})}}, nil
}

func (s *jetStreamScheduler) Register(spec string, task *asynq.Task, opts ...asynq.Option) (string, error) {
	schedule, err := cron.ParseStandard(spec)
	if err != nil {
		return "", err
	}
	next := schedule.Next
	if every, ok := schedule.(cron.ConstantDelaySchedule); ok {
		next = func(t time.Time) time.Time { return t.Truncate(every.Delay).Add(every.Delay) }
	}
	// The same on every replica.
	parts := []string{spec, task.Type(), string(task.Payload())}
	for _, o := range opts {
		parts = append(parts, o.String())
	}
	id := digest(parts...)

	s.running.Go(func() {
		select {
		case <-s.started:
		case <-s.quit.Done():
		}
		for s.quit.Err() == nil {
			tick := next(time.Now().UTC())
			if tick.IsZero() {
				return // 30 February
			}
			select {
			case <-s.quit.Done():
				return
			case <-time.After(time.Until(tick)):
			}
			if err := s.fire(id, tick, task, opts); err != nil {
				log.Printf("JOBS005: schedule %q: task of type %s is not enqueued: %v", spec, task.Type(), err)
			}
		}
	})
	return id, nil
}

// fire tries again for a minute: a NATS cluster refuses a message while another
// replica sends the same one, and that one can still fail. It stops before the
// stream forgets the message id, after two minutes, so the task of a tick is never
// enqueued twice.
func (s *jetStreamScheduler) fire(id string, tick time.Time, task *asynq.Task, opts []asynq.Option) error {
	minute, cancel := context.WithTimeout(s.abort, time.Minute)
	defer cancel()
	for {
		ctx, cancel := context.WithTimeout(minute, 5*time.Second)
		_, err := s.enqueue(ctx, task, opts, jetstream.WithMsgID(fmt.Sprintf("%s-%d", id, tick.Unix())))
		cancel()
		if err == nil || errors.Is(err, ErrDuplicateTask) {
			return nil // a duplicate, with Unique or TaskID: the task of an earlier tick is not done
		}
		select {
		case <-minute.Done():
			return err
		case <-time.After(time.Second):
		}
	}
}

func (s *jetStreamScheduler) Start() error {
	close(s.started)
	return nil
}
