package api

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"path/filepath"
	"regexp"
	"strings"
	"time"
	"uuid"

	"github.com/moznion/go-optional"
	"github.com/rs/zerolog/log"

	"github.com/AgentDrasil/asgard/backend/lib/agents/dispatch"
	"github.com/AgentDrasil/asgard/backend/lib/dbmodels"
	"github.com/AgentDrasil/asgard/backend/lib/runnerhub"
	"github.com/AgentDrasil/asgard/pkg/agentspec"
)

var envCommandRegex = regexp.MustCompile(`(^|\s)/env:([A-Za-z0-9_]+)`)

// convertEnvCommands replaces slash env annotations like /env:VAR_NAME with env `VAR_NAME`.
// It requires /env: to be preceded by start-of-string or whitespace so URLs like https://x.com/env:KEY are preserved.
func convertEnvCommands(prompt string) string {
	if prompt == "" || !strings.Contains(prompt, "/env:") {
		return prompt
	}
	return envCommandRegex.ReplaceAllString(prompt, "${1}env `$2`")
}

// TriggerMessageRequest represents the payload for POST /api/agents/{id}/message.
type TriggerMessageRequest struct {
	Prompt string `json:"prompt"`
	ChatID string `json:"chatId,omitempty"`
	RunDir string `json:"runDir,omitempty"`
	// RunnerID is the runner a new chat executes on. Required when the chat
	// has no runner yet; afterwards it may be omitted or repeat the bound one.
	RunnerID          string `json:"runnerId,omitempty"`
	Model             string `json:"model,omitempty"`
	Wait              bool   `json:"wait,omitempty"`
	Headless          bool   `json:"-"`
	AllowCrossSession *bool  `json:"allowCrossSession,omitempty"`
	// Worktree opts a new chat in to its own git worktree of RunDir. It is
	// only honoured while the chat has no messages.
	Worktree bool `json:"worktree,omitempty"`

	Metadata map[string]any `json:"metadata,omitempty"`

	Attachments []dbmodels.Attachment `json:"attachments,omitempty"`
}

// formatPromptWithAttachments formats a user prompt with attached files info for sandboxed agent execution.
// It enforces zero-trust validation:
// 1. Limits attachments to at most 20 entries.
// 2. Ignores any client-supplied Path.
// 3. Sanitizes Name via filepath.Base, length <= 255, and control character filtering.
// 4. Generates sandbox path strictly as /tmp/attachments/<safeName>.
func formatPromptWithAttachments(prompt string, attachments []dbmodels.Attachment) string {
	prompt = convertEnvCommands(prompt)
	if len(attachments) == 0 {
		return prompt
	}

	maxAtts := 20
	if len(attachments) > maxAtts {
		attachments = attachments[:maxAtts]
	}

	type validAtt struct {
		name        string
		sandboxPath string
		size        int64
	}

	valid := make([]validAtt, 0, len(attachments))
	for _, att := range attachments {
		rawName := strings.TrimSpace(att.Name)
		if rawName == "" {
			continue
		}
		// Replace backslashes first for cross-platform safety
		rawName = strings.ReplaceAll(rawName, "\\", "/")
		base := filepath.Base(rawName)
		if base == "." || base == ".." || base == "/" || base != rawName {
			continue
		}
		if len(base) > 255 {
			continue
		}

		var sb strings.Builder
		hasControl := false
		for _, r := range base {
			if r < 32 || r == 127 || r == '/' || r == '\\' {
				hasControl = true
				break
			}
			sb.WriteRune(r)
		}
		if hasControl {
			continue
		}
		safeName := strings.TrimSpace(sb.String())
		if safeName == "" || safeName == "." || safeName == ".." {
			continue
		}

		sandboxPath := "/tmp/attachments/" + safeName
		valid = append(valid, validAtt{
			name:        safeName,
			sandboxPath: sandboxPath,
			size:        att.Size,
		})
	}

	if len(valid) == 0 {
		return prompt
	}

	var sb strings.Builder
	sb.WriteString(prompt)
	sb.WriteString("\n\n[Attached Files]\n")
	for _, att := range valid {
		fmt.Fprintf(&sb, "- %s (%s, %d bytes)\n", att.name, att.sandboxPath, att.size)
	}
	sb.WriteString("Please inspect and process these attachments directly from the sandbox filesystem.")

	return sb.String()
}

