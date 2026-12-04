package agent

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/AgentDrasil/asgard/simplest/internal/provider"
	"github.com/AgentDrasil/asgard/simplest/internal/types"
)

// --- fakes ---

// fakeProvider plays a scripted list of assistant responses, one per call.
type fakeProvider struct {
	mu        sync.Mutex
	responses []*types.AssistantMessage
	calls     int
	contexts  []*types.Context
	options   []*types.StreamOptions
	models    []*types.Model
}

func (f *fakeProvider) Stream(ctx context.Context, model *types.Model, cx *types.Context, opts *types.StreamOptions) <-chan types.AssistantMessageEvent {
	f.mu.Lock()
	i := f.calls
	f.calls++
	f.contexts = append(f.contexts, cx)
	f.options = append(f.options, opts)
	f.models = append(f.models, model)
	f.mu.Unlock()

	ch := make(chan types.AssistantMessageEvent, 8)
	requestStart := time.Now().UnixMilli()
	go func() {
		defer close(ch)
		partial := &types.AssistantMessage{Timestamp: requestStart}
		ch <- types.Partial{Kind: types.EvStart, Partial: partial}
		if i >= len(f.responses) || f.responses[i] == nil {
			errMsg := &types.AssistantMessage{
				Content: []types.AssistantContent{}, StopReason: types.StopError,
				ErrorMessage: "no scripted response", Timestamp: requestStart,
			}
			ch <- types.StreamErrorEvent{Kind: types.EvStreamError, Reason: types.StopError, Message: errMsg}
			return
		}
		resp := f.responses[i]
		// Real providers stamp the response at request start; the agent loop
		// uses that to decide whether it may attach a duration.
		resp.Timestamp = requestStart
		if len(resp.Content) > 0 {
			ch <- types.Partial{Kind: types.EvTextDelta, ContentIndex: 0, Delta: "x", Partial: partial}
		}
		ch <- types.DoneEvent{Kind: types.EvDone, Reason: resp.StopReason, Message: resp}
	}()
	return ch
}

func textMsg(text string) *types.AssistantMessage {
	return &types.AssistantMessage{
		Content:    []types.AssistantContent{types.TextContent{Type: "text", Text: text}},
		StopReason: types.StopStop,
		Timestamp:  1,
	}
}

func toolCallMsg(calls ...types.ToolCall) *types.AssistantMessage {
	content := []types.AssistantContent{}
	for _, tc := range calls {
		content = append(content, tc)
	}
	return &types.AssistantMessage{
		Content:    content,
		StopReason: types.StopToolUse,
		Timestamp:  1,
	}
}

func call(id, name, argsJSON string) types.ToolCall {
	return types.ToolCall{Type: "toolCall", ID: id, Name: name, Arguments: json.RawMessage(argsJSON)}
}

// recordingTool executes and records invocations.
type recordingTool struct {
	name            string
	mode            types.ToolExecutionMode
	output          string
	err             error
	onStart         func()
	executions      []string // tool call ids in completion order
	started         chan string
	nilResult       bool
	panicValue      any
	panicParameters any
}

func newRecordingTool(name string) *recordingTool {
	return &recordingTool{name: name, output: "ok:" + name, started: make(chan string, 16)}
}

func (t *recordingTool) Name() string        { return t.name }
func (t *recordingTool) Description() string { return "desc" }
func (t *recordingTool) Label() string       { return t.name }
func (t *recordingTool) Parameters() json.RawMessage {
	if t.panicParameters != nil {
		panic(t.panicParameters)
	}
	return json.RawMessage(`{"type":"object","properties":{"x":{"type":"string"}}}`)
}
func (t *recordingTool) PromptSnippet() string                  { return "" }
func (t *recordingTool) PromptGuidelines() []string             { return nil }
func (t *recordingTool) ExecutionMode() types.ToolExecutionMode { return t.mode }

func (t *recordingTool) Execute(ctx context.Context, id string, args json.RawMessage, onUpdate types.UpdateFunc) (*types.ToolResult, error) {
	t.started <- id
	if t.panicValue != nil {
		panic(t.panicValue)
	}
	if t.onStart != nil {
		t.onStart()
	}
	if onUpdate != nil {
		onUpdate(&types.ToolResult{Content: []types.AssistantContent{types.TextContent{Type: "text", Text: "partial"}}})
	}
	t.executions = append(t.executions, id)
	if t.err != nil {
		return nil, t.err
	}
	if t.nilResult {
		return nil, nil
	}
	return &types.ToolResult{
		Content: []types.AssistantContent{types.TextContent{Type: "text", Text: t.output}},
	}, nil
}

func baseRequest(p types.Provider, tools ...types.AgentTool) Request {
	return Request{
		SystemPrompt: "sys",
		Messages:     []types.Message{&types.UserMessage{Content: types.TextOnly("go"), Timestamp: 1}},
		Model:        &types.Model{ID: "m", API: types.APIOpenAICompat, Provider: "p", ContextWindow: 100000},
		Provider:     p,
		Tools:        tools,
	}
}

func collect(t *testing.T, ch <-chan types.AgentEvent) ([]types.AgentEvent, *types.AgentEvent) {
	t.Helper()
	var all []types.AgentEvent
	for ev := range ch {
		all = append(all, ev)
		if ev.Kind == types.AgentEnd {
			return all, &ev
		}
	}
	t.Fatal("channel closed without agent_end")
	return nil, nil
}

func kinds(evs []types.AgentEvent) string {
	s := ""
	for _, e := range evs {
		if s != "" {
			s += ","
		}
		s += string(e.Kind)
	}
	return s
}

// --- tests ---

func TestRunTextOnlySingleTurn(t *testing.T) {
	fp := &fakeProvider{responses: []*types.AssistantMessage{textMsg("done")}}
	evs, end := collect(t, Run(context.Background(), baseRequest(fp)))

	want := "agent_start,turn_start,message_start,message_update,message_end,turn_end,agent_end"
	if got := kinds(evs); got != want {
		t.Fatalf("events:\n got %s\nwant %s", got, want)
	}
	if len(end.Messages) != 1 {
		t.Fatalf("agent_end messages = %d", len(end.Messages))
	}
}

func TestRunLoopWithToolCall(t *testing.T) {
	tool := newRecordingTool("read")
	fp := &fakeProvider{responses: []*types.AssistantMessage{
		toolCallMsg(call("c1", "read", `{"x":"y"}`)),
		textMsg("final"),
	}}
	req := baseRequest(fp, tool)
	evs, end := collect(t, Run(context.Background(), req))

	got := kinds(evs)
	for _, want := range []string{"tool_execution_start", "tool_execution_update", "tool_execution_end", "message_end"} {
		if !contains(got, want) {
			t.Fatalf("missing %s in %s", want, got)
		}
	}
	if len(tool.executions) != 1 || tool.executions[0] != "c1" {
		t.Fatalf("tool executions: %v", tool.executions)
	}
	if len(end.Messages) != 3 { // assistant + toolResult + assistant
		t.Fatalf("messages = %d: %+v", len(end.Messages), end.Messages)
	}
	trm, ok := end.Messages[1].(*types.ToolResultMessage)
	if !ok || trm.ToolCallID != "c1" || trm.IsError {
		t.Fatalf("tool result message wrong: %+v", end.Messages[1])
	}
	blocks, _ := types.DecodeToolResultContent(trm.Content)
	if types.StringContentOf(blocks) != "ok:read" {
		t.Fatalf("tool result content: %q", types.StringContentOf(blocks))
	}

	// The second provider call must include the tool result in context.
	second := fp.contexts[1]
	if n := len(second.Messages); n == 0 {
		t.Fatal("second call context empty")
	}
	lastIsToolResult := false
	for _, m := range second.Messages {
		if _, ok := m.(*types.ToolResultMessage); ok {
			lastIsToolResult = true
		}
	}
	if !lastIsToolResult {
		t.Fatal("tool result not in second-turn context")
	}
}

func contains(s, sub string) bool {
	return strings.Contains(s, sub)
}

func TestUnknownToolFailsWithoutExecuting(t *testing.T) {
	fp := &fakeProvider{responses: []*types.AssistantMessage{
		toolCallMsg(call("c1", "nope", `{}`)),
		textMsg("recovered"),
	}}
	evs, _ := collect(t, Run(context.Background(), baseRequest(fp)))
	var endEv *types.AgentEvent
	var toolRes *types.ToolResultMessage
	for _, e := range evs {
		if e.Kind == types.AgentEnd {
			endEv = &e
		}
		if e.Kind == types.MessageEnd && e.ToolMsg != nil && e.ToolMsg.IsError {
			toolRes = e.ToolMsg
		}
	}
	if endEv == nil || len(endEv.Messages) != 3 {
		t.Fatalf("run should continue after unknown tool: %+v", endEv)
	}
	if toolRes == nil || toolRes.ToolName != "nope" {
		t.Fatalf("expected error tool result for unknown tool: %+v", toolRes)
	}
}

func TestBeforeHookBlocksTool(t *testing.T) {
	tool := newRecordingTool("bash")
	fp := &fakeProvider{responses: []*types.AssistantMessage{
		toolCallMsg(call("c1", "bash", `{}`)),
		textMsg("after block"),
	}}
	req := baseRequest(fp, tool)
	req.BeforeToolCall = func(in BeforeToolCallInput) *BeforeToolCallDecision {
		return &BeforeToolCallDecision{Block: true, Reason: "not allowed"}
	}
	evs, end := collect(t, Run(context.Background(), req))

	if len(tool.executions) != 0 {
		t.Fatal("blocked tool must not execute")
	}
	var trm *types.ToolResultMessage
	for _, e := range evs {
		if e.Kind == types.MessageEnd && e.ToolMsg != nil {
			trm = e.ToolMsg
		}
	}
	if trm == nil || !trm.IsError {
		t.Fatal("blocked call should yield error tool result")
	}
	blocks, _ := types.DecodeToolResultContent(trm.Content)
	if types.StringContentOf(blocks) != "not allowed" {
		t.Fatalf("block reason lost: %q", types.StringContentOf(blocks))
	}
	if len(end.Messages) != 3 {
		t.Fatalf("loop should continue after block: %d msgs", len(end.Messages))
	}
}

func TestAfterHookOverridesResult(t *testing.T) {
	tool := newRecordingTool("edit")
	fp := &fakeProvider{responses: []*types.AssistantMessage{
		toolCallMsg(call("c1", "edit", `{}`)),
		textMsg("done"),
	}}
	req := baseRequest(fp, tool)
	req.AfterToolCall = func(in AfterToolCallInput) *AfterToolCallOverride {
		isErr := true
		return &AfterToolCallOverride{
			Content: []types.AssistantContent{types.TextContent{Type: "text", Text: "replaced"}},
			IsError: &isErr,
		}
	}
	evs, _ := collect(t, Run(context.Background(), req))
	var trm *types.ToolResultMessage
	for _, e := range evs {
		if e.Kind == types.MessageEnd && e.ToolMsg != nil {
			trm = e.ToolMsg
		}
	}
	if trm == nil || !trm.IsError {
		t.Fatal("override isError not applied")
	}
	blocks, _ := types.DecodeToolResultContent(trm.Content)
	if types.StringContentOf(blocks) != "replaced" {
		t.Fatalf("content override not applied: %q", types.StringContentOf(blocks))
	}
}

func TestTerminateStopsLoop(t *testing.T) {
	tool := newRecordingTool("exit")
	fp := &fakeProvider{responses: []*types.AssistantMessage{
		toolCallMsg(call("c1", "exit", `{}`)),
		textMsg("never"),
	}}
	tool.output = "" // replaced below via hook terminate
	req := baseRequest(fp, tool)
	req.AfterToolCall = func(in AfterToolCallInput) *AfterToolCallOverride {
		return &AfterToolCallOverride{Terminate: true}
	}
	evs, end := collect(t, Run(context.Background(), req))
	if fp.calls != 1 {
		t.Fatalf("loop must not call provider again after terminate, calls=%d", fp.calls)
	}
	if kinds(evs) == "" || len(end.Messages) != 2 {
		t.Fatalf("unexpected run shape: %d msgs", len(end.Messages))
	}
}

func TestLengthStopFailsAllToolCalls(t *testing.T) {
	tool := newRecordingTool("write")
	msg := toolCallMsg(call("c1", "write", `{`), call("c2", "write", `{}`))
	msg.StopReason = types.StopLength
	fp := &fakeProvider{responses: []*types.AssistantMessage{msg, textMsg("retry")}}
	evs, _ := collect(t, Run(context.Background(), baseRequest(fp, tool)))

	if len(tool.executions) != 0 {
		t.Fatal("length-stopped tool calls must not execute")
	}
	errorCount := 0
	for _, e := range evs {
		if e.Kind == types.ToolExecutionEnd && e.IsError {
			errorCount++
		}
	}
	if errorCount != 2 {
		t.Fatalf("want 2 failed tool calls, got %d", errorCount)
	}
}

func TestErrorStopEndsRunImmediately(t *testing.T) {
	fp := &fakeProvider{responses: []*types.AssistantMessage{
		{Content: []types.AssistantContent{}, StopReason: types.StopError, ErrorMessage: "boom"},
		textMsg("never"),
	}}
	evs, end := collect(t, Run(context.Background(), baseRequest(fp)))
	if fp.calls != 1 {
		t.Fatalf("calls = %d", fp.calls)
	}
	if got := kinds(evs); !contains(got, "turn_end") || !contains(got, "agent_end") {
		t.Fatalf("events: %s", got)
	}
	if len(end.Messages) != 1 || end.Messages[0].MessageRole() != types.RoleAssistant {
		t.Fatalf("agent_end messages wrong: %+v", end.Messages)
	}
}

func TestSequentialExecutionForcedByToolMode(t *testing.T) {
	slow := newRecordingTool("slow")
	fast := newRecordingTool("fast")
	slow.mode = types.ExecutionSequential
	fp := &fakeProvider{responses: []*types.AssistantMessage{
		toolCallMsg(call("c1", "slow", `{}`), call("c2", "fast", `{}`)),
		textMsg("fin"),
	}}
	evs, _ := collect(t, Run(context.Background(), baseRequest(fp, slow, fast)))

	// Sequential mode: execution starts are ordered and first completes before second starts.
	var order []string
	for _, e := range evs {
		switch e.Kind {
		case types.ToolExecutionStart:
			order = append(order, "start:"+e.ToolName)
		case types.ToolExecutionEnd:
			order = append(order, "end:"+e.ToolName)
		}
	}
	want := []string{"start:slow", "end:slow", "start:fast", "end:fast"}
	if fmt.Sprint(order) != fmt.Sprint(want) {
		t.Fatalf("sequential order wrong: %v", order)
	}
}

// waitTool blocks inside Execute until released, recording entry.
type waitTool struct {
	tool    *recordingTool
	inside  chan struct{}
	release chan struct{}
}

func (w *waitTool) Name() string                           { return w.tool.Name() }
func (w *waitTool) Description() string                    { return w.tool.Description() }
func (w *waitTool) Label() string                          { return w.tool.Label() }
func (w *waitTool) Parameters() json.RawMessage            { return w.tool.Parameters() }
func (w *waitTool) PromptSnippet() string                  { return "" }
func (w *waitTool) PromptGuidelines() []string             { return nil }
func (w *waitTool) ExecutionMode() types.ToolExecutionMode { return types.ExecutionParallel }

func (w *waitTool) Execute(ctx context.Context, id string, args json.RawMessage, onUpdate types.UpdateFunc) (*types.ToolResult, error) {
	w.inside <- struct{}{}
	select {
	case <-w.release:
	case <-ctx.Done():
	}
	return &types.ToolResult{
		Content: []types.AssistantContent{types.TextContent{Type: "text", Text: "ok:" + id}},
	}, nil
}

func TestParallelExecutionOverlaps(t *testing.T) {
	inside := make(chan struct{}, 2)
	release := make(chan struct{})
	a := &waitTool{tool: newRecordingTool("a"), inside: inside, release: release}
	bb := &waitTool{tool: newRecordingTool("b"), inside: inside, release: release}

	fp := &fakeProvider{responses: []*types.AssistantMessage{
		toolCallMsg(call("c1", "a", `{}`), call("c2", "b", `{}`)),
		textMsg("fin"),
	}}

	// Fail the test if the second tool never enters Execute concurrently.
	go func() {
		<-inside
		<-inside
		close(release)
	}()

	evs, end := collect(t, Run(context.Background(), baseRequest(fp, a, bb)))
	starts := 0
	for _, e := range evs {
		if e.Kind == types.ToolExecutionStart {
			starts++
		}
	}
	if starts != 2 || len(end.Messages) != 4 {
		t.Fatalf("starts=%d msgs=%d", starts, len(end.Messages))
	}
}

func TestSteeringQueueInjectsMessages(t *testing.T) {
	fp := &fakeProvider{responses: []*types.AssistantMessage{
		textMsg("first answer"),
		textMsg("second answer"),
	}}
	req := baseRequest(fp)
	drains := 0
	req.GetSteeringMessages = func() []types.Message {
		drains++
		if drains == 2 { // drained once at start, once after turn 1
			return []types.Message{&types.UserMessage{Content: types.TextOnly("steer!"), Timestamp: 9}}
		}
		return nil
	}
	_, end := collect(t, Run(context.Background(), req))
	if fp.calls != 2 {
		t.Fatalf("steering should trigger another turn, calls=%d", fp.calls)
	}
	if len(end.Messages) != 3 { // assistant + steered user msg + assistant
		t.Fatalf("messages = %d", len(end.Messages))
	}
	u, ok := end.Messages[1].(*types.UserMessage)
	if !ok {
		t.Fatalf("second message should be steered user msg, got %T", end.Messages[1])
	}
	if types.StringContentOf(mustDecodeUser(u.Content)) != "steer!" {
		t.Fatal("steered content wrong")
	}
}

func TestFollowUpQueueContinuesAfterStop(t *testing.T) {
	fp := &fakeProvider{responses: []*types.AssistantMessage{
		textMsg("one"),
		textMsg("two"),
	}}
	req := baseRequest(fp)
	followed := false
	req.GetFollowUpMessages = func() []types.Message {
		if followed {
			return nil
		}
		followed = true
		return []types.Message{&types.UserMessage{Content: types.TextOnly("follow-up"), Timestamp: 9}}
	}
	_, end := collect(t, Run(context.Background(), req))
	if fp.calls != 2 || len(end.Messages) != 3 {
		t.Fatalf("follow-up not processed: calls=%d msgs=%d", fp.calls, len(end.Messages))
	}
}

func TestAgent_FinishTurn_End(t *testing.T) {
	t.Parallel()
	tool := newRecordingTool("read")
	fp := &fakeProvider{responses: []*types.AssistantMessage{
		toolCallMsg(call("c1", "read", `{}`)),
		textMsg("never reached"),
	}}
	req := baseRequest(fp, tool)
	var calledSummary *TurnSummary
	req.FinishTurn = func(s TurnSummary) *FinishTurnDecision {
		calledSummary = &s
		return &FinishTurnDecision{Action: FinishTurnEnd}
	}
	evs, end := collect(t, Run(context.Background(), req))
	require.NotNil(t, calledSummary)
	assert.Equal(t, 1, fp.calls, "should stop after first turn when FinishTurnEnd returned")
	require.Len(t, end.Messages, 2, "assistant + tool result")

	// Verify turn_end was emitted
	var turnEndCount int
	for _, ev := range evs {
		if ev.Kind == types.TurnEnd {
			turnEndCount++
		}
	}
	assert.Equal(t, 1, turnEndCount)
}

