// Copyright 2026 Google LLC
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//     http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

// Demo UI server — OpenClaw multiplex visualization.
//
// Tiny stdlib HTTP server. Reads worker + actor state from the substrate
// ateapi gRPC service, reads pod logs from the k8s API via client-go,
// exposes JSON endpoints, and serves index.html that polls them.
//
// No kubectl shellouts — all data flows go through:
//  1. ateapi gRPC (workers / actors / actor names) — mirrors the pattern
//     in demos/sandbox/client/main.go.
//  2. client-go corev1 typed client (pod logs) — uses the operator's
//     kubeconfig when running outside the cluster; in-cluster service
//     account credentials otherwise.
//
// Connecting to ateapi: by default the server auto-port-forwards to
// svc/api in ate-system, mints an ate-client ServiceAccount token, and
// verifies ateapi's serving cert against the live ClusterTrustBundle —
// the same authenticated path kubectl-ate uses. It needs a kube context
// with access to ate-system (a laptop/dev kubeconfig, or an in-cluster
// ServiceAccount with the ate-client RBAC):
//
//	PORT=8090 DEMO_NAMESPACE=openclaw-multiplex-demo go run ./server.go
//
// To target an already-forwarded endpoint instead of auto-forwarding,
// set ATEAPI_ADDR (still authenticated — token + CTB verification):
//
//	kubectl port-forward svc/api 8443:443 -n ate-system &
//	PORT=8090 ATEAPI_ADDR=localhost:8443 DEMO_NAMESPACE=openclaw-multiplex-demo go run ./server.go
//
// (Pick a UI PORT that doesn't collide with any manual port-forward.)
package main

import (
	"bytes"
	"context"
	"crypto/tls"
	_ "embed"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"math/rand"
	"net/http"
	"os"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/agent-substrate/substrate/internal/ateclient"
	"github.com/agent-substrate/substrate/pkg/proto/ateapipb"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/rest"
	"k8s.io/client-go/tools/clientcmd"
)

const (
	defaultPort      = "8080"
	defaultNamespace = "openclaw-multiplex-demo"
	maxAssignments   = 50
	rpcTimeout       = 10 * time.Second
	logTailLines     = int64(25)

	// Assignment lifecycle states the UI badge logic reads.
	// queued → running → completed; computeState drives the
	// transitions from elapsed-since-creation.
	stateQueued    = "queued"
	stateRunning   = "running"
	stateCompleted = "completed"
)

var predefinedTasks = []string{
	"Summarize my unread inbox and flag anything urgent",
	"Find three 30-minute slots next week for a focus block",
	"Draft a polite follow-up to last week's unanswered email",
	"Check the weather for the weekend and suggest an outing",
	"Cancel the meeting at 3pm and notify the attendees",
	"Pull together a one-paragraph summary of today's calendar",
	"Remind me to call the dentist when I'm back at my desk",
	"Sort the last 20 emails into archive, reply, and defer",
	"Find a recipe using what's in the fridge and make a list",
	"Draft a status update for the team from this week's notes",
}

type assignment struct {
	ID          string   `json:"id"`
	Agent       string   `json:"agent"`
	Worker      string   `json:"worker,omitempty"`
	Task        string   `json:"task"`
	State       string   `json:"state"`
	Response    string   `json:"response,omitempty"`
	CreatedAt   float64  `json:"created_at"`
	StartedAt   *float64 `json:"started_at"`
	CompletedAt *float64 `json:"completed_at"`
}

// podSummary is the per-worker shape the UI's index.html renders. Field
// names match the original kubectl-shellout JSON contract so the page
// doesn't need to change. Some k8s-specific fields (Node, StartedAt,
// Image) aren't surfaced by ateapi today; we backfill with substrate-
// native semantics: Node ← worker_pool, StartedAt ← "" (omit), and the
// Image field is dropped since the UI doesn't read it.
type podSummary struct {
	Name      string `json:"name"`
	Node      string `json:"node"`
	Phase     string `json:"phase"`
	Ready     bool   `json:"ready"`
	StartedAt string `json:"started_at"`
}

