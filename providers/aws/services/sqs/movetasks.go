package sqs

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/base64"
	"encoding/json"
	"errors"
	"time"

	"github.com/jyotipmishra/nexusstack/kernel/scheduler"
	"github.com/jyotipmishra/nexusstack/kernel/store"
	"github.com/jyotipmishra/nexusstack/providers/aws/protocols/awsjson"
	gen "github.com/jyotipmishra/nexusstack/providers/aws/services/sqs/api"
)

// Message move tasks redrive messages from a dead-letter queue, back to the queues they came
// from or to another queue. A task moves the messages its queue held when it started, at its
// rate each second, on the scheduler.
const (
	moveTimerKind      = "sqs.move-messages"
	moveTick           = time.Second
	defaultMoveRate    = 500 // The most a task may ask for, used when it doesn't say.
	maxMoveTasksListed = 10

	taskRunning   = "RUNNING"
	taskCompleted = "COMPLETED"
	taskCancelled = "CANCELLED"
	taskFailed    = "FAILED"
)

func noSuchResource(what string) error {
	return gen.NewResourceNotFoundExceptionError("The resource that you specified for the " + what + " parameter doesn't exist.")
}

// queueByArn finds a queue in the caller's account and region by its ARN.
func (s *Service) queueByArn(ctx context.Context, arn, param string) (queue, error) {
	parts := splitArn(arn)
	account, region := scope(ctx)
	if parts == nil || parts[0] != region || parts[1] != account {
		return queue{}, noSuchResource(param)
	}
	q, err := s.find(ctx, s.db, account, region, parts[2])
	if isMissing(err) {
		return q, noSuchResource(param)
	}
	return q, err
}

// StartMessageMoveTask starts moving a dead-letter queue's messages. Only one task can run
// for a queue at a time.
func (s *Service) StartMessageMoveTask(ctx context.Context, in *gen.StartMessageMoveTaskRequest) (*gen.StartMessageMoveTaskResult, error) {
	rate := int32(0)
	if in.MaxNumberOfMessagesPerSecond != nil {
		rate = *in.MaxNumberOfMessagesPerSecond
		if err := between("MaxNumberOfMessagesPerSecond", rate, 1, defaultMoveRate); err != nil {
			return nil, err
		}
	}
	source, err := s.queueByArn(ctx, in.SourceArn, "SourceArn")
	if err != nil {
		return nil, err
	}
	if in.DestinationArn != "" {
		dest, err := s.queueByArn(ctx, in.DestinationArn, "DestinationArn")
		if err != nil {
			return nil, err
		}
		// A FIFO queue's messages need a FIFO queue, and a standard queue's a standard one.
		if dest.fifo != source.fifo {
			return nil, awsjson.InvalidParameter("The destination queue must be of the same type as the source queue.")
		}
	}
	var isDLQ bool
	if err := s.db.QueryRowContext(ctx, `SELECT EXISTS (SELECT 1 FROM queues WHERE account = ? AND region = ? AND redrive_policy != ''
		AND json_extract(redrive_policy, '$.deadLetterTargetArn') = ?)`, source.account, source.region, source.arn()).Scan(&isDLQ); err != nil {
		return nil, err
	}
	if !isDLQ {
		return nil, awsjson.InvalidParameter("Source queue must be configured as a Dead Letter Queue.")
	}
	id, _ := json.Marshal(map[string]string{"taskId": rand.Text(), "sourceArn": source.arn()}) // Only strings.
	handle := base64.RawURLEncoding.EncodeToString(id)
	now := s.clock.Now()
	err = store.InTx(ctx, s.db, func(tx *sql.Tx) error {
		var running bool
		if err := tx.QueryRowContext(ctx, `SELECT EXISTS (SELECT 1 FROM move_tasks WHERE queue_id = ? AND status = ?)`, source.id, taskRunning).Scan(&running); err != nil {
			return err
		}
		if running {
			return awsjson.InvalidParameter("There is already a task running. Only one active task is allowed for a source queue arn at a given time.")
		}
		var count, last int64
		if err := tx.QueryRowContext(ctx, `SELECT count(*), coalesce(max(seq), 0) FROM messages WHERE queue_id = ? AND expires_at > ?`, source.id, now.UnixMilli()).
			Scan(&count, &last); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `INSERT INTO move_tasks (handle, queue_id, source_arn, destination_arn, rate, status, to_move, moved, last_seq, started, failure)
			VALUES (?, ?, ?, ?, ?, ?, ?, 0, ?, ?, '')`, handle, source.id, source.arn(), in.DestinationArn, rate, taskRunning, count, last, now.UnixMilli()); err != nil {
			return err
		}
		return scheduler.Schedule(ctx, tx, scheduler.Timer{Kind: moveTimerKind, Key: handle, At: now})
	})
	if err != nil {
		return nil, err
	}
	return &gen.StartMessageMoveTaskResult{TaskHandle: handle}, nil
}