func TestAgent_FinishTurn_Continue(t *testing.T) {
	t.Parallel()
	// Model does NOT call any tools, but FinishTurn returns FinishTurnContinue on turn 1
	fp := &fakeProvider{responses: []*types.AssistantMessage{
		textMsg("turn 1 text without tools"),
		textMsg("turn 2 text"),
	}}
	req := baseRequest(fp)
	turnCount := 0
	req.FinishTurn = func(s TurnSummary) *FinishTurnDecision {
		turnCount++
		if turnCount == 1 {
			return &FinishTurnDecision{Action: FinishTurnContinue}
		}
		return &FinishTurnDecision{Action: FinishTurnEnd}
	}
	_, end := collect(t, Run(context.Background(), req))
	assert.Equal(t, 2, fp.calls, "FinishTurnContinue should trigger next assistant turn")
	assert.Equal(t, 2, turnCount)
	assert.Len(t, end.Messages, 2, "turn 1 msg + turn 2 msg")
}

func TestAgent_FinishTurn_CalledOnError(t *testing.T) {
	t.Parallel()
	fp := &fakeProvider{responses: []*types.AssistantMessage{
		{
			Content:      []types.AssistantContent{},
			StopReason:   types.StopError,
			ErrorMessage: "something went wrong",
			Timestamp:    1,
		},
	}}
	req := baseRequest(fp)
	var calledSummary *TurnSummary
	req.FinishTurn = func(s TurnSummary) *FinishTurnDecision {
		calledSummary = &s
		// Returning FinishTurnContinue must be ignored on error turns
		return &FinishTurnDecision{Action: FinishTurnContinue}
	}
	_, end := collect(t, Run(context.Background(), req))
	require.NotNil(t, calledSummary, "FinishTurn must be called even on error")
	require.NotNil(t, calledSummary.Message)
	assert.Equal(t, types.StopError, calledSummary.Message.StopReason)
	assert.Equal(t, 1, fp.calls, "run must terminate on error even if FinishTurn returned continue")
	assert.Len(t, end.Messages, 1)
}

func TestValidationFailureProducesErrorResult(t *testing.T) {
	tool := newRecordingTool("read")
	fp := &fakeProvider{responses: []*types.AssistantMessage{
		toolCallMsg(call("c1", "read", `{"wrong":true}`)),
		textMsg("ok"),
	}}
	req := baseRequest(fp, tool)
	req.Validate = func(args json.RawMessage, parameters json.RawMessage) error {
		return fmt.Errorf("invalid arguments")
	}
	evs, _ := collect(t, Run(context.Background(), req))
	if len(tool.executions) != 0 {
		t.Fatal("validation failure must prevent execution")
	}
	for _, e := range evs {
		if e.Kind == types.ToolExecutionEnd && !e.IsError {
			t.Fatal("validation failure should produce error result")
		}
	}
}

func TestConvertToLlmAppliedAtBoundary(t *testing.T) {
	fp := &fakeProvider{responses: []*types.AssistantMessage{textMsg("hi")}}
	req := baseRequest(fp)
	req.ConvertToLlm = func(msgs []types.Message) ([]types.Message, error) {
		return append([]types.Message{}, msgs...), nil
	}
	collect(t, Run(context.Background(), req))
	if len(fp.contexts) == 0 || len(fp.contexts[0].Messages) == 0 {
		t.Fatal("provider context empty")
	}
	if fp.contexts[0].SystemPrompt != "sys" {
		t.Fatalf("system prompt missing")
	}
}

func TestConvertToLlmErrorSyntheticMetadata(t *testing.T) {
	t.Parallel()

	fp := &fakeProvider{responses: []*types.AssistantMessage{textMsg("never")}}
	req := baseRequest(fp)
	req.ThinkingLevel = types.ThinkingHigh
	req.ConvertToLlm = func(msgs []types.Message) ([]types.Message, error) {
		return nil, fmt.Errorf("convert failed")
	}

	_, end := collect(t, Run(context.Background(), req))
	require.NotNil(t, end)
	require.Len(t, end.Messages, 1, "only the synthetic error message is produced")
	am, ok := end.Messages[0].(*types.AssistantMessage)
	require.True(t, ok)
	assert.Equal(t, types.StopError, am.StopReason)
	assert.Equal(t, "convert failed", am.ErrorMessage)
	assert.Equal(t, types.ThinkingHigh, am.ThinkingLevel,
		"synthetic terminal errors still record the requested thinking level")
	assert.Nil(t, am.DurationMs, "no provider request happened, so there is no duration")
	assert.Equal(t, 0, fp.calls)
}

func TestAutoCompactTriggersSummary(t *testing.T) {
	tool := newRecordingTool("read")
	fp := &fakeProvider{responses: []*types.AssistantMessage{
		toolCallMsg(call("c1", "read", `{}`)),
		textMsg("two"),
	}}
	longUser := &types.UserMessage{Content: types.TextOnly(strings.Repeat("filler ", 60)), Timestamp: 1}
	req := Request{
		SystemPrompt: "sys",
		Messages:     []types.Message{longUser},
		Model:        &types.Model{ID: "m", API: types.APIOpenAICompat, Provider: "p", ContextWindow: 10},
		Provider:     fp,
		Tools:        []types.AgentTool{tool},
	}
	req.AutoCompact = &AutoCompactConfig{
		ThresholdFrac: 0.5,
		Summarize: func(ctx context.Context, msgs []types.Message) (string, error) {
			return "the summary", nil
		},
	}
	compactedAt := -1
	origSummarize := req.AutoCompact.Summarize
	req.AutoCompact.Summarize = func(ctx context.Context, msgs []types.Message) (string, error) {
		if compactedAt < 0 {
			compactedAt = fp.calls
		}
		return origSummarize(ctx, msgs)
	}
	_, end := collect(t, Run(context.Background(), req))
	if compactedAt != 0 {
		t.Fatalf("compaction should run before the next provider call, ran at call %d", compactedAt)
	}
	// The next turn context should be just the summary user message.
	ctx2 := fp.contexts[1]
	if len(ctx2.Messages) != 1 {
		t.Fatalf("post-compaction context should be [summary], got %d", len(ctx2.Messages))
	}
	u, ok := ctx2.Messages[0].(*types.UserMessage)
	if !ok {
		t.Fatalf("summary should be a user message, got %T", ctx2.Messages[0])
	}
	blocks, _ := types.DecodeUserContent(u.Content)
	text := types.StringContentOf(blocks)
	if !strings.Contains(text, "the summary") || !strings.Contains(text, "<summary>") {
		t.Fatalf("summary framing wrong: %q", text)
	}
	if len(end.Messages) == 0 {
		t.Fatal("no messages produced")
	}
}

func TestContextCancellationAborts(t *testing.T) {
	tool := newRecordingTool("slow")
	fp := &fakeProvider{responses: []*types.AssistantMessage{
		toolCallMsg(call("c1", "slow", `{}`)),
	}}
	ctx, cancel := context.WithCancel(context.Background())
	tool.onStart = cancel
	tool.err = fmt.Errorf("cancelled")
	evs, end := collect(t, Run(ctx, baseRequest(fp, tool)))
	if len(evs) == 0 || end == nil {
		t.Fatal("must still deliver agent_end after cancellation")
	}
	if fp.calls != 1 {
		t.Fatalf("calls=%d", fp.calls)
	}
}

func mustDecodeUser(raw json.RawMessage) []types.AssistantContent {
	blocks, _ := types.DecodeUserContent(raw)
	return blocks
}

func TestAgent_PrepareRequest_CalledBeforeStream(t *testing.T) {
	t.Parallel()

	t.Run("dynamic modification persists across turns", func(t *testing.T) {
		t.Parallel()

		tool := newRecordingTool("tool1")
		fp := &fakeProvider{responses: []*types.AssistantMessage{
			toolCallMsg(call("c1", "tool1", `{}`)),
			textMsg("done"),
		}}
		req := baseRequest(fp, tool)
		req.ThinkingLevel = types.ThinkingOff

		var callCount int
		req.PrepareRequest = func(r *Request) *Request {
			callCount++
			cloned := *r
			cloned.ThinkingLevel = types.ThinkingHigh
			return &cloned
		}

		_, end := collect(t, Run(context.Background(), req))
		require.NotNil(t, end)
		assert.Equal(t, 2, fp.calls)
		assert.Equal(t, 2, callCount)
		require.Len(t, fp.options, 2)
		assert.Equal(t, types.ThinkingHigh, fp.options[0].ThinkingLevel)
		assert.Equal(t, types.ThinkingHigh, fp.options[1].ThinkingLevel)
	})

	t.Run("returning nil keeps original config without panic", func(t *testing.T) {
		t.Parallel()

		fp := &fakeProvider{responses: []*types.AssistantMessage{
			textMsg("hello"),
		}}
		req := baseRequest(fp)
		req.ThinkingLevel = types.ThinkingMedium

		var callCount int
		req.PrepareRequest = func(r *Request) *Request {
			callCount++
			return nil
		}

		_, end := collect(t, Run(context.Background(), req))
		require.NotNil(t, end)
		assert.Equal(t, 1, fp.calls)
		assert.Equal(t, 1, callCount)
		require.Len(t, fp.options, 1)
		assert.Equal(t, types.ThinkingMedium, fp.options[0].ThinkingLevel)
	})

	t.Run("replacing Tools rebuilds toolsByName", func(t *testing.T) {
		t.Parallel()

		// Tool set swapped via PrepareRequest: the new tool must resolve and the
		// removed one must not (regression cover for toolIndex(nextReq.Tools)).
		newTool := newRecordingTool("replacement")
		fp := &fakeProvider{responses: []*types.AssistantMessage{
			toolCallMsg(call("c1", "replacement", `{}`)),
			textMsg("done"),
		}}
		req := baseRequest(fp, newRecordingTool("original"))

		req.PrepareRequest = func(r *Request) *Request {
			cloned := *r
			cloned.Tools = []types.AgentTool{newTool}
			return &cloned
		}

		evs, end := collect(t, Run(context.Background(), req))
		require.NotNil(t, end)
		// The replacement tool executed exactly once and the run completed normally.
		assert.Equal(t, []string{"c1"}, newTool.executions)
		foundTR := false
		for _, ev := range evs {
			if ev.Kind == types.AgentEnd {
				for _, m := range ev.Messages {
					if tr, ok := m.(*types.ToolResultMessage); ok {
						foundTR = !tr.IsError
					}
				}
			}
		}
		assert.True(t, foundTR, "replacement tool must have resolved and succeeded")
	})
}

func TestAgent_PrepareNextTurn_OnlyOnContinuation(t *testing.T) {
	t.Parallel()

	t.Run("Case A: single turn ends without tools, hook not called", func(t *testing.T) {
		t.Parallel()

		fp := &fakeProvider{responses: []*types.AssistantMessage{
			textMsg("done immediately"),
		}}
		req := baseRequest(fp)

		var hookCalled bool
		req.PrepareNextTurn = func(turnIndex int) ([]types.Message, error) {
			hookCalled = true
			return nil, nil
		}
		req.FinishTurn = func(s TurnSummary) *FinishTurnDecision {
			return &FinishTurnDecision{Action: FinishTurnEnd}
		}

		_, end := collect(t, Run(context.Background(), req))
		require.NotNil(t, end)
		assert.False(t, hookCalled, "PrepareNextTurn must not be called when turn is ending without continuation")
		assert.Equal(t, 1, fp.calls)
	})

	t.Run("Case B: tool call continues, hook called and extra message injected into context", func(t *testing.T) {
		t.Parallel()

		tool := newRecordingTool("tool1")
		fp := &fakeProvider{responses: []*types.AssistantMessage{
			toolCallMsg(call("c1", "tool1", `{}`)),
			textMsg("final"),
		}}
		req := baseRequest(fp, tool)

		var capturedTurnIndices []int
		extraUserMsg := &types.UserMessage{
			Content:   types.TextOnly("hint for next turn"),
			Timestamp: 42,
		}
		req.PrepareNextTurn = func(turnIndex int) ([]types.Message, error) {
			capturedTurnIndices = append(capturedTurnIndices, turnIndex)
			return []types.Message{extraUserMsg}, nil
		}

		_, end := collect(t, Run(context.Background(), req))
		require.NotNil(t, end)
		assert.Equal(t, 2, fp.calls)
		require.Len(t, capturedTurnIndices, 1)
		assert.Equal(t, 1, capturedTurnIndices[0])

		// Verify extra message was injected into fp.contexts[1]
		require.Len(t, fp.contexts, 2)
		secondContextMsgs := fp.contexts[1].Messages
		var foundExtra bool
		for _, m := range secondContextMsgs {
			if u, ok := m.(*types.UserMessage); ok {
				blocks, err := types.DecodeUserContent(u.Content)
				if err == nil && types.StringContentOf(blocks) == "hint for next turn" {
					foundExtra = true
					break
				}
			}
		}
		assert.True(t, foundExtra, "extra message from PrepareNextTurn must be present in the second turn context")

		// Verify extra message is included in end.Messages
		var foundInEnd bool
		for _, m := range end.Messages {
			if u, ok := m.(*types.UserMessage); ok {
				blocks, err := types.DecodeUserContent(u.Content)
				if err == nil && types.StringContentOf(blocks) == "hint for next turn" {
					foundInEnd = true
					break
				}
			}
		}
		assert.True(t, foundInEnd, "extra message must be included in end.Messages")
	})

	t.Run("Case C: hook error terminates run cleanly", func(t *testing.T) {
		t.Parallel()

		tool := newRecordingTool("tool1")
		fp := &fakeProvider{responses: []*types.AssistantMessage{
			toolCallMsg(call("c1", "tool1", `{}`)),
			textMsg("should never run"),
		}}
		req := baseRequest(fp, tool)
		req.ThinkingLevel = types.ThinkingHigh

		req.PrepareNextTurn = func(turnIndex int) ([]types.Message, error) {
			return nil, fmt.Errorf("injected prepare error")
		}

		evs, end := collect(t, Run(context.Background(), req))
		require.NotNil(t, end)
		assert.Equal(t, 1, fp.calls, "provider stream should not be called again after prepare error")

		var hasTurnEnd bool
		var lastMsg *types.AssistantMessage
		for _, ev := range evs {
			if ev.Kind == types.TurnEnd && ev.Message != nil {
				hasTurnEnd = true
				lastMsg = ev.Message
			}
		}
		assert.True(t, hasTurnEnd)
		require.NotNil(t, lastMsg)
		assert.Equal(t, types.StopError, lastMsg.StopReason)
		assert.Equal(t, "injected prepare error", lastMsg.ErrorMessage)
		assert.Equal(t, types.ThinkingHigh, lastMsg.ThinkingLevel,
			"synthetic hook-error turn must record the requested thinking level")
		assert.Nil(t, lastMsg.DurationMs, "synthetic hook-error turn has no provider request")
	})
}

func TestAgent_PersistCallback_InvokedPerTurn(t *testing.T) {
	t.Parallel()

	tool := newRecordingTool("tool1")
	fp := &fakeProvider{responses: []*types.AssistantMessage{
		toolCallMsg(call("c1", "tool1", `{}`)),
		textMsg("done"),
	}}

	longUser := &types.UserMessage{
		Content:   types.TextOnly(strings.Repeat("filler ", 60)),
		Timestamp: 1,
	}

	req := Request{
		SystemPrompt: "sys",
		Messages:     []types.Message{longUser},
		Model:        &types.Model{ID: "m", API: types.APIOpenAICompat, Provider: "p", ContextWindow: 10},
		Provider:     fp,
		Tools:        []types.AgentTool{tool},
		AutoCompact: &AutoCompactConfig{
			ThresholdFrac: 0.5,
			Summarize: func(ctx context.Context, msgs []types.Message) (string, error) {
				return "compacted summary", nil
			},
		},
	}

	// Steering queue with one message
	steeringDone := false
	req.GetSteeringMessages = func() []types.Message {
		if !steeringDone {
			steeringDone = true
			return []types.Message{
				&types.UserMessage{
					Content:   types.TextOnly("steering message"),
					Timestamp: 2,
				},
			}
		}
		return nil
	}

	var mu sync.Mutex
	var persisted []types.Message
	req.Persist = func(m types.Message) error {
		mu.Lock()
		defer mu.Unlock()
		persisted = append(persisted, m)
		return nil
	}

	_, end := collect(t, Run(context.Background(), req))
	require.NotNil(t, end)

	mu.Lock()
	defer mu.Unlock()

	require.Equal(t, len(end.Messages), len(persisted), "persisted message count must match end.Messages")
	for i := range end.Messages {
		assert.Same(t, end.Messages[i], persisted[i], "persisted message at index %d must match end.Messages[%d]", i, i)
	}
}

type modelAwareTool struct {
	model *types.Model
}

func (m *modelAwareTool) Name() string                           { return "aware_tool" }
func (m *modelAwareTool) Label() string                          { return "aware_tool" }
func (m *modelAwareTool) Description() string                    { return "tool aware of model" }
func (m *modelAwareTool) Parameters() json.RawMessage            { return json.RawMessage(`{"type":"object"}`) }
func (m *modelAwareTool) PromptSnippet() string                  { return "" }
func (m *modelAwareTool) PromptGuidelines() []string             { return nil }
func (m *modelAwareTool) ExecutionMode() types.ToolExecutionMode { return "" }
func (m *modelAwareTool) Execute(ctx context.Context, id string, args json.RawMessage, onUpdate types.UpdateFunc) (*types.ToolResult, error) {
	return &types.ToolResult{}, nil
}
func (m *modelAwareTool) SetModel(model *types.Model) {
	m.model = model
}

func TestRun_InjectsModelIntoTools(t *testing.T) {
	t.Parallel()

	targetModel := &types.Model{
		ID:       "test-model",
		Provider: "openai",
	}

	tool := &modelAwareTool{}
	req := baseRequest(&fakeProvider{responses: []*types.AssistantMessage{textMsg("hello")}})
	req.Model = targetModel
	req.Tools = []types.AgentTool{tool}

	collect(t, Run(context.Background(), req))

	assert.Equal(t, targetModel, tool.model)
}

// --- emitted-event snapshot isolation ---

func TestSnapshotAssistantCopiesContentSlice(t *testing.T) {
	t.Parallel()

	m := &types.AssistantMessage{
		Content:      []types.AssistantContent{types.TextContent{Type: types.TypeText, Text: "a"}},
		API:          types.APIOpenAICompat,
		Provider:     "p",
		Model:        "m1",
		ErrorMessage: "boom",
		Timestamp:    42,
		Usage:        types.Usage{Input: 7, Output: 9},
	}
	cp := snapshotAssistant(m)
	require.NotSame(t, m, cp)
	// Scalar fields must survive the copy; a zeroed struct would fail these.
	assert.Equal(t, m.API, cp.API)
	assert.Equal(t, m.Provider, cp.Provider)
	assert.Equal(t, m.Model, cp.Model)
	assert.Equal(t, m.ErrorMessage, cp.ErrorMessage)
	assert.Equal(t, m.Timestamp, cp.Timestamp)
	assert.Equal(t, m.Usage, cp.Usage)

	// Mutating the copy must not touch the original (slice independence).
	cp.Content[0] = types.TextContent{Type: types.TypeText, Text: "b"}
	cp.Content = append(cp.Content, types.TextContent{Type: types.TypeText, Text: "c"})
	require.Len(t, m.Content, 1)
	assert.Equal(t, "a", m.Content[0].(types.TextContent).Text)

	// An empty-but-non-nil Content slice stays non-nil (marshals as []).
	empty := snapshotAssistant(&types.AssistantMessage{Content: []types.AssistantContent{}})
	assert.NotNil(t, empty.Content)
	assert.Empty(t, empty.Content)

	assert.Nil(t, snapshotAssistant(nil))
}