// actorSummary mirrors the original kubectl-plugin JSON contract. Kind
// is always "Actor" now (ActorTemplates / WorkerPools are not surfaced
// via ateapi today); Phase is derived from the proto Status enum.
type actorSummary struct {
	Kind    string `json:"kind"`
	Name    string `json:"name"`
	Phase   string `json:"phase"`
	Message string `json:"message"`
}

// indexHTML is the dashboard page, embedded at build time so the binary is
// self-contained and independent of the working directory.
//
//go:embed index.html
var indexHTML []byte

var (
	namespace   = envOr("DEMO_NAMESPACE", defaultNamespace)
	ateapiAddr  = os.Getenv("ATEAPI_ADDR") // empty → auto port-forward to svc/api in ate-system
	mu          sync.Mutex
	assignments = make([]*assignment, 0, maxAssignments) // newest first

	ateClient  ateapipb.ControlClient
	ateAPI     *ateclient.Client
	kubeClient *kubernetes.Clientset
)

func envOr(key, fallback string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	return fallback
}

// newKubeClient returns a typed kubernetes client. Tries in-cluster
// config first (works when running as a pod); falls back to the
// operator's kubeconfig (works when running on a dev VM after
// `gcloud container clusters get-credentials` / `kind export
// kubeconfig`). Returns nil + nil error when neither is available
// — log endpoints will then 503 gracefully without crashing the
// server (handy when iterating on the demo locally with no
// cluster context).
func newKubeClient() (*kubernetes.Clientset, error) {
	if cfg, err := rest.InClusterConfig(); err == nil {
		return kubernetes.NewForConfig(cfg)
	}

	loader := clientcmd.NewDefaultClientConfigLoadingRules()
	cfg, err := clientcmd.NewNonInteractiveDeferredLoadingClientConfig(
		loader, &clientcmd.ConfigOverrides{}).ClientConfig()
	if err != nil {
		// No usable kube config — return nil clientset, no error;
		// handleLogs will degrade to a clear 503.
		log.Printf("[ui] no kube context available (logs disabled): %v", err)
		return nil, nil
	}
	return kubernetes.NewForConfig(cfg)
}

// actorStatusString maps the proto Status enum to the human-readable
// phase string the UI's badge logic understands (running / suspended
// / etc).
func actorStatusString(s ateapipb.ActorState) string {
	switch s {
	case ateapipb.ActorState_ACTOR_STATE_RESUMING:
		return "Resuming"
	case ateapipb.ActorState_ACTOR_STATE_RUNNING:
		return "Running"
	case ateapipb.ActorState_ACTOR_STATE_SUSPENDING:
		return "Suspending"
	case ateapipb.ActorState_ACTOR_STATE_SUSPENDED:
		return "Suspended"
	default:
		return "?"
	}
}

// workerPhase derives a pod-like phase string from a substrate Worker.
// A worker hosting an actor is "Running"; an idle worker is "Idle".
// The UI's badgeFor() treats "running" as green; "idle" falls through
// to the neutral badge, which is the right visual treatment.
func workerPhase(w *ateapipb.Worker) string {
	if w.Status != nil && w.Status.Assignment != nil && w.Status.Assignment.Actor != nil && w.Status.Assignment.Actor.Name != "" {
		return "Running"
	}
	return "Idle"
}

// listActorNames returns current actor names in the namespace via
// ateapi. Replaces the prior kubectl-shellout fallback chain.
// listActorNames returns current actor names in the namespace via
// ateapi (used by the dashboard's actor panel, not by giveTask).
func listActorNames(ctx context.Context) []string {
	if ateClient == nil {
		return nil
	}
	rctx, cancel := context.WithTimeout(ctx, rpcTimeout)
	defer cancel()
	resp, err := ateClient.ListActors(rctx, &ateapipb.ListActorsRequest{})
	if err != nil {
		log.Printf("[ui] ListActors error: %v", err)
		return nil
	}
	names := make([]string, 0, len(resp.GetActors()))
	for _, a := range resp.GetActors() {
		if id := a.GetMetadata().GetName(); id != "" {
			names = append(names, id)
		}
	}
	sort.Strings(names)
	return names
}

