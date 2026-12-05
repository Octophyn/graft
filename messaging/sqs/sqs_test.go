package sqs

import (
	"context"
	"encoding/json"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	awsconfig "github.com/aws/aws-sdk-go-v2/config"
	"github.com/aws/aws-sdk-go-v2/credentials"
	"github.com/aws/aws-sdk-go-v2/service/sns"
	"github.com/aws/aws-sdk-go-v2/service/sqs"
	sqstypes "github.com/aws/aws-sdk-go-v2/service/sqs/types"

	"github.com/Octophyn/graft/config"
	"github.com/Octophyn/graft/messaging"
	"github.com/Octophyn/graft/messaging/messagingtest"
)

// endpoint is an SNS/SQS emulator (Moto, from scripts/services.sh); the tests
// that need it skip without GRAFT_IT_AWS_ENDPOINT, and fail without it under
// GRAFT_IT_REQUIRED=1.
func endpoint(t *testing.T) string {
	t.Helper()
	e := os.Getenv("GRAFT_IT_AWS_ENDPOINT")
	if e == "" {
		if os.Getenv("GRAFT_IT_REQUIRED") == "1" {
			t.Fatal("GRAFT_IT_AWS_ENDPOINT is not set: start the services with scripts/services.sh up")
		}
		t.Skip("GRAFT_IT_AWS_ENDPOINT not set: run scripts/services.sh up and eval \"$(scripts/services.sh env)\"")
	}
	return e
}

func testAWS(t *testing.T) aws.Config {
	t.Helper()
	// DEVELOPMENT ONLY - NOT SECURE FOR PRODUCTION: static dummy credentials
	// for the local emulator; real deployments use the default credential chain.
	ac, err := awsconfig.LoadDefaultConfig(context.Background(), awsconfig.WithRegion("us-east-1"),
		awsconfig.WithCredentialsProvider(credentials.NewStaticCredentialsProvider("test", "test", "")))
	if err != nil {
		t.Fatal(err)
	}
	return ac
}

func newBroker(t *testing.T) *Broker {
	t.Helper()
	b, err := New(Options{AWS: testAWS(t), Endpoint: endpoint(t), WaitTime: time.Second, VisibilityTimeout: 5 * time.Second})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = b.Close(context.Background()) })
	return b
}

// The driver meets the contract every driver must meet, except retention for
// groups that do not exist yet (a queue, not a log). It takes about a minute
// on Moto, which holds a queue while a long poll waits on it, so each publish
// to a topic with a polling subscriber waits for the poll (real SQS does not).
func TestSQSBrokerConforms(t *testing.T) {
	endpoint(t)
	messagingtest.Run(t, func(t *testing.T) messaging.Broker { return newBroker(t) }, messagingtest.NoRetention())
}

// Topics and queues are FIFO, encrypted at rest, and a queue accepts messages
// only from its own topic.
func TestResourcesAreEncryptedAndScoped(t *testing.T) {
	b := newBroker(t)
	ctx := context.Background()
	topic := messagingtest.Topic(t)
	url, err := b.ensureQueue(ctx, topic, "billing")
	if err != nil {
		t.Fatal(err)
	}
	arn, _ := b.topics.Load(topic)
	ta, err := b.sns.GetTopicAttributes(ctx, &sns.GetTopicAttributesInput{TopicArn: aws.String(arn.(string))})
	if err != nil {
		t.Fatal(err)
	}
	if ta.Attributes["FifoTopic"] != "true" || ta.Attributes["KmsMasterKeyId"] != "alias/aws/sns" {
		t.Fatalf("topic: %v", ta.Attributes)
	}
	qa, err := b.sqs.GetQueueAttributes(ctx, &sqs.GetQueueAttributesInput{QueueUrl: aws.String(url),
		AttributeNames: []sqstypes.QueueAttributeName{sqstypes.QueueAttributeNameAll}})
	if err != nil {
		t.Fatal(err)
	}
	if qa.Attributes["FifoQueue"] != "true" || qa.Attributes["SqsManagedSseEnabled"] != "true" {
		t.Fatalf("queue: %v", qa.Attributes)
	}
	var policy struct {
		Statement []struct {
			Principal map[string]string
			Condition map[string]map[string]string
		}
	}
	if err := json.Unmarshal([]byte(qa.Attributes["Policy"]), &policy); err != nil || len(policy.Statement) != 1 ||
		policy.Statement[0].Principal["Service"] != "sns.amazonaws.com" || policy.Statement[0].Condition["ArnEquals"]["aws:SourceArn"] != arn.(string) {
		t.Fatalf("the queue policy admits only the topic: %v %s", err, qa.Attributes["Policy"])
	}
	if !strings.HasSuffix(url, ".fifo") || !strings.Contains(url, "graft-") {
		t.Fatal(url)
	}
}