func TestSnapshotEventCopiesToolCallAndPartial(t *testing.T) {
	t.Parallel()

	tc := call("c1", "read", `{"x":"1"}`)
	ev := types.Partial{
		Kind:         types.EvToolcallDelta,
		ContentIndex: 0,
		ToolCall:     &tc,
		Partial:      &types.AssistantMessage{Content: []types.AssistantContent{tc}},
	}
	snap, ae := snapshotEvent(ev)
	copied, ok := (*ae).(types.Partial)
	require.True(t, ok)

	require.NotSame(t, ev.Partial, snap, "message must be copied")
	require.Same(t, snap, copied.Partial, "event must embed the same shared snapshot")

	require.NotSame(t, ev.ToolCall, copied.ToolCall, "ToolCall must be copied")

	// Mutating the snapshot must not leak back into the original event.
	copied.ToolCall.Name = "mutated"
	copied.Partial.Content[0] = types.TextContent{Type: types.TypeText, Text: "mutated"}

	assert.Equal(t, "read", ev.ToolCall.Name)
	orig, ok := ev.Partial.Content[0].(types.ToolCall)
	require.True(t, ok)
	assert.Equal(t, "c1", orig.ID)
}

// handshakeProvider keeps the live partial reachable so the test can mutate it
// after message_start has been observed by the consumer, proving emitted
// events do not alias the still-mutating message.
type handshakeProvider struct {
	mutateNow chan struct{} // closed by the consumer once message_start is stored
	live      *types.AssistantMessage
}

func (p *handshakeProvider) Stream(ctx context.Context, model *types.Model, cx *types.Context, opts *types.StreamOptions) <-chan types.AssistantMessageEvent {
	ch := make(chan types.AssistantMessageEvent, 4)
	go func() {
		defer close(ch)
		partial := &types.AssistantMessage{
			Content: []types.AssistantContent{types.TextContent{Type: types.TypeText, Text: "before"}},
		}
		p.live = partial
		ch <- types.Partial{Kind: types.EvStart, Partial: partial}
		<-p.mutateNow
		// Mutate the live partial only after message_start left the loop:
		// rewrite the text block, append another one, change a field.
		partial.Content[0] = types.TextContent{Type: types.TypeText, Text: "after"}
		partial.Content = append(partial.Content, types.TextContent{Type: types.TypeText, Text: "extra"})
		partial.StopReason = types.StopLength
		ch <- types.Partial{Kind: types.EvTextDelta, ContentIndex: 0, Delta: "x", Partial: partial}
		ch <- types.DoneEvent{Kind: types.EvDone, Reason: types.StopStop, Message: textMsg("final")}
	}()
	return ch
}

// Port of the pi event-snapshot fix: message_start/message_update must carry
// immutable snapshots, not the live partial the provider goroutine keeps
// mutating. Handshaked with channels; no sleeps. The short timeout below only
// turns a broken handshake / missing message_start into a fast failure.
func TestMessageEventsSnapshotLivePartial(t *testing.T) {
	t.Parallel()

	p := &handshakeProvider{mutateNow: make(chan struct{})}
	var closeOnce sync.Once
	signalMutate := func() { closeOnce.Do(func() { close(p.mutateNow) }) }
	// If message_start never arrives, unblock the provider so the run can
	// finish (or the timeout below fires) instead of deadlocking.
	t.Cleanup(signalMutate)

	evCh := Run(context.Background(), baseRequest(p))

	var startEv, updateEv, endEv *types.AgentEvent
	timeout := time.NewTimer(5 * time.Second)
	defer timeout.Stop()
loop:
	for {
		select {
		case ev, ok := <-evCh:
			if !ok {
				break loop
			}
			switch ev.Kind {
			case types.MessageStart:
				if ev.AssistantEv != nil && startEv == nil {
					cp := ev
					startEv = &cp
					signalMutate() // consumer holds the event; let the provider mutate
				}
			case types.MessageUpdate:
				if ev.AssistantEv != nil && updateEv == nil {
					cp := ev
					updateEv = &cp
				}
			case types.AgentEnd:
				cp := ev
				endEv = &cp
			}
			if endEv != nil {
				break loop
			}
		case <-timeout.C:
			require.Fail(t, "timed out waiting for agent events (message_start never emitted?)")
		}
	}

	require.NotNil(t, startEv, "assistant message_start must carry an AssistantEv")

	// The stored event reflects the state at emission time, not after.
	msg := startEv.Message
	require.NotNil(t, msg)
	require.NotSame(t, p.live, msg, "message_start must not alias the live partial")
	startText, ok := msg.Content[0].(types.TextContent)
	require.True(t, ok)
	assert.Equal(t, "before", startText.Text)
	assert.Len(t, msg.Content, 1, "appended block after emission must not leak into the stored event")
	assert.Equal(t, types.StopReason(""), msg.StopReason, "post-emission StopReason mutation must not leak into the stored event")

	// AssistantEv's Partial must be a stable snapshot too, shared with Message.
	ae, ok := (*startEv.AssistantEv).(types.Partial)
	require.True(t, ok)
	require.NotNil(t, ae.Partial)
	require.NotSame(t, p.live, ae.Partial)
	require.Same(t, msg, ae.Partial, "Message and AssistantEv.Partial must share one snapshot")
	require.Len(t, ae.Partial.Content, 1)
	aeText, ok := ae.Partial.Content[0].(types.TextContent)
	require.True(t, ok)
	assert.Equal(t, "before", aeText.Text)

	// Later events still track provider progress: message_update is snapshotted
	// after the mutation, so it shows both blocks.
	require.NotNil(t, updateEv)
	require.Len(t, updateEv.Message.Content, 2)

	// The run still finishes with the canonical final message.
	require.NotNil(t, endEv)
	require.Len(t, endEv.Messages, 1)
	finished, ok := endEv.Messages[0].(*types.AssistantMessage)
	require.True(t, ok)
	finishedText, ok := finished.Content[0].(types.TextContent)
	require.True(t, ok)
	assert.Equal(t, "final", finishedText.Text)
}

// Port of pi 87f9a3641: a tool call with malformed final arguments
// (ArgumentsError set by the provider) must not execute the tool; validation
// reports the raw arguments text back to the model and the run continues.
func TestAgentArgumentsErrorSkipsExecutionAndReports(t *testing.T) {
	t.Parallel()

	bad := toolCallMsg(call("c1", "read", `{}`))
	bad.Content[0] = types.ToolCall{
		Type: "toolCall", ID: "c1", Name: "read",
		Arguments:      json.RawMessage(`{}`),
		ArgumentsError: "unexpected end of JSON input\n\nReceived arguments:\n{\"comm",
	}
	tool := newRecordingTool("read")
	fp := &fakeProvider{responses: []*types.AssistantMessage{bad, textMsg("recovered")}}
	_, end := collect(t, Run(context.Background(), baseRequest(fp, tool)))

	// The tool must not run; the run continues to the follow-up model turn.
	assert.Empty(t, tool.executions)
	assert.Equal(t, 2, fp.calls)
	require.Len(t, end.Messages, 3) // assistant + error tool result + assistant

	trm, ok := end.Messages[1].(*types.ToolResultMessage)
	require.True(t, ok, "second message must be the tool result, got %T", end.Messages[1])
	assert.True(t, trm.IsError)
	blocks, err := types.DecodeToolResultContent(trm.Content)
	require.NoError(t, err)
	text := types.StringContentOf(blocks)
	assert.True(t, strings.HasPrefix(text, `Invalid arguments for tool "read":`),
		"error text must match upstream wording, got %q", text)
	assert.Contains(t, text, "Received arguments:")
	assert.Contains(t, text, `{"comm`)

	// The follow-up turn must see the error tool result in context.
	require.NotEmpty(t, fp.contexts[1].Messages)
	var sawToolResult bool
	for _, m := range fp.contexts[1].Messages {
		if t2, ok := m.(*types.ToolResultMessage); ok && t2.IsError {
			sawToolResult = true
		}
	}
	assert.True(t, sawToolResult, "error tool result must be in the follow-up context")
}

// A failed session write must terminate the run with a synthetic error
// assistant message and a well-formed, balanced terminal sequence instead of
// silently continuing with model context the session does not have.
func TestPersistErrorTerminatesRunWithErrorTurn(t *testing.T) {
	t.Parallel()

	persistErr := fmt.Errorf("disk on fire")
	hookErr := fmt.Errorf("hook blew up")

	tests := []struct {
		name          string
		tools         func() []types.AgentTool
		responses     []*types.AssistantMessage
		persist       func(m types.Message) error
		prepareNext   func(turnIndex int) ([]types.Message, error)
		finishTurn    bool // FinishTurn returns Continue so the loop wants another turn
		autoCompact   bool // tiny context window so every turn compacts
		longInput     bool // long initial user message (needed for autoCompact)
		wantCalls     int
		wantPersisted int    // messages handed to Persist (incl. the failing one)
		wantEndMsgs   int    // agent_end.Messages length
		wantTurns     int    // count(turn_start) == count(turn_end)
		wantTail      string // trailing event kinds
		wantErrParts  []string
		// whether the synthetic terminal message is itself handed to Persist
		// (only the hook-error path folds its persist failure into one turn)
		wantSyntheticPersisted bool
	}{
		{
			name:      "assistant persist failure ends run before next turn",
			responses: []*types.AssistantMessage{textMsg("first"), textMsg("never")},
			persist:   func(m types.Message) error { return persistErr },
			// The loop would start another turn; the persist failure must win.
			finishTurn: true,
			wantCalls:  1, wantPersisted: 1, wantEndMsgs: 2,
			wantTurns:    1,
			wantTail:     "message_start,message_end,turn_end,agent_end",
			wantErrParts: []string{"session persist:", "disk on fire"},
		},
		{
			name:      "tool result persist failure ends run without another turn",
			tools:     func() []types.AgentTool { return []types.AgentTool{newRecordingTool("read")} },
			responses: []*types.AssistantMessage{toolCallMsg(call("c1", "read", `{}`)), textMsg("never")},
			persist: func(m types.Message) error {
				if _, ok := m.(*types.ToolResultMessage); ok {
					return persistErr
				}
				return nil
			},
			wantCalls: 1, wantPersisted: 2, wantEndMsgs: 3,
			wantTurns:    1,
			wantTail:     "message_start,message_end,turn_end,agent_end",
			wantErrParts: []string{"session persist:", "disk on fire"},
		},
		{
			name:      "prepared message persist failure stops before next provider call",
			responses: []*types.AssistantMessage{textMsg("one"), textMsg("never")},
			persist: func(m types.Message) error {
				if _, ok := m.(*types.UserMessage); ok {
					return persistErr
				}
				return nil
			},
			prepareNext: func(turnIndex int) ([]types.Message, error) {
				return []types.Message{&types.UserMessage{Content: types.TextOnly("hint"), Timestamp: 2}}, nil
			},
			finishTurn: true,
			wantCalls:  1, wantPersisted: 2, wantEndMsgs: 3, // assistant + hint + synthetic
			wantTurns:    2,
			wantTail:     "message_start,message_end,turn_end,agent_end",
			wantErrParts: []string{"session persist:", "disk on fire"},
		},
		{
			name:      "hook-error terminal persist failure folds both errors into one turn",
			responses: []*types.AssistantMessage{textMsg("one"), textMsg("never")},
			persist: func(m types.Message) error {
				am, ok := m.(*types.AssistantMessage)
				if ok && am.StopReason == types.StopError {
					return persistErr // the synthetic hook-error terminal
				}
				return nil
			},
			prepareNext: func(turnIndex int) ([]types.Message, error) {
				return nil, hookErr
			},
			finishTurn: true,
			wantCalls:  1, wantPersisted: 2, wantEndMsgs: 2, // assistant + folded terminal
			wantTurns:    2,
			wantTail:     "turn_start,message_start,message_end,turn_end,agent_end",
			wantErrParts: []string{"hook blew up", "session persist:", "disk on fire"},
			// The terminal message is recorded and its persist failure is
			// folded into its own ErrorMessage.
			wantSyntheticPersisted: true,
		},
		{
			name:        "compaction summary persist failure ends run before any provider call",
			responses:   []*types.AssistantMessage{textMsg("never")},
			persist:     func(m types.Message) error { return persistErr },
			autoCompact: true,
			longInput:   true,
			wantCalls:   0, wantPersisted: 1, wantEndMsgs: 2, // summary + synthetic
			wantTurns:    1,
			wantTail:     "message_start,message_end,turn_end,agent_end",
			wantErrParts: []string{"session persist:", "disk on fire"},
		},
		{
			name:      "nil persist keeps normal flow",
			responses: []*types.AssistantMessage{textMsg("done")},
			persist:   nil,
			wantCalls: 1, wantPersisted: 0, wantEndMsgs: 1,
			wantTurns: 1,
			wantTail:  "turn_end,agent_end",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			fp := &fakeProvider{responses: tt.responses}
			var tools []types.AgentTool
			if tt.tools != nil {
				tools = tt.tools()
			}
			req := baseRequest(fp, tools...)
			req.ThinkingLevel = types.ThinkingHigh
			if tt.longInput {
				req.Messages = []types.Message{
					&types.UserMessage{Content: types.TextOnly(strings.Repeat("filler ", 60)), Timestamp: 1},
				}
			}
			if tt.autoCompact {
				// Tiny window so the long input always crosses the threshold.
				req.Model.ContextWindow = 10
				req.AutoCompact = &AutoCompactConfig{
					ThresholdFrac: 0.5,
					Summarize: func(ctx context.Context, msgs []types.Message) (string, error) {
						return "the summary", nil
					},
				}
			}
			if tt.finishTurn {
				req.FinishTurn = func(s TurnSummary) *FinishTurnDecision {
					return &FinishTurnDecision{Action: FinishTurnContinue}
				}
			}
			if tt.prepareNext != nil {
				req.PrepareNextTurn = tt.prepareNext
			}
			var persisted []types.Message
			if tt.persist != nil {
				req.Persist = func(m types.Message) error {
					err := tt.persist(m)
					persisted = append(persisted, m)
					return err
				}
			}

			evs, end := collect(t, Run(context.Background(), req))

			assert.Equal(t, tt.wantCalls, fp.calls, "provider must not be called again after a persist failure")
			assert.Len(t, persisted, tt.wantPersisted, "messages handed to Persist")

			// Terminal stream is well-formed and balanced: exactly one
			// agent_end (the last event) and matching turn_start/turn_end.
			agentEnds, turnStarts, turnEnds := 0, 0, 0
			for _, ev := range evs {
				switch ev.Kind {
				case types.AgentEnd:
					agentEnds++
				case types.TurnStart:
					turnStarts++
				case types.TurnEnd:
					turnEnds++
				}
			}
			assert.Equal(t, 1, agentEnds, "exactly one agent_end")
			assert.Equal(t, tt.wantTurns, turnStarts, "turn_start count")
			assert.Equal(t, tt.wantTurns, turnEnds, "turn_end count")
			require.NotEmpty(t, evs)
			assert.Equal(t, types.AgentEnd, evs[len(evs)-1].Kind)
			assert.True(t, strings.HasSuffix(kinds(evs), tt.wantTail),
				"event tail:\n got %s\nwant suffix %s", kinds(evs), tt.wantTail)

			if tt.persist == nil {
				// Normal flow: no synthetic error turn anywhere.
				for _, m := range end.Messages {
					if am, ok := m.(*types.AssistantMessage); ok {
						assert.NotEqual(t, types.StopError, am.StopReason)
					}
				}
				return
			}

			// The synthetic error message closes agent_end.Messages.
			require.Len(t, end.Messages, tt.wantEndMsgs)
			synthetic, ok := end.Messages[len(end.Messages)-1].(*types.AssistantMessage)
			require.True(t, ok, "last message must be the synthetic error assistant, got %T", end.Messages[len(end.Messages)-1])
			assert.Equal(t, types.StopError, synthetic.StopReason)
			for _, part := range tt.wantErrParts {
				assert.Contains(t, synthetic.ErrorMessage, part)
			}
			assert.Empty(t, synthetic.Content)
			assert.Equal(t, req.Model.API, synthetic.API)
			assert.Equal(t, req.Model.Provider, synthetic.Provider)
			assert.Equal(t, req.Model.ID, synthetic.Model)
			assert.Equal(t, types.ThinkingHigh, synthetic.ThinkingLevel,
				"synthetic persist-error turn must record the requested thinking level")
			assert.Nil(t, synthetic.DurationMs, "synthetic persist-error turn has no provider request")

			// The synthetic message is the payload of the final
			// message_start/message_end/turn_end (agent_end via Messages).
			n := len(evs)
			require.GreaterOrEqual(t, n, 4)
			assert.Same(t, synthetic, evs[n-4].Message)
			assert.Same(t, synthetic, evs[n-3].Message)
			assert.Same(t, synthetic, evs[n-2].Message)

			if tt.wantSyntheticPersisted {
				handed := false
				for _, m := range persisted {
					if m == types.Message(synthetic) {
						handed = true
					}
				}
				assert.True(t, handed, "folded hook-error terminal must be handed to Persist")
			} else {
				// failPersist paths never hand the synthetic message to Persist.
				for _, m := range persisted {
					assert.NotSame(t, synthetic, m)
				}
			}
		})
	}
}

// gatedTool blocks in Execute until its gate closes, recording whether a
// precondition channel was already closed at entry.
type gatedTool struct {
	name         string
	preflight    <-chan struct{} // observed (non-blocking) at Execute entry
	gate         chan struct{}   // closed to let Execute finish
	sawPreflight bool
	executed     chan string
}

func newGatedTool(name string, preflight <-chan struct{}, executed chan string) *gatedTool {
	return &gatedTool{name: name, preflight: preflight, gate: make(chan struct{}), executed: executed}
}

func (g *gatedTool) Name() string                           { return g.name }
func (g *gatedTool) Label() string                          { return g.name }
func (g *gatedTool) Description() string                    { return "gated" }
func (g *gatedTool) Parameters() json.RawMessage            { return json.RawMessage(`{"type":"object"}`) }
func (g *gatedTool) PromptSnippet() string                  { return "" }
func (g *gatedTool) PromptGuidelines() []string             { return nil }
func (g *gatedTool) ExecutionMode() types.ToolExecutionMode { return types.ExecutionParallel }
func (g *gatedTool) Execute(ctx context.Context, id string, args json.RawMessage, onUpdate types.UpdateFunc) (*types.ToolResult, error) {
	select {
	case <-g.preflight:
		g.sawPreflight = true
	default:
	}
	if g.executed != nil {
		g.executed <- g.name
	}
	select {
	case <-g.gate:
	case <-ctx.Done():
	}
	return &types.ToolResult{
		Content: []types.AssistantContent{types.TextContent{Type: types.TypeText, Text: "ok:" + g.name}},
	}, nil
}