// computeState returns the substrate-driven UI state for an assignment by
// looking up the actor's real status. This replaces the original cosmetic
// timer: the task state now tracks the actual actor lifecycle.
//
//	queued  — ResumeActor has been called; actor is RESUMING
//	running — actor is STATUS_RUNNING
//	completed — actor is STATUS_SUSPENDED again (the rotation loop or a
//	            manual suspend freed the worker)
//
// If the actor can't be found (deleted), the task is completed.
func computeState(ctx context.Context, asg *assignment) string {
	if ateClient == nil {
		return asg.State
	}
	rctx, cancel := context.WithTimeout(ctx, rpcTimeout)
	defer cancel()
	resp, err := ateClient.ListActors(rctx, &ateapipb.ListActorsRequest{})
	if err != nil {
		return asg.State
	}
	for _, a := range resp.GetActors() {
		if a.GetMetadata().GetName() != asg.Agent {
			continue
		}
		switch a.GetStatus().GetState() {
		case ateapipb.ActorState_ACTOR_STATE_RESUMING:
			return stateQueued
		case ateapipb.ActorState_ACTOR_STATE_RUNNING:
			return stateRunning
		case ateapipb.ActorState_ACTOR_STATE_SUSPENDED, ateapipb.ActorState_ACTOR_STATE_SUSPENDING:
			return stateCompleted
		}
	}
	return stateCompleted // actor not found → task is done
}

// applyComputedStates walks current assignments and stamps started_at /
// completed_at as states advance. Caller must NOT hold mu.
func applyComputedStates() {
	mu.Lock()
	defer mu.Unlock()
	for _, asg := range assignments {
		newState := computeState(context.Background(), asg)
		if newState == asg.State {
			continue
		}
		asg.State = newState
		if newState == stateRunning && asg.StartedAt == nil {
			v := nowSec()
			asg.StartedAt = &v
		} else if newState == stateCompleted && asg.CompletedAt == nil {
			v := nowSec()
			asg.CompletedAt = &v
		}
	}
}

func nowSec() float64 {
	return float64(time.Now().UnixNano()) / 1e9
}

// giveTask picks a suspended agent, resumes it via the substrate control
// plane, waits for it to reach RUNNING, then POSTs the task to the actor's
// OpenClaw HTTP endpoint (/v1/chat/completions on port 80 inside the worker
// pod) and stores the real agent response. The task genuinely reaches the
// agent through OpenClaw's OpenAI-compatible API.
func giveTask(ctx context.Context, actor, task string) (*assignment, string) {
	if ateClient == nil {
		return nil, "ateapi client not initialized"
	}
	// Find suspended actors (candidates for resume).
	rctx, cancel := context.WithTimeout(ctx, rpcTimeout)
	defer cancel()
	resp, err := ateClient.ListActors(rctx, &ateapipb.ListActorsRequest{})
	if err != nil {
		return nil, "ListActors: " + err.Error()
	}
	var suspended []string
	for _, a := range resp.GetActors() {
		if a.GetMetadata().GetAtespace() == "ate-golden" {
			continue
		}
		if namespace != "" && a.GetActorTemplateNamespace() != "" && a.GetActorTemplateNamespace() != namespace {
			continue
		}
		if a.GetStatus().GetState() == ateapipb.ActorState_ACTOR_STATE_SUSPENDED {
			suspended = append(suspended, a.GetMetadata().GetName())
		}
	}
	if len(suspended) == 0 {
		return nil, "no suspended agents available to resume"
	}
	// When the operator names a target actor, use it verbatim (after
	// confirming it's actually suspended here); otherwise pick a random one.
	agent := actor
	valid := false
	if agent != "" {
		for _, s := range suspended {
			if s == agent {
				valid = true
				break
			}
		}
		if !valid {
			return nil, fmt.Sprintf("actor %q is not suspended or not found; suspended actors: %v", agent, suspended)
		}
	} else {
		agent = suspended[rand.Intn(len(suspended))]
	}

	// 1. Resume the actor via the control plane.
	resumeCtx, resumeCancel := context.WithTimeout(ctx, 60*time.Second)
	defer resumeCancel()
	if _, err := ateClient.ResumeActor(resumeCtx, &ateapipb.ResumeActorRequest{
		Actor: &ateapipb.ObjectRef{Atespace: "demo", Name: agent},
	}); err != nil {
		return nil, fmt.Sprintf("ResumeActor %s: %v", agent, err)
	}

	now := nowSec()
	asg := &assignment{
		ID:        fmt.Sprintf("asg-%d", time.Now().UnixMilli()),
		Agent:     agent,
		Task:      task,
		State:     stateQueued,
		CreatedAt: now,
	}
	mu.Lock()
	assignments = append([]*assignment{asg}, assignments...)
	if len(assignments) > maxAssignments {
		assignments = assignments[:maxAssignments]
	}
	mu.Unlock()

	// 2. Wait for the actor to reach RUNNING, then look up its worker pod.
	go func() {
		workerPod, workerIP := waitForActorRunning(agent, 60*time.Second)
		if workerIP == "" {
			setAssignmentResponse(asg.ID, "", fmt.Errorf("actor %s did not reach RUNNING", agent))
			return
		}
		// Record the worker pod the actor was resumed onto, so the UI can
		// show which physical pod served this task (making suspend/resume
		// rotation visible per-task).
		setAssignmentWorker(asg.ID, workerPod)
		// 3. POST the task to OpenClaw's /v1/chat/completions through
		// substrate's gateway (atenet-router), which routes to the actor
		// by the Host header.
		response, err := postChatCompletion(agent, task)
		if err != nil {
			setAssignmentResponse(asg.ID, "", fmt.Errorf("chat completion failed: %w", err))
			return
		}
		setAssignmentResponse(asg.ID, response, nil)
	}()

	return asg, ""
}

