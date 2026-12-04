package integration

// Redis Sentinel failing over under a live store, and gRPC through an HTTP/2
// proxy (Envoy) in front of a Graft server.

import (
	"context"
	"errors"
	"fmt"
	"io"
	"strconv"
	"strings"
	"testing"
	"time"

	goredis "github.com/redis/go-redis/v9"
	"google.golang.org/grpc/codes"
	healthpb "google.golang.org/grpc/health/grpc_health_v1"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/types/known/wrapperspb"

	"github.com/Octophyn/graft"
	gredis "github.com/Octophyn/graft/cache/redis"
	"github.com/Octophyn/graft/config"
	"github.com/Octophyn/graft/errs"
	"github.com/Octophyn/graft/rpc"
)

// TestRedisSentinelFailover kills the master the sentinel reports while a
// store configured with master_name writes. The sentinel promotes the
// replica, the store follows it without being recreated, and what was written
// before the failover is still there.
func TestRedisSentinelFailover(t *testing.T) {
	ctx := context.Background()
	sentinelAddr := need(t, "GRAFT_IT_REDIS_SENTINEL_ADDR")
	master := need(t, "GRAFT_IT_REDIS_SENTINEL_MASTER")
	nodes := map[string]string{} // port -> container
	for _, kv := range strings.Split(need(t, "GRAFT_IT_REDIS_SENTINEL_NODES"), ",") {
		port, name, _ := strings.Cut(kv, "=")
		nodes[port] = name
	}
	sc := goredis.NewSentinelClient(&goredis.Options{Addr: sentinelAddr})
	defer sc.Close()
	masterPort := func() string {
		addr, err := sc.GetMasterAddrByName(ctx, master).Result()
		if err != nil || len(addr) != 2 {
			return ""
		}
		return addr[1]
	}
	// A previous run may have failed over: wait until a master with a
	// connected replica is in place.
	eventually(t, "a master with an in-sync replica", 60*time.Second, func() bool {
		p := masterPort()
		if p == "" {
			return false
		}
		c := goredis.NewClient(&goredis.Options{Addr: "127.0.0.1:" + p})
		defer c.Close()
		info, err := c.Info(ctx, "replication").Result()
		return err == nil && strings.Contains(info, "role:master") && strings.Contains(info, "connected_slaves:1")
	})
	before := masterPort()
	victim := nodes[before]
	if victim == "" {
		t.Fatalf("no container known for the master on port %s", before)
	}

	prefix := fmt.Sprintf("fo%d:", time.Now().UnixNano())
	s, err := gredis.FromConfig(config.FromMap(map[string]any{"cache": map[string]any{"redis": map[string]any{
		"addrs": []any{sentinelAddr}, "master_name": master, "key_prefix": prefix,
		"dial_timeout": "500ms", "read_timeout": "500ms", "write_timeout": "500ms"}}}), quiet)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	for i := range 100 {
		if err := s.Set(ctx, "k"+strconv.Itoa(i), []byte(strconv.Itoa(i)), time.Hour); err != nil {
			t.Fatal(err)
		}
	}
	// Make sure the replica has the writes before the master goes.
	mc := goredis.NewClient(&goredis.Options{Addr: "127.0.0.1:" + before})
	if n, err := mc.Wait(ctx, 1, 5*time.Second).Result(); err != nil || n < 1 {
		t.Fatalf("the replica did not acknowledge the writes: %d %v", n, err)
	}
	mc.Close()

	restart := outage(t, victim)
	start := time.Now()
	eventually(t, "writes reach the promoted replica", 60*time.Second, func() bool {
		return s.Set(ctx, "after", []byte("failover"), time.Hour) == nil
	})
	took := time.Since(start)
	if after := masterPort(); after == before || after == "" {
		t.Fatalf("the sentinel still reports %q as master", after)
	}
	for i := range 100 {
		v, ok, err := s.Get(ctx, "k"+strconv.Itoa(i))
		if err != nil || !ok || string(v) != strconv.Itoa(i) {
			t.Fatalf("key k%d written before the failover: %q %v %v", i, v, ok, err)
		}
	}
	// The old master comes back as a replica of the new one, so the next run
	// starts from a master with a replica again.
	restart()
	eventually(t, "the old master rejoins as a replica", 60*time.Second, func() bool {
		c := goredis.NewClient(&goredis.Options{Addr: "127.0.0.1:" + before})
		defer c.Close()
		info, err := c.Info(ctx, "replication").Result()
		return err == nil && strings.Contains(info, "role:slave") && strings.Contains(info, "master_link_status:up")
	})
	t.Logf("writes resumed %v after the master was killed", took.Round(100*time.Millisecond))
}

type (
	str = *wrapperspb.StringValue
	i32 = *wrapperspb.Int32Value
)

