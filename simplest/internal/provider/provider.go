// Package provider implements the two supported wire protocols as
// types.Provider implementations: OpenAI-compatible chat completions and
// Google Generative AI (Gemini), both over server-sent events using stdlib
// net/http only.
package provider

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"

	"github.com/AgentDrasil/asgard/simplest/internal/types"
)

const eventBuffer = 64

// CalculateCost fills u.Cost from the model's $/MTok rates.
// If tiered pricing is configured, it selects the tier matching the total input tokens
// (Input + CacheRead + CacheWrite) with the highest InputTokensAbove threshold
// strictly exceeded, falling back to base rates otherwise.
// Port of pi 005af57d8: tier thresholds are exclusive.
func CalculateCost(m *types.Model, u *types.Usage) {
	if m == nil || u == nil {
		return
	}
	rates := m.Cost.ModelCostRates
	if len(m.Cost.Tiers) > 0 {
		totalInput := u.Input + u.CacheRead + u.CacheWrite
		var matchedTier *types.ModelCostTier
		for i := range m.Cost.Tiers {
			tier := &m.Cost.Tiers[i]
			if totalInput > tier.InputTokensAbove {
				if matchedTier == nil || tier.InputTokensAbove > matchedTier.InputTokensAbove {
					matchedTier = tier
				}
			}
		}
		if matchedTier != nil {
			rates = matchedTier.ModelCostRates
		}
	}

	u.Cost.Input = rates.Input / 1e6 * float64(u.Input)
	u.Cost.Output = rates.Output / 1e6 * float64(u.Output)
	u.Cost.CacheRead = rates.CacheRead / 1e6 * float64(u.CacheRead)
	u.Cost.CacheWrite = rates.CacheWrite / 1e6 * float64(u.CacheWrite)
	u.Cost.Total = u.Cost.Input + u.Cost.Output + u.Cost.CacheRead + u.Cost.CacheWrite
}

// HTTPStatusError represents a non-2xx HTTP response from an LLM provider.
type HTTPStatusError struct {
	StatusCode int
	Body       string
	RetryAfter string
	// ShouldRetry mirrors the x-should-retry response header: "true" forces a
	// retry, "false" suppresses it regardless of status.
	ShouldRetry string
	// RetryAfterMs mirrors the retry-after-ms response header (milliseconds).
	RetryAfterMs string
}

func (e *HTTPStatusError) Error() string {
	if e.Body == "" {
		return fmt.Sprintf("provider returned HTTP %d", e.StatusCode)
	}
	return fmt.Sprintf("%d: %s", e.StatusCode, e.Body)
}

// postSSE issues a POST expecting an SSE response. Non-2xx responses are
// converted to HTTPStatusError carrying up to 4000 chars of the body and
// any Retry-After response header.
func postSSE(ctx context.Context, client *http.Client, url string, headers map[string]string, body []byte, beforeRequest func(*http.Request, []byte) ([]byte, error)) (*http.Response, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, url, bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/json")
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	if beforeRequest != nil {
		mutatedBody, err := beforeRequest(req, body)
		if err != nil {
			return nil, err
		}
		if mutatedBody != nil {
			// Update GetBody alongside Body so transport-level retries or
			// redirects replay the mutated body, not the original.
			req.Body = io.NopCloser(bytes.NewReader(mutatedBody))
			req.GetBody = func() (io.ReadCloser, error) {
				return io.NopCloser(bytes.NewReader(mutatedBody)), nil
			}
			req.ContentLength = int64(len(mutatedBody))
		}
	}
	resp, err := client.Do(req)
	if err != nil {
		return nil, err
	}
	if resp.StatusCode < 200 || resp.StatusCode > 299 {
		retryAfter := resp.Header.Get("Retry-After")
		shouldRetry := resp.Header.Get("x-should-retry")
		retryAfterMs := resp.Header.Get("retry-after-ms")
		defer func() { _ = resp.Body.Close() }()
		b, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
		snippet := string(bytes.TrimSpace(b))
		if len(snippet) > 4000 {
			snippet = snippet[:4000]
		}
		return nil, &HTTPStatusError{
			StatusCode:   resp.StatusCode,
			Body:         snippet,
			RetryAfter:   retryAfter,
			ShouldRetry:  shouldRetry,
			RetryAfterMs: retryAfterMs,
		}
	}
	return resp, nil
}

// scanSSE calls fn for each "data:" payload line in the SSE stream.
func scanSSE(resp *http.Response, fn func(payload string) error) error {
	defer func() { _ = resp.Body.Close() }()
	sc := bufio.NewScanner(resp.Body)
	sc.Buffer(make([]byte, 64*1024), 16*1024*1024)
	for sc.Scan() {
		line := sc.Text()
		if !strings.HasPrefix(line, "data:") {
			continue
		}
		payload := strings.TrimSpace(line[len("data:"):])
		if payload == "" {
			continue
		}
		if err := fn(payload); err != nil {
			return err
		}
	}
	return sc.Err()
}

// streamContext reports whether ctx is still alive; used to distinguish
// aborts from errors at stream end.
func streamAborted(ctx context.Context) bool {
	return ctx.Err() != nil
}

