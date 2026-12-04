package integration

// Services that go away under a running application and come back: the
// database, Kafka and NATS are killed (podman stop -t 0, like a crash) while
// clients use them, then started again. The application must report the
// outage, lose nothing it acknowledged, and recover by itself.

import (
	"context"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Octophyn/graft/db"
	"github.com/Octophyn/graft/messaging"
	"github.com/Octophyn/graft/messaging/kafka"
	"github.com/Octophyn/graft/messaging/messagingtest"
	gnats "github.com/Octophyn/graft/messaging/nats"
)

// outage kills a service container and returns a function that starts it
// again. The container is started again when the test ends in any case.
func outage(t *testing.T, container string) (restart func()) {
	t.Helper()
	if _, err := exec.LookPath("podman"); err != nil || exec.Command("podman", "inspect", container).Run() != nil {
		if os.Getenv("GRAFT_IT_REQUIRED") == "1" {
			t.Fatalf("container %s is needed: start the services with scripts/services.sh up", container)
		}
		t.Skipf("container %s not available", container)
	}
	if out, err := exec.Command("podman", "stop", "-t", "0", container).CombinedOutput(); err != nil {
		t.Fatalf("stopping %s: %v %s", container, err, out)
	}
	var once sync.Once
	restart = func() {
		once.Do(func() {
			if out, err := exec.Command("podman", "start", container).CombinedOutput(); err != nil {
				t.Errorf("starting %s: %v %s", container, err, out)
			}
		})
	}
	t.Cleanup(restart)
	return restart
}

// container is the name of an engine's container: scripts/services.sh's by
// default, another when scripts/db-versions.sh runs the tests on other versions.
func container(engine string) string {
	if v := os.Getenv("GRAFT_IT_" + map[string]string{"postgres": "PG", "mysql": "MYSQL"}[engine] + "_CONTAINER"); v != "" {
		return v
	}
	return "graft-it-" + engine
}

// TestDatabaseRestartUnderLoad kills the database under 8 concurrent clients
// and a transaction in flight. The transaction must fail without committing
// anything, readiness must report the outage, and the pool must recover by
// itself once the server is back.
func TestDatabaseRestartUnderLoad(t *testing.T) {
	forEachEngine(t, func(t *testing.T, e engine, dsn string) {
		d := e.open(t, dsn, db.MigrationSet{})
		tbl := e.table(t, d, "CREATE TABLE {t} (id INT PRIMARY KEY, v INT)")
		ctx := context.Background()

		stop := make(chan struct{})
		var ok, failed atomic.Int64
		var wg sync.WaitGroup
		for range 8 {
			wg.Add(1)
			go func() {
				defer wg.Done()
				for {
					select {
					case <-stop:
						return
					default:
					}
					qctx, cancel := context.WithTimeout(ctx, 2*time.Second)
					var n int
					err := d.QueryRow(qctx, "SELECT COUNT(*) FROM "+tbl).Scan(&n)
					cancel()
					if err != nil {
						failed.Add(1)
						time.Sleep(50 * time.Millisecond)
					} else {
						ok.Add(1)
					}
				}
			}()
		}
		defer func() { close(stop); wg.Wait() }()

		inTx, release, txErr := make(chan struct{}), make(chan struct{}), make(chan error, 1)
		go func() {
			txErr <- d.Tx(ctx, func(ctx context.Context) error {
				if _, err := d.Exec(ctx, "INSERT INTO "+tbl+" (id, v) VALUES (1, 1)"); err != nil {
					return err
				}
				close(inTx)
				<-release
				_, err := d.Exec(ctx, "INSERT INTO "+tbl+" (id, v) VALUES (2, 2)")
				return err
			})
		}()
		<-inTx
		time.Sleep(300 * time.Millisecond)
		if ok.Load() == 0 {
			t.Fatal("the load did not start")
		}

		restart := outage(t, container(e.name))
		close(release)
		if err := <-txErr; err == nil {
			t.Fatal("a transaction whose server died must fail")
		}
		eventually(t, "readiness reports the outage", 15*time.Second, func() bool {
			hctx, cancel := context.WithTimeout(ctx, time.Second)
			defer cancel()
			return d.HealthCheck(hctx) != nil
		})
		downAt := time.Now()
		restart()

		eventually(t, "the pool reconnects by itself", 120*time.Second, func() bool {
			qctx, cancel := context.WithTimeout(ctx, 2*time.Second)
			defer cancel()
			var n int
			return d.QueryRow(qctx, "SELECT 1").Scan(&n) == nil && d.HealthCheck(qctx) == nil
		})
		recovered := time.Since(downAt)
		before := ok.Load()
		time.Sleep(time.Second)
		if ok.Load() == before {
			t.Fatal("the concurrent clients did not resume")
		}
		var n int
		if err := d.QueryRow(ctx, "SELECT COUNT(*) FROM "+tbl).Scan(&n); err != nil || n != 0 {
			t.Fatalf("nothing of the interrupted transaction may be committed: %d rows, %v", n, err)
		}
		t.Logf("%s: %d queries failed during the outage; serving again %v after the restart began", e.name, failed.Load(), recovered.Round(100*time.Millisecond))
	})
}