// Port of upstream v0.99.2 (agent-loop.ts): parallel tool_execution_end
// events are emitted in completion order, while the tool-result message_start
// events stay in assistant source order.
func TestParallelEndEventsInCompletionOrder(t *testing.T) {
	t.Parallel()

	executed := make(chan string, 2)
	slow := newGatedTool("slow", nil, executed)
	fast := newGatedTool("fast", nil, executed)
	close(fast.gate) // fast finishes immediately

	// Assistant order: c1=slow, c2=fast.
	fp := &fakeProvider{responses: []*types.AssistantMessage{
		toolCallMsg(call("c1", "slow", `{}`), call("c2", "fast", `{}`)),
		textMsg("done"),
	}}
	req := baseRequest(fp, slow, fast)

	releaseOnce := new(sync.Once)
	t.Cleanup(func() { releaseOnce.Do(func() { close(slow.gate) }) })

	evCh := Run(context.Background(), req)
	var endOrder, msgStartOrder []string
	timeout := time.NewTimer(5 * time.Second)
	defer timeout.Stop()
loop:
	for {
		select {
		case ev, ok := <-evCh:
			if !ok {
				break loop
			}
			switch ev.Kind {
			case types.ToolExecutionEnd:
				endOrder = append(endOrder, ev.ToolName)
				if ev.ToolName == "fast" {
					// The slow tool may now finish; the fast end must already
					// have been emitted.
					releaseOnce.Do(func() { close(slow.gate) })
				}
			case types.MessageStart:
				if ev.ToolMsg != nil {
					msgStartOrder = append(msgStartOrder, ev.ToolMsg.ToolCallID)
				}
			case types.AgentEnd:
				break loop
			}
		case <-timeout.C:
			t.Fatalf("timed out waiting for events: ends=%v msgStarts=%v", endOrder, msgStartOrder)
		}
	}

	assert.Equal(t, []string{"fast", "slow"}, endOrder, "tool_execution_end must follow completion order")
	assert.Equal(t, []string{"c1", "c2"}, msgStartOrder, "tool-result message_start must stay in assistant source order")
}

// Port of upstream v0.99.2 (agent-loop.ts): every prepared call is preflighted
// (before hook + validation) before any prepared tool starts executing.
func TestPreflightBeforeParallelExecution(t *testing.T) {
	t.Parallel()

	preflightDone := make(chan struct{})
	executed := make(chan string, 2)
	a := newGatedTool("a", preflightDone, executed)
	b := newGatedTool("b", nil, executed)
	close(b.gate)

	fp := &fakeProvider{responses: []*types.AssistantMessage{
		toolCallMsg(call("c1", "a", `{}`), call("c2", "b", `{}`)),
		textMsg("done"),
	}}
	req := baseRequest(fp, a, b)
	var closeOnce sync.Once
	req.BeforeToolCall = func(in BeforeToolCallInput) *BeforeToolCallDecision {
		if in.ToolCall.Name == "b" {
			closeOnce.Do(func() { close(preflightDone) })
		}
		return nil
	}

	// Consume events while the tools run: once both tools have entered
	// Execute (their entry sends), verify the snapshot and open the gates so
	// the run completes.
	evCh := Run(context.Background(), req)
	go func() {
		<-executed
		<-executed
		assert.True(t, a.sawPreflight, "tool a must observe tool b's preflight completed before its Execute began")
		close(a.gate) // b.gate is already closed; only a needs releasing
	}()
	evs, _ := collect(t, evCh)
	assert.True(t, a.sawPreflight, "tool a must observe tool b's preflight completed before its Execute began")
	_ = evs
}

// executePrepared must re-check the abort signal and never call the tool when
// the run context is already canceled.
func TestExecutePreparedAbortedBeforeExecute(t *testing.T) {
	t.Parallel()

	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	l := &loop{
		ctx: ctx,
		ch:  make(chan types.AgentEvent, 8),
		req: &Request{},
	}
	tool := newRecordingTool("read")
	p := &preparedCall{tc: call("c1", "read", `{}`), tool: tool}

	result, isErr, duration := l.executePrepared(p)

	assert.True(t, isErr)
	assert.Nil(t, duration, "a tool that never ran must not report a duration")
	require.NotNil(t, result)
	blocks, err := types.DecodeToolResultContent(func() json.RawMessage {
		raw, _ := types.MarshalBlocks(result.Content)
		return raw
	}())
	require.NoError(t, err)
	assert.Equal(t, "Operation aborted", types.StringContentOf(blocks))
	assert.Empty(t, tool.executions, "canceled context must prevent tool execution")
}

// The tool hooks receive the run context.
func TestHooksReceiveRunContext(t *testing.T) {
	t.Parallel()

	runCtx, cancel := context.WithCancel(context.Background())
	defer cancel()

	tool := newRecordingTool("read")
	fp := &fakeProvider{responses: []*types.AssistantMessage{
		toolCallMsg(call("c1", "read", `{}`)),
		textMsg("done"),
	}}
	req := baseRequest(fp, tool)
	var beforeCtx, afterCtx context.Context
	req.BeforeToolCall = func(in BeforeToolCallInput) *BeforeToolCallDecision {
		beforeCtx = in.Context
		return nil
	}
	req.AfterToolCall = func(in AfterToolCallInput) *AfterToolCallOverride {
		afterCtx = in.Context
		return nil
	}

	collect(t, Run(runCtx, req))

	assert.Same(t, runCtx, beforeCtx, "BeforeToolCall must receive the run context")
	assert.Same(t, runCtx, afterCtx, "AfterToolCall must receive the run context")
}

// --- run metadata: thinking level and durations (pi 36a686ee8 / B10) ---

// finalAssistantMessages returns every assistant message in agent_end.Messages.
func finalAssistantMessages(msgs []types.Message) []*types.AssistantMessage {
	var out []*types.AssistantMessage
	for _, m := range msgs {
		if am, ok := m.(*types.AssistantMessage); ok {
			out = append(out, am)
		}
	}
	return out
}

func TestAssistantMessageRecordsThinkingLevelAndDuration(t *testing.T) {
	t.Parallel()

	t.Run("requested level", func(t *testing.T) {
		t.Parallel()

		fp := &fakeProvider{responses: []*types.AssistantMessage{textMsg("done")}}
		req := baseRequest(fp)
		req.ThinkingLevel = types.ThinkingHigh

		_, end := collect(t, Run(context.Background(), req))
		require.NotNil(t, end)

		assistants := finalAssistantMessages(end.Messages)
		require.Len(t, assistants, 1)
		final := assistants[0]
		assert.Equal(t, types.ThinkingHigh, final.ThinkingLevel,
			"final assistant must record the requested thinking level")
		require.NotNil(t, final.DurationMs, "final assistant must record a request duration")
		assert.GreaterOrEqual(t, *final.DurationMs, int64(0))
	})

	t.Run("default level is off", func(t *testing.T) {
		t.Parallel()

		fp := &fakeProvider{responses: []*types.AssistantMessage{textMsg("done")}}
		_, end := collect(t, Run(context.Background(), baseRequest(fp)))
		require.NotNil(t, end)

		assistants := finalAssistantMessages(end.Messages)
		require.Len(t, assistants, 1)
		final := assistants[0]
		assert.Equal(t, types.ThinkingOff, final.ThinkingLevel,
			"an empty request level must be recorded as off")
		require.NotNil(t, final.DurationMs)
		assert.GreaterOrEqual(t, *final.DurationMs, int64(0))
	})

	t.Run("error turn", func(t *testing.T) {
		t.Parallel()

		fp := &fakeProvider{responses: []*types.AssistantMessage{
			{Content: []types.AssistantContent{}, StopReason: types.StopError, ErrorMessage: "boom"},
		}}
		req := baseRequest(fp)
		req.ThinkingLevel = types.ThinkingLow

		_, end := collect(t, Run(context.Background(), req))
		require.NotNil(t, end)

		assistants := finalAssistantMessages(end.Messages)
		require.Len(t, assistants, 1)
		assert.Equal(t, types.ThinkingLow, assistants[0].ThinkingLevel)
		require.NotNil(t, assistants[0].DurationMs)
		assert.GreaterOrEqual(t, *assistants[0].DurationMs, int64(0))
	})
}

func TestToolResultRecordsExecuteDuration(t *testing.T) {
	t.Parallel()

	tool := newRecordingTool("read")
	fp := &fakeProvider{responses: []*types.AssistantMessage{
		toolCallMsg(call("c1", "read", `{}`)),
		textMsg("done"),
	}}
	evs, end := collect(t, Run(context.Background(), baseRequest(fp, tool)))

	var endEv *types.AgentEvent
	for i := range evs {
		if evs[i].Kind == types.ToolExecutionEnd && evs[i].ToolCallID == "c1" {
			endEv = &evs[i]
		}
	}
	require.NotNil(t, endEv, "missing tool_execution_end for c1")
	require.NotNil(t, endEv.DurationMs, "tool_execution_end must carry durationMs")
	assert.GreaterOrEqual(t, *endEv.DurationMs, int64(0))

	var trm *types.ToolResultMessage
	for _, m := range end.Messages {
		if r, ok := m.(*types.ToolResultMessage); ok && r.ToolCallID == "c1" {
			trm = r
		}
	}
	require.NotNil(t, trm, "missing tool-result message for c1")
	require.NotNil(t, trm.DurationMs, "tool-result message must carry durationMs")
	assert.Equal(t, *endEv.DurationMs, *trm.DurationMs,
		"end event and message must report the same duration")
}

func TestToolExecuteErrorStillRecordsDuration(t *testing.T) {
	t.Parallel()

	tool := newRecordingTool("read")
	tool.err = errors.New("boom")
	fp := &fakeProvider{responses: []*types.AssistantMessage{
		toolCallMsg(call("c1", "read", `{}`)),
		textMsg("done"),
	}}
	evs, end := collect(t, Run(context.Background(), baseRequest(fp, tool)))

	var endEv *types.AgentEvent
	for i := range evs {
		if evs[i].Kind == types.ToolExecutionEnd && evs[i].ToolCallID == "c1" {
			endEv = &evs[i]
		}
	}
	require.NotNil(t, endEv)
	assert.True(t, endEv.IsError)
	require.NotNil(t, endEv.DurationMs, "a failed Execute call still ran and must report a duration")

	var trm *types.ToolResultMessage
	for _, m := range end.Messages {
		if r, ok := m.(*types.ToolResultMessage); ok && r.ToolCallID == "c1" {
			trm = r
		}
	}
	require.NotNil(t, trm)
	require.NotNil(t, trm.DurationMs)
}

func TestImmediateToolResultsHaveNoDuration(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name  string
		build func(t *testing.T) (*fakeProvider, Request, *recordingTool)
	}{
		{
			name: "unknown tool",
			build: func(t *testing.T) (*fakeProvider, Request, *recordingTool) {
				t.Helper()
				fp := &fakeProvider{responses: []*types.AssistantMessage{
					toolCallMsg(call("c1", "nope", `{}`)),
					textMsg("recovered"),
				}}
				return fp, baseRequest(fp), nil
			},
		},
		{
			name: "validation failure (sequential)",
			build: func(t *testing.T) (*fakeProvider, Request, *recordingTool) {
				t.Helper()
				tool := newRecordingTool("read")
				tool.mode = types.ExecutionSequential
				fp := &fakeProvider{responses: []*types.AssistantMessage{
					toolCallMsg(call("c1", "read", `{}`)),
					textMsg("recovered"),
				}}
				req := baseRequest(fp, tool)
				req.Validate = func(args, parameters json.RawMessage) error {
					return errors.New("bad args")
				}
				return fp, req, tool
			},
		},
		{
			name: "blocked before execute",
			build: func(t *testing.T) (*fakeProvider, Request, *recordingTool) {
				t.Helper()
				tool := newRecordingTool("bash")
				fp := &fakeProvider{responses: []*types.AssistantMessage{
					toolCallMsg(call("c1", "bash", `{}`)),
					textMsg("recovered"),
				}}
				req := baseRequest(fp, tool)
				req.BeforeToolCall = func(in BeforeToolCallInput) *BeforeToolCallDecision {
					return &BeforeToolCallDecision{Block: true, Reason: "not allowed"}
				}
				return fp, req, tool
			},
		},
		{
			name: "length stop",
			build: func(t *testing.T) (*fakeProvider, Request, *recordingTool) {
				t.Helper()
				tool := newRecordingTool("write")
				msg := toolCallMsg(call("c1", "write", `{`), call("c2", "write", `{}`))
				msg.StopReason = types.StopLength
				fp := &fakeProvider{responses: []*types.AssistantMessage{msg, textMsg("retry")}}
				return fp, baseRequest(fp, tool), tool
			},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			_, req, tool := tc.build(t)
			evs, end := collect(t, Run(context.Background(), req))
			require.NotNil(t, end)

			var ends []*types.AgentEvent
			for i := range evs {
				if evs[i].Kind == types.ToolExecutionEnd {
					ends = append(ends, &evs[i])
				}
			}
			require.NotEmpty(t, ends, "expected at least one tool_execution_end")
			for _, ev := range ends {
				assert.Nil(t, ev.DurationMs,
					"tool %q did not run, so tool_execution_end must omit durationMs", ev.ToolName)
			}

			var trms []*types.ToolResultMessage
			for _, m := range end.Messages {
				if trm, ok := m.(*types.ToolResultMessage); ok {
					trms = append(trms, trm)
				}
			}
			require.NotEmpty(t, trms, "expected at least one tool-result message")
			for _, trm := range trms {
				assert.Nil(t, trm.DurationMs,
					"tool %q did not run, so its result message must omit durationMs", trm.ToolName)
			}

			if tool != nil {
				assert.Empty(t, tool.executions, "tool must not execute")
			}
		})
	}
}

// staleProvider returns a prebuilt response whose timestamp predates the
// request, simulating a cached/reused message.
type staleProvider struct{ msg *types.AssistantMessage }

func (p *staleProvider) Stream(ctx context.Context, model *types.Model, cx *types.Context, opts *types.StreamOptions) <-chan types.AssistantMessageEvent {
	ch := make(chan types.AssistantMessageEvent, 2)
	ch <- types.Partial{Kind: types.EvStart, Partial: &types.AssistantMessage{Timestamp: p.msg.Timestamp}}
	ch <- types.DoneEvent{Kind: types.EvDone, Reason: p.msg.StopReason, Message: p.msg}
	close(ch)
	return ch
}

// closedProvider emits message_start and then closes the stream without any
// terminal event. The message is timestamped when Stream starts (not before
// Run), matching real providers so the agent's duration guard is deterministic.
type closedProvider struct{}

func (p *closedProvider) Stream(ctx context.Context, model *types.Model, cx *types.Context, opts *types.StreamOptions) <-chan types.AssistantMessageEvent {
	ch := make(chan types.AssistantMessageEvent, 1)
	ch <- types.Partial{Kind: types.EvStart, Partial: &types.AssistantMessage{Timestamp: time.Now().UnixMilli()}}
	close(ch)
	return ch
}

func TestAssistantDurationPreservedFromProvider(t *testing.T) {
	t.Parallel()

	provided := int64(77)
	resp := textMsg("done")
	resp.DurationMs = &provided
	fp := &fakeProvider{responses: []*types.AssistantMessage{resp}}
	req := baseRequest(fp)
	req.ThinkingLevel = types.ThinkingHigh

	_, end := collect(t, Run(context.Background(), req))
	require.NotNil(t, end)
	assistants := finalAssistantMessages(end.Messages)
	require.Len(t, assistants, 1)
	require.NotNil(t, assistants[0].DurationMs)
	assert.Equal(t, provided, *assistants[0].DurationMs,
		"a provider-supplied duration must not be overwritten")
	assert.Equal(t, types.ThinkingHigh, assistants[0].ThinkingLevel,
		"thinking level is recorded even when the provider supplied a duration")
}

func TestAssistantDurationAbsentForStaleResponse(t *testing.T) {
	t.Parallel()

	p := &staleProvider{msg: &types.AssistantMessage{
		Content:    []types.AssistantContent{types.TextContent{Type: "text", Text: "cached"}},
		StopReason: types.StopStop,
		Timestamp:  time.Now().Add(-time.Hour).UnixMilli(),
	}}
	req := baseRequest(p)
	req.ThinkingLevel = types.ThinkingMinimal

	_, end := collect(t, Run(context.Background(), req))
	require.NotNil(t, end)
	assistants := finalAssistantMessages(end.Messages)
	require.Len(t, assistants, 1)
	assert.Nil(t, assistants[0].DurationMs,
		"a response timestamped before the request must not get a duration")
	assert.Equal(t, types.ThinkingMinimal, assistants[0].ThinkingLevel)
}

func TestStreamErrorAssistantMetadata(t *testing.T) {
	t.Parallel()

	// No scripted responses: fakeProvider emits a StreamError with a start
	// timestamp.
	fp := &fakeProvider{}
	req := baseRequest(fp)
	req.ThinkingLevel = types.ThinkingMedium

	_, end := collect(t, Run(context.Background(), req))
	require.NotNil(t, end)
	assistants := finalAssistantMessages(end.Messages)
	require.Len(t, assistants, 1)
	assert.Equal(t, types.StopError, assistants[0].StopReason)
	assert.Equal(t, types.ThinkingMedium, assistants[0].ThinkingLevel)
	require.NotNil(t, assistants[0].DurationMs,
		"a provider StreamError still came from a request and must carry a duration")
	assert.GreaterOrEqual(t, *assistants[0].DurationMs, int64(0))
}

func TestClosedStreamAssistantMetadata(t *testing.T) {
	t.Parallel()

	req := baseRequest(&closedProvider{})
	req.ThinkingLevel = types.ThinkingLow

	_, end := collect(t, Run(context.Background(), req))
	require.NotNil(t, end)
	assistants := finalAssistantMessages(end.Messages)
	require.Len(t, assistants, 1)
	assert.Equal(t, types.StopError, assistants[0].StopReason)
	assert.Contains(t, assistants[0].ErrorMessage, "without a terminal event")
	assert.Equal(t, types.ThinkingLow, assistants[0].ThinkingLevel)
	require.NotNil(t, assistants[0].DurationMs)
	assert.GreaterOrEqual(t, *assistants[0].DurationMs, int64(0))
}

func TestToolNilResultStillRecordsDuration(t *testing.T) {
	t.Parallel()

	tool := newRecordingTool("read")
	tool.nilResult = true
	fp := &fakeProvider{responses: []*types.AssistantMessage{
		toolCallMsg(call("c1", "read", `{}`)),
		textMsg("done"),
	}}
	evs, end := collect(t, Run(context.Background(), baseRequest(fp, tool)))

	var endEv *types.AgentEvent
	for i := range evs {
		if evs[i].Kind == types.ToolExecutionEnd && evs[i].ToolCallID == "c1" {
			endEv = &evs[i]
		}
	}
	require.NotNil(t, endEv)
	assert.True(t, endEv.IsError)
	require.NotNil(t, endEv.DurationMs, "Execute ran even though it returned nil")

	var trm *types.ToolResultMessage
	for _, m := range end.Messages {
		if r, ok := m.(*types.ToolResultMessage); ok && r.ToolCallID == "c1" {
			trm = r
		}
	}
	require.NotNil(t, trm)
	require.NotNil(t, trm.DurationMs)
	blocks, err := types.DecodeToolResultContent(trm.Content)
	require.NoError(t, err)
	assert.Equal(t, "tool returned no result", types.StringContentOf(blocks))
}

func TestParallelToolDurationsIndependent(t *testing.T) {
	t.Parallel()

	executed := make(chan string, 2)
	a := newGatedTool("a", nil, executed)
	b := newGatedTool("b", nil, executed)

	fp := &fakeProvider{responses: []*types.AssistantMessage{
		toolCallMsg(call("c1", "a", `{}`), call("c2", "b", `{}`)),
		textMsg("done"),
	}}
	evCh := Run(context.Background(), baseRequest(fp, a, b))

	// Release both tools once each has entered Execute. No sleeps: the
	// channel sends make the overlap ordering deterministic.
	go func() {
		<-executed
		<-executed
		close(a.gate)
		close(b.gate)
	}()

	evs, end := collect(t, evCh)
	durations := map[string]*int64{}
	for i := range evs {
		if evs[i].Kind != types.ToolExecutionEnd {
			continue
		}
		require.NotNil(t, evs[i].DurationMs, "tool %s must report its own duration", evs[i].ToolCallID)
		assert.GreaterOrEqual(t, *evs[i].DurationMs, int64(0))
		durations[evs[i].ToolCallID] = evs[i].DurationMs
	}
	require.Len(t, durations, 2)

	for _, m := range end.Messages {
		trm, ok := m.(*types.ToolResultMessage)
		if !ok {
			continue
		}
		require.NotNil(t, trm.DurationMs)
		require.Contains(t, durations, trm.ToolCallID)
		assert.Equal(t, *durations[trm.ToolCallID], *trm.DurationMs,
			"each result message must carry its own call's duration")
	}
	assert.NotSame(t, durations["c1"], durations["c2"],
		"parallel calls must not share one duration value")
}