// emitter builds the streaming AssistantMessage and emits protocol events.
// It tracks the currently open text/thinking block so block switches emit
// matching *_end events as the stream progresses.
type emitter struct {
	ch     chan types.AssistantMessageEvent
	out    *types.AssistantMessage
	open   int    // index of the open block; -1 when none
	openKd string // "text" | "thinking" | ""
}

func newEmitter(ch chan types.AssistantMessageEvent) *emitter {
	// Timestamp is stamped at message creation (request start), not at stream
	// end, so terminal metadata and dedupe rules can reason about when the
	// response was requested. The agent loop relies on this to decide whether
	// it may attach its own duration (pi 36a686ee8).
	return &emitter{
		ch:   ch,
		out:  &types.AssistantMessage{Timestamp: time.Now().UnixMilli()},
		open: -1,
	}
}

func (em *emitter) send(ev types.AssistantMessageEvent) { em.ch <- ev }

func (em *emitter) snapshotOut() *types.AssistantMessage {
	if em.out == nil {
		return nil
	}
	cp := *em.out
	cp.Content = append([]types.AssistantContent{}, em.out.Content...)
	return &cp
}

func (em *emitter) partial(kind types.AssistantMessageEventKind, idx int, delta, content string, tc *types.ToolCall) {
	em.send(types.Partial{
		Kind:         kind,
		ContentIndex: idx,
		Delta:        delta,
		Content:      content,
		ToolCall:     tc,
		Partial:      em.snapshotOut(),
	})
}

func (em *emitter) start(api, provider, model string) {
	em.out.API = api
	em.out.Provider = provider
	em.out.Model = model
	em.partial(types.EvStart, 0, "", "", nil)
}

// closeOpen terminates the currently open text/thinking block, if any.
func (em *emitter) closeOpen() {
	if em.open < 0 {
		return
	}
	idx := em.open
	switch b := em.out.Content[idx].(type) {
	case types.TextContent:
		em.partial(types.EvTextEnd, idx, "", b.Text, nil)
	case types.ThinkingContent:
		em.partial(types.EvThinkingEnd, idx, "", b.Thinking, nil)
	}
	em.open = -1
	em.openKd = ""
}

func (em *emitter) textDelta(delta string) {
	if em.open < 0 || em.openKd != "text" {
		em.closeOpen()
		em.out.Content = append(em.out.Content, types.TextContent{Type: types.TypeText})
		em.open = len(em.out.Content) - 1
		em.openKd = "text"
		em.partial(types.EvTextStart, em.open, "", "", nil)
	}
	b := em.out.Content[em.open].(types.TextContent)
	b.Text += delta
	em.out.Content[em.open] = b
	em.partial(types.EvTextDelta, em.open, delta, "", nil)
}

func (em *emitter) thinkingDelta(delta, signature string) {
	if em.open < 0 || em.openKd != "thinking" {
		em.closeOpen()
		em.out.Content = append(em.out.Content, types.ThinkingContent{Type: types.TypeThinking})
		em.open = len(em.out.Content) - 1
		em.openKd = "thinking"
		em.partial(types.EvThinkingStart, em.open, "", "", nil)
	}
	b := em.out.Content[em.open].(types.ThinkingContent)
	b.Thinking += delta
	if signature != "" {
		b.Signature = signature
	}
	em.out.Content[em.open] = b
	em.partial(types.EvThinkingDelta, em.open, delta, "", nil)
}

// appendToolCall adds a new tool call block and emits toolcall_start.
func (em *emitter) appendToolCall(tc types.ToolCall) int {
	em.closeOpen()
	em.out.Content = append(em.out.Content, tc)
	idx := len(em.out.Content) - 1
	t := tc
	em.partial(types.EvToolcallStart, idx, "", "", &t)
	return idx
}

// toolCallDelta updates the tool call block at idx with an argument fragment
// and emits toolcall_delta.
func (em *emitter) toolCallDelta(idx int, delta string, argsSoFar json.RawMessage) {
	tc := em.out.Content[idx].(types.ToolCall)
	tc.Arguments = argsSoFar
	em.out.Content[idx] = tc
	t := tc
	em.partial(types.EvToolcallDelta, idx, delta, "", &t)
}

// toolCallEnd finalizes the block at idx and emits toolcall_end.
func (em *emitter) toolCallEnd(idx int) {
	tc := em.out.Content[idx].(types.ToolCall)
	t := tc
	em.partial(types.EvToolcallEnd, idx, "", "", &t)
}

func (em *emitter) done(reason types.StopReason) {
	em.closeOpen()
	em.out.StopReason = reason
	em.ch <- types.DoneEvent{Kind: types.EvDone, Reason: reason, Message: em.out}
}

// fail terminates the stream with an error event. Aborted contexts yield
// reason "aborted", everything else "error".
func (em *emitter) fail(ctx context.Context, err error) {
	em.closeOpen()
	reason := types.StopError
	if streamAborted(ctx) {
		reason = types.StopAborted
	}
	em.out.StopReason = reason
	if err != nil {
		em.out.ErrorMessage = err.Error()
	}
	em.ch <- types.StreamErrorEvent{Kind: types.EvStreamError, Reason: reason, Message: em.out}
}
