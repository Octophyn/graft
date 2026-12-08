package messaging

import (
	"context"
	"fmt"
	"io"
	"strconv"
	"strings"
	"sync"
	"text/tabwriter"
	"time"
)

// The operator commands for dead-letter topics, run through the application
// binary (graft messaging ..., or GRAFT_TOOL="messaging ..." ./app) so they
// use its broker configuration:
//
//	messaging dlq list <topic> [--limit N] [--wait 5s]
//	messaging dlq replay <topic> [--limit N] [--wait 5s] --yes
//
// <topic> is the original topic; its dead letters are on <topic>.dlq. list
// reads them with a throwaway consumer group of its own (acknowledging there
// consumes nothing for anyone else).
// replay republishes each to the topic it came from (graft-source-topic),
// without the dead-letter headers and with its message id, so an inbox
// de-duplicates; its group is fixed, so a second replay does not resend
// what the first one did. Both need a real broker (Kafka, NATS): the
// in-memory broker lives inside the running application. --wait is how long
// to wait after the last message for another; the first may take up to 10s
// longer while the consumer group joins (Kafka needs a few seconds).
const toolUsage = "messaging dlq list <topic> [--limit N] [--wait 5s] | messaging dlq replay <topic> [--limit N] [--wait 5s] --yes"

// RunTool implements graft.ToolRunner: the "messaging" operator commands.
//
// Internal: part of the protocol between the graft CLI and applications.
func (c *Consumers) RunTool(ctx context.Context, name string, args []string, out io.Writer) (bool, error) {
	if name != "messaging" {
		return false, nil
	}
	if len(args) < 3 || args[0] != "dlq" || (args[1] != "list" && args[1] != "replay") {
		return true, fmt.Errorf("usage: %s", toolUsage)
	}
	op, topic := args[1], args[2]
	limit, wait, yes := 20, 5*time.Second, false
	for i := 3; i < len(args); i++ {
		switch a := args[i]; a {
		case "--yes":
			yes = true
		case "--limit", "--wait":
			if i+1 >= len(args) {
				return true, fmt.Errorf("%s needs a value", a)
			}
			i++
			if a == "--limit" {
				n, err := strconv.Atoi(args[i])
				if err != nil || n < 1 {
					return true, fmt.Errorf("--limit wants a positive number")
				}
				limit = n
			} else {
				d, err := time.ParseDuration(args[i])
				if err != nil || d <= 0 {
					return true, fmt.Errorf("--wait wants a duration such as 5s")
				}
				wait = d
			}
		default:
			return true, fmt.Errorf("unknown argument %s; usage: %s", a, toolUsage)
		}
	}
	if op == "replay" && !yes {
		return true, fmt.Errorf("messaging dlq replay republishes messages: add --yes to confirm")
	}
	if br, ok := c.broker.(Browser); ok && op == "list" {
		msgs, err := br.Browse(ctx, topic+".dlq", limit)
		if err != nil {
			return true, fmt.Errorf("browsing %s.dlq: %w", topic, err)
		}
		printDeadLetters(out, topic, msgs)
		return true, nil
	}
	group := "graft-dlq-replay"
	if op == "list" {
		group = fmt.Sprintf("graft-dlq-peek-%d", time.Now().UnixNano())
	}

	var (
		mu       sync.Mutex
		seen     []Message
		replayed int
		lastErr  error
		started  = time.Now()
		last     time.Time
	)
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	sub, err := c.broker.Subscribe(ctx, SubscribeSpec{Topic: topic + ".dlq", Group: group, StartAt: Earliest, MaxInFlight: 1},
		func(hctx context.Context, d Delivery) {
			mu.Lock()
			defer mu.Unlock()
			last = time.Now()
			m := d.Message
			if op == "list" {
				// The group is this command's alone: acknowledging keeps the
				// broker from redelivering, and consumes nothing for others.
				_ = d.Ack()
				if len(seen) < limit {
					seen = append(seen, m)
				}
				return
			}
			if len(seen) >= limit {
				_ = d.Nack() // over the limit: left for the next replay
				return
			}
			src := m.Headers[HeaderSourceTopic]
			if src == "" {
				src = topic
			}
			h := map[string]string{}
			for k, v := range m.Headers {
				switch k {
				case HeaderError, HeaderAttempts, HeaderSourceTopic, HeaderGroup:
				default:
					h[k] = v
				}
			}
			if err := c.broker.Publish(hctx, Message{Topic: src, Key: m.Key, Headers: h, Body: m.Body}); err != nil {
				lastErr = err
				_ = d.Nack()
				return
			}
			if err := d.Ack(); err != nil {
				lastErr = err
				return
			}
			seen = append(seen, m)
			replayed++
		})
	if err != nil {
		return true, fmt.Errorf("subscribing to %s.dlq: %w", topic, err)
	}
	// Read until --limit messages, or until nothing has arrived for --wait
	// (before the first message: --wait plus the time a group takes to join).
	for {
		time.Sleep(100 * time.Millisecond)
		mu.Lock()
		idle := time.Since(last) > wait
		if last.IsZero() {
			idle = time.Since(started) > wait+10*time.Second
		}
		done := len(seen) >= limit || idle || lastErr != nil
		mu.Unlock()
		if done || ctx.Err() != nil {
			break
		}
	}
	cctx, ccancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer ccancel()
	_ = sub.Close(cctx)

	mu.Lock()
	defer mu.Unlock()
	printDeadLetters(out, topic, seen)
	if op == "replay" {
		fmt.Fprintf(out, "\n%d message(s) republished\n", replayed)
	}
	return true, lastErr
}

func printDeadLetters(out io.Writer, topic string, msgs []Message) {
	tw := tabwriter.NewWriter(out, 0, 4, 2, ' ', 0)
	defer tw.Flush()
	fmt.Fprintln(tw, "ID\tKEY\tFROM\tGROUP\tATTEMPTS\tERROR")
	for _, m := range msgs {
		fmt.Fprintf(tw, "%s\t%s\t%s\t%s\t%s\t%s\n", m.Headers[HeaderID], m.Key, m.Headers[HeaderSourceTopic], m.Headers[HeaderGroup],
			m.Headers[HeaderAttempts], oneLine(m.Headers[HeaderError]))
	}
	if len(msgs) == 0 {
		fmt.Fprintf(tw, "(no dead letters on %s.dlq)\n", topic)
	}
}

func oneLine(s string) string {
	s = strings.Join(strings.Fields(s), " ")
	if len(s) > 100 {
		s = s[:97] + "..."
	}
	return s
}
