#!/usr/bin/env bash

# Copyright 2026 Google LLC
#
# Licensed under the Apache License, Version 2.0 (the "License");
# you may not use this file except in compliance with the License.
# You may obtain a copy of the License at
#
#     http://www.apache.org/licenses/LICENSE-2.0
#
# Unless required by applicable law or agreed to in writing, software
# distributed under the License is distributed on an "AS IS" BASIS,
# WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
# See the License for the specific language governing permissions and
# limitations under the License.

# Demo workload entrypoint: runs the OpenClaw personal-assistant gateway
# (https://openclaw.ai) as a long-lived process. The gateway exposes an
# OpenAI-compatible HTTP API (POST /v1/chat/completions, enabled in
# openclaw.json) on port 18789, which is how the dashboard's "Give a task"
# button drives a real agent turn.
#
# Substrate's atunnel forwards inbound HTTP (from the authenticated
# atenet-router) to the actor's port 80. We socat-forward 80 → 18789 so the
# OpenClaw HTTP API is reachable through substrate's gateway path. The
# OpenClaw gateway itself binds to 0.0.0.0:18789 (bind:"lan" in openclaw.json).
#
# Substrate snapshots the whole process tree + filesystem on suspend and
# restores them on resume, so OpenClaw's persona, memory, skills, and any
# in-flight chat sessions survive hibernation without explicit save logic.
#
# OpenClaw's own idle periods (waiting for chat messages, between heartbeats/
# cron) are exactly the "agent-like workloads that tend to be idle most of the
# time" substrate is built for.
#
# Env vars:
#   ACTOR_NAME         — the persona name for this OpenClaw instance
#   OPENAI_API_KEY     — API key for the model endpoint. For a no-auth
#                        self-hosted server (vLLM, Ollama, llama.cpp, LM Studio),
#                        set this to any non-empty placeholder.
#   OPENAI_BASE_URL    — base URL of the OpenAI-compatible endpoint, e.g.
#                        http://vllm.models.svc.cluster.local:8000/v1 for an
#                        in-cluster vLLM Service, or http://host.docker.internal:1234/v1
#                        for a model server on the node host. OpenClaw's OpenAI
#                        provider reads both env vars.
#
# NOTE: OpenClaw's interactive `openclaw onboard` (persona + chat-app setup)
# is not run here. For a real deployment, either pre-onboard and bake the
# configured /sandbox/.openclaw into the image, or drive onboarding through
# NemoClaw's non-interactive blueprint path. This demo starts the gateway
# against whatever state the image provides, so the suspend/resume behavior
# is observable without live chat-platform credentials.

set -u

if [ -z "${OPENAI_BASE_URL:-}" ]; then
  echo "[openclaw-actor] ERROR: OPENAI_BASE_URL not set; refusing to start" >&2
  echo "[openclaw-actor] set it to the OpenAI-compatible endpoint, e.g. http://vllm.models.svc.cluster.local:8000/v1" >&2
  exit 1
fi

# Self-hosted servers (vLLM, Ollama, llama.cpp, LM Studio) often don't auth.
# OpenClaw's OpenAI provider still expects a non-empty key, so default to a
# placeholder when the operator didn't set one.
export OPENAI_API_KEY="${OPENAI_API_KEY:-self-hosted-no-auth}"

ACTOR_NAME="${ACTOR_NAME:-openclaw}"

echo "[openclaw-actor:${ACTOR_NAME}] starting OpenClaw gateway; persona=${ACTOR_NAME}"

# Forward substrate's actor ingress port (80) to the OpenClaw gateway port
# (18789). Substrate's atunnel connects to port 80 inside the sandbox; the
# OpenClaw HTTP API listens on 18789. socat makes them the same.
if command -v socat >/dev/null 2>&1; then
  socat TCP-LISTEN:80,fork,reuseaddr TCP:127.0.0.1:18789 &
  FORWARD_PID=$!
  echo "[openclaw-actor:${ACTOR_NAME}] forwarding :80 -> :18789 (socat pid ${FORWARD_PID})"
else
  echo "[openclaw-actor:${ACTOR_NAME}] WARNING: socat not found; substrate ingress (port 80) will not reach the OpenClaw API (port 18789)" >&2
fi

cleanup() {
  echo "[openclaw-actor:${ACTOR_NAME}] received signal; stopping"
  if [ -n "${FORWARD_PID:-}" ]; then
    kill -TERM "$FORWARD_PID" 2>/dev/null || true
  fi
  exit 0
}
trap cleanup TERM INT

# Start the OpenClaw gateway in the foreground. This is the process substrate
# snapshots; the dashboard drives agent turns through its HTTP API.
# `openclaw gateway run` starts the gateway server (listens on port 18789,
# exposes the OpenAI-compatible HTTP API enabled in openclaw.json).
# --allow-unconfigured lets the gateway start without a full onboarding
# (no chat channels configured); the HTTP API still works.
exec openclaw gateway run --allow-unconfigured