// brokerSurvivesRestart publishes while the broker is killed and started
// again, with a consumer group attached throughout. Every message whose
// Publish returned nil must be delivered (at least once), and both the
// publisher and the consumer must recover without being recreated.
func brokerSurvivesRestart(t *testing.T, b messaging.Broker, container string) {
	t.Helper()
	ctx := context.Background()
	topic := messagingtest.Topic(t)
	var mu sync.Mutex
	got := map[int]int{}
	sub, err := b.Subscribe(ctx, messaging.SubscribeSpec{Topic: topic, Group: "restart", StartAt: messaging.Earliest},
		func(_ context.Context, d messaging.Delivery) {
			n, _ := strconv.Atoi(string(d.Message.Body))
			mu.Lock()
			got[n]++
			mu.Unlock()
			_ = d.Ack()
		})
	if err != nil {
		t.Fatal(err)
	}
	defer sub.Close(context.Background())

	acked := map[int]bool{}
	next := 0
	publish := func() bool {
		n := next
		next++
		pctx, cancel := context.WithTimeout(ctx, 3*time.Second)
		defer cancel()
		if err := b.Publish(pctx, messaging.Message{Topic: topic, Key: strconv.Itoa(n % 8), Body: []byte(strconv.Itoa(n))}); err != nil {
			return false
		}
		acked[n] = true
		return true
	}
	for range 200 {
		if !publish() {
			t.Fatal("publishing before the outage failed")
		}
	}
	eventually(t, "the first messages are consumed", 60*time.Second, func() bool {
		mu.Lock()
		defer mu.Unlock()
		return len(got) >= 200
	})

	restart := outage(t, container)
	failedDuring := 0
	for range 3 {
		if !publish() {
			failedDuring++
		}
	}
	restart()
	start := time.Now()
	eventually(t, "publishing works again", 120*time.Second, publish)
	resumed := time.Since(start)
	for range 200 {
		publish()
	}
	eventually(t, "every acknowledged message is consumed", 120*time.Second, func() bool {
		mu.Lock()
		defer mu.Unlock()
		for n := range acked {
			if got[n] == 0 {
				return false
			}
		}
		return true
	})
	mu.Lock()
	dups := 0
	for _, c := range got {
		dups += c - 1
	}
	mu.Unlock()
	if len(acked) < 400 {
		t.Fatalf("only %d messages were acknowledged", len(acked))
	}
	t.Logf("%d acknowledged and delivered (%d redelivered); %d of 3 publishes failed during the outage; publishing resumed %v after the restart began",
		len(acked), dups, failedDuring, resumed.Round(100*time.Millisecond))
}

func TestKafkaRestartUnderLiveClients(t *testing.T) {
	b, err := kafka.New(kafka.Options{Brokers: strings.Split(need(t, "GRAFT_IT_KAFKA_BROKERS"), ","), Partitions: 4,
		AckInterval: 100 * time.Millisecond, SessionTimeout: 6 * time.Second, Logger: quiet})
	if err != nil {
		t.Fatal(err)
	}
	defer b.Close(context.Background())
	brokerSurvivesRestart(t, b, "graft-it-kafka")
}

