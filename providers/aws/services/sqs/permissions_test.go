package sqs

import (
	"encoding/json"
	"strconv"
	"strings"
	"testing"

	gen "github.com/jyotipmishra/nexusstack/providers/aws/services/sqs/api"
)

func (e *env) tags(t *testing.T, url string) map[string]string {
	t.Helper()
	out, err := e.s.ListQueueTags(e.ctx, &gen.ListQueueTagsRequest{QueueUrl: url})
	if err != nil {
		t.Fatal(err)
	}
	return out.Tags
}

func TestQueueTags(t *testing.T) {
	e := newEnv(t)
	out, err := e.s.CreateQueue(e.ctx, &gen.CreateQueueRequest{QueueName: "q", Tags: map[string]string{"team": "a"}})
	if err != nil {
		t.Fatal(err)
	}
	url := out.QueueUrl
	// Creating the queue again keeps the tags it has.
	if _, err := e.s.CreateQueue(e.ctx, &gen.CreateQueueRequest{QueueName: "q", Tags: map[string]string{"team": "b"}}); err != nil {
		t.Fatal(err)
	}
	if got := e.tags(t, url); len(got) != 1 || got["team"] != "a" {
		t.Fatalf("%v", got)
	}
	if _, err := e.s.TagQueue(e.ctx, &gen.TagQueueRequest{QueueUrl: url, Tags: map[string]string{"team": "c", "env": "dev"}}); err != nil {
		t.Fatal(err)
	}
	if got := e.tags(t, url); len(got) != 2 || got["team"] != "c" || got["env"] != "dev" {
		t.Fatalf("%v", got)
	}
	if _, err := e.s.UntagQueue(e.ctx, &gen.UntagQueueRequest{QueueUrl: url, TagKeys: []string{"team", "absent"}}); err != nil {
		t.Fatal(err)
	}
	if got := e.tags(t, url); len(got) != 1 || got["env"] != "dev" {
		t.Fatalf("%v", got)
	}
	// A queue can have 50 tags. Replacing a value doesn't count as another.
	many := map[string]string{}
	for i := range 49 {
		many["k"+strconv.Itoa(i)] = "v"
	}
	if _, err := e.s.TagQueue(e.ctx, &gen.TagQueueRequest{QueueUrl: url, Tags: many}); err != nil {
		t.Fatal(err)
	}
	if _, err := e.s.TagQueue(e.ctx, &gen.TagQueueRequest{QueueUrl: url, Tags: map[string]string{"env": "prod"}}); err != nil {
		t.Fatal(err)
	}
	_, err = e.s.TagQueue(e.ctx, &gen.TagQueueRequest{QueueUrl: url, Tags: map[string]string{"one-more": "x"}})
	wantType(t, err, "InvalidParameterValue")
}

func TestQueueTagErrors(t *testing.T) {
	e := newEnv(t)
	url := e.create(t, "q", nil)
	for _, tags := range []map[string]string{{"": "x"}, {strings.Repeat("k", 129): "x"}, {"k": strings.Repeat("v", 257)}, {"AWS:owner": "x"}} {
		_, err := e.s.TagQueue(e.ctx, &gen.TagQueueRequest{QueueUrl: url, Tags: tags})
		wantType(t, err, "InvalidParameterValue")
		_, err = e.s.CreateQueue(e.ctx, &gen.CreateQueueRequest{QueueName: "other", Tags: tags})
		wantType(t, err, "InvalidParameterValue")
	}
	missing := url + "-missing"
	_, err := e.s.TagQueue(e.ctx, &gen.TagQueueRequest{QueueUrl: missing, Tags: map[string]string{"k": "v"}})
	wantType(t, err, "QueueDoesNotExist")
	_, err = e.s.UntagQueue(e.ctx, &gen.UntagQueueRequest{QueueUrl: missing, TagKeys: []string{"k"}})
	wantType(t, err, "QueueDoesNotExist")
	_, err = e.s.ListQueueTags(e.ctx, &gen.ListQueueTagsRequest{QueueUrl: missing})
	wantType(t, err, "QueueDoesNotExist")
}

// statementsOf decodes a queue's policy statements.
func (e *env) statementsOf(t *testing.T, url string) []map[string]any {
	t.Helper()
	policy := e.attributes(t, url, "Policy")["Policy"]
	if policy == "" {
		return nil
	}
	var doc struct {
		Version, Id string
		Statement   []map[string]any
	}
	if err := json.Unmarshal([]byte(policy), &doc); err != nil {
		t.Fatal(err)
	}
	if doc.Version != "2012-10-17" {
		t.Fatalf("%+v", doc)
	}
	return doc.Statement
}