// --- panic recovery (B2) ---

func toolEndEvent(t *testing.T, evs []types.AgentEvent, callID string) *types.AgentEvent {
	t.Helper()
	for i := range evs {
		if evs[i].Kind == types.ToolExecutionEnd && evs[i].ToolCallID == callID {
			return &evs[i]
		}
	}
	t.Fatalf("tool_execution_end for %s not found", callID)
	return nil
}

func toolResultMessage(t *testing.T, msgs []types.Message, callID string) *types.ToolResultMessage {
	t.Helper()
	for _, m := range msgs {
		if trm, ok := m.(*types.ToolResultMessage); ok && trm.ToolCallID == callID {
			return trm
		}
	}
	t.Fatalf("tool result message for %s not found", callID)
	return nil
}

func toolResultText(t *testing.T, trm *types.ToolResultMessage) string {
	t.Helper()
	blocks, err := types.DecodeToolResultContent(trm.Content)
	require.NoError(t, err)
	return types.StringContentOf(blocks)
}

func TestToolExecutePanicRecovered(t *testing.T) {
	t.Parallel()

	tool := newRecordingTool("read")
	tool.panicValue = "execute boom"
	fp := &fakeProvider{responses: []*types.AssistantMessage{
		toolCallMsg(call("c1", "read", `{}`)),
		textMsg("recovered"),
	}}

	evs, end := collect(t, Run(context.Background(), baseRequest(fp, tool)))
	require.NotNil(t, end)
	assert.Equal(t, 2, fp.calls, "run must continue after a tool panic")

	endEv := toolEndEvent(t, evs, "c1")
	assert.True(t, endEv.IsError)
	require.NotNil(t, endEv.DurationMs, "a tool that ran and panicked still has a duration")

	trm := toolResultMessage(t, end.Messages, "c1")
	assert.True(t, trm.IsError)
	require.NotNil(t, trm.DurationMs)
	text := toolResultText(t, trm)
	assert.Contains(t, text, "tool execution panicked:")
	assert.Contains(t, text, "execute boom")
}

func TestBeforeToolCallPanicRecovered(t *testing.T) {
	t.Parallel()

	tool := newRecordingTool("read")
	fp := &fakeProvider{responses: []*types.AssistantMessage{
		toolCallMsg(call("c1", "read", `{}`)),
		textMsg("recovered"),
	}}
	req := baseRequest(fp, tool)
	req.BeforeToolCall = func(in BeforeToolCallInput) *BeforeToolCallDecision {
		panic("before boom")
	}

	evs, end := collect(t, Run(context.Background(), req))
	require.NotNil(t, end)
	assert.Equal(t, 2, fp.calls, "run must continue after a beforeToolCall panic")
	assert.Empty(t, tool.executions, "panicking preparation must not execute the tool")

	endEv := toolEndEvent(t, evs, "c1")
	assert.True(t, endEv.IsError)
	assert.Nil(t, endEv.DurationMs, "the tool never ran")

	trm := toolResultMessage(t, end.Messages, "c1")
	assert.True(t, trm.IsError)
	assert.Nil(t, trm.DurationMs)
	text := toolResultText(t, trm)
	assert.Contains(t, text, "tool preparation panicked:")
	assert.Contains(t, text, "before boom")
}

func TestAfterToolCallPanicRecovered(t *testing.T) {
	t.Parallel()

	tool := newRecordingTool("read")
	fp := &fakeProvider{responses: []*types.AssistantMessage{
		toolCallMsg(call("c1", "read", `{}`)),
		textMsg("recovered"),
	}}
	req := baseRequest(fp, tool)
	req.AfterToolCall = func(in AfterToolCallInput) *AfterToolCallOverride {
		panic("after boom")
	}

	evs, end := collect(t, Run(context.Background(), req))
	require.NotNil(t, end)
	assert.Equal(t, 2, fp.calls, "run must continue after an afterToolCall panic")
	assert.Equal(t, []string{"c1"}, tool.executions, "the tool ran before the hook panicked")

	endEv := toolEndEvent(t, evs, "c1")
	assert.True(t, endEv.IsError)
	require.NotNil(t, endEv.DurationMs, "the tool ran, so its duration is kept")

	trm := toolResultMessage(t, end.Messages, "c1")
	assert.True(t, trm.IsError)
	require.NotNil(t, trm.DurationMs)
	assert.Equal(t, *endEv.DurationMs, *trm.DurationMs)
	text := toolResultText(t, trm)
	assert.Contains(t, text, "afterToolCall panicked:")
	assert.Contains(t, text, "after boom")
}

func TestValidatePanicRecovered(t *testing.T) {
	t.Parallel()

	tool := newRecordingTool("read")
	fp := &fakeProvider{responses: []*types.AssistantMessage{
		toolCallMsg(call("c1", "read", `{}`)),
		textMsg("recovered"),
	}}
	req := baseRequest(fp, tool)
	req.Validate = func(args, parameters json.RawMessage) error {
		panic("validate boom")
	}

	evs, end := collect(t, Run(context.Background(), req))
	require.NotNil(t, end)
	assert.Equal(t, 2, fp.calls, "run must continue after a Validate panic")
	assert.Empty(t, tool.executions, "panicking validation must not execute the tool")

	endEv := toolEndEvent(t, evs, "c1")
	assert.True(t, endEv.IsError)
	assert.Nil(t, endEv.DurationMs, "the tool never ran")

	trm := toolResultMessage(t, end.Messages, "c1")
	assert.True(t, trm.IsError)
	assert.Nil(t, trm.DurationMs)
	text := toolResultText(t, trm)
	assert.Contains(t, text, "tool preparation panicked:")
	assert.Contains(t, text, "validate boom")
}

func TestConvertToLlmPanicRecovered(t *testing.T) {
	t.Parallel()

	fp := &fakeProvider{responses: []*types.AssistantMessage{textMsg("never")}}
	req := baseRequest(fp)
	req.ThinkingLevel = types.ThinkingMedium
	req.ConvertToLlm = func(msgs []types.Message) ([]types.Message, error) {
		panic("convert boom")
	}

	_, end := collect(t, Run(context.Background(), req))
	require.NotNil(t, end)
	assert.Equal(t, 0, fp.calls, "a panicking ConvertToLlm must not reach the provider")
	require.Len(t, end.Messages, 1)

	am, ok := end.Messages[0].(*types.AssistantMessage)
	require.True(t, ok)
	assert.Equal(t, types.StopError, am.StopReason)
	assert.Contains(t, am.ErrorMessage, "ConvertToLlm panicked:")
	assert.Contains(t, am.ErrorMessage, "convert boom")
	assert.Equal(t, types.ThinkingMedium, am.ThinkingLevel)
	assert.Nil(t, am.DurationMs, "no provider request happened")
}

func TestToolParametersPanicRecovered(t *testing.T) {
	t.Parallel()

	tool := newRecordingTool("read")
	tool.panicParameters = "params boom"
	fp := &fakeProvider{responses: []*types.AssistantMessage{textMsg("done")}}
	req := baseRequest(fp, tool)
	req.ThinkingLevel = types.ThinkingHigh

	evs, end := collect(t, Run(context.Background(), req))
	require.NotNil(t, end)
	assert.Equal(t, 1, fp.calls, "a panicking Parameters() must not abort the provider request")

	require.Len(t, fp.contexts, 1)
	require.Len(t, fp.contexts[0].Tools, 1, "the tool must remain listed")
	def := fp.contexts[0].Tools[0]
	assert.Equal(t, "read", def.Name)
	assert.Equal(t, "desc", def.Description)
	assert.JSONEq(t, `{"type":"object","properties":{}}`, string(def.Parameters),
		"panicking Parameters() must fall back to the empty-object schema")

	require.NotEmpty(t, evs)
	assert.Equal(t, types.AgentEnd, evs[len(evs)-1].Kind)
	require.Len(t, end.Messages, 1)
	am, ok := end.Messages[0].(*types.AssistantMessage)
	require.True(t, ok)
	assert.Equal(t, types.StopStop, am.StopReason, "the turn must complete normally")
}

// --- steering / prepared-message timing (B7) ---

func userTextOf(t *testing.T, m types.Message) string {
	t.Helper()
	u, ok := m.(*types.UserMessage)
	require.True(t, ok, "expected user message, got %T", m)
	return types.StringContentOf(mustDecodeUser(u.Content))
}

func userMessageIndex(t *testing.T, msgs []types.Message, text string) int {
	t.Helper()
	for i, m := range msgs {
		if u, ok := m.(*types.UserMessage); ok && types.StringContentOf(mustDecodeUser(u.Content)) == text {
			return i
		}
	}
	return -1
}

func TestAgent_PreparedMessagesEmittedAfterTurnStart(t *testing.T) {
	t.Parallel()

	tool := newRecordingTool("tool1")
	fp := &fakeProvider{responses: []*types.AssistantMessage{
		toolCallMsg(call("c1", "tool1", `{}`)),
		textMsg("final"),
	}}
	req := baseRequest(fp, tool)

	preparedMsg := &types.UserMessage{Content: types.TextOnly("prepared hint"), Timestamp: 42}
	steerMsg := &types.UserMessage{Content: types.TextOnly("steering"), Timestamp: 43}

	steeringCalls := 0
	req.GetSteeringMessages = func() []types.Message {
		steeringCalls++
		if steeringCalls == 2 {
			return []types.Message{steerMsg}
		}
		return nil
	}
	req.PrepareNextTurn = func(turnIndex int) ([]types.Message, error) {
		return []types.Message{preparedMsg}, nil
	}
	var persisted []types.Message
	req.Persist = func(m types.Message) error {
		persisted = append(persisted, m)
		return nil
	}

	evs, end := collect(t, Run(context.Background(), req))
	require.NotNil(t, end)
	assert.Equal(t, 2, fp.calls)

	// assistant, tool result, prepared, steering, final assistant. The prepared
	// message is persisted when the hook runs, not again when it is emitted.
	require.Len(t, persisted, 5)
	preparedPersists := 0
	for _, m := range persisted {
		if m == preparedMsg {
			preparedPersists++
		}
	}
	assert.Equal(t, 1, preparedPersists, "prepared message must be persisted exactly once")

	turnEnd := -1
	for i, ev := range evs {
		if ev.Kind == types.TurnEnd {
			turnEnd = i
			break
		}
	}
	require.GreaterOrEqual(t, turnEnd, 0)
	require.GreaterOrEqual(t, len(evs), turnEnd+6)

	assert.Equal(t, types.TurnStart, evs[turnEnd+1].Kind)
	assert.Equal(t, types.MessageStart, evs[turnEnd+2].Kind)
	assert.Same(t, preparedMsg, evs[turnEnd+2].UserMsg, "prepared message must be emitted first")
	assert.Equal(t, types.MessageEnd, evs[turnEnd+3].Kind)
	assert.Same(t, preparedMsg, evs[turnEnd+3].UserMsg)
	assert.Equal(t, types.MessageStart, evs[turnEnd+4].Kind)
	assert.Same(t, steerMsg, evs[turnEnd+4].UserMsg, "steering follows prepared messages")
	assert.Equal(t, types.MessageEnd, evs[turnEnd+5].Kind)
	assert.Same(t, steerMsg, evs[turnEnd+5].UserMsg)

	// The earlier steering drain already returned a message, so the hook's
	// post-run poll must be skipped (one-at-a-time), and the final drain runs
	// after the second turn.
	assert.Equal(t, 3, steeringCalls)

	require.Len(t, fp.contexts, 2)
	ctxMsgs := fp.contexts[1].Messages
	preparedIdx := userMessageIndex(t, ctxMsgs, "prepared hint")
	steerIdx := userMessageIndex(t, ctxMsgs, "steering")
	require.NotEqual(t, -1, preparedIdx, "prepared message missing from next context")
	require.NotEqual(t, -1, steerIdx, "steering message missing from next context")
	assert.Less(t, preparedIdx, steerIdx, "prepared messages precede steering in the next request")
}

func TestAgent_SteeringQueuedDuringPrepareNextTurn(t *testing.T) {
	t.Parallel()

	tool := newRecordingTool("tool1")
	fp := &fakeProvider{responses: []*types.AssistantMessage{
		toolCallMsg(call("c1", "tool1", `{}`)),
		textMsg("final"),
	}}
	req := baseRequest(fp, tool)

	steerMsg := &types.UserMessage{Content: types.TextOnly("queued during hook"), Timestamp: 44}
	queued := false
	steeringCalls := 0
	req.GetSteeringMessages = func() []types.Message {
		steeringCalls++
		if queued {
			queued = false
			return []types.Message{steerMsg}
		}
		return nil
	}
	req.PrepareNextTurn = func(turnIndex int) ([]types.Message, error) {
		queued = true
		return nil, nil
	}

	evs, end := collect(t, Run(context.Background(), req))
	require.NotNil(t, end)
	assert.Equal(t, 2, fp.calls, "steering queued during the hook must not wait an extra turn")

	turnEnd := -1
	for i, ev := range evs {
		if ev.Kind == types.TurnEnd {
			turnEnd = i
			break
		}
	}
	require.GreaterOrEqual(t, turnEnd, 0)
	require.GreaterOrEqual(t, len(evs), turnEnd+4)
	assert.Equal(t, types.TurnStart, evs[turnEnd+1].Kind)
	assert.Equal(t, types.MessageStart, evs[turnEnd+2].Kind)
	assert.Same(t, steerMsg, evs[turnEnd+2].UserMsg)
	assert.Equal(t, types.MessageEnd, evs[turnEnd+3].Kind)
	assert.Same(t, steerMsg, evs[turnEnd+3].UserMsg)

	// initial, post-turn, post-hook, post-second-turn.
	assert.Equal(t, 4, steeringCalls)

	require.Len(t, fp.contexts, 2)
	require.NotEqual(t, -1, userMessageIndex(t, fp.contexts[1].Messages, "queued during hook"),
		"steering queued during PrepareNextTurn must be in the next request")
}

func TestAgent_PreparedMessagesAfterFollowUpTurnStart(t *testing.T) {
	t.Parallel()

	fp := &fakeProvider{responses: []*types.AssistantMessage{
		textMsg("one"),
		textMsg("two"),
	}}
	req := baseRequest(fp)

	preparedMsg := &types.UserMessage{Content: types.TextOnly("prepared hint"), Timestamp: 45}
	followUpMsg := &types.UserMessage{Content: types.TextOnly("follow up"), Timestamp: 46}
	followUpCalls := 0
	req.GetFollowUpMessages = func() []types.Message {
		followUpCalls++
		if followUpCalls == 1 {
			return []types.Message{followUpMsg}
		}
		return nil
	}
	req.PrepareNextTurn = func(turnIndex int) ([]types.Message, error) {
		return []types.Message{preparedMsg}, nil
	}

	evs, end := collect(t, Run(context.Background(), req))
	require.NotNil(t, end)
	assert.Equal(t, 2, fp.calls)

	turnEnd := -1
	for i, ev := range evs {
		if ev.Kind == types.TurnEnd {
			turnEnd = i
			break
		}
	}
	require.GreaterOrEqual(t, turnEnd, 0)
	require.GreaterOrEqual(t, len(evs), turnEnd+6)
	assert.Equal(t, types.TurnStart, evs[turnEnd+1].Kind)
	assert.Equal(t, types.MessageStart, evs[turnEnd+2].Kind)
	assert.Same(t, preparedMsg, evs[turnEnd+2].UserMsg)
	assert.Equal(t, types.MessageEnd, evs[turnEnd+3].Kind)
	assert.Equal(t, types.MessageStart, evs[turnEnd+4].Kind)
	assert.Same(t, followUpMsg, evs[turnEnd+4].UserMsg)
	assert.Equal(t, types.MessageEnd, evs[turnEnd+5].Kind)

	require.Len(t, fp.contexts, 2)
	ctxMsgs := fp.contexts[1].Messages
	preparedIdx := userMessageIndex(t, ctxMsgs, "prepared hint")
	followUpIdx := userMessageIndex(t, ctxMsgs, "follow up")
	require.NotEqual(t, -1, preparedIdx)
	require.NotEqual(t, -1, followUpIdx)
	assert.Less(t, preparedIdx, followUpIdx)
}

// --- PrepareRequest context replacement (B8) ---

func TestAgent_PrepareRequest_ReplacesMessages(t *testing.T) {
	t.Parallel()

	t.Run("non-nil replacement", func(t *testing.T) {
		t.Parallel()

		fp := &fakeProvider{responses: []*types.AssistantMessage{textMsg("done")}}
		req := baseRequest(fp)
		replacement := &types.UserMessage{Content: types.TextOnly("replacement transcript"), Timestamp: 9}

		req.PrepareRequest = func(r *Request) *Request {
			cloned := *r
			cloned.Messages = []types.Message{replacement}
			cloned.SystemPrompt = "replacement system"
			return &cloned
		}

		_, end := collect(t, Run(context.Background(), req))
		require.NotNil(t, end)
		require.Len(t, fp.contexts, 1)
		require.Len(t, fp.contexts[0].Messages, 1)
		assert.Equal(t, "replacement transcript", userTextOf(t, fp.contexts[0].Messages[0]))
		assert.Equal(t, "replacement system", fp.contexts[0].SystemPrompt)

		// agent_end only carries messages produced by this run.
		require.Len(t, end.Messages, 1)
		assert.Equal(t, types.RoleAssistant, end.Messages[0].MessageRole())
		assert.Equal(t, "done", types.StringContentOf(end.Messages[0].(*types.AssistantMessage).Content))
	})

	t.Run("nil Messages leaves transcript unchanged", func(t *testing.T) {
		t.Parallel()

		fp := &fakeProvider{responses: []*types.AssistantMessage{textMsg("done")}}
		req := baseRequest(fp)

		req.PrepareRequest = func(r *Request) *Request {
			cloned := *r
			cloned.Messages = nil
			return &cloned
		}

		_, end := collect(t, Run(context.Background(), req))
		require.NotNil(t, end)
		require.Len(t, fp.contexts, 1)
		require.Len(t, fp.contexts[0].Messages, 1)
		assert.Equal(t, "go", userTextOf(t, fp.contexts[0].Messages[0]))
	})

	t.Run("empty non-nil clears transcript", func(t *testing.T) {
		t.Parallel()

		fp := &fakeProvider{responses: []*types.AssistantMessage{textMsg("done")}}
		req := baseRequest(fp)

		req.PrepareRequest = func(r *Request) *Request {
			cloned := *r
			cloned.Messages = []types.Message{}
			return &cloned
		}

		_, end := collect(t, Run(context.Background(), req))
		require.NotNil(t, end)
		require.Len(t, fp.contexts, 1)
		assert.Empty(t, fp.contexts[0].Messages)
	})
}