// waitForActorRunning polls ateapi until the named actor is RUNNING and its
// worker assignment is visible, then returns the worker pod name and IP. Returns
// ("", "") on timeout.
//
// ResumeActor returns as soon as the actor is RUNNING, but the worker
// assignment record can be written moments later — so "RUNNING but not yet in
// ListWorkers" is a transient state to retry, not a failure. Keep polling
// until the deadline rather than bailing on the first empty lookup.
func waitForActorRunning(actorName string, timeout time.Duration) (string, string) {
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		ctx, cancel := context.WithTimeout(context.Background(), rpcTimeout)
		resp, err := ateClient.ListActors(ctx, &ateapipb.ListActorsRequest{})
		cancel()
		if err != nil {
			time.Sleep(500 * time.Millisecond)
			continue
		}
		for _, a := range resp.GetActors() {
			if a.GetMetadata().GetName() != actorName || a.GetStatus().GetState() != ateapipb.ActorState_ACTOR_STATE_RUNNING {
				continue
			}
			// Actor is RUNNING; resolve its worker pod. Transiently
			// the assignment may not be visible yet — retry, don't fail.
			wctx, wcancel := context.WithTimeout(context.Background(), rpcTimeout)
			wresp, werr := ateClient.ListWorkers(wctx, &ateapipb.ListWorkersRequest{})
			wcancel()
			if werr != nil {
				break // retry on the next poll
			}
			for _, w := range wresp.GetWorkers() {
				if w.GetStatus() == nil || w.GetStatus().GetAssignment() == nil || w.GetStatus().GetAssignment().GetActor() == nil {
					continue
				}
				if w.GetStatus().GetAssignment().GetActor().GetName() == actorName {
					return w.GetWorkerPod(), w.GetIp()
				}
			}
		}
		time.Sleep(500 * time.Millisecond)
	}
	return "", ""
}