func TestPermissions(t *testing.T) {
	e := newEnv(t)
	url := e.create(t, "q", nil)
	if _, err := e.s.AddPermission(e.ctx, &gen.AddPermissionRequest{QueueUrl: url, Label: "senders", AWSAccountIds: []string{"222222222222", "333333333333"},
		Actions: []string{"SendMessage", "GetQueueUrl"}}); err != nil {
		t.Fatal(err)
	}
	st := e.statementsOf(t, url)
	if len(st) != 1 || st[0]["Sid"] != "senders" || st[0]["Effect"] != "Allow" || st[0]["Resource"] != "arn:aws:sqs:us-east-1:111:q" {
		t.Fatalf("%v", st)
	}
	principal, _ := json.Marshal(st[0]["Principal"])
	actions, _ := json.Marshal(st[0]["Action"])
	if string(principal) != `{"AWS":["arn:aws:iam::222222222222:root","arn:aws:iam::333333333333:root"]}` || string(actions) != `["SQS:SendMessage","SQS:GetQueueUrl"]` {
		t.Fatalf("%s %s", principal, actions)
	}
	if _, err := e.s.AddPermission(e.ctx, &gen.AddPermissionRequest{QueueUrl: url, Label: "all", AWSAccountIds: []string{"222222222222"}, Actions: []string{"*"}}); err != nil {
		t.Fatal(err)
	}
	if st := e.statementsOf(t, url); len(st) != 2 {
		t.Fatalf("%v", st)
	}
	_, err := e.s.AddPermission(e.ctx, &gen.AddPermissionRequest{QueueUrl: url, Label: "all", AWSAccountIds: []string{"222222222222"}, Actions: []string{"*"}})
	wantType(t, err, "InvalidParameterValue")

	// Removing the last statement removes the policy.
	for _, label := range []string{"senders", "all"} {
		if _, err := e.s.RemovePermission(e.ctx, &gen.RemovePermissionRequest{QueueUrl: url, Label: label}); err != nil {
			t.Fatal(err)
		}
	}
	if st := e.statementsOf(t, url); st != nil {
		t.Fatalf("%v", st)
	}
	_, err = e.s.RemovePermission(e.ctx, &gen.RemovePermissionRequest{QueueUrl: url, Label: "all"})
	wantType(t, err, "InvalidParameterValue")

	// A policy set as an attribute, with a single statement object, gets more added to it.
	e.setAttributes(t, url, map[string]string{"Policy": `{"Version":"2012-10-17","Statement":{"Sid":"mine","Effect":"Deny","Principal":"*","Action":"SQS:*"}}`})
	if _, err := e.s.AddPermission(e.ctx, &gen.AddPermissionRequest{QueueUrl: url, Label: "extra", AWSAccountIds: []string{"222222222222"}, Actions: []string{"PurgeQueue"}}); err != nil {
		t.Fatal(err)
	}
	if st := e.statementsOf(t, url); len(st) != 2 || st[0]["Sid"] != "mine" || st[1]["Sid"] != "extra" {
		t.Fatalf("%v", st)
	}
	// One whose statements aren't a list or an object has nothing to remove.
	e.setAttributes(t, url, map[string]string{"Policy": `{"Statement":"odd"}`})
	_, err = e.s.RemovePermission(e.ctx, &gen.RemovePermissionRequest{QueueUrl: url, Label: "mine"})
	wantType(t, err, "InvalidParameterValue")
}

func TestPermissionErrors(t *testing.T) {
	e := newEnv(t)
	url := e.create(t, "q", nil)
	good := gen.AddPermissionRequest{QueueUrl: url, Label: "l", AWSAccountIds: []string{"222222222222"}, Actions: []string{"SendMessage"}}
	for _, change := range []func(*gen.AddPermissionRequest){
		func(in *gen.AddPermissionRequest) { in.Label = "bad label" },
		func(in *gen.AddPermissionRequest) { in.AWSAccountIds = nil },
		func(in *gen.AddPermissionRequest) { in.AWSAccountIds = []string{"12"} },
		func(in *gen.AddPermissionRequest) { in.Actions = nil },
		func(in *gen.AddPermissionRequest) { in.Actions = []string{"DeleteQueue"} },
		func(in *gen.AddPermissionRequest) {
			in.Actions = strings.Split(strings.Repeat("SendMessage,", 8)[:95], ",")
		},
	} {
		in := good
		change(&in)
		_, err := e.s.AddPermission(e.ctx, &in)
		wantType(t, err, "InvalidParameterValue")
	}
	good.QueueUrl = url + "-missing"
	_, err := e.s.AddPermission(e.ctx, &good)
	wantType(t, err, "QueueDoesNotExist")
	_, err = e.s.RemovePermission(e.ctx, &gen.RemovePermissionRequest{QueueUrl: good.QueueUrl, Label: "l"})
	wantType(t, err, "QueueDoesNotExist")
}