// moveTask is a running task as a tick reads it.
type moveTask struct {
	queueID     int64
	destination string
	rate, moved int64
	lastSeq     int64
	status      string
}

// moveMessages runs one tick of a task: it moves up to the task's rate of visible messages
// and schedules the next tick, or finishes. A message whose destination is gone, or that has
// no source queue to return to, fails the task, leaving it and the rest where they are.
func (s *Service) moveMessages(ctx context.Context, t scheduler.Timer) error {
	now := s.clock.Now()
	woken := map[int64]bool{}
	err := store.InTx(ctx, s.db, func(tx *sql.Tx) error {
		var task moveTask
		err := tx.QueryRowContext(ctx, `SELECT queue_id, destination_arn, rate, moved, last_seq, status FROM move_tasks WHERE handle = ?`, t.Key).
			Scan(&task.queueID, &task.destination, &task.rate, &task.moved, &task.lastSeq, &task.status)
		// A task whose queue was deleted is gone, and a cancelled one has stopped.
		if errors.Is(err, sql.ErrNoRows) || err == nil && task.status != taskRunning {
			return nil
		}
		if err != nil {
			return err
		}
		limit := task.rate
		if limit == 0 {
			limit = defaultMoveRate
		}
		ready, err := readMessages(ctx, tx, `queue_id = ? AND seq <= ? AND visible_at <= ? AND expires_at > ? ORDER BY seq LIMIT ?`,
			task.queueID, task.lastSeq, now.UnixMilli(), now.UnixMilli(), limit)
		if err != nil {
			return err
		}
		for _, m := range ready {
			target := task.destination
			if target == "" {
				target = m.source
			}
			dest, reason, err := s.moveTarget(ctx, tx, target)
			if err != nil {
				return err
			}
			if reason != "" {
				_, err := tx.ExecContext(ctx, `UPDATE move_tasks SET status = ?, failure = ?, moved = ? WHERE handle = ?`, taskFailed, reason, task.moved, t.Key)
				return err
			}
			if _, err := insert(ctx, tx, dest, outgoing{id: m.msg.MessageId, body: m.msg.Body, md5: m.msg.MD5OfBody, attrs: m.attrs,
				attrsMD5: attributesMD5(decodeAttributes(m.attrs)), system: m.system, systemMD5: attributesMD5(decodeAttributes(m.system)), sender: m.sender,
				group: m.group, dedup: m.dedup, sentAt: now.UnixMilli()}, now.UnixMilli()); err != nil {
				return err
			}
			if _, err := tx.ExecContext(ctx, `DELETE FROM messages WHERE seq = ?`, m.seq); err != nil {
				return err
			}
			woken[dest.id] = true
			task.moved++
		}
		// The task is done once none of the messages it set out to move are left.
		var status string
		if err := tx.QueryRowContext(ctx, `UPDATE move_tasks SET moved = ?, status = CASE WHEN EXISTS (SELECT 1 FROM messages
			WHERE queue_id = ? AND seq <= ? AND expires_at > ?) THEN ? ELSE ? END WHERE handle = ? RETURNING status`,
			task.moved, task.queueID, task.lastSeq, now.UnixMilli(), taskRunning, taskCompleted, t.Key).Scan(&status); err != nil || status == taskCompleted {
			return err
		}
		// Messages in flight are moved once they're visible again.
		return scheduler.Schedule(ctx, tx, scheduler.Timer{Kind: moveTimerKind, Key: t.Key, At: now.Add(moveTick)})
	})
	if err == nil {
		for id := range woken {
			s.wake(id)
		}
	}
	return err
}

