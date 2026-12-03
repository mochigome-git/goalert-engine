package realtime

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/coder/websocket/wsjson"
	"go.uber.org/zap"
)

// BroadcastOptions describes a Realtime Broadcast channel.
//
// Topic is the bare topic name (e.g. "service:alert-rules"); the client adds
// the "realtime:" prefix the server expects. Private channels are authorized
// by RLS policies on realtime.messages; the API key must be a JWT that may
// read the topic (the service_role key bypasses RLS).
type BroadcastOptions struct {
	Topic   string
	Private bool
}

const phxClose = "phx_close"
const phxError = "phx_error"

const broadcastRejoinDelay = 5 * time.Second

func wireTopic(topic string) string { return "realtime:" + topic }

// ListenToBroadcast joins a Broadcast channel and calls handler for every
// message on it. It waits for the server's join reply and returns an error
// if the join is refused or times out, so callers can fall back to
// something else. The channel is rejoined automatically after reconnects.
func (client *Client) ListenToBroadcast(opts BroadcastOptions, handler func(event string, payload map[string]any)) error {
	if !client.isClientAlive() {
		return errors.New("client not connected")
	}

	topic := wireTopic(opts.Topic)

	client.mu.Lock()
	client.broadcastHandlers[topic] = handler
	client.mu.Unlock()

	if err := client.joinBroadcast(opts, true); err != nil {
		client.mu.Lock()
		delete(client.broadcastHandlers, topic)
		client.mu.Unlock()
		return err
	}

	client.mu.Lock()
	client.broadcastSubs = append(client.broadcastSubs, opts)
	client.mu.Unlock()
	return nil
}

func (client *Client) nextRef() string {
	client.mu.Lock()
	defer client.mu.Unlock()
	client.refSeq++
	return "b" + strconv.FormatUint(client.refSeq, 10)
}

// looksLikeJWT: only a JWT can be sent as access_token. Newer non-JWT keys
// are authenticated by the apikey query parameter alone.
func looksLikeJWT(key string) bool {
	return strings.Count(key, ".") == 2 && strings.HasPrefix(key, "eyJ")
}

func (client *Client) joinBroadcast(opts BroadcastOptions, wait bool) error {
	ref := client.nextRef()
	topic := wireTopic(opts.Topic)

	payload := map[string]any{
		"config": map[string]any{
			"broadcast":        map[string]any{"ack": false, "self": false},
			"presence":         map[string]any{"key": "", "enabled": false},
			"postgres_changes": []any{},
			"private":          opts.Private,
		},
	}
	if looksLikeJWT(client.ApiKey) {
		payload["access_token"] = client.ApiKey
	}

	msg := map[string]any{
		"topic":    topic,
		"event":    JOIN_EVENT,
		"payload":  payload,
		"ref":      ref,
		"join_ref": ref,
	}

	var reply chan error
	if wait {
		reply = make(chan error, 1)
		client.mu.Lock()
		client.pendingJoins[ref] = reply
		client.mu.Unlock()
		defer func() {
			client.mu.Lock()
			delete(client.pendingJoins, ref)
			client.mu.Unlock()
		}()
	}

	client.mu.Lock()
	conn := client.conn
	ctx := client.ctx
	client.mu.Unlock()
	if conn == nil || ctx == nil {
		return errors.New("joinBroadcast: no active connection")
	}

	writeCtx, cancel := context.WithTimeout(ctx, client.dialTimeout)
	defer cancel()
	if err := wsjson.Write(writeCtx, conn, msg); err != nil {
		return fmt.Errorf("joinBroadcast %s: %w", opts.Topic, err)
	}

	if !wait {
		return nil
	}

	select {
	case err := <-reply:
		return err
	case <-time.After(client.dialTimeout):
		return fmt.Errorf("joinBroadcast %s: no reply within %s", opts.Topic, client.dialTimeout)
	}
}

// rejoinBroadcasts re-joins every Broadcast channel (after a reconnect).
func (client *Client) rejoinBroadcasts() {
	client.mu.Lock()
	subs := append([]BroadcastOptions(nil), client.broadcastSubs...)
	client.mu.Unlock()

	for _, sub := range subs {
		if err := client.joinBroadcast(sub, false); err != nil {
			client.logger.Warn("Broadcast rejoin failed", zap.String("topic", sub.Topic), zap.Error(err))
		}
	}
}

func (client *Client) broadcastOptionsFor(topic string) (BroadcastOptions, bool) {
	client.mu.Lock()
	defer client.mu.Unlock()
	for _, sub := range client.broadcastSubs {
		if wireTopic(sub.Topic) == topic {
			return sub, true
		}
	}
	return BroadcastOptions{}, false
}

// handleBroadcastFrame handles join replies, broadcast messages and channel
// close/error frames for Broadcast channels. Returns true if it consumed msg.
func (client *Client) handleBroadcastFrame(msg map[string]any) bool {
	event, _ := msg["event"].(string)
	topic, _ := msg["topic"].(string)

	switch event {
	case REPLY_EVENT:
		ref, _ := msg["ref"].(string)
		client.mu.Lock()
		ch, ok := client.pendingJoins[ref]
		client.mu.Unlock()
		if !ok {
			return false
		}
		payload, _ := msg["payload"].(map[string]any)
		status, _ := payload["status"].(string)
		if status == "ok" {
			ch <- nil
		} else {
			ch <- fmt.Errorf("join %s refused: %v", topic, payload["response"])
		}
		return true

	case BROADCAST_EVENT:
		client.mu.Lock()
		handler, ok := client.broadcastHandlers[topic]
		client.mu.Unlock()
		if !ok {
			return false
		}
		payload, _ := msg["payload"].(map[string]any)
		bEvent, _ := payload["event"].(string)
		body, _ := payload["payload"].(map[string]any)
		go handler(bEvent, body)
		return true

	case phxClose, phxError:
		opts, ok := client.broadcastOptionsFor(topic)
		if !ok {
			return false
		}
		client.logger.Warn("Broadcast channel closed by server, rejoining",
			zap.String("topic", opts.Topic), zap.String("event", event))
		go func() {
			time.Sleep(broadcastRejoinDelay)
			if !client.isClientAlive() {
				return // the reconnect loop rejoins everything
			}
			if err := client.joinBroadcast(opts, false); err != nil {
				client.logger.Warn("Broadcast rejoin failed", zap.String("topic", opts.Topic), zap.Error(err))
			}
		}()
		return true
	}

	return false
}