// postChatCompletion sends a chat-completion request to the OpenClaw HTTP
// API running inside the actor. The request goes through substrate's gateway
// (atenet-router → atunnel → actor port 80 → socat → openclaw gateway 18789).
// The router addresses the actor by the Host header
// (<actor>.<atespace>.actors.resources.substrate.ate.dev) and resumes it if
// it's suspended. Auth uses the baked-in gateway token from openclaw.json.
//
// ROUTER_ADDR is the atenet-router address (e.g. localhost:8443 via
// port-forward, or atenet-router.ate-system.svc:443 from in-cluster).
func postChatCompletion(actorName, task string) (string, error) {
	body := map[string]interface{}{
		"model":    "openclaw/default",
		"messages": []map[string]string{{"role": "user", "content": task}},
	}
	b, err := json.Marshal(body)
	if err != nil {
		return "", err
	}
	routerAddr := envOr("ROUTER_ADDR", "localhost:8443")
	actorHost := fmt.Sprintf("%s.demo.actors.resources.substrate.ate.dev", actorName)
	url := fmt.Sprintf("https://%s/v1/chat/completions", routerAddr)
	req, err := http.NewRequest("POST", url, bytes.NewReader(b))
	if err != nil {
		return "", err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer substrate-openclaw-demo")
	req.Host = actorHost
	client := &http.Client{
		Timeout:   120 * time.Second,
		Transport: &http.Transport{TLSClientConfig: &tls.Config{InsecureSkipVerify: true}},
	}
	resp, err := client.Do(req)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	respBody, err := io.ReadAll(resp.Body)
	if err != nil {
		return "", err
	}
	if resp.StatusCode != http.StatusOK {
		return "", fmt.Errorf("HTTP %d: %s", resp.StatusCode, string(respBody))
	}
	// Extract the assistant message content from the OpenAI-format response.
	var cc struct {
		Choices []struct {
			Message struct {
				Content string `json:"content"`
			} `json:"message"`
		} `json:"choices"`
	}
	if err := json.Unmarshal(respBody, &cc); err != nil {
		return string(respBody), nil // fall back to raw body
	}
	if len(cc.Choices) > 0 {
		return cc.Choices[0].Message.Content, nil
	}
	return string(respBody), nil
}

// setAssignmentResponse stores the agent's response (or an error) on the
// assignment. The computeState poller will flip the task to "completed" when
// the actor is later suspended by the rotation loop.
func setAssignmentResponse(id, response string, err error) {
	mu.Lock()
	defer mu.Unlock()
	for _, asg := range assignments {
		if asg.ID != id {
			continue
		}
		if err != nil {
			asg.Response = "error: " + err.Error()
		} else {
			asg.Response = response
		}
		return
	}
}

// setAssignmentWorker records which worker pod the assignment's actor was
// resumed onto, so the UI can show the physical pod per task (and reveal the
// suspend/resume rotation onto different workers).
func setAssignmentWorker(id, workerPod string) {
	mu.Lock()
	defer mu.Unlock()
	for _, asg := range assignments {
		if asg.ID != id {
			continue
		}
		asg.Worker = workerPod
		return
	}
}

// writeJSON serializes body as JSON with no-store cache headers.
func writeJSON(w http.ResponseWriter, status int, body interface{}) {
	data, err := json.Marshal(body)
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(status)
	_, _ = w.Write(data)
}

func handleIndex(w http.ResponseWriter, r *http.Request) {
	if r.URL.Path != "/" && r.URL.Path != "/index.html" {
		http.NotFound(w, r)
		return
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	_, _ = w.Write(indexHTML)
}

func handleHealthz(w http.ResponseWriter, _ *http.Request) {
	writeJSON(w, http.StatusOK, map[string]interface{}{
		"ok":          true,
		"namespace":   namespace,
		"ateapi_addr": ateapiAddr,
		"logs":        kubeClient != nil,
	})
}

// handlePods returns worker-shaped JSON sourced from ateapi.ListWorkers.
// The JSON shape mirrors the original kubectl-shellout contract so
// index.html doesn't need to change.
func handlePods(w http.ResponseWriter, r *http.Request) {
	if ateClient == nil {
		writeJSON(w, http.StatusServiceUnavailable, map[string]string{"error": "ateapi client not initialized"})
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), rpcTimeout)
	defer cancel()
	resp, err := ateClient.ListWorkers(ctx, &ateapipb.ListWorkersRequest{})
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "ListWorkers: " + err.Error()})
		return
	}
	pods := make([]podSummary, 0, len(resp.GetWorkers()))
	for _, wk := range resp.GetWorkers() {
		// Filter to the demo namespace by the worker's own namespace
		// (the WorkerPool's namespace), so idle workers from other
		// WorkerPools in the cluster don't leak into the dashboard.
		if ns, wkns := namespace, wk.GetWorkerNamespace(); ns != "" && wkns != "" && wkns != ns {
			continue
		}
		ready := false
		if wk.Status != nil && wk.Status.Assignment != nil && wk.Status.Assignment.Actor != nil && wk.Status.Assignment.Actor.Name != "" {
			ready = true
		}
		pods = append(pods, podSummary{
			Name:      wk.GetWorkerPod(),
			Node:      wk.GetWorkerPool(), // closest semantic analog
			Phase:     workerPhase(wk),
			Ready:     ready,
			StartedAt: "", // not exposed by ateapi today
		})
	}
	sort.Slice(pods, func(i, j int) bool { return pods[i].Name < pods[j].Name })
	writeJSON(w, http.StatusOK, map[string][]podSummary{"pods": pods})
}

