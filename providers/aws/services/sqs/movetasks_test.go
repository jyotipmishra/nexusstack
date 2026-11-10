package sqs

import (
	"context"
	"testing"
	"time"

	"github.com/jyotipmishra/nexusstack/kernel/scheduler"
	gen "github.com/jyotipmishra/nexusstack/providers/aws/services/sqs/api"
)

const arnPrefix = "arn:aws:sqs:us-east-1:111:"

// tick lets a second pass and runs the timers that are due.
func (e *env) tick(t *testing.T) {
	t.Helper()
	e.clock.Advance(time.Second)
	if _, err := e.sched.Tick(context.Background()); err != nil {
		t.Fatal(err)
	}
}

func (e *env) tasks(t *testing.T, source string, n int32) []gen.ListMessageMoveTasksResultEntry {
	t.Helper()
	out, err := e.s.ListMessageMoveTasks(e.ctx, &gen.ListMessageMoveTasksRequest{SourceArn: arnPrefix + source, MaxResults: &n})
	if err != nil {
		t.Fatal(err)
	}
	return out.Results
}

func (e *env) startMove(t *testing.T, in gen.StartMessageMoveTaskRequest) string {
	t.Helper()
	out, err := e.s.StartMessageMoveTask(e.ctx, &in)
	if err != nil {
		t.Fatal(err)
	}
	return out.TaskHandle
}

// deadLetters sets up queues a and b that send messages received once to dlq, and puts
// one message from each there.
func (e *env) deadLetters(t *testing.T) (a, b, dlq string) {
	t.Helper()
	dlq = e.create(t, "dlq", nil)
	a = e.create(t, "a", map[string]string{"RedrivePolicy": redrive("dlq", "1"), "VisibilityTimeout": "0"})
	b = e.create(t, "b", map[string]string{"RedrivePolicy": redrive("dlq", "1"), "VisibilityTimeout": "0"})
	for _, url := range []string{a, b} {
		e.send(t, url, "from "+url[len(url)-1:])
		e.receive(t, url, 1)
		e.receive(t, url, 1)
	}
	if n := e.attributes(t, dlq, "ApproximateNumberOfMessages")["ApproximateNumberOfMessages"]; n != "2" {
		t.Fatalf("dead letters = %s", n)
	}
	return a, b, dlq
}

func TestMoveTaskReturnsMessagesToTheirSources(t *testing.T) {
	e := newEnv(t)
	a, b, _ := e.deadLetters(t)
	handle := e.startMove(t, gen.StartMessageMoveTaskRequest{SourceArn: arnPrefix + "dlq", MaxNumberOfMessagesPerSecond: ptr(int32(1))})
	task := e.tasks(t, "dlq", 1)[0]
	if task.Status != "RUNNING" || task.TaskHandle != handle || *task.ApproximateNumberOfMessagesToMove != 2 || *task.ApproximateNumberOfMessagesMoved != 0 ||
		*task.MaxNumberOfMessagesPerSecond != 1 || task.DestinationArn != "" || task.SourceArn != arnPrefix+"dlq" || *task.StartedTimestamp != e.clock.Now().UnixMilli() {
		t.Fatalf("%+v", task)
	}
	// At one a second, each tick moves one message back where it came from.
	e.tick(t)
	if task := e.tasks(t, "dlq", 1)[0]; *task.ApproximateNumberOfMessagesMoved != 1 || task.Status != "RUNNING" {
		t.Fatalf("%+v", task)
	}
	e.tick(t)
	task = e.tasks(t, "dlq", 1)[0]
	if task.Status != "COMPLETED" || *task.ApproximateNumberOfMessagesMoved != 2 || task.TaskHandle != "" {
		t.Fatalf("%+v", task)
	}
	for _, url := range []string{a, b} {
		got := e.receiveWith(t, gen.ReceiveMessageRequest{QueueUrl: url, AttributeNames: []string{"All"}})
		if len(got) != 1 || got[0].Body != "from "+url[len(url)-1:] || got[0].Attributes["DeadLetterQueueSourceArn"] != "" {
			t.Fatalf("%s: %+v", url, got)
		}
	}
	// A finished task can't be cancelled.
	_, err := e.s.CancelMessageMoveTask(e.ctx, &gen.CancelMessageMoveTaskRequest{TaskHandle: handle})
	wantType(t, err, "InvalidParameterValue")
}