// Steering queued during a slow PrepareNextTurn hook on the follow-up path must
// be picked up before the follow-up and without an extra provider turn.
func TestAgent_SteeringQueuedDuringFollowUpPrepareNextTurn(t *testing.T) {
	t.Parallel()

	fp := &fakeProvider{responses: []*types.AssistantMessage{
		textMsg("one"),
		textMsg("two"),
	}}
	req := baseRequest(fp)

	preparedMsg := &types.UserMessage{Content: types.TextOnly("prepared hint"), Timestamp: 47}
	steerMsg := &types.UserMessage{Content: types.TextOnly("steering during hook"), Timestamp: 48}
	followUpMsg := &types.UserMessage{Content: types.TextOnly("follow up"), Timestamp: 49}

	queued := false
	steeringCalls := 0
	req.GetSteeringMessages = func() []types.Message {
		steeringCalls++
		if queued {
			queued = false
			return []types.Message{steerMsg}
		}
		return nil
	}
	followUpCalls := 0
	req.GetFollowUpMessages = func() []types.Message {
		followUpCalls++
		if followUpCalls == 1 {
			return []types.Message{followUpMsg}
		}
		return nil
	}
	req.PrepareNextTurn = func(turnIndex int) ([]types.Message, error) {
		queued = true
		return []types.Message{preparedMsg}, nil
	}

	evs, end := collect(t, Run(context.Background(), req))
	require.NotNil(t, end)
	assert.Equal(t, 2, fp.calls, "steering queued during the follow-up hook must not add a turn")

	turnEnd := -1
	for i, ev := range evs {
		if ev.Kind == types.TurnEnd {
			turnEnd = i
			break
		}
	}
	require.GreaterOrEqual(t, turnEnd, 0)
	require.GreaterOrEqual(t, len(evs), turnEnd+8)

	// previous turn_end -> turn_start -> prepared -> steering -> follow-up.
	assert.Equal(t, types.TurnStart, evs[turnEnd+1].Kind)
	assert.Equal(t, types.MessageStart, evs[turnEnd+2].Kind)
	assert.Same(t, preparedMsg, evs[turnEnd+2].UserMsg)
	assert.Equal(t, types.MessageEnd, evs[turnEnd+3].Kind)
	assert.Equal(t, types.MessageStart, evs[turnEnd+4].Kind)
	assert.Same(t, steerMsg, evs[turnEnd+4].UserMsg)
	assert.Equal(t, types.MessageEnd, evs[turnEnd+5].Kind)
	assert.Equal(t, types.MessageStart, evs[turnEnd+6].Kind)
	assert.Same(t, followUpMsg, evs[turnEnd+6].UserMsg)
	assert.Equal(t, types.MessageEnd, evs[turnEnd+7].Kind)

	// initial drain, post-turn drain, post-hook re-poll, post-second-turn drain.
	assert.Equal(t, 4, steeringCalls)

	require.Len(t, fp.contexts, 2)
	ctxMsgs := fp.contexts[1].Messages
	preparedIdx := userMessageIndex(t, ctxMsgs, "prepared hint")
	steerIdx := userMessageIndex(t, ctxMsgs, "steering during hook")
	followUpIdx := userMessageIndex(t, ctxMsgs, "follow up")
	require.NotEqual(t, -1, preparedIdx, "prepared message missing from next context")
	require.NotEqual(t, -1, steerIdx, "steering message missing from next context")
	require.NotEqual(t, -1, followUpIdx, "follow-up message missing from next context")
	assert.Less(t, preparedIdx, steerIdx, "prepared precedes steering")
	assert.Less(t, steerIdx, followUpIdx, "steering precedes follow-up")
}

// --- context-rich PrepareNextTurnContext hook (B9) ---

func TestAgent_PrepareNextTurnContext_ReceivesTurnState(t *testing.T) {
	t.Parallel()

	tool := newRecordingTool("tool1")
	fp := &fakeProvider{responses: []*types.AssistantMessage{
		toolCallMsg(call("c1", "tool1", `{}`)),
		textMsg("final"),
	}}
	req := baseRequest(fp, tool)

	appended := &types.UserMessage{Content: types.TextOnly("hook append"), Timestamp: 50}
	var captured TurnContext
	req.PrepareNextTurnContext = func(tc TurnContext) (*TurnUpdate, error) {
		captured = tc
		return &TurnUpdate{Append: []types.Message{appended}}, nil
	}

	_, end := collect(t, Run(context.Background(), req))
	require.NotNil(t, end)

	require.NotNil(t, captured.Message)
	assert.Same(t, fp.responses[0], captured.Message, "TurnContext.Message must be the completed assistant message")
	require.Len(t, captured.ToolResults, 1)
	assert.Equal(t, "c1", captured.ToolResults[0].ToolCallID)
	assert.Same(t, toolResultMessage(t, end.Messages, "c1"), captured.ToolResults[0])

	require.Len(t, captured.Messages, 3, "active transcript: user, assistant, tool result")
	assert.Equal(t, types.RoleUser, captured.Messages[0].MessageRole())
	assert.Same(t, captured.Message, captured.Messages[1])
	assert.Equal(t, types.RoleToolResult, captured.Messages[2].MessageRole())

	require.Len(t, captured.NewMessages, 2, "messages produced by this run before the hook")
	assert.Same(t, captured.Message, captured.NewMessages[0])
	assert.Equal(t, types.RoleToolResult, captured.NewMessages[1].MessageRole())

	// Messages appended by the hook are not part of the snapshot it received.
	assert.NotContains(t, captured.Messages, appended)
}

func TestAgent_PrepareNextTurnContext_AppendEmissionAndPersistence(t *testing.T) {
	t.Parallel()

	tool := newRecordingTool("tool1")
	fp := &fakeProvider{responses: []*types.AssistantMessage{
		toolCallMsg(call("c1", "tool1", `{}`)),
		textMsg("final"),
	}}
	req := baseRequest(fp, tool)

	preparedMsg := &types.UserMessage{Content: types.TextOnly("prepared hint"), Timestamp: 51}
	steerMsg := &types.UserMessage{Content: types.TextOnly("steering"), Timestamp: 52}
	steeringCalls := 0
	req.GetSteeringMessages = func() []types.Message {
		steeringCalls++
		if steeringCalls == 2 {
			return []types.Message{steerMsg}
		}
		return nil
	}
	req.PrepareNextTurnContext = func(tc TurnContext) (*TurnUpdate, error) {
		return &TurnUpdate{Append: []types.Message{preparedMsg}}, nil
	}
	var persisted []types.Message
	req.Persist = func(m types.Message) error {
		persisted = append(persisted, m)
		return nil
	}

	evs, end := collect(t, Run(context.Background(), req))
	require.NotNil(t, end)
	assert.Equal(t, 2, fp.calls)

	turnEnd := -1
	for i, ev := range evs {
		if ev.Kind == types.TurnEnd {
			turnEnd = i
			break
		}
	}
	require.GreaterOrEqual(t, turnEnd, 0)
	require.GreaterOrEqual(t, len(evs), turnEnd+6)
	assert.Equal(t, types.TurnStart, evs[turnEnd+1].Kind)
	assert.Equal(t, types.MessageStart, evs[turnEnd+2].Kind)
	assert.Same(t, preparedMsg, evs[turnEnd+2].UserMsg)
	assert.Equal(t, types.MessageEnd, evs[turnEnd+3].Kind)
	assert.Equal(t, types.MessageStart, evs[turnEnd+4].Kind)
	assert.Same(t, steerMsg, evs[turnEnd+4].UserMsg)
	assert.Equal(t, types.MessageEnd, evs[turnEnd+5].Kind)

	require.Len(t, fp.contexts, 2)
	ctxMsgs := fp.contexts[1].Messages
	preparedIdx := userMessageIndex(t, ctxMsgs, "prepared hint")
	steerIdx := userMessageIndex(t, ctxMsgs, "steering")
	require.NotEqual(t, -1, preparedIdx)
	require.NotEqual(t, -1, steerIdx)
	assert.Less(t, preparedIdx, steerIdx)

	// assistant, tool result, prepared, steering, final assistant; prepared
	// is persisted once at hook time, not again on emission.
	require.Len(t, persisted, 5)
	preparedPersists := 0
	for _, m := range persisted {
		if m == preparedMsg {
			preparedPersists++
		}
	}
	assert.Equal(t, 1, preparedPersists)
}

func TestAgent_PrepareNextTurnContext_ReplacesMessages(t *testing.T) {
	t.Parallel()

	tool := newRecordingTool("tool1")
	fp := &fakeProvider{responses: []*types.AssistantMessage{
		toolCallMsg(call("c1", "tool1", `{}`)),
		textMsg("final"),
	}}
	req := baseRequest(fp, tool)

	replacement := &types.UserMessage{Content: types.TextOnly("compacted transcript"), Timestamp: 53}
	req.PrepareNextTurnContext = func(tc TurnContext) (*TurnUpdate, error) {
		return &TurnUpdate{Messages: []types.Message{replacement}}, nil
	}

	_, end := collect(t, Run(context.Background(), req))
	require.NotNil(t, end)
	require.Len(t, fp.contexts, 2)
	require.Len(t, fp.contexts[1].Messages, 1)
	assert.Equal(t, "compacted transcript", userTextOf(t, fp.contexts[1].Messages[0]))
	assert.Equal(t, "sys", fp.contexts[1].SystemPrompt)

	// agent_end still contains only the run-produced messages.
	require.Len(t, end.Messages, 3)
	for _, m := range end.Messages {
		if u, ok := m.(*types.UserMessage); ok {
			assert.NotEqual(t, "compacted transcript", userTextOf(t, u))
		}
	}
}

func TestAgent_PrepareNextTurnContext_ModelAndThinkingLevel(t *testing.T) {
	t.Parallel()

	tool := &modelAwareTool{}
	fp := &fakeProvider{responses: []*types.AssistantMessage{
		toolCallMsg(call("c1", "aware_tool", `{}`)),
		textMsg("two"),
	}}
	req := baseRequest(fp, tool)

	nextModel := &types.Model{ID: "next-model", API: types.APIOpenAICompat, Provider: "next"}
	high := types.ThinkingHigh
	req.PrepareNextTurnContext = func(tc TurnContext) (*TurnUpdate, error) {
		return &TurnUpdate{Model: nextModel, ThinkingLevel: &high}, nil
	}

	_, end := collect(t, Run(context.Background(), req))
	require.NotNil(t, end)
	require.Len(t, fp.models, 2)
	assert.Same(t, nextModel, fp.models[1], "next provider request must use the updated model")
	assert.Same(t, nextModel, tool.model, "updated model must be re-injected into tools")
	require.Len(t, fp.options, 2)
	assert.Equal(t, types.ThinkingHigh, fp.options[1].ThinkingLevel)
}

func TestAgent_PrepareNextTurnContext_TakesPrecedenceOverLegacy(t *testing.T) {
	t.Parallel()

	tool := newRecordingTool("tool1")
	fp := &fakeProvider{responses: []*types.AssistantMessage{
		toolCallMsg(call("c1", "tool1", `{}`)),
		textMsg("two"),
	}}
	req := baseRequest(fp, tool)

	newMsg := &types.UserMessage{Content: types.TextOnly("new hook"), Timestamp: 54}
	oldMsg := &types.UserMessage{Content: types.TextOnly("old hook"), Timestamp: 55}
	oldCalled := false
	newCalled := false
	req.PrepareNextTurn = func(turnIndex int) ([]types.Message, error) {
		oldCalled = true
		return []types.Message{oldMsg}, nil
	}
	req.PrepareNextTurnContext = func(tc TurnContext) (*TurnUpdate, error) {
		newCalled = true
		return &TurnUpdate{Append: []types.Message{newMsg}}, nil
	}

	_, end := collect(t, Run(context.Background(), req))
	require.NotNil(t, end)
	assert.True(t, newCalled)
	assert.False(t, oldCalled, "legacy hook must not run when the context hook is set")
	require.Len(t, fp.contexts, 2)
	assert.NotEqual(t, -1, userMessageIndex(t, fp.contexts[1].Messages, "new hook"))
	assert.Equal(t, -1, userMessageIndex(t, fp.contexts[1].Messages, "old hook"))
}

func TestAgent_PrepareNextTurnContext_ErrorTerminalTurn(t *testing.T) {
	t.Parallel()

	tool := newRecordingTool("tool1")
	fp := &fakeProvider{responses: []*types.AssistantMessage{
		toolCallMsg(call("c1", "tool1", `{}`)),
		textMsg("never"),
	}}
	req := baseRequest(fp, tool)
	req.PrepareNextTurnContext = func(tc TurnContext) (*TurnUpdate, error) {
		return nil, fmt.Errorf("context hook boom")
	}

	evs, end := collect(t, Run(context.Background(), req))
	require.NotNil(t, end)
	assert.Equal(t, 1, fp.calls, "hook error must not start another provider request")

	turnStarts, turnEnds, agentEnds := 0, 0, 0
	for _, ev := range evs {
		switch ev.Kind {
		case types.TurnStart:
			turnStarts++
		case types.TurnEnd:
			turnEnds++
		case types.AgentEnd:
			agentEnds++
		}
	}
	assert.Equal(t, 1, agentEnds)
	assert.Equal(t, turnStarts, turnEnds, "terminal error turn must be balanced")
	assert.Equal(t, 2, turnStarts)

	require.NotEmpty(t, end.Messages)
	synthetic, ok := end.Messages[len(end.Messages)-1].(*types.AssistantMessage)
	require.True(t, ok)
	assert.Equal(t, types.StopError, synthetic.StopReason)
	assert.Contains(t, synthetic.ErrorMessage, "context hook boom")
}

// --- cancellation terminal turn (B18) ---

// cancelingCloseProvider starts a stream, cancels the run, then closes the
// channel without a terminal event.
type cancelingCloseProvider struct {
	cancel context.CancelFunc
	calls  int
}

func (p *cancelingCloseProvider) Stream(ctx context.Context, model *types.Model, cx *types.Context, opts *types.StreamOptions) <-chan types.AssistantMessageEvent {
	p.calls++
	ch := make(chan types.AssistantMessageEvent, 2)
	ch <- types.Partial{
		Kind:    types.EvStart,
		Partial: &types.AssistantMessage{Timestamp: time.Now().UnixMilli()},
	}
	p.cancel()
	close(ch)
	return ch
}

func TestRunCancellationAfterTurnEmitsAbortedTurn(t *testing.T) {
	t.Parallel()

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	fp := &fakeProvider{responses: []*types.AssistantMessage{textMsg("done")}}
	req := baseRequest(fp)
	req.FinishTurn = func(s TurnSummary) *FinishTurnDecision {
		cancel()
		return nil
	}

	evs, end := collect(t, Run(ctx, req))
	require.NotNil(t, end)
	assert.Equal(t, 1, fp.calls)

	require.NotEmpty(t, end.Messages)
	aborted, ok := end.Messages[len(end.Messages)-1].(*types.AssistantMessage)
	require.True(t, ok)
	assert.Equal(t, types.StopAborted, aborted.StopReason)
	assert.NotEmpty(t, aborted.ErrorMessage)
	assert.Nil(t, aborted.DurationMs)

	agentEnds, turnStarts, turnEnds := 0, 0, 0
	for _, ev := range evs {
		switch ev.Kind {
		case types.AgentEnd:
			agentEnds++
		case types.TurnStart:
			turnStarts++
		case types.TurnEnd:
			turnEnds++
		}
	}
	assert.Equal(t, 1, agentEnds, "exactly one agent_end")
	require.NotEmpty(t, evs)
	assert.Equal(t, types.AgentEnd, evs[len(evs)-1].Kind)
	assert.Equal(t, turnStarts, turnEnds, "turn_start/turn_end must be balanced")
	assert.GreaterOrEqual(t, turnStarts, 1)

	var abortedStarts, abortedEnds, abortedTurns int
	for _, ev := range evs {
		if ev.Message != aborted {
			continue
		}
		switch ev.Kind {
		case types.MessageStart:
			abortedStarts++
		case types.MessageEnd:
			abortedEnds++
		case types.TurnEnd:
			abortedTurns++
		}
	}
	assert.Equal(t, 1, abortedStarts)
	assert.Equal(t, 1, abortedEnds)
	assert.Equal(t, 1, abortedTurns)
}

func TestRunPreCanceledEmitsAbortedTurn(t *testing.T) {
	t.Parallel()

	ctx, cancel := context.WithCancel(context.Background())
	cancel() // already canceled before Run

	fp := &fakeProvider{responses: []*types.AssistantMessage{textMsg("never")}}
	evs, end := collect(t, Run(ctx, baseRequest(fp)))
	require.NotNil(t, end)
	assert.Equal(t, 0, fp.calls, "a canceled run must not call the provider")

	require.Len(t, end.Messages, 1)
	aborted, ok := end.Messages[0].(*types.AssistantMessage)
	require.True(t, ok)
	assert.Equal(t, types.StopAborted, aborted.StopReason)
	assert.NotEmpty(t, aborted.ErrorMessage)

	agentEnds, turnStarts, turnEnds := 0, 0, 0
	var abortedStarts, abortedEnds, abortedTurns int
	for _, ev := range evs {
		switch ev.Kind {
		case types.AgentEnd:
			agentEnds++
		case types.TurnStart:
			turnStarts++
		case types.TurnEnd:
			turnEnds++
		}
		if ev.Message == aborted {
			switch ev.Kind {
			case types.MessageStart:
				abortedStarts++
			case types.MessageEnd:
				abortedEnds++
			case types.TurnEnd:
				abortedTurns++
			}
		}
	}
	assert.Equal(t, 1, agentEnds)
	require.NotEmpty(t, evs)
	assert.Equal(t, types.AgentEnd, evs[len(evs)-1].Kind)
	assert.Equal(t, 1, turnStarts)
	assert.Equal(t, 1, turnEnds)
	assert.Equal(t, 1, abortedStarts)
	assert.Equal(t, 1, abortedEnds)
	assert.Equal(t, 1, abortedTurns)
}

func TestRunClosedStreamCanceledIsAborted(t *testing.T) {
	t.Parallel()

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	p := &cancelingCloseProvider{cancel: cancel}
	evs, end := collect(t, Run(ctx, baseRequest(p)))
	require.NotNil(t, end)
	assert.Equal(t, 1, p.calls)

	require.Len(t, end.Messages, 1)
	aborted, ok := end.Messages[0].(*types.AssistantMessage)
	require.True(t, ok)
	assert.Equal(t, types.StopAborted, aborted.StopReason)
	assert.NotEqual(t, types.StopError, aborted.StopReason)
	assert.Contains(t, aborted.ErrorMessage, "context canceled")

	agentEnds, turnStarts, turnEnds := 0, 0, 0
	for _, ev := range evs {
		switch ev.Kind {
		case types.AgentEnd:
			agentEnds++
		case types.TurnStart:
			turnStarts++
		case types.TurnEnd:
			turnEnds++
		}
	}
	assert.Equal(t, 1, agentEnds)
	require.NotEmpty(t, evs)
	assert.Equal(t, types.AgentEnd, evs[len(evs)-1].Kind)
	assert.Equal(t, turnStarts, turnEnds)
}

// --- auto-compaction retention/hook (U8/U9/B32) ---

func compactionLoop(msgs []types.Message, window int64, cfg *AutoCompactConfig) *loop {
	return &loop{
		ctx:      context.Background(),
		req:      &Request{Model: &types.Model{ID: "m", ContextWindow: window}, AutoCompact: cfg},
		messages: msgs,
		newMsgs:  []types.Message{},
	}
}