// cancelWhenDone runs cancel once ctx ends (no-op for a nil ctx). The returned
// func detaches it.
func cancelWhenDone(ctx context.Context, cancel func()) func() bool {
	if ctx == nil {
		return func() bool { return false }
	}
	return context.AfterFunc(ctx, cancel)
}

// findLoadedAgent returns the loaded agent with the given id or name, or nil.
func (s *Server) findLoadedAgent(agentID string) *agentspec.Agent {
	s.mu.RLock()
	defer s.mu.RUnlock()
	for _, a := range s.agents {
		if a.Config.ID == agentID || a.Config.Name == agentID {
			return a
		}
	}
	return nil
}

// handleTriggerMessage handles POST /api/agents/{id}/message, launching agent execution
// either asynchronously (202 Accepted) or synchronously (200 OK when wait=true).
func (s *Server) handleTriggerMessage(w http.ResponseWriter, r *http.Request) {
	agentID := r.PathValue("id")
	if agentID == "" {
		http.Error(w, `{"error":"agent id is required"}`, http.StatusBadRequest)
		return
	}

	targetAgent := s.findLoadedAgent(agentID)

	// A runner-owned agent is only visible once the request names its runner,
	// so with runner binding the lookup is finished below.
	if targetAgent == nil && !s.bindingEnforced() {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusNotFound)
		_ = json.NewEncoder(w).Encode(map[string]string{"error": "agent not found"})
		return
	}

	var req TriggerMessageRequest
	if r.Body != nil && r.Body != http.NoBody {
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			http.Error(w, `{"error":"invalid request body: `+err.Error()+`"}`, http.StatusBadRequest)
			return
		}
	}

	s.triggerMessage(context.Background(), r, w, agentID, targetAgent, req, r.URL.Query().Get("wait") == "true")
}