func TestMoveTaskToADestination(t *testing.T) {
	e := newEnv(t)
	e.deadLetters(t)
	other := e.create(t, "other", nil)
	e.startMove(t, gen.StartMessageMoveTaskRequest{SourceArn: arnPrefix + "dlq", DestinationArn: arnPrefix + "other"})
	e.tick(t)
	if got := e.receive(t, other, 10); len(got) != 2 {
		t.Fatalf("%+v", got)
	}
	// A message in flight waits until it's visible, and messages that arrive later stay.
	dlq := "http://localhost:4750/111/dlq"
	e.send(t, dlq, "held")
	e.receive(t, dlq, 1)
	e.startMove(t, gen.StartMessageMoveTaskRequest{SourceArn: arnPrefix + "dlq", DestinationArn: arnPrefix + "other"})
	e.send(t, dlq, "later")
	e.tick(t)
	if task := e.tasks(t, "dlq", 1)[0]; task.Status != "RUNNING" || task.DestinationArn != arnPrefix+"other" {
		t.Fatalf("%+v", task)
	}
	e.clock.Advance(30 * time.Second)
	e.tick(t)
	if task := e.tasks(t, "dlq", 1)[0]; task.Status != "COMPLETED" || *task.ApproximateNumberOfMessagesMoved != 1 {
		t.Fatalf("%+v", task)
	}
	if got := e.receive(t, dlq, 10); len(got) != 1 || got[0].Body != "later" {
		t.Fatalf("%+v", got)
	}
	// Lists are newest first.
	if tasks := e.tasks(t, "dlq", 10); len(tasks) != 2 || *tasks[0].ApproximateNumberOfMessagesMoved != 1 || *tasks[1].ApproximateNumberOfMessagesMoved != 2 {
		t.Fatalf("%+v", tasks)
	}
}

func TestCancelMessageMoveTask(t *testing.T) {
	e := newEnv(t)
	a, _, _ := e.deadLetters(t)
	handle := e.startMove(t, gen.StartMessageMoveTaskRequest{SourceArn: arnPrefix + "dlq", MaxNumberOfMessagesPerSecond: ptr(int32(1))})
	e.tick(t)
	out, err := e.s.CancelMessageMoveTask(e.ctx, &gen.CancelMessageMoveTaskRequest{TaskHandle: handle})
	if err != nil || *out.ApproximateNumberOfMessagesMoved != 1 {
		t.Fatalf("%+v %v", out, err)
	}
	// Nothing more moves, and another task can start.
	e.tick(t)
	if task := e.tasks(t, "dlq", 1)[0]; task.Status != "CANCELLED" || *task.ApproximateNumberOfMessagesMoved != 1 {
		t.Fatalf("%+v", task)
	}
	if got := e.receive(t, a, 10); len(got) != 1 {
		t.Fatalf("%+v", got)
	}
	e.startMove(t, gen.StartMessageMoveTaskRequest{SourceArn: arnPrefix + "dlq"})
	// A stale tick for a cancelled task does nothing.
	if err := e.s.moveMessages(context.Background(), scheduler.Timer{Key: handle}); err != nil {
		t.Fatal(err)
	}
}