func TestNATSRestartUnderLiveClients(t *testing.T) {
	// File storage: JetStream keeps acknowledged messages across the restart.
	b, err := gnats.New(gnats.Options{URL: need(t, "GRAFT_IT_NATS_URL"), Partitions: 4, AckWait: 2 * time.Second})
	if err != nil {
		t.Fatal(err)
	}
	defer b.Close(context.Background())
	brokerSurvivesRestart(t, b, "graft-it-nats")
}

// survivesNodeLoss publishes and consumes on a 3-node cluster while one node
// is killed and, later, started again. With every topic or stream replicated
// three times, the other two nodes keep serving: publishing may pause while a
// new leader is elected, and every acknowledged message is delivered.
func survivesNodeLoss(t *testing.T, b messaging.Broker, node string) {
	t.Helper()
	ctx := context.Background()
	topic := messagingtest.Topic(t)
	var mu sync.Mutex
	got := map[int]int{}
	sub, err := b.Subscribe(ctx, messaging.SubscribeSpec{Topic: topic, Group: "node-loss", StartAt: messaging.Earliest},
		func(_ context.Context, d messaging.Delivery) {
			n, _ := strconv.Atoi(string(d.Message.Body))
			mu.Lock()
			got[n]++
			mu.Unlock()
			_ = d.Ack()
		})
	if err != nil {
		t.Fatal(err)
	}
	defer sub.Close(context.Background())
	acked := map[int]bool{}
	next := 0
	var lastOK time.Time
	var longestGap time.Duration
	publish := func() bool {
		n := next
		next++
		pctx, cancel := context.WithTimeout(ctx, 3*time.Second)
		defer cancel()
		if err := b.Publish(pctx, messaging.Message{Topic: topic, Key: strconv.Itoa(n % 8), Body: []byte(strconv.Itoa(n))}); err != nil {
			return false
		}
		now := time.Now()
		if !lastOK.IsZero() && now.Sub(lastOK) > longestGap {
			longestGap = now.Sub(lastOK)
		}
		lastOK, acked[n] = now, true
		return true
	}
	// A fresh cluster creates the topic (and the group's offsets topic) with
	// three replicas and elects their leaders before the first publish lands.
	eventually(t, "the first publish to the healthy cluster", 60*time.Second, publish)
	lastOK = time.Time{}
	for range 200 {
		if !publish() {
			t.Fatal("publishing to the healthy cluster failed")
		}
	}
	longestGap = 0
	restart := outage(t, node)
	lost := 0
	for end := time.Now().Add(15 * time.Second); time.Now().Before(end); {
		if !publish() {
			lost++
		}
	}
	if time.Since(lastOK) > 5*time.Second {
		t.Fatalf("publishing stopped with one node of three down (last success %v ago)", time.Since(lastOK).Round(time.Millisecond))
	}
	restart()
	for range 200 {
		publish()
	}
	eventually(t, "every acknowledged message is consumed", 120*time.Second, func() bool {
		mu.Lock()
		defer mu.Unlock()
		for n := range acked {
			if got[n] == 0 {
				return false
			}
		}
		return true
	})
	t.Logf("%d acknowledged and delivered; %d publishes failed while %s was down; longest pause between acknowledgements %v",
		len(acked), lost, node, longestGap.Round(10*time.Millisecond))
}

func TestKafkaClusterSurvivesLosingABroker(t *testing.T) {
	b, err := kafka.New(kafka.Options{Brokers: strings.Split(need(t, "GRAFT_IT_KAFKA_CLUSTER_BROKERS"), ","), Partitions: 4,
		ReplicationFactor: 3, AckInterval: 100 * time.Millisecond, SessionTimeout: 6 * time.Second, Logger: quiet})
	if err != nil {
		t.Fatal(err)
	}
	defer b.Close(context.Background())
	survivesNodeLoss(t, b, "graft-it-kafka-c1")
}

func TestNATSClusterSurvivesLosingANode(t *testing.T) {
	b, err := gnats.New(gnats.Options{URL: need(t, "GRAFT_IT_NATS_CLUSTER_URLS"), Partitions: 4, Replicas: 3, AckWait: 2 * time.Second})
	if err != nil {
		t.Fatal(err)
	}
	defer b.Close(context.Background())
	survivesNodeLoss(t, b, "graft-it-nats-c1")
}