func TestAutoCompactUsageThreshold(t *testing.T) {
	t.Parallel()

	build := func(usage types.Usage) []types.Message {
		return []types.Message{
			&types.UserMessage{Content: types.TextOnly(strings.Repeat("a", 400))}, // ~100 tokens
			&types.AssistantMessage{Usage: usage},
			&types.UserMessage{Content: types.TextOnly(strings.Repeat("b", 400))}, // ~100 tokens
		}
	}

	summarized := 0
	cfg := &AutoCompactConfig{
		ReserveTokens:    100,
		KeepRecentTokens: 50,
		Summarize: func(ctx context.Context, msgs []types.Message) (string, error) {
			summarized++
			return "summary", nil
		},
		OnCompacted: func(info CompactionInfo) error { return nil },
	}

	// usage 800 + trailing 100 == window(1000)-reserve(100): not above.
	below := compactionLoop(build(types.Usage{Input: 700, Output: 100}), 1000, cfg)
	require.NoError(t, below.maybeCompact())
	assert.Zero(t, summarized, "estimated == threshold must not compact")

	// usage 850 + trailing 100 > 900: compact.
	above := compactionLoop(build(types.Usage{Input: 750, Output: 100}), 1000, cfg)
	require.NoError(t, above.maybeCompact())
	assert.Equal(t, 1, summarized, "estimated above threshold must compact")
}

func TestAutoCompactThresholdTokens(t *testing.T) {
	t.Parallel()

	build := func(usage types.Usage) []types.Message {
		return []types.Message{
			&types.UserMessage{Content: types.TextOnly(strings.Repeat("a", 400))}, // ~100 tokens
			&types.AssistantMessage{Usage: usage},
			&types.UserMessage{Content: types.TextOnly(strings.Repeat("b", 400))}, // ~100 tokens
		}
	}

	tests := []struct {
		name          string
		window        int64
		reserve       int64
		threshold     int64
		usage         types.Usage
		wantCompact   bool
		wantKeptCount int
	}{
		{
			name:        "at explicit threshold does not compact",
			window:      1000,
			threshold:   500,
			usage:       types.Usage{Input: 300, Output: 100}, // 400 + 100 == 500
			wantCompact: false,
		},
		{
			name:          "above explicit threshold compacts with retention",
			window:        1000,
			threshold:     500,
			usage:         types.Usage{Input: 350, Output: 100}, // 450 + 100 == 550 > 500
			wantCompact:   true,
			wantKeptCount: 1,
		},
		{
			name:          "takes smaller of ThresholdTokens and window-ReserveTokens",
			window:        1000,
			reserve:       600, // window-reserve = 400 < 500
			threshold:     500,
			usage:         types.Usage{Input: 250, Output: 100}, // 350 + 100 == 450 > 400
			wantCompact:   true,
			wantKeptCount: 1,
		},
		{
			name:          "ThresholdTokens smaller than window-ReserveTokens wins",
			window:        1000,
			reserve:       200, // window-reserve = 800 > 500
			threshold:     500,
			usage:         types.Usage{Input: 350, Output: 100}, // 450 + 100 == 550 > 500
			wantCompact:   true,
			wantKeptCount: 1,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			summarized := 0
			var gotKept int
			cfg := &AutoCompactConfig{
				ReserveTokens:    tt.reserve,
				ThresholdTokens:  tt.threshold,
				KeepRecentTokens: 50,
				Summarize: func(ctx context.Context, msgs []types.Message) (string, error) {
					summarized++
					return "summary", nil
				},
				OnCompacted: func(info CompactionInfo) error {
					gotKept = len(info.Kept)
					return nil
				},
			}

			l := compactionLoop(build(tt.usage), tt.window, cfg)
			require.NoError(t, l.maybeCompact())
			if tt.wantCompact {
				assert.Equal(t, 1, summarized)
				assert.Equal(t, tt.wantKeptCount, gotKept)
			} else {
				assert.Zero(t, summarized)
			}
		})
	}
}

func TestAutoCompactLegacyThresholdFrac(t *testing.T) {
	t.Parallel()

	persisted := 0
	cfg := &AutoCompactConfig{
		ThresholdFrac: 0.5,
		Summarize: func(ctx context.Context, msgs []types.Message) (string, error) {
			return "legacy summary", nil
		},
	}

	// 1000 chars ~= 250 tokens < 50? no: window 100*0.5=50, so it triggers.
	l := compactionLoop([]types.Message{
		&types.UserMessage{Content: types.TextOnly(strings.Repeat("x", 1000))},
	}, 100, cfg)
	l.req.Persist = func(m types.Message) error { persisted++; return nil }
	require.NoError(t, l.maybeCompact())
	require.Len(t, l.messages, 1)
	assert.Contains(t, types.StringContentOf(mustDecodeUser(l.messages[0].(*types.UserMessage).Content)), "legacy summary")
	require.Len(t, l.newMsgs, 1, "legacy mode persists the summary as a message")
	assert.Equal(t, 1, persisted)

	// 100 chars ~= 25 tokens < 50: no compaction.
	small := compactionLoop([]types.Message{
		&types.UserMessage{Content: types.TextOnly(strings.Repeat("x", 100))},
	}, 100, cfg)
	require.NoError(t, small.maybeCompact())
	assert.Len(t, small.messages, 1)
	assert.Empty(t, small.newMsgs)
}

func TestAutoCompactKeepRecentCutAndThinkingFreeInput(t *testing.T) {
	t.Parallel()

	u0 := &types.UserMessage{Content: types.TextOnly("prefix user"), Timestamp: 1}
	a0 := &types.AssistantMessage{
		Content: []types.AssistantContent{
			types.ThinkingContent{Type: types.TypeThinking, Thinking: "SECRET THOUGHTS"},
			types.TextContent{Type: types.TypeText, Text: strings.Repeat("z", 400)},
		},
	}
	u1 := &types.UserMessage{Content: types.TextOnly("boundary user"), Timestamp: 2}
	a1 := &types.AssistantMessage{Content: []types.AssistantContent{types.TextContent{Type: types.TypeText, Text: strings.Repeat("a", 200)}}}
	u2 := &types.UserMessage{Content: types.TextOnly("kept user B"), Timestamp: 3}
	a2 := &types.AssistantMessage{Content: []types.AssistantContent{types.TextContent{Type: types.TypeText, Text: "tail"}}}
	msgs := []types.Message{u0, a0, u1, a1, u2, a2}

	var summaryInput []types.Message
	var info *CompactionInfo
	cfg := &AutoCompactConfig{
		ReserveTokens:    10,
		KeepRecentTokens: 20,
		Summarize: func(ctx context.Context, msgs []types.Message) (string, error) {
			summaryInput = msgs
			return "summary", nil
		},
		OnCompacted: func(ci CompactionInfo) error {
			info = &ci
			return nil
		},
	}
	l := compactionLoop(msgs, 100, cfg)
	l.req.Persist = func(m types.Message) error { t.Fatal("hook mode must not persist the summary"); return nil }

	require.NoError(t, l.maybeCompact())

	require.Len(t, summaryInput, 2, "summarize only the prefix before the cut")
	assert.Same(t, u0, summaryInput[0])
	summaryAssistant, ok := summaryInput[1].(*types.AssistantMessage)
	require.True(t, ok)
	assert.NotSame(t, a0, summaryAssistant)
	for _, blk := range summaryAssistant.Content {
		_, isThinking := blk.(types.ThinkingContent)
		assert.False(t, isThinking, "summary input must omit thinking blocks")
	}
	// Original message is untouched.
	assert.Len(t, a0.Content, 2)
	_, originalThinking := a0.Content[0].(types.ThinkingContent)
	assert.True(t, originalThinking, "original thinking must not be mutated")

	require.NotNil(t, info)
	assert.Equal(t, "summary", info.Summary)
	assert.Greater(t, info.TokensBefore, int64(90))
	require.Len(t, info.SummaryInput, 2)
	require.Len(t, info.Kept, 4)
	assert.Same(t, u1, info.Kept[0])
	assert.Same(t, a1, info.Kept[1])
	assert.Same(t, u2, info.Kept[2])
	assert.Same(t, a2, info.Kept[3])

	require.Len(t, l.messages, 5, "[summary] + kept suffix")
	assert.Contains(t, types.StringContentOf(mustDecodeUser(l.messages[0].(*types.UserMessage).Content)), "summary")
	assert.Same(t, u1, l.messages[1])
	assert.Same(t, a2, l.messages[4])
	assert.Empty(t, l.newMsgs, "hook mode must not record the summary as a run message")
}

func TestAutoCompactNilHookPersistsSummary(t *testing.T) {
	t.Parallel()

	u0 := &types.UserMessage{Content: types.TextOnly("prefix user")}
	a0 := &types.AssistantMessage{Content: []types.AssistantContent{types.TextContent{Type: types.TypeText, Text: strings.Repeat("z", 400)}}}
	u1 := &types.UserMessage{Content: types.TextOnly("boundary user")}
	a1 := &types.AssistantMessage{Content: []types.AssistantContent{types.TextContent{Type: types.TypeText, Text: strings.Repeat("a", 200)}}}
	u2 := &types.UserMessage{Content: types.TextOnly("tail")}

	persisted := []types.Message{}
	cfg := &AutoCompactConfig{
		ReserveTokens:    10,
		KeepRecentTokens: 20,
		Summarize: func(ctx context.Context, msgs []types.Message) (string, error) {
			return "summary", nil
		},
	}
	l := compactionLoop([]types.Message{u0, a0, u1, a1, u2}, 100, cfg)
	l.req.Persist = func(m types.Message) error {
		persisted = append(persisted, m)
		return nil
	}

	require.NoError(t, l.maybeCompact())
	require.Len(t, persisted, 1, "summary is persisted exactly once")
	assert.Same(t, l.messages[0], persisted[0])
	require.Len(t, l.newMsgs, 1)
	assert.Same(t, l.messages[0], l.newMsgs[0])
	require.Len(t, l.messages, 4, "[summary] + kept suffix")
}

func TestAutoCompactOnCompactedRunLevel(t *testing.T) {
	t.Parallel()

	u0 := &types.UserMessage{Content: types.TextOnly("prefix user")}
	a0 := &types.AssistantMessage{Content: []types.AssistantContent{types.TextContent{Type: types.TypeText, Text: strings.Repeat("z", 4000)}}}
	u1 := &types.UserMessage{Content: types.TextOnly("boundary user")}
	a1 := &types.AssistantMessage{Content: []types.AssistantContent{types.TextContent{Type: types.TypeText, Text: strings.Repeat("a", 4000)}}}
	u2 := &types.UserMessage{Content: types.TextOnly("tail")}

	fp := &fakeProvider{responses: []*types.AssistantMessage{textMsg("done")}}
	req := Request{
		Messages: []types.Message{u0, a0, u1, a1, u2},
		Model:    &types.Model{ID: "m", API: types.APIOpenAICompat, Provider: "p", ContextWindow: 1500},
		Provider: fp,
	}
	var info *CompactionInfo
	req.AutoCompact = &AutoCompactConfig{
		ReserveTokens:    100,
		KeepRecentTokens: 10,
		Summarize: func(ctx context.Context, msgs []types.Message) (string, error) {
			return "compact summary", nil
		},
		OnCompacted: func(ci CompactionInfo) error {
			info = &ci
			return nil
		},
	}
	var persisted []types.Message
	req.Persist = func(m types.Message) error {
		persisted = append(persisted, m)
		return nil
	}

	_, end := collect(t, Run(context.Background(), req))
	require.NotNil(t, end)
	require.NotNil(t, info)
	require.Len(t, info.Kept, 3)
	assert.Same(t, u1, info.Kept[0])
	encoded, err := json.Marshal(*info)
	require.NoError(t, err, "host must be able to serialize CompactionInfo")
	assert.Contains(t, string(encoded), "compact summary")

	require.Len(t, fp.contexts, 1)
	ctxMsgs := fp.contexts[0].Messages
	require.Len(t, ctxMsgs, 4, "[summary, u1, a1, u2]")
	assert.Contains(t, types.StringContentOf(mustDecodeUser(ctxMsgs[0].(*types.UserMessage).Content)), "compact summary")

	// The summary is host-owned: not persisted and not in agent_end messages.
	require.Len(t, persisted, 1, "only the produced assistant message is persisted")
	assert.Equal(t, types.RoleAssistant, persisted[0].MessageRole())
	require.Len(t, end.Messages, 1)
	for _, m := range end.Messages {
		if u, ok := m.(*types.UserMessage); ok {
			assert.NotContains(t, types.StringContentOf(mustDecodeUser(u.Content)), "compact summary")
		}
	}
}

func TestAutoCompactOnCompactedErrorTerminatesRun(t *testing.T) {
	t.Parallel()

	u0 := &types.UserMessage{Content: types.TextOnly("prefix user")}
	a0 := &types.AssistantMessage{Content: []types.AssistantContent{types.TextContent{Type: types.TypeText, Text: strings.Repeat("z", 4000)}}}
	u1 := &types.UserMessage{Content: types.TextOnly("boundary user")}
	a1 := &types.AssistantMessage{Content: []types.AssistantContent{types.TextContent{Type: types.TypeText, Text: strings.Repeat("a", 200)}}}
	u2 := &types.UserMessage{Content: types.TextOnly("tail")}

	fp := &fakeProvider{responses: []*types.AssistantMessage{textMsg("never")}}
	req := Request{
		Messages: []types.Message{u0, a0, u1, a1, u2},
		Model:    &types.Model{ID: "m", API: types.APIOpenAICompat, Provider: "p", ContextWindow: 1000},
		Provider: fp,
	}
	var summaryInput []types.Message
	req.AutoCompact = &AutoCompactConfig{
		ReserveTokens:    100,
		KeepRecentTokens: 10,
		Summarize: func(ctx context.Context, msgs []types.Message) (string, error) {
			summaryInput = msgs
			return "summary", nil
		},
		OnCompacted: func(ci CompactionInfo) error {
			return fmt.Errorf("hook boom")
		},
	}

	_, end := collect(t, Run(context.Background(), req))
	require.NotNil(t, end)
	assert.Equal(t, 0, fp.calls, "hook error must terminate before the provider call")
	require.NotEmpty(t, end.Messages)
	synthetic, ok := end.Messages[len(end.Messages)-1].(*types.AssistantMessage)
	require.True(t, ok)
	assert.Equal(t, types.StopError, synthetic.StopReason)
	assert.Contains(t, synthetic.ErrorMessage, "compaction:")
	assert.Contains(t, synthetic.ErrorMessage, "hook boom")
	assert.NotContains(t, synthetic.ErrorMessage, "session persist")
	require.Len(t, summaryInput, 2, "hook must run with a non-empty prefix")
}

func TestAutoCompactCutZeroDoesNotSummarize(t *testing.T) {
	t.Parallel()

	u := &types.UserMessage{Content: types.TextOnly(strings.Repeat("x", 400))} // ~100 tokens
	a := &types.AssistantMessage{Content: []types.AssistantContent{types.TextContent{Type: types.TypeText, Text: "ok"}}}
	msgs := []types.Message{u, a}

	summarizeCalls, hookCalls := 0, 0
	cfg := &AutoCompactConfig{
		ReserveTokens: 10, // threshold 90 tokens; estimate ~101
		Summarize: func(ctx context.Context, msgs []types.Message) (string, error) {
			summarizeCalls++
			return "summary", nil
		},
		OnCompacted: func(info CompactionInfo) error {
			hookCalls++
			return nil
		},
	}
	l := compactionLoop(msgs, 100, cfg)
	original := l.messages
	require.NoError(t, l.maybeCompact())

	assert.Zero(t, summarizeCalls, "no prefix below keep-recent must not be summarized")
	assert.Zero(t, hookCalls)
	require.Len(t, l.messages, len(original))
	for i := range original {
		assert.Same(t, original[i], l.messages[i])
	}
	assert.Same(t, &original[0], &l.messages[0], "transcript slice must be untouched")
	assert.Empty(t, l.newMsgs)
}

func TestAutoCompactUsageDeepCopyAndNil(t *testing.T) {
	t.Parallel()

	reasoning := int64(42)
	var info *CompactionInfo
	cfg := &AutoCompactConfig{
		ReserveTokens:    100,
		KeepRecentTokens: 50,
		Summarize: func(ctx context.Context, msgs []types.Message) (string, error) {
			return "summary", nil
		},
		OnCompacted: func(ci CompactionInfo) error {
			info = &ci
			return nil
		},
	}

	lastAssistant := &types.AssistantMessage{Usage: types.Usage{Input: 750, Output: 100, Reasoning: &reasoning}}
	l := compactionLoop([]types.Message{
		&types.UserMessage{Content: types.TextOnly(strings.Repeat("a", 400))},
		lastAssistant,
		&types.UserMessage{Content: types.TextOnly(strings.Repeat("b", 400))},
	}, 1000, cfg)
	require.NoError(t, l.maybeCompact())
	require.NotNil(t, info)
	require.NotNil(t, info.Usage)
	require.NotNil(t, info.Usage.Reasoning)
	assert.NotSame(t, lastAssistant.Usage.Reasoning, info.Usage.Reasoning, "usage copy must not alias Reasoning")
	assert.Equal(t, int64(42), *info.Usage.Reasoning)

	// No usage on the last assistant -> nil Usage in CompactionInfo.
	info = nil
	l = compactionLoop([]types.Message{
		&types.UserMessage{Content: types.TextOnly(strings.Repeat("a", 400))},
		&types.AssistantMessage{Content: []types.AssistantContent{types.TextContent{Type: types.TypeText, Text: strings.Repeat("z", 400)}}},
		&types.UserMessage{Content: types.TextOnly(strings.Repeat("b", 400))},
	}, 100, &AutoCompactConfig{
		ReserveTokens:    10,
		KeepRecentTokens: 50,
		Summarize: func(ctx context.Context, msgs []types.Message) (string, error) {
			return "summary", nil
		},
		OnCompacted: func(ci CompactionInfo) error {
			info = &ci
			return nil
		},
	})
	require.NoError(t, l.maybeCompact())
	require.NotNil(t, info)
	assert.Nil(t, info.Usage)
}

func TestCompactSettingsDefaults(t *testing.T) {
	t.Parallel()

	reserve, keep, retention := compactSettings(&AutoCompactConfig{})
	assert.Equal(t, int64(16384), reserve)
	assert.Equal(t, int64(20000), keep)
	assert.False(t, retention, "ReserveTokens==0 selects the legacy path")

	reserve, keep, retention = compactSettings(&AutoCompactConfig{ReserveTokens: 100})
	assert.Equal(t, int64(100), reserve)
	assert.Equal(t, int64(20000), keep)
	assert.True(t, retention)

	reserve, keep, retention = compactSettings(&AutoCompactConfig{ReserveTokens: 100, KeepRecentTokens: 5})
	assert.Equal(t, int64(100), reserve)
	assert.Equal(t, int64(5), keep)
	assert.True(t, retention)
}

func TestAutoCompactLegacyWithHook(t *testing.T) {
	t.Parallel()

	a := &types.AssistantMessage{
		Content: []types.AssistantContent{
			types.ThinkingContent{Type: types.TypeThinking, Thinking: "SECRET"},
			types.TextContent{Type: types.TypeText, Text: "old answer"},
		},
	}
	msgs := []types.Message{
		&types.UserMessage{Content: types.TextOnly(strings.Repeat("x", 1000))},
		a,
	}
	var info *CompactionInfo
	var summarizeInput []types.Message
	cfg := &AutoCompactConfig{
		ThresholdFrac: 0.5,
		Summarize: func(ctx context.Context, msgs []types.Message) (string, error) {
			summarizeInput = msgs
			return "legacy summary", nil
		},
		OnCompacted: func(ci CompactionInfo) error {
			info = &ci
			return nil
		},
	}
	l := compactionLoop(msgs, 100, cfg)
	persisted := 0
	l.req.Persist = func(m types.Message) error { persisted++; return nil }

	require.NoError(t, l.maybeCompact())
	require.NotNil(t, info)
	assert.Equal(t, "legacy summary", info.Summary)
	assert.Nil(t, info.Kept, "legacy mode has no retained suffix")
	require.Len(t, info.SummaryInput, 2, "legacy summary input is the whole transcript")
	require.Len(t, summarizeInput, 2)
	for i := range summarizeInput {
		assert.Same(t, summarizeInput[i], info.SummaryInput[i])
	}
	summaryAssistant := info.SummaryInput[1].(*types.AssistantMessage)
	for _, blk := range summaryAssistant.Content {
		_, thinking := blk.(types.ThinkingContent)
		assert.False(t, thinking)
	}
	require.Len(t, l.messages, 1)
	assert.Contains(t, types.StringContentOf(mustDecodeUser(l.messages[0].(*types.UserMessage).Content)), "legacy summary")
	assert.Empty(t, l.newMsgs)
	assert.Zero(t, persisted, "hook mode must not persist the summary")
}