func TestMoveTaskFailures(t *testing.T) {
	e := newEnv(t)
	e.deadLetters(t)
	// A message sent straight to the dead-letter queue has no source to return to.
	e.send(t, "http://localhost:4750/111/dlq", "orphan")
	e.startMove(t, gen.StartMessageMoveTaskRequest{SourceArn: arnPrefix + "dlq"})
	e.tick(t)
	task := e.tasks(t, "dlq", 1)[0]
	if task.Status != "FAILED" || task.FailureReason == "" || *task.ApproximateNumberOfMessagesMoved != 2 {
		t.Fatalf("%+v", task)
	}
	// A destination that's gone fails the task too, and the messages stay.
	gone := e.create(t, "gone", nil)
	e.startMove(t, gen.StartMessageMoveTaskRequest{SourceArn: arnPrefix + "dlq", DestinationArn: arnPrefix + "gone"})
	if _, err := e.s.DeleteQueue(e.ctx, &gen.DeleteQueueRequest{QueueUrl: gone}); err != nil {
		t.Fatal(err)
	}
	e.tick(t)
	if task := e.tasks(t, "dlq", 1)[0]; task.Status != "FAILED" || task.FailureReason != "The queue "+arnPrefix+"gone doesn't exist." {
		t.Fatalf("%+v", task)
	}
	// A task whose queue is deleted simply stops.
	handle := e.startMove(t, gen.StartMessageMoveTaskRequest{SourceArn: arnPrefix + "dlq", DestinationArn: arnPrefix + "a"})
	if _, err := e.s.DeleteQueue(e.ctx, &gen.DeleteQueueRequest{QueueUrl: "http://localhost:4750/111/dlq"}); err != nil {
		t.Fatal(err)
	}
	if err := e.s.moveMessages(context.Background(), scheduler.Timer{Key: handle}); err != nil {
		t.Fatal(err)
	}
}

func TestMoveTaskValidation(t *testing.T) {
	e := newEnv(t)
	e.deadLetters(t)
	e.create(t, "plain", nil)
	e.fifo(t, "f.fifo", nil)
	for _, tc := range []struct {
		in   gen.StartMessageMoveTaskRequest
		want string
	}{
		{gen.StartMessageMoveTaskRequest{SourceArn: arnPrefix + "dlq", MaxNumberOfMessagesPerSecond: ptr(int32(0))}, "InvalidParameterValue"},
		{gen.StartMessageMoveTaskRequest{SourceArn: arnPrefix + "dlq", MaxNumberOfMessagesPerSecond: ptr(int32(501))}, "InvalidParameterValue"},
		{gen.StartMessageMoveTaskRequest{SourceArn: "not an arn"}, "ResourceNotFoundException"},
		{gen.StartMessageMoveTaskRequest{SourceArn: "arn:aws:sqs:eu-west-1:111:dlq"}, "ResourceNotFoundException"},
		{gen.StartMessageMoveTaskRequest{SourceArn: arnPrefix + "missing"}, "ResourceNotFoundException"},
		{gen.StartMessageMoveTaskRequest{SourceArn: arnPrefix + "dlq", DestinationArn: arnPrefix + "missing"}, "ResourceNotFoundException"},
		{gen.StartMessageMoveTaskRequest{SourceArn: arnPrefix + "dlq", DestinationArn: arnPrefix + "f.fifo"}, "InvalidParameterValue"},
		{gen.StartMessageMoveTaskRequest{SourceArn: arnPrefix + "plain"}, "InvalidParameterValue"},
	} {
		_, err := e.s.StartMessageMoveTask(e.ctx, &tc.in)
		wantType(t, err, tc.want)
	}
	e.startMove(t, gen.StartMessageMoveTaskRequest{SourceArn: arnPrefix + "dlq"})
	_, err := e.s.StartMessageMoveTask(e.ctx, &gen.StartMessageMoveTaskRequest{SourceArn: arnPrefix + "dlq"})
	wantType(t, err, "InvalidParameterValue")

	_, err = e.s.CancelMessageMoveTask(e.ctx, &gen.CancelMessageMoveTaskRequest{TaskHandle: "unknown"})
	wantType(t, err, "ResourceNotFoundException")
	_, err = e.s.ListMessageMoveTasks(e.ctx, &gen.ListMessageMoveTasksRequest{SourceArn: arnPrefix + "dlq", MaxResults: ptr(int32(11))})
	wantType(t, err, "InvalidParameterValue")
	_, err = e.s.ListMessageMoveTasks(e.ctx, &gen.ListMessageMoveTasksRequest{SourceArn: arnPrefix + "missing"})
	wantType(t, err, "ResourceNotFoundException")
	// A queue without tasks has an empty list, and one result is the default.
	if out, err := e.s.ListMessageMoveTasks(e.ctx, &gen.ListMessageMoveTasksRequest{SourceArn: arnPrefix + "plain"}); err != nil || out.Results == nil || len(out.Results) != 0 {
		t.Fatalf("%+v %v", out, err)
	}
}