// triggerMessage is the body of POST /api/agents/{id}/message once the request
// is decoded: it launches the agent run and writes the response to w.
// targetAgent is nil when the agent is runner-owned and still to be resolved
// through runner binding. queryWait is the ?wait=true query flag. When
// stopWith is non-nil, a synchronous (wait) execution started here is cancelled
// as soon as it ends (in-process callers whose own run went away).
func (s *Server) triggerMessage(stopWith context.Context, authReq *http.Request, w http.ResponseWriter, agentID string, targetAgent *agentspec.Agent, req TriggerMessageRequest, queryWait bool) {
	if strings.TrimSpace(req.Prompt) == "" {
		http.Error(w, `{"error":"prompt is required"}`, http.StatusBadRequest)
		return
	}

	chatID := req.ChatID
	if chatID == "" {
		chatID = uuid.NewV7().String()
	} else if !IsValidChatID(chatID) {
		http.Error(w, `{"error":"invalid chatId format"}`, http.StatusBadRequest)
		return
	}

	// Anything but a subagent's push or reply is a reason to run the chat: it
	// ends the hold a stop put on subagent messages.
	if src, _ := req.Metadata["source"].(string); src != "subagent-finished" && src != "subagent-reply" && src != "subagent-ask" && src != "subagent-answer" {
		s.clearStopped(chatID)
	}

	runnerID, needBind, bindErr := s.resolveRunner(chatID, req.RunnerID)
	if bindErr == nil && runnerID != "" && authReq != nil {
		// Applies to bound chats too, so a revoked user is cut off. In-process
		// callers (call-peer) pass no request: peers stay on the caller's runner.
		bindErr = s.authorizeRunner(authReq, runnerID)
	}
	if bindErr != nil {
		writeJSONError(w, bindErr.status, bindErr.msg)
		return
	}
	if targetAgent == nil {
		var ferr error
		targetAgent, ferr = s.findAgentFor(runnerID, agentID)
		if ferr != nil {
			writeJSONError(w, http.StatusInternalServerError, "failed to list agents of runner: "+ferr.Error())
			return
		}
		if targetAgent == nil {
			writeJSONError(w, http.StatusNotFound, "agent not found")
			return
		}
	}
	if req.Worktree {
		if msg := s.worktreeOptInError(targetAgent, req.RunDir); msg != "" {
			writeJSONError(w, http.StatusBadRequest, msg)
			return
		}
	}
	if needBind {
		if berr := s.persistRunnerBinding(chatID, runnerID); berr != nil {
			writeJSONError(w, berr.status, berr.msg)
			return
		}
	}

	wait := req.Wait || queryWait

	var callerSubject string
	if authReq != nil {
		callerSubject = s.userSubject(authReq)
	}

	// A call-peer from the run holding this chat's guard is admitted under
	// that guard instead of hitting the chat-wide 409.
	if pc := peerCallFromContext(stopWith); pc != nil && pc.chatID == chatID {
		if s.triggerNestedPeer(stopWith, w, pc, targetAgent, runnerID, chatID, req) {
			return
		}
	}

	// 1. Workflow branch: acquire the guard; on conflict return 409, otherwise run
	// runWorkflow and keep the guard release
	if targetAgent.Config.Type == "workflow" {
		execCtx, handle, loaded := s.beginExecution(chatID, targetAgent.Config.ID, true)
		if loaded {
			http.Error(w, `{"error":"session is already running a task"}`, http.StatusConflict)
			return
		}
		if !s.requireRunnerOnline(w, runnerID) {
			s.releaseExecution(chatID)
			handle.cancel()
			return
		}

		runDirOpt := optional.None[string]()
		if req.RunDir != "" {
			runDirOpt = optional.Some(req.RunDir)
		}
		allowOpt := optional.None[bool]()
		if req.AllowCrossSession != nil {
			allowOpt = optional.Some(*req.AllowCrossSession)
		}
		if s.repo != nil {
			agentIconOpt := dbmodels.SessionAgentIconOption(targetAgent.Config.Icon)
			if err := s.repo.UpdateAgentSession(chatID, targetAgent.Config.ID, "", "", runDirOpt, allowOpt, callerSubject, agentIconOpt, dbmodels.SessionWorktreeOption(req.Worktree)); err != nil {
				log.Warn().Err(err).Str("chat_id", chatID).Msg("failed to update agent session on trigger message")
			}
		}

		if wait {
			defer s.releaseExecution(chatID)
			defer handle.cancel()
			defer cancelWhenDone(stopWith, func() {
				s.cancelWorkflowSession(chatID, handle)
				handle.cancel()
			})()
			status, output, err := s.runWorkflow(execCtx, targetAgent, chatID, req)
			if err != nil {
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(http.StatusInternalServerError)
				_ = json.NewEncoder(w).Encode(map[string]any{
					"status": status,
					"error":  err.Error(),
					"chatId": chatID,
				})
				return
			}
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusOK)
			_ = json.NewEncoder(w).Encode(map[string]any{
				"status": status,
				"output": output,
				"chatId": chatID,
			})
			return
		}

		// Async workflow
		go func() {
			defer s.releaseExecution(chatID)
			defer handle.cancel()
			_, _, err := s.runWorkflow(execCtx, targetAgent, chatID, req)
			if err != nil {
				log.Error().Err(err).Str("chat_id", chatID).Str("agent", targetAgent.Config.ID).Msg("async workflow execution error")
			}
		}()

		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusAccepted)
		_ = json.NewEncoder(w).Encode(map[string]any{
			"status": "accepted",
			"chatId": chatID,
		})
		return
	}

	// Try to acquire the guard
	execCtx, handle, loaded := s.beginExecution(chatID, targetAgent.Config.ID, false)

	// 2. Synchronous wait branch while running: keep the existing 409 contract
	if wait && loaded {
		http.Error(w, `{"error":"session is already running a task"}`, http.StatusConflict)
		return
	}

	// 3. Synchronous wait branch while idle: keep the existing sync path with guard release
	if wait && !loaded {
		defer s.releaseExecution(chatID)
		defer handle.cancel()
		defer cancelWhenDone(stopWith, handle.cancel)()
		if !s.requireRunnerOnline(w, runnerID) {
			return
		}
		runDirOpt := optional.None[string]()
		if req.RunDir != "" {
			runDirOpt = optional.Some(req.RunDir)
		}
		allowOpt := optional.None[bool]()
		if req.AllowCrossSession != nil {
			allowOpt = optional.Some(*req.AllowCrossSession)
		}
		if s.repo != nil {
			agentIconOpt := dbmodels.SessionAgentIconOption(targetAgent.Config.Icon)
			if err := s.repo.UpdateAgentSession(chatID, targetAgent.Config.ID, "", "", runDirOpt, allowOpt, callerSubject, agentIconOpt, dbmodels.SessionWorktreeOption(req.Worktree)); err != nil {
				log.Warn().Err(err).Str("chat_id", chatID).Msg("failed to update agent session on trigger message")
			}
		}
		status, output, err := s.runSingleAgent(execCtx, targetAgent, chatID, req)
		if err != nil {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusInternalServerError)
			_ = json.NewEncoder(w).Encode(map[string]any{
				"status": status,
				"error":  err.Error(),
				"chatId": chatID,
			})
			return
		}

		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		_ = json.NewEncoder(w).Encode(map[string]any{
			"status": status,
			"output": output,
			"chatId": chatID,
		})
		return
	}

	// 4. Async single-agent enqueue branch: !wait && loaded
	if loaded {
		if len(req.Attachments) > 0 {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusBadRequest)
			_ = json.NewEncoder(w).Encode(map[string]string{"error": "queued messages only support plain text; attachments are not allowed"})
			return
		}

		// A run that sits idle waiting for its subagents takes the message as
		// its next turn right away instead of queueing it behind a run that
		// only ends when the subagents are done.
		if src, _ := req.Metadata["source"].(string); src != "subagent-finished" && src != "subagent-reply" && s.isIdleHeld(chatID) {
			if s.tryInject(chatID, targetAgent.Config.ID, req.Prompt) {
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(http.StatusAccepted)
				_ = json.NewEncoder(w).Encode(map[string]any{
					"status":   "accepted",
					"chatId":   chatID,
					"injected": true,
				})
				return
			}
		}

		if s.repo != nil {
			existing, err := s.repo.GetQueuedMessages(chatID)
			if err != nil {
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(http.StatusInternalServerError)
				_ = json.NewEncoder(w).Encode(map[string]string{"error": "failed to check queue capacity: " + err.Error()})
				return
			}
			if len(existing) >= dbmodels.MaxQueuedMessagesPerSession {
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(http.StatusBadRequest)
				_ = json.NewEncoder(w).Encode(map[string]string{"error": queueLimitMessage})
				return
			}

			qmsg, err := s.repo.EnqueueMessage(chatID, req.Prompt, req.Model)
			if err != nil {
				if errors.Is(err, dbmodels.ErrQueueFull) {
					w.Header().Set("Content-Type", "application/json")
					w.WriteHeader(http.StatusBadRequest)
					_ = json.NewEncoder(w).Encode(map[string]string{"error": queueLimitMessage})
					return
				}
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(http.StatusInternalServerError)
				_ = json.NewEncoder(w).Encode(map[string]string{"error": "failed to enqueue message: " + err.Error()})
				return
			}

			updatedQueue, _ := s.repo.GetQueuedMessages(chatID)
			if updatedQueue == nil {
				updatedQueue = []dbmodels.QueuedMessage{}
			}
			s.PublishSessionEvent(chatID, SessionEvent{
				Type:    EventTypeQueue,
				Payload: map[string]any{"queue": updatedQueue},
			})

			// Try to start the shared consumer (in case the previous one just finished)
			session, _ := s.repo.GetSessionMeta(chatID)
			runDir := req.RunDir
			if session != nil && session.RunDir != "" {
				runDir = session.RunDir
			}
			s.unparkQueue(chatID)
			s.startQueueConsumerIfIdle(chatID, targetAgent, runDir)

			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusAccepted)
			_ = json.NewEncoder(w).Encode(map[string]any{
				"status":    "queued",
				"chatId":    chatID,
				"messageId": qmsg.ID,
			})
			return
		}

		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusServiceUnavailable)
		_ = json.NewEncoder(w).Encode(map[string]string{"error": "database unavailable in degraded mode"})
		return
	}

	// 5. Async single-agent initial dispatch branch: !wait && !loaded
	// The guard lifecycle is fully handed over to runSingleAgentWithQueue (no defer here)
	if !s.requireRunnerOnline(w, runnerID) {
		s.releaseExecution(chatID)
		handle.cancel()
		return
	}
	// A deferred quota reset of this chat gets another chance now that its
	// runner is known to be reachable.
	if s.repo != nil {
		s.goBg(func() { s.repo.RetryPendingQuotaReset(chatID) })
	}
	runDirOpt := optional.None[string]()
	if req.RunDir != "" {
		runDirOpt = optional.Some(req.RunDir)
	}
	allowOpt := optional.None[bool]()
	if req.AllowCrossSession != nil {
		allowOpt = optional.Some(*req.AllowCrossSession)
	}
	if s.repo != nil {
		agentIconOpt := dbmodels.SessionAgentIconOption(targetAgent.Config.Icon)
		if err := s.repo.UpdateAgentSession(chatID, targetAgent.Config.ID, "", "", runDirOpt, allowOpt, callerSubject, agentIconOpt, dbmodels.SessionWorktreeOption(req.Worktree)); err != nil {
			log.Warn().Err(err).Str("chat_id", chatID).Msg("failed to update agent session on trigger message")
		}
	}

	s.goBg(func() { s.runSingleAgentWithQueue(execCtx, targetAgent, chatID, req) })

	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusAccepted)
	_ = json.NewEncoder(w).Encode(map[string]any{
		"status": "accepted",
		"chatId": chatID,
	})
}