func TestDeadLettersAreKeptAndBrowsable(t *testing.T) {
	b := newBroker(t)
	ctx := context.Background()
	dlq := messagingtest.Topic(t) + ".dlq"
	for _, body := range []string{"a", "b", "c"} {
		if err := b.Publish(ctx, messaging.Message{Topic: dlq, Key: body, Body: []byte(body),
			Headers: map[string]string{messaging.HeaderError: "boom", messaging.HeaderID: dlq + body}}); err != nil {
			t.Fatal(err)
		}
	}
	for range 2 {
		msgs, err := b.Browse(ctx, dlq, 10)
		if err != nil || len(msgs) != 3 || msgs[0].Headers[messaging.HeaderError] != "boom" {
			t.Fatalf("%v %+v", err, msgs)
		}
	}
	if _, err := b.Browse(ctx, "not-a-dlq", 1); err == nil {
		t.Fatal("only dead-letter topics can be browsed")
	}
}

// A Nack in the middle of one key's batch releases the messages after it, so
// they are processed after the nacked one, in order.
func TestNackKeepsOrderWithinAKey(t *testing.T) {
	b := newBroker(t)
	ctx := context.Background()
	topic := messagingtest.Topic(t)
	var mu sync.Mutex
	var seen []string
	nacked := false
	sub, err := b.Subscribe(ctx, messaging.SubscribeSpec{Topic: topic, Group: "g", MaxInFlight: 10}, func(_ context.Context, d messaging.Delivery) {
		mu.Lock()
		defer mu.Unlock()
		body := string(d.Message.Body)
		if body == "2" && !nacked {
			nacked = true
			_ = d.Nack()
			return
		}
		seen = append(seen, body)
		_ = d.Ack()
	})
	if err != nil {
		t.Fatal(err)
	}
	defer sub.Close(ctx)
	msgs := make([]messaging.Message, 5)
	for i := range msgs {
		msgs[i] = messaging.Message{Topic: topic, Key: "k", Body: []byte{byte('1' + i)}}
	}
	if err := b.Publish(ctx, msgs...); err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(20 * time.Second)
	for {
		mu.Lock()
		n := len(seen)
		got := strings.Join(seen, ",")
		mu.Unlock()
		if n == 5 {
			if got != "1,2,3,4,5" {
				t.Fatalf("order after a nack: %s", got)
			}
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("got %s", got)
		}
		time.Sleep(50 * time.Millisecond)
	}
}

func TestConfig(t *testing.T) {
	t.Setenv("AWS_REGION", "")
	c := config.FromMap(map[string]any{"messaging": map[string]any{"sqs": map[string]any{"region": "eu-west-1", "prefix": "shop-"}}})
	o, err := OptionsFromSection(c, "messaging.sqs", nil)
	if err != nil {
		t.Fatal(err)
	}
	if o.AWS.Region != "eu-west-1" || o.Prefix != "shop-" || o.SNSKMSKeyID != "alias/aws/sns" || o.WaitTime != 10*time.Second {
		t.Fatalf("%+v", o)
	}
	b, err := New(o)
	if err != nil {
		t.Fatal(err)
	}
	long := strings.Repeat("orders.created.v2.", 10)
	if n := b.name(maxNameQueue, long, "billing"); len(n) > maxNameQueue || !strings.HasSuffix(n, ".fifo") || !strings.HasPrefix(n, "shop-") {
		t.Fatalf("queue name %q (%d)", n, len(n))
	}
	if b.name(maxNameQueue, "a.b", "g") == b.name(maxNameQueue, "a_b", "g") {
		t.Fatal("distinct topics that sanitize alike keep distinct names")
	}
	if _, err := New(Options{}); err == nil {
		t.Fatal("a region is required")
	}
}