// handleActors returns actor-shaped JSON sourced from ateapi.ListActors.
// ActorTemplates / WorkerPools (k8s CRDs) are no longer surfaced —
// substrate-native Actors are the canonical demo entity.
func handleActors(w http.ResponseWriter, r *http.Request) {
	if ateClient == nil {
		writeJSON(w, http.StatusServiceUnavailable, map[string]string{"error": "ateapi client not initialized"})
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), rpcTimeout)
	defer cancel()
	resp, err := ateClient.ListActors(ctx, &ateapipb.ListActorsRequest{})
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "ListActors: " + err.Error()})
		return
	}
	actors := make([]actorSummary, 0, len(resp.GetActors()))
	for _, a := range resp.GetActors() {
		// Skip substrate's internal golden-snapshot actors, which live
		// in the reserved "ate-golden" atespace — one per ActorTemplate,
		// created at template init. They share the demo's template
		// namespace so the template-namespace filter alone lets them
		// through; exclude them explicitly.
		if as := a.GetMetadata().GetAtespace(); as == "ate-golden" {
			continue
		}
		if namespace != "" && a.GetActorTemplateNamespace() != "" && a.GetActorTemplateNamespace() != namespace {
			continue
		}
		// Carry the template name as the meta message so the UI's
		// secondary line shows useful provenance (the original
		// kubectl path put k8s `status.message` here — for
		// substrate Actors there's no equivalent, so the template
		// name is the closest semantic match).
		msg := ""
		if t := a.GetActorTemplateName(); t != "" {
			msg = "template: " + t
		}
		actors = append(actors, actorSummary{
			Kind:    "Actor",
			Name:    a.GetMetadata().GetName(),
			Phase:   actorStatusString(a.GetStatus().GetState()),
			Message: msg,
		})
	}
	sort.Slice(actors, func(i, j int) bool { return actors[i].Name < actors[j].Name })
	writeJSON(w, http.StatusOK, map[string][]actorSummary{"actors": actors})
}

// handleLogs streams the last N lines of a pod's logs via the typed
// k8s client. Replaces the prior `kubectl logs --tail=25` shellout.
func handleLogs(w http.ResponseWriter, r *http.Request) {
	pod := strings.TrimPrefix(r.URL.Path, "/api/logs/")
	pod = strings.Trim(pod, "/")
	if pod == "" || strings.Contains(pod, "/") {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "bad pod ref"})
		return
	}
	if kubeClient == nil {
		writeJSON(w, http.StatusServiceUnavailable, map[string]string{"error": "k8s client not initialized"})
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), rpcTimeout)
	defer cancel()
	tail := logTailLines
	opts := &corev1.PodLogOptions{TailLines: &tail}
	req := kubeClient.CoreV1().Pods(namespace).GetLogs(pod, opts)
	stream, err := req.Stream(ctx)
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		return
	}
	defer stream.Close()
	data, err := io.ReadAll(stream)
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error(), "logs": string(data)})
		return
	}
	writeJSON(w, http.StatusOK, map[string]string{"logs": string(data), "stderr": ""})
}

func handleTaskStatus(w http.ResponseWriter, _ *http.Request) {
	applyComputedStates()
	mu.Lock()
	snapshot := make([]*assignment, len(assignments))
	copy(snapshot, assignments)
	mu.Unlock()
	writeJSON(w, http.StatusOK, map[string][]*assignment{"assignments": snapshot})
}