// startQueueConsumerIfIdle attempts to atomically acquire the guard and start consumer loop
func (s *Server) startQueueConsumerIfIdle(chatID string, targetAgent *agentspec.Agent, runDir string) bool {
	execCtx, handle, loaded := s.beginExecution(chatID, targetAgent.Config.ID, false)
	if loaded {
		return false
	}
	go func() {
		defer handle.cancel()
		s.runQueueConsumerLoop(execCtx, targetAgent, chatID, runDir)
	}()
	return true
}

func (s *Server) executeSingleAgent(ctx context.Context, agent *agentspec.Agent, chatID string, req TriggerMessageRequest) (string, string, error) {
	if s.runSingleAgentFn != nil {
		return s.runSingleAgentFn(ctx, agent, chatID, req)
	}
	return s.runSingleAgent(ctx, agent, chatID, req)
}

// handleQueuedTaskError handles task execution errors for both the initial run and queued tasks.
// If the error is an agentRunError (sandbox error), subsequent queued messages are cleared and an error message is appended and published.
// If it is a non-sandbox failure (excluding cancellation/shutdown), a visible error message is appended and queued messages are preserved.
func (s *Server) handleQueuedTaskError(chatID string, targetAgent *agentspec.Agent, qErr error) {
	if s.repo == nil {
		return
	}
	var runErr *agentRunError
	isRunErr := errors.As(qErr, &runErr)
	isShutdown := errors.Is(qErr, context.Canceled) || errors.Is(qErr, context.DeadlineExceeded)
	// A failure that is not the aftermath of a stop is the chat's durable
	// outcome (a stop has recorded "killed" already), so subagent list and
	// status report it as failed, also after a restart.
	if (isRunErr || !isShutdown) && !s.sessionStopInProgress(chatID) {
		if err := s.repo.SetSpawnOutcome(chatID, dbmodels.SpawnOutcomeFailed); err != nil {
			log.Warn().Err(err).Str("chat_id", chatID).Msg("failed to record failed outcome")
		}
	}
	if isRunErr {
		// Core sandbox failure: clear the remaining queue and append an error notice
		_, _ = s.repo.ClearQueuedMessages(chatID)
		errMsg := dbmodels.ChatMessage{
			ID:        fmt.Sprintf("error-%s-%s", chatID, uuid.NewV7().String()),
			Role:      "error",
			Content:   fmt.Sprintf("task execution failed: %v. all queued messages for this session have been cleared.", qErr),
			AgentName: targetAgent.Config.Name,
			Timestamp: time.Now().UnixMilli(),
		}
		_ = s.repo.AppendMessage(chatID, errMsg)
		s.PublishSessionEvent(chatID, SessionEvent{Type: EventTypeMessage, Message: &errMsg})
		s.PublishSessionEvent(chatID, SessionEvent{Type: EventTypeQueue, Payload: map[string]any{"queue": []dbmodels.QueuedMessage{}}})
	} else if !isShutdown {
		// Non-sandbox pre-execution failure that is not a graceful shutdown:
		// append a visible error telling the user the message never ran; keep the queue
		errMsg := dbmodels.ChatMessage{
			ID:        fmt.Sprintf("error-%s-%s", chatID, uuid.NewV7().String()),
			Role:      "error",
			Content:   fmt.Sprintf("task scheduling failed (this message was not executed): %v", qErr),
			AgentName: targetAgent.Config.Name,
			Timestamp: time.Now().UnixMilli(),
		}
		_ = s.repo.AppendMessage(chatID, errMsg)
		s.PublishSessionEvent(chatID, SessionEvent{Type: EventTypeMessage, Message: &errMsg})
	}
}

