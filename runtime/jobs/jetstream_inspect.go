package jobs

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"math"
	"slices"
	"strings"
	"time"

	"github.com/hibiken/asynq"
	"github.com/nats-io/nats.go/jetstream"

	"github.com/appsome/ix/runtime/natsx"
)

// inspectTimeout is for one call of the Inspector, which takes no context.
const inspectTimeout = 10 * time.Second

type jetStreamInspector struct{ *taskStream }

// NewJetStreamInspector connects and returns an Inspector for the stream. It works
// like that of NewInspector, except:
//
//   - Tasks are listed in the order in which they got their state.
//   - QueueStats has no Processed and Failed: NATS does not count them.
//   - A task that a worker takes at the very moment it is archived or deleted runs
//     all the same.
func NewJetStreamInspector(ctx context.Context, cfg JetStreamConfig) (*Inspector, error) {
	s, err := openTaskStream(ctx, cfg)
	if err != nil {
		return nil, err
	}
	return &Inspector{inner: jetStreamInspector{s}}, nil
}

// queues reads the subject of every task.
// shortcut: megabytes per call from about 100,000 tasks on, count per queue then.
func (i jetStreamInspector) queues() ([]QueueStats, error) {
	ctx, cancel := context.WithTimeout(context.Background(), inspectTimeout)
	defer cancel()
	found := map[string]*QueueStats{}
	stats := func(token string) *QueueStats {
		name, _ := natsx.ParseToken(token)
		if found[name] == nil {
			found[name] = &QueueStats{Queue: name}
		}
		return found[name]
	}

	info, err := i.stream.Info(ctx, jetstream.WithSubjectFilter(i.prefix+">"))
	if err != nil {
		return nil, fmt.Errorf("jobs: queues: %w", err)
	}
	for subject := range info.State.Subjects {
		part := strings.Split(strings.TrimPrefix(subject, i.prefix), ".") // group, state, queue, id
		q := stats(part[2])
		switch State(part[1]) {
		case StatePending:
			q.Pending++
		case StateScheduled:
			q.Scheduled++
		case StateRetry:
			q.Retry++
		case StateArchived:
			q.Archived++
		case StateCompleted:
			q.Completed++
		}
	}
	consumers := i.stream.ListConsumers(ctx)
	for consumer := range consumers.Info() {
		q := stats(consumer.Name)
		q.Active = min(consumer.NumAckPending, q.Pending)
		q.Pending -= q.Active
	}
	if err := consumers.Err(); err != nil {
		return nil, fmt.Errorf("jobs: queues: %w", err)
	}

	out := make([]QueueStats, 0, len(found))
	for _, name := range slices.Sorted(maps.Keys(found)) {
		q := found[name]
		q.Size = q.Active + q.Pending + q.Scheduled + q.Retry + q.Archived + q.Completed
		out = append(out, *q)
	}
	return out, nil
}

// delivered is the last message of the queue that a worker got. The pending
// messages up to it are active.
func (i jetStreamInspector) delivered(ctx context.Context, queue string) (uint64, error) {
	consumer, err := i.stream.Consumer(ctx, natsx.Token(queue))
	if errors.Is(err, jetstream.ErrConsumerNotFound) {
		return 0, nil // no server ever ran
	}
	if err != nil {
		return 0, err
	}
	return consumer.CachedInfo().Delivered.Stream, nil
}

// list walks the messages of a state.
// shortcut: one request per task up to the end of the page, read them in batches
// when somebody looks at page 100.
func (i jetStreamInspector) list(queue string, state State, page, pageSize int) ([]*asynq.TaskInfo, error) {
	ctx, cancel := context.WithTimeout(context.Background(), inspectTimeout)
	defer cancel()
	stored, from, to := state, uint64(1), uint64(math.MaxUint64)
	switch state {
	case StateActive, StatePending:
		delivered, err := i.delivered(ctx, queue)
		if err != nil {
			return nil, err
		}
		if stored = StatePending; state == StateActive {
			to = delivered
		} else {
			from = delivered + 1
		}
	case StateScheduled, StateRetry, StateArchived, StateCompleted:
	default:
		return nil, errUnknownState
	}

	var out []*asynq.TaskInfo
	filter := i.subject(stored, queue, "") + ">"
	for n := 0; n < page*pageSize; n++ {
		msg, err := i.stream.GetMsg(ctx, from, jetstream.WithGetMsgSubject(filter))
		if errors.Is(err, jetstream.ErrMsgNotFound) || err == nil && msg.Sequence > to {
			break
		}
		if err != nil {
			return nil, err
		}
		from = msg.Sequence + 1
		if n < (page-1)*pageSize {
			continue
		}
		t := readRecord(msg.Header)
		id, _ := natsx.ParseToken(msg.Subject[strings.LastIndex(msg.Subject, ".")+1:])
		task := &asynq.TaskInfo{ID: id, Queue: queue, Type: t.Type, Payload: msg.Data, MaxRetry: t.MaxRetry, Retried: t.Retried, LastErr: t.LastErr}
		if state == StateScheduled || state == StateRetry {
			task.NextProcessAt = t.ProcessAt
		}
		out = append(out, task)
	}
	return out, nil
}

func (i jetStreamInspector) RunTask(queue, id string) error {
	return i.move(queue, id, StatePending, StateScheduled, StateRetry, StateArchived, StateCompleted)
}

func (i jetStreamInspector) ArchiveTask(queue, id string) error {
	return i.move(queue, id, StateArchived, StatePending, StateScheduled, StateRetry, StateCompleted)
}

func (i jetStreamInspector) DeleteTask(queue, id string) error {
	return i.move(queue, id, "", StatePending, StateScheduled, StateRetry, StateArchived, StateCompleted)
}

// move writes the task in the state to, unless that is empty, and removes it from
// the one it has.
func (i jetStreamInspector) move(queue, id string, to State, from ...State) error {
	ctx, cancel := context.WithTimeout(context.Background(), inspectTimeout)
	defer cancel()
	for _, state := range from {
		msg, err := i.stream.GetLastMsgForSubject(ctx, i.subject(state, queue, id))
		if errors.Is(err, jetstream.ErrMsgNotFound) {
			continue
		}
		if err != nil {
			return err
		}
		if state == StatePending {
			delivered, err := i.delivered(ctx, queue)
			if err != nil {
				return err
			}
			if msg.Sequence <= delivered {
				return errors.New("the task is active")
			}
		}
		if to != "" {
			if err := i.put(ctx, to, queue, id, readRecord(msg.Header), msg.Data); err != nil {
				return err
			}
		}
		err = i.stream.DeleteMsg(ctx, msg.Sequence)
		if to == StatePending && errors.Is(err, jetstream.ErrMsgDeleteUnsuccessful) {
			err = nil // its time came just now
		}
		return err
	}
	return asynq.ErrTaskNotFound
}