func handleGiveTask(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.NotFound(w, r)
		return
	}
	// The task text is optional. When the caller supplies it ({"task": "..."}),
	// use it verbatim so the operator can inject arbitrary state/prompts into
	// the agent. Otherwise fall back to a random predefined task.
	var body struct {
		Task  string `json:"task"`
		Actor string `json:"actor"`
	}
	if r.Body != nil {
		raw, _ := io.ReadAll(io.LimitReader(r.Body, 1<<20))
		_ = r.Body.Close()
		_ = json.Unmarshal(raw, &body)
	}
	task := strings.TrimSpace(body.Task)
	if task == "" {
		task = predefinedTasks[rand.Intn(len(predefinedTasks))]
	}

	asg, errMsg := giveTask(r.Context(), strings.TrimSpace(body.Actor), task)
	if errMsg != "" {
		writeJSON(w, http.StatusServiceUnavailable, map[string]string{"error": errMsg})
		return
	}
	writeJSON(w, http.StatusOK, asg)
}

// handleSuspend suspends a running actor via the substrate control plane.
// POST /api/suspend?actor=<name>. The actor's status transitions to
// SUSPENDING → SUSPENDED, freeing its worker pod for another actor.
func handleSuspend(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.NotFound(w, r)
		return
	}
	actorName := r.URL.Query().Get("actor")
	if actorName == "" {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "actor query param required"})
		return
	}
	if ateClient == nil {
		writeJSON(w, http.StatusServiceUnavailable, map[string]string{"error": "ateapi client not initialized"})
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 60*time.Second)
	defer cancel()
	if _, err := ateClient.SuspendActor(ctx, &ateapipb.SuspendActorRequest{
		Actor: &ateapipb.ObjectRef{Atespace: "demo", Name: actorName},
	}); err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": fmt.Sprintf("SuspendActor %s: %v", actorName, err)})
		return
	}
	writeJSON(w, http.StatusOK, map[string]string{"ok": "true", "actor": actorName})
}

func main() {
	port := envOr("PORT", defaultPort)

	// Open the ateapi connection up front so the UI surfaces a clear
	// startup error at boot rather than per-request failures with
	// cryptic gRPC messages. NewClient mints an ate-client token and
	// verifies ateapi's serving cert against the live ClusterTrustBundle;
	// an empty endpoint auto-port-forwards to svc/api in ate-system.
	log.Printf("[ui] connecting to ateapi (endpoint=%q; empty = auto port-forward to svc/api)", ateapiAddr)
	cli, err := ateclient.NewClient(context.Background(), "", "", ateapiAddr, "", false)
	if err != nil {
		log.Fatalf("connect ateapi: %v", err)
	}
	ateAPI = cli
	ateClient = cli
	defer ateAPI.Close()

	// Best-effort k8s client for logs; nil is OK (handleLogs degrades
	// to a 503 with a clear message). This lets the demo start even
	// when no cluster context is configured — useful for quick UI
	// shape iteration.
	kc, kerr := newKubeClient()
	if kerr != nil {
		log.Printf("[ui] kube client init error (logs disabled): %v", kerr)
	}
	kubeClient = kc

	mux := http.NewServeMux()
	mux.HandleFunc("/", handleIndex)
	mux.HandleFunc("/healthz", handleHealthz)
	mux.HandleFunc("/api/pods", handlePods)
	mux.HandleFunc("/api/actors", handleActors)
	mux.HandleFunc("/api/logs/", handleLogs)
	mux.HandleFunc("/api/task-status", handleTaskStatus)
	mux.HandleFunc("/api/give-task", handleGiveTask)
	mux.HandleFunc("/api/suspend", handleSuspend)

	addr := "0.0.0.0:" + port
	log.Printf("[ui] serving %s (namespace=%s ateapi=%s logs=%t)", addr, namespace, ateapiAddr, kubeClient != nil)

	srv := &http.Server{
		Addr:              addr,
		Handler:           mux,
		ReadHeaderTimeout: 5 * time.Second,
	}
	if err := srv.ListenAndServe(); err != nil && err != http.ErrServerClosed {
		log.Fatalf("server error: %v", err)
	}
}