func (s *Server) runSingleAgentWithQueue(ctx context.Context, targetAgent *agentspec.Agent, chatID string, req TriggerMessageRequest) {
	if handle := executionHandleFromContext(ctx); handle != nil {
		defer handle.cancel()
	}

	// Phase 1: execute the initial task
	_, dispatchGen := s.chatRunnerState(chatID)
	_, _, qErr := s.executeSingleAgent(ctx, targetAgent, chatID, req)
	if qErr != nil {
		s.handleQueuedTaskError(chatID, targetAgent, qErr)
		// Queued messages only wait for a runner reconnect after an offline
		// failure; any other failure would repeat for them. releaseExecution
		// drains whatever may run.
		if errors.Is(qErr, runnerhub.ErrRunnerOffline) {
			s.parkQueueUntilReconnect(chatID, dispatchGen)
		} else {
			s.parkQueue(chatID)
		}
		s.releaseExecution(chatID)
		return
	}

	// Phase 2: initial task succeeded, enter the single consumer loop for queued tasks
	s.runQueueConsumerLoop(ctx, targetAgent, chatID, req.RunDir)
}

func (s *Server) runQueueConsumerLoop(ctx context.Context, targetAgent *agentspec.Agent, chatID string, runDir string) {
	for {
		if s.repo == nil {
			s.releaseExecution(chatID)
			break
		}

		// Queued messages wait for their runner: leave them queued and let the
		// runner's reconnect restart the consumer (RunnerOnline).
		offline, gen := s.chatRunnerState(chatID)
		if offline {
			log.Info().Str("chat_id", chatID).Msg("runner offline, queued messages stay queued")
			// Parked against the generation seen here: a reconnect after this
			// observation (whose RunnerOnline may have found the guard held)
			// is noticed by the drain that releaseExecution performs.
			s.parkQueueUntilReconnect(chatID, gen)
			s.releaseExecution(chatID)
			break
		}

		// Key invariant: the Pop at the top of the loop always runs inside the
		// guard critical section
		nextMsg, popErr := s.repo.PopNextQueuedMessage(chatID)
		if popErr != nil {
			log.Error().Err(popErr).Msg("failed to pop next queued message")
			// Append a visible error but keep the remaining queue; release the
			// guard and exit
			errMsg := dbmodels.ChatMessage{
				ID:        fmt.Sprintf("error-%s-%s", chatID, uuid.NewV7().String()),
				Role:      "error",
				Content:   fmt.Sprintf("failed to fetch queued message: %v. the session is paused; queued messages are preserved and can be retried after restart.", popErr),
				AgentName: targetAgent.Config.Name,
				Timestamp: time.Now().UnixMilli(),
			}
			_ = s.repo.AppendMessage(chatID, errMsg)
			s.PublishSessionEvent(chatID, SessionEvent{Type: EventTypeMessage, Message: &errMsg})
			s.parkQueue(chatID)
			s.releaseExecution(chatID)
			break
		}
		if nextMsg == nil {
			// Release the guard and re-check non-destructively via Peek
			s.releaseExecution(chatID)
			head, perr := s.repo.PeekNextQueuedMessage(chatID)
			if perr != nil {
				log.Error().Err(perr).Msg("failed to peek next queued message")
				errMsg := dbmodels.ChatMessage{
					ID:        fmt.Sprintf("error-%s-%s", chatID, uuid.NewV7().String()),
					Role:      "error",
					Content:   fmt.Sprintf("failed to fetch queued message: %v. the session is paused; queued messages are preserved and can be retried after restart.", perr),
					AgentName: targetAgent.Config.Name,
					Timestamp: time.Now().UnixMilli(),
				}
				_ = s.repo.AppendMessage(chatID, errMsg)
				s.PublishSessionEvent(chatID, SessionEvent{Type: EventTypeMessage, Message: &errMsg})
				s.parkQueue(chatID)
				break
			}
			if head == nil {
				break // queue is truly drained; safe to exit
			}
			if _, loaded := s.activeExecutions.LoadOrStore(chatID, executionGuardValue(ctx)); loaded {
				break // a concurrent enqueuer already acquired the guard and started a new
				// consumer goroutine; head was not physically deleted and is picked up by
				// that goroutine — zero message loss
			}
			// Guard re-acquired: the destructive Pop is now safe
			s.publishSubagentState(chatID)
			nextMsg, _ = s.repo.PopNextQueuedMessage(chatID)
			if nextMsg == nil {
				// The queue head was just withdrawn by the user. This goroutine still
				// owns the guard — do NOT release it here! continue back to the loop top,
				// keeping the "Pop always runs under the guard" invariant and preventing
				// concurrent double-runs or deleting someone else's guard
				continue
			}
		}

		dispatchGen := gen

		// Broadcast the latest queue snapshot after dequeue
		remaining, _ := s.repo.GetQueuedMessages(chatID)
		if remaining == nil {
			remaining = []dbmodels.QueuedMessage{}
		}
		s.PublishSessionEvent(chatID, SessionEvent{Type: EventTypeQueue, Payload: map[string]any{"queue": remaining}})

		// Execute the queued task
		// The transcript id derives from the queued message, so a retry after
		// the runner dropped updates the same user message instead of adding one.
		_, _, qErr := s.executeSingleAgent(ctx, targetAgent, chatID, TriggerMessageRequest{
			Prompt: nextMsg.Prompt, Model: nextMsg.Model, RunDir: runDir,
			Metadata: map[string]any{"message_id": "msg-" + nextMsg.ID},
		})
		if qErr != nil {
			offline := errors.Is(qErr, runnerhub.ErrRunnerOffline)
			if offline || errors.Is(qErr, dispatch.ErrNotDispatched) {
				// The message never reached a runner: put it back at its
				// original position and keep the rest of the queue.
				if err := s.repo.RequeueFront(nextMsg); err != nil {
					log.Error().Err(err).Str("chat_id", chatID).Msg("failed to re-queue message that was not dispatched")
				}
				if q, _ := s.repo.GetQueuedMessages(chatID); q != nil {
					s.PublishSessionEvent(chatID, SessionEvent{Type: EventTypeQueue, Payload: map[string]any{"queue": q}})
				}
				if offline {
					// Only a reconnect newer than this dispatch can help.
					s.parkQueueUntilReconnect(chatID, dispatchGen)
				} else {
					// Retrying would fail the same way: notice only.
					s.handleQueuedTaskError(chatID, targetAgent, qErr)
					s.parkQueue(chatID)
				}
				s.releaseExecution(chatID)
				break
			}
			s.handleQueuedTaskError(chatID, targetAgent, qErr)
			s.parkQueue(chatID)
			s.releaseExecution(chatID)
			break
		}
	}
}

// runSingleAgent executes a single CLI agent synchronously, returning its final assistant text.
func (s *Server) runSingleAgent(ctx context.Context, agent *agentspec.Agent, chatID string, req TriggerMessageRequest) (status string, output string, err error) {
	exec := NewSingleAgentExecutor(agent, s.conf, s.repo, s, nil)
	out, err := exec.Execute(ctx, SingleAgentRunParams{
		ChatID:      chatID,
		Prompt:      req.Prompt,
		RunDir:      req.RunDir,
		Model:       req.Model,
		Metadata:    req.Metadata,
		Attachments: req.Attachments,
	})
	if err != nil {
		return "failed", "", err
	}
	return "completed", out, nil
}

// queueLimitMessage is the error body of a full per-chat message queue. It is
// shared by the writers and by SendToSubagent, which maps it to a limit error.
const queueLimitMessage = "Queue limit reached (maximum 3 messages)"