// moveTarget finds the queue a moved message goes to. A reason is returned instead when it
// can't go anywhere.
func (s *Service) moveTarget(ctx context.Context, tx *sql.Tx, arn string) (queue, string, error) {
	parts := splitArn(arn)
	if parts == nil {
		return queue{}, "A message has no source queue to return to, so it can only be moved to a destination queue.", nil
	}
	q, err := s.find(ctx, tx, parts[1], parts[0], parts[2])
	if isMissing(err) {
		return q, "The queue " + arn + " doesn't exist.", nil
	}
	return q, "", err
}

// CancelMessageMoveTask stops a running task. Messages it already moved stay moved.
func (s *Service) CancelMessageMoveTask(ctx context.Context, in *gen.CancelMessageMoveTaskRequest) (*gen.CancelMessageMoveTaskResult, error) {
	account, region := scope(ctx)
	var moved int64
	err := store.InTx(ctx, s.db, func(tx *sql.Tx) error {
		var status string
		err := tx.QueryRowContext(ctx, `SELECT t.status, t.moved FROM move_tasks t JOIN queues q ON q.id = t.queue_id
			WHERE t.handle = ? AND q.account = ? AND q.region = ?`, in.TaskHandle, account, region).Scan(&status, &moved)
		switch {
		case errors.Is(err, sql.ErrNoRows):
			return noSuchResource("TaskHandle")
		case err != nil:
			return err
		case status != taskRunning:
			return awsjson.InvalidParameter("Only a task with status RUNNING can be cancelled, and this one is " + status + ".")
		}
		if _, err := tx.ExecContext(ctx, `UPDATE move_tasks SET status = ? WHERE handle = ?`, taskCancelled, in.TaskHandle); err != nil {
			return err
		}
		return scheduler.Cancel(ctx, tx, moveTimerKind, in.TaskHandle)
	})
	if err != nil {
		return nil, err
	}
	return &gen.CancelMessageMoveTaskResult{ApproximateNumberOfMessagesMoved: &moved}, nil
}

// ListMessageMoveTasks lists a queue's most recent tasks, newest first: one, or up to 10.
func (s *Service) ListMessageMoveTasks(ctx context.Context, in *gen.ListMessageMoveTasksRequest) (*gen.ListMessageMoveTasksResult, error) {
	limit := int32(1)
	if in.MaxResults != nil {
		limit = *in.MaxResults
		if err := between("MaxResults", limit, 1, maxMoveTasksListed); err != nil {
			return nil, err
		}
	}
	source, err := s.queueByArn(ctx, in.SourceArn, "SourceArn")
	if err != nil {
		return nil, err
	}
	rows, err := s.db.QueryContext(ctx, `SELECT handle, source_arn, destination_arn, rate, status, to_move, moved, started, failure FROM move_tasks
		WHERE queue_id = ? ORDER BY started DESC, rowid DESC LIMIT ?`, source.id, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := &gen.ListMessageMoveTasksResult{Results: []gen.ListMessageMoveTasksResultEntry{}}
	for rows.Next() {
		var e gen.ListMessageMoveTasksResultEntry
		var handle, failure string
		var rate int32
		var toMove, moved, started int64
		if err := rows.Scan(&handle, &e.SourceArn, &e.DestinationArn, &rate, &e.Status, &toMove, &moved, &started, &failure); err != nil {
			return nil, err
		}
		e.ApproximateNumberOfMessagesToMove, e.ApproximateNumberOfMessagesMoved, e.StartedTimestamp = &toMove, &moved, &started
		if rate > 0 {
			e.MaxNumberOfMessagesPerSecond = &rate
		}
		// Only a running task's handle is useful, since only it can be cancelled.
		if e.Status == taskRunning {
			e.TaskHandle = handle
		}
		if e.Status == taskFailed {
			e.FailureReason = failure
		}
		out.Results = append(out.Results, e)
	}
	return out, rows.Err()
}