// --- context overflow detection & compact-and-retry recovery (pi 73f8de80b) ---

// overflowProvider returns a context-overflow StreamError on its first call
// (and on every call when alwaysOverflow is set), then a normal DoneEvent.
type overflowProvider struct {
	mu             sync.Mutex
	calls          int
	contexts       []*types.Context
	alwaysOverflow bool
}

func (p *overflowProvider) Stream(ctx context.Context, model *types.Model, cx *types.Context, opts *types.StreamOptions) <-chan types.AssistantMessageEvent {
	p.mu.Lock()
	i := p.calls
	p.calls++
	p.contexts = append(p.contexts, cx)
	p.mu.Unlock()

	ch := make(chan types.AssistantMessageEvent, 8)
	go func() {
		defer close(ch)
		start := time.Now().UnixMilli()
		if i == 0 || p.alwaysOverflow {
			msg := &types.AssistantMessage{
				Content:      []types.AssistantContent{},
				StopReason:   types.StopError,
				ErrorMessage: "prompt is too long: 200000 tokens > 100000 maximum",
				Timestamp:    start,
			}
			ch <- types.Partial{Kind: types.EvStart, Partial: msg}
			ch <- types.StreamErrorEvent{Kind: types.EvStreamError, Reason: types.StopError, Message: msg}
			return
		}
		final := &types.AssistantMessage{
			Content:    []types.AssistantContent{types.TextContent{Type: "text", Text: "ok:recovered"}},
			StopReason: types.StopStop,
			Timestamp:  start,
		}
		ch <- types.Partial{Kind: types.EvStart, Partial: &types.AssistantMessage{Timestamp: start}}
		ch <- types.DoneEvent{Kind: types.EvDone, Reason: types.StopStop, Message: final}
	}()
	return ch
}

// overflowTranscript builds a transcript with a compactable prefix: two long
// user messages plus the current user prompt. The forced retention cut keeps
// u2 and the current message (keepRecent defaults to 20000 tokens; u2 alone
// crosses it), so the retried stream still sees the current prompt.
func overflowTranscript() []types.Message {
	return []types.Message{
		&types.UserMessage{Content: types.TextOnly(strings.Repeat("a ", 25000)), Timestamp: 1}, // 50k chars
		&types.UserMessage{Content: types.TextOnly(strings.Repeat("b ", 45000)), Timestamp: 2}, // 90k chars
		&types.UserMessage{Content: types.TextOnly("answer me"), Timestamp: 3},
	}
}

func currentUserMsg() *types.UserMessage {
	return &types.UserMessage{Content: types.TextOnly("answer me"), Timestamp: 3}
}

func overflowRequest(p types.Provider, summarize func(ctx context.Context, msgs []types.Message) (string, error)) Request {
	req := Request{
		Messages: overflowTranscript(),
		Model:    &types.Model{ID: "m", API: types.APIOpenAICompat, Provider: "p", ContextWindow: 100000},
		Provider: p,
	}
	if summarize != nil {
		req.AutoCompact = &AutoCompactConfig{ThresholdFrac: 0.8, Summarize: summarize}
	}
	return req
}

func assertEventsBalanced(t *testing.T, evs []types.AgentEvent) {
	t.Helper()
	starts, ends, turnStarts, turnEnds := 0, 0, 0, 0
	for _, ev := range evs {
		switch ev.Kind {
		case types.MessageStart:
			starts++
		case types.MessageEnd:
			ends++
		case types.TurnStart:
			turnStarts++
		case types.TurnEnd:
			turnEnds++
		}
	}
	assert.Equal(t, starts, ends, "message_start/message_end must be balanced")
	assert.Equal(t, turnStarts, turnEnds, "turn_start/turn_end must be balanced")
}

func TestContextOverflowCompactsAndRetriesOnce(t *testing.T) {
	p := &overflowProvider{}
	var (
		mu         sync.Mutex
		persisted  []types.Message
		summarizes int
	)
	req := overflowRequest(p, func(ctx context.Context, msgs []types.Message) (string, error) {
		mu.Lock()
		summarizes++
		mu.Unlock()
		return "compact summary", nil
	})
	req.Persist = func(m types.Message) error {
		mu.Lock()
		persisted = append(persisted, m)
		mu.Unlock()
		return nil
	}

	evs, end := collect(t, Run(context.Background(), req))
	require.NotNil(t, end)

	// Exactly one compaction and two provider calls (failed stream + retry).
	assert.Equal(t, 1, summarizes, "exactly one forced compaction")
	assert.Equal(t, 2, p.calls, "overflow stream plus one retry")

	// The run completes normally with the retried assistant message.
	require.NotEmpty(t, end.Messages)
	final := end.Messages[len(end.Messages)-1].(*types.AssistantMessage)
	require.NotNil(t, final)
	assert.Equal(t, types.StopStop, final.StopReason)
	assert.Equal(t, "ok:recovered", assistantText(final))

	// Persisted messages: only the compaction summary and the final assistant.
	mu.Lock()
	require.Len(t, persisted, 2, "only summary and final assistant are persisted: %+v", persisted)
	mu.Unlock()
	_, isUser := persisted[0].(*types.UserMessage)
	assert.True(t, isUser, "first persisted message is the compaction summary")
	summaryBlocks, _ := types.DecodeUserContent(persisted[0].(*types.UserMessage).Content)
	assert.Contains(t, types.StringContentOf(summaryBlocks), "compact summary")
	fa, isAssistant := persisted[1].(*types.AssistantMessage)
	require.True(t, isAssistant)
	assert.Equal(t, types.StopStop, fa.StopReason)

	// The retried request sees the summary followed by the kept suffix ending
	// in the current user message — the failed assistant message is gone and
	// the current prompt survived the forced compaction.
	require.Len(t, p.contexts, 2)
	require.Len(t, p.contexts[1].Messages, 3)
	_, isSummaryUser := p.contexts[1].Messages[0].(*types.UserMessage)
	assert.True(t, isSummaryUser, "retry context should start with the summary")
	retryText := ""
	for _, m := range p.contexts[1].Messages[1:] {
		u := m.(*types.UserMessage)
		blocks, _ := types.DecodeUserContent(u.Content)
		retryText += types.StringContentOf(blocks) + "|"
	}
	assert.Contains(t, retryText, "b", "kept suffix retained")
	assert.Contains(t, retryText, "answer me", "the current user message must survive forced compaction")

	assertEventsBalanced(t, evs)
	assert.Equal(t, 2, len(end.Messages), "agent_end carries summary + final assistant")
}

func TestContextOverflowWithoutAutoCompactIsTerminal(t *testing.T) {
	p := &overflowProvider{}
	evs, end := collect(t, Run(context.Background(), overflowRequest(p, nil)))
	require.NotNil(t, end)
	require.NotEmpty(t, end.Messages)
	final := end.Messages[len(end.Messages)-1].(*types.AssistantMessage)
	require.NotNil(t, final)
	assert.Equal(t, types.StopError, final.StopReason)
	assert.Contains(t, final.ErrorMessage, "prompt is too long")
	assert.Equal(t, 1, p.calls, "no retry without AutoCompact")
	assertEventsBalanced(t, evs)
}

func TestContextOverflowTwiceCompactsOnceThenTerminal(t *testing.T) {
	p := &overflowProvider{alwaysOverflow: true}
	var (
		mu         sync.Mutex
		persisted  []types.Message
		summarizes int
	)
	req := overflowRequest(p, func(ctx context.Context, msgs []types.Message) (string, error) {
		mu.Lock()
		summarizes++
		mu.Unlock()
		return "compact summary", nil
	})
	req.Persist = func(m types.Message) error {
		mu.Lock()
		persisted = append(persisted, m)
		mu.Unlock()
		return nil
	}

	evs, end := collect(t, Run(context.Background(), req))
	require.NotNil(t, end)

	assert.Equal(t, 1, summarizes, "only one compact-and-retry attempt per run")
	assert.Equal(t, 2, p.calls, "failed stream plus one retry only")

	require.NotEmpty(t, end.Messages)
	final := end.Messages[len(end.Messages)-1].(*types.AssistantMessage)
	require.NotNil(t, final)
	assert.Equal(t, types.StopError, final.StopReason)
	assert.Contains(t, final.ErrorMessage, "prompt is too long")

	// The first (dropped) overflow message is not persisted; the retried one
	// follows the normal terminal path and is.
	mu.Lock()
	require.Len(t, persisted, 2, "summary plus retried failed assistant: %+v", persisted)
	mu.Unlock()
	fa, ok := persisted[1].(*types.AssistantMessage)
	require.True(t, ok)
	assert.Equal(t, types.StopError, fa.StopReason)

	assertEventsBalanced(t, evs)
}

func TestContextOverflowRecoveryFailsWhenSummarizeErrors(t *testing.T) {
	p := &overflowProvider{}
	req := overflowRequest(p, func(ctx context.Context, msgs []types.Message) (string, error) {
		return "", errors.New("summarizer down")
	})
	var mu sync.Mutex
	var persisted []types.Message
	req.Persist = func(m types.Message) error {
		mu.Lock()
		persisted = append(persisted, m)
		mu.Unlock()
		return nil
	}
	evs, end := collect(t, Run(context.Background(), req))
	require.NotNil(t, end)
	require.NotEmpty(t, end.Messages)
	final := end.Messages[len(end.Messages)-1].(*types.AssistantMessage)
	require.NotNil(t, final)
	assert.Equal(t, types.StopError, final.StopReason)
	assert.Contains(t, final.ErrorMessage, "context overflow recovery")
	assert.Contains(t, final.ErrorMessage, "summarizer down")
	assert.Equal(t, 1, p.calls, "no retry when force compaction fails")
	mu.Lock()
	defer mu.Unlock()
	assert.Empty(t, persisted, "the failed assistant message must not be persisted")
	assertEventsBalanced(t, evs)
}

// assistantText extracts the concatenated text blocks of an assistant message.
func assistantText(m *types.AssistantMessage) string {
	out := ""
	for _, blk := range m.Content {
		if tc, ok := blk.(types.TextContent); ok {
			out += tc.Text
		}
	}
	return out
}

// Regression (B31 review): with the legacy compaction config
// (ReserveTokens <= 0) the forced recovery must still keep a recent suffix —
// the retried stream must contain the summary AND the current user message,
// never a summary-only transcript.
func TestContextOverflowLegacyConfigKeepsCurrentMessage(t *testing.T) {
	p := &overflowProvider{}
	req := overflowRequest(p, func(ctx context.Context, msgs []types.Message) (string, error) {
		return "compact summary", nil
	})
	require.NotNil(t, req.AutoCompact)
	assert.EqualValues(t, 0, req.AutoCompact.ReserveTokens, "test targets the legacy config")
	_, end := collect(t, Run(context.Background(), req))
	require.NotNil(t, end)
	assert.Equal(t, types.StopStop, end.Messages[len(end.Messages)-1].(*types.AssistantMessage).StopReason)

	require.Len(t, p.contexts, 2)
	retry := p.contexts[1].Messages
	require.GreaterOrEqual(t, len(retry), 2)
	blocks, _ := types.DecodeUserContent(retry[0].(*types.UserMessage).Content)
	assert.Contains(t, types.StringContentOf(blocks), "compact summary", "summary first")
	texts := make([]string, 0, len(retry)-1)
	for _, m := range retry[1:] {
		u := m.(*types.UserMessage)
		b, _ := types.DecodeUserContent(u.Content)
		texts = append(texts, types.StringContentOf(b))
	}
	assert.Contains(t, strings.Join(texts, "|"), "answer me",
		"the current user message was passed to the retried stream")
}

// A forced recovery with nothing safely compactable must terminate with a
// clear error and must not persist the failed assistant message.
func TestContextOverflowNothingCompactableFailsCleanly(t *testing.T) {
	p := &overflowProvider{}
	req := Request{
		Messages: []types.Message{currentUserMsg()},
		Model:    &types.Model{ID: "m", API: types.APIOpenAICompat, Provider: "p", ContextWindow: 100000},
		Provider: p,
		AutoCompact: &AutoCompactConfig{ThresholdFrac: 0.8, Summarize: func(ctx context.Context, msgs []types.Message) (string, error) {
			t.Error("summarize must not be called when nothing is safely compactable")
			return "unused", nil
		}},
	}
	var mu sync.Mutex
	var persisted []types.Message
	req.Persist = func(m types.Message) error {
		mu.Lock()
		persisted = append(persisted, m)
		mu.Unlock()
		return nil
	}

	evs, end := collect(t, Run(context.Background(), req))
	require.NotNil(t, end)
	final := end.Messages[len(end.Messages)-1].(*types.AssistantMessage)
	assert.Equal(t, types.StopError, final.StopReason)
	assert.Contains(t, final.ErrorMessage, "nothing safely compactable")
	assert.Equal(t, 1, p.calls, "no retry when nothing is compactable")

	mu.Lock()
	defer mu.Unlock()
	assert.Empty(t, persisted, "the failed assistant message must not be persisted")
	assertEventsBalanced(t, evs)
}

// Cancellation during forced compaction wins over any compaction error and
// ends the run aborted — no retry stream is issued.
func TestContextOverflowCancelDuringCompaction(t *testing.T) {
	p := &overflowProvider{}
	ctx, cancel := context.WithCancel(context.Background())
	req := overflowRequest(p, func(ctx context.Context, msgs []types.Message) (string, error) {
		cancel()
		return "compact summary", nil
	})
	evs, end := collect(t, Run(ctx, req))
	require.NotNil(t, end)
	final := end.Messages[len(end.Messages)-1].(*types.AssistantMessage)
	assert.Equal(t, types.StopAborted, final.StopReason, "cancellation during forced compaction must abort, not report a compaction error")
	assert.NotContains(t, final.ErrorMessage, "compaction:")
	assert.Equal(t, 1, p.calls, "no retry stream after cancellation")
	assertEventsBalanced(t, evs)
}

// A no-body HTTP 413 reaches the agent boundary as the HTTPStatusError
// sentinel text; recovery must still compact and retry (pi 73f8de80b).
func TestContextOverflowHTTP413NoBodyRecovers(t *testing.T) {
	p := &http413Provider{}
	var mu sync.Mutex
	summarizes := 0
	req := overflowRequest(p, func(ctx context.Context, msgs []types.Message) (string, error) {
		mu.Lock()
		summarizes++
		mu.Unlock()
		return "compact summary", nil
	})
	evs, end := collect(t, Run(context.Background(), req))
	require.NotNil(t, end)
	final := end.Messages[len(end.Messages)-1].(*types.AssistantMessage)
	assert.Equal(t, types.StopStop, final.StopReason)
	mu.Lock()
	defer mu.Unlock()
	assert.Equal(t, 1, summarizes, "forced compaction ran")
	assert.Equal(t, 2, p.calls, "overflow stream plus one retry")
	assertEventsBalanced(t, evs)
}

// http413Provider returns the empty-body HTTP 413 sentinel error text first,
// then a normal response.
type http413Provider struct {
	mu          sync.Mutex
	calls       int
	contexts413 []*types.Context
}

func (p *http413Provider) Stream(ctx context.Context, model *types.Model, cx *types.Context, opts *types.StreamOptions) <-chan types.AssistantMessageEvent {
	p.mu.Lock()
	i := p.calls
	p.calls++
	p.contexts413 = append(p.contexts413, cx)
	p.mu.Unlock()
	ch := make(chan types.AssistantMessageEvent, 8)
	go func() {
		defer close(ch)
		start := time.Now().UnixMilli()
		if i == 0 {
			msg := &types.AssistantMessage{
				Content:      []types.AssistantContent{},
				StopReason:   types.StopError,
				ErrorMessage: (&provider.HTTPStatusError{StatusCode: 413}).Error(),
				Timestamp:    start,
			}
			ch <- types.Partial{Kind: types.EvStart, Partial: msg}
			ch <- types.StreamErrorEvent{Kind: types.EvStreamError, Reason: types.StopError, Message: msg}
			return
		}
		final := &types.AssistantMessage{
			Content:    []types.AssistantContent{types.TextContent{Type: "text", Text: "ok:413-recovered"}},
			StopReason: types.StopStop,
			Timestamp:  start,
		}
		ch <- types.Partial{Kind: types.EvStart, Partial: &types.AssistantMessage{Timestamp: start}}
		ch <- types.DoneEvent{Kind: types.EvDone, Reason: types.StopStop, Message: final}
	}()
	return ch
}

// OnCompacted fires during forced recovery and owns summary persistence.
func TestContextOverflowForcedCompactionOnCompacted(t *testing.T) {
	p := &overflowProvider{}
	var (
		mu         sync.Mutex
		persisted  []types.Message
		infos      []CompactionInfo
		summarizes int
	)
	req := overflowRequest(p, func(ctx context.Context, msgs []types.Message) (string, error) {
		mu.Lock()
		summarizes++
		mu.Unlock()
		return "hook summary", nil
	})
	req.AutoCompact.OnCompacted = func(info CompactionInfo) error {
		mu.Lock()
		infos = append(infos, info)
		mu.Unlock()
		return nil
	}
	req.Persist = func(m types.Message) error {
		mu.Lock()
		persisted = append(persisted, m)
		mu.Unlock()
		return nil
	}

	_, end := collect(t, Run(context.Background(), req))
	require.NotNil(t, end)
	assert.Equal(t, types.StopStop, end.Messages[len(end.Messages)-1].(*types.AssistantMessage).StopReason)

	mu.Lock()
	defer mu.Unlock()
	require.Len(t, infos, 1, "OnCompacted ran during forced recovery")
	assert.Equal(t, "hook summary", infos[0].Summary)
	for _, m := range persisted {
		_, isUser := m.(*types.UserMessage)
		assert.False(t, isUser, "OnCompacted owns summary persistence; Persist must not see it")
	}
	assert.Equal(t, 2, p.calls)
}

// PrepareRequest is re-applied after forced compaction, so the retried
// stream reflects the hook's replacement (here: a system-level transcript
// swap that prepends a marker user message).
func TestContextOverflowReappliesPrepareRequestOnRetry(t *testing.T) {
	p := &overflowProvider{}
	var prepareCalls int
	req := overflowRequest(p, func(ctx context.Context, msgs []types.Message) (string, error) {
		return "compact summary", nil
	})
	req.PrepareRequest = func(r *Request) *Request {
		prepareCalls++
		replaced := append([]types.Message{currentUserMsg()}, r.Messages...)
		next := *r
		next.Messages = replaced
		return &next
	}
	_, end := collect(t, Run(context.Background(), req))
	require.NotNil(t, end)
	assert.Equal(t, types.StopStop, end.Messages[len(end.Messages)-1].(*types.AssistantMessage).StopReason)
	assert.GreaterOrEqual(t, prepareCalls, 2, "PrepareRequest ran for the original stream and the retry")

	require.Len(t, p.contexts, 2)
	retry := p.contexts[1].Messages
	require.NotEmpty(t, retry)
	first := retry[0].(*types.UserMessage)
	blocks, _ := types.DecodeUserContent(first.Content)
	assert.Contains(t, types.StringContentOf(blocks), "answer me",
		"retried context reflects the hook's replacement")
}