// TestGRPCThroughEnvoy serves a Graft gRPC server behind Envoy (HTTP/2 on
// both sides) and checks what a proxy can break: metadata, deadlines,
// structured error codes, streaming and the health service.
func TestGRPCThroughEnvoy(t *testing.T) {
	ctx := context.Background()
	envoy := need(t, "GRAFT_IT_ENVOY_GRPC")
	port, err := strconv.Atoi(need(t, "GRAFT_IT_ENVOY_UPSTREAM_PORT"))
	if err != nil {
		t.Fatal(err)
	}
	sawDeadline := make(chan time.Duration, 1)
	app, err := graft.New(graft.WithLogger(quiet), graft.Profile("test"),
		graft.WithConfig(config.FromMap(map[string]any{"grpc": map[string]any{"host": "127.0.0.1", "port": port}})),
		rpc.Module(), graft.NewModule("echo", graft.Invoke(func(s *rpc.Server) {
			svc := s.Service("demo.v1.Echo")
			rpc.Unary(svc, "Echo", rpc.Method[str, str]{Run: func(ctx context.Context, in str) (str, error) {
				md, _ := metadata.FromIncomingContext(ctx)
				get := func(k string) string {
					if v := md.Get(k); len(v) > 0 {
						return v[0]
					}
					return ""
				}
				return wrapperspb.String(in.Value + "|" + get("x-caller") + "|" + get("authorization")), nil
			}})
			rpc.Unary(svc, "Slow", rpc.Method[str, str]{Run: func(ctx context.Context, in str) (str, error) {
				if dl, ok := ctx.Deadline(); ok {
					sawDeadline <- time.Until(dl)
				} else {
					sawDeadline <- 0
				}
				<-ctx.Done()
				return nil, ctx.Err()
			}})
			rpc.Unary(svc, "Missing", rpc.Method[str, str]{Run: func(context.Context, str) (str, error) {
				return nil, errs.NotFound("NOTE_NOT_FOUND", "no such note")
			}})
			rpc.ServerStream(svc, "Count", rpc.ServerStreamMethod[i32, i32]{Run: func(_ context.Context, in i32, send func(i32) error) error {
				for i := range in.Value {
					if err := send(wrapperspb.Int32(i)); err != nil {
						return err
					}
				}
				return nil
			}})
		})))
	if err != nil {
		t.Fatal(err)
	}
	if err := app.Start(ctx); err != nil {
		t.Fatalf("starting the gRPC server on port %d: %v", port, err)
	}
	defer app.Stop(context.Background())

	conn, err := rpc.Dial(envoy)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()

	echo := rpc.Call[str, str](conn, "demo.v1.Echo", "Echo")
	var got str
	eventually(t, "a call through Envoy", 30*time.Second, func() bool {
		cctx := metadata.AppendToOutgoingContext(ctx, "x-caller", "billing", "authorization", "Bearer abc")
		got, err = echo(cctx, wrapperspb.String("hi"))
		return err == nil
	})
	if got.Value != "hi|billing|Bearer abc" {
		t.Fatalf("metadata through the proxy: %q", got.Value)
	}

	slow := rpc.Call[str, str](conn, "demo.v1.Echo", "Slow")
	cctx, cancel := context.WithTimeout(ctx, 800*time.Millisecond)
	start := time.Now()
	_, err = slow(cctx, wrapperspb.String("x"))
	cancel()
	if status.Code(err) != codes.DeadlineExceeded || time.Since(start) > 3*time.Second {
		t.Fatalf("the caller's deadline ends the call: %v after %v", err, time.Since(start))
	}
	if d := <-sawDeadline; d <= 0 || d > 800*time.Millisecond {
		t.Fatalf("the server must see the caller's deadline through the proxy, saw %v", d)
	}

	_, err = rpc.Call[str, str](conn, "demo.v1.Echo", "Missing")(ctx, wrapperspb.String("x"))
	var e *errs.Error
	if status.Code(err) != codes.NotFound || !errors.As(rpc.AsError(err), &e) || e.Code != "NOTE_NOT_FOUND" {
		t.Fatalf("the structured error survives the proxy: %v", err)
	}

	stream, err := rpc.CallServerStream[i32, i32](conn, "demo.v1.Echo", "Count")(ctx, wrapperspb.Int32(50))
	if err != nil {
		t.Fatal(err)
	}
	n := 0
	for {
		v, err := stream.Recv()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil || v.Value != int32(n) {
			t.Fatalf("stream message %d: %v %v", n, v, err)
		}
		n++
	}
	if n != 50 {
		t.Fatalf("streamed %d of 50", n)
	}

	h, err := healthpb.NewHealthClient(conn).Check(ctx, &healthpb.HealthCheckRequest{})
	if err != nil || h.Status != healthpb.HealthCheckResponse_SERVING {
		t.Fatalf("health through the proxy: %v %v", h, err)
	}
}