func TestMoveTaskDatabaseFailures(t *testing.T) {
	start := func(e *env) error {
		_, err := e.s.StartMessageMoveTask(e.ctx, &gen.StartMessageMoveTaskRequest{SourceArn: arnPrefix + "dlq"})
		return err
	}
	for _, tc := range []struct {
		name     string
		sabotage []string
		call     func(*env) error
	}{
		{"dead-letter check", []string{`UPDATE queues SET redrive_policy = 'x' WHERE name IN ('a', 'b')`}, start},
		{"running check", []string{"DROP TABLE move_tasks"}, start},
		{"message count", []string{"DROP TABLE messages"}, start},
		{"task record", []string{`CREATE TRIGGER fail BEFORE INSERT ON move_tasks BEGIN SELECT RAISE(ABORT, 'injected'); END`}, start},
		{"task timer", []string{"DROP TABLE timers"}, start},
		{"list query", []string{"DROP TABLE move_tasks"}, func(e *env) error {
			_, err := e.s.ListMessageMoveTasks(e.ctx, &gen.ListMessageMoveTasksRequest{SourceArn: arnPrefix + "dlq"})
			return err
		}},
		{"cancel lookup", []string{"DROP TABLE move_tasks"}, func(e *env) error {
			_, err := e.s.CancelMessageMoveTask(e.ctx, &gen.CancelMessageMoveTaskRequest{TaskHandle: "x"})
			return err
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := newEnv(t)
			e.deadLetters(t)
			exec(t, e.s.db, tc.sabotage...)
			if err := tc.call(e); err == nil {
				t.Fatal("expected the database failure")
			}
		})
	}

	// Failures while a task runs, cancels or lists.
	for _, tc := range []struct {
		name, sabotage string
		call           func(*env, string) error
	}{
		{"tick task", `UPDATE move_tasks SET moved = 'x'`, nil},
		{"tick messages", `DROP TABLE messages`, nil},
		{"tick destination", `UPDATE queues SET visibility = 'x' WHERE name = 'a'`, nil},
		{"tick insert", `CREATE TRIGGER fail BEFORE INSERT ON messages BEGIN SELECT RAISE(ABORT, 'injected'); END`, nil},
		{"tick delete", `CREATE TRIGGER fail BEFORE DELETE ON messages BEGIN SELECT RAISE(ABORT, 'injected'); END`, nil},
		{"tick progress", `CREATE TRIGGER fail BEFORE UPDATE ON move_tasks BEGIN SELECT RAISE(ABORT, 'injected'); END`, nil},
		{"tick timer", `DROP TABLE timers`, nil},
		{"list scan", `UPDATE move_tasks SET to_move = 'x'`, func(e *env, _ string) error {
			_, err := e.s.ListMessageMoveTasks(e.ctx, &gen.ListMessageMoveTasksRequest{SourceArn: arnPrefix + "dlq"})
			return err
		}},
		{"cancel update", `CREATE TRIGGER fail BEFORE UPDATE ON move_tasks BEGIN SELECT RAISE(ABORT, 'injected'); END`, func(e *env, handle string) error {
			_, err := e.s.CancelMessageMoveTask(e.ctx, &gen.CancelMessageMoveTaskRequest{TaskHandle: handle})
			return err
		}},
		{"cancel timer", `DROP TABLE timers`, func(e *env, handle string) error {
			_, err := e.s.CancelMessageMoveTask(e.ctx, &gen.CancelMessageMoveTaskRequest{TaskHandle: handle})
			return err
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := newEnv(t)
			e.deadLetters(t)
			// One message stays, so a tick that moves the other has more to do.
			handle := e.startMove(t, gen.StartMessageMoveTaskRequest{SourceArn: arnPrefix + "dlq", MaxNumberOfMessagesPerSecond: ptr(int32(1))})
			exec(t, e.s.db, tc.sabotage)
			call := tc.call
			if call == nil {
				call = func(e *env, handle string) error {
					return e.s.moveMessages(context.Background(), scheduler.Timer{Key: handle})
				}
			}
			if err := call(e, handle); err == nil {
				t.Fatal("expected the database failure")
			}
		})
	}
}
