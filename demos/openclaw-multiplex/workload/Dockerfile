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

# OpenClaw multiplex demo workload.
#
# Installs the OpenClaw personal-assistant CLI (https://openclaw.ai) and
# pre-creates the /sandbox/.openclaw state tree that OpenClaw expects at
# runtime (mirroring the layout NemoClaw's sandbox base image bakes in).
# Substrate snapshots the whole tree across suspend/resume, so an actor's
# persona, memory, skills, and chat-channel sessions persist without any
# explicit save logic — that is the point of running OpenClaw on substrate
# versus a plain long-lived pod.
#
# OpenClaw is a long-running gateway daemon (it connects to WhatsApp,
# Telegram, Discord, etc. and idles between messages), NOT a one-shot CLI
# like `claude --print`. So run.sh execs the daemon in the foreground and
# substrate suspends the actor during OpenClaw's natural idle periods.

FROM node:22-slim

RUN apt-get update \
  && apt-get install -y --no-install-recommends ca-certificates curl git socat \
  && rm -rf /var/lib/apt/lists/*

RUN npm install -g openclaw@latest

# OpenClaw on-disk state layout (matches NemoClaw's sandbox base image).
# These directories hold the persistent state that survives suspend/resume:
# memory, persona, skills, chat-channel sessions, credentials, cron jobs.
RUN mkdir -p /sandbox/.openclaw/agents/main/agent \
        /sandbox/.openclaw/extensions \
        /sandbox/.openclaw/workspace \
        /sandbox/.openclaw/skills \
        /sandbox/.openclaw/hooks \
        /sandbox/.openclaw/identity \
        /sandbox/.openclaw/devices \
        /sandbox/.openclaw/canvas \
        /sandbox/.openclaw/cron \
        /sandbox/.openclaw/memory \
        /sandbox/.openclaw/logs \
        /sandbox/.openclaw/credentials \
        /sandbox/.openclaw/flows \
        /sandbox/.openclaw/sandbox \
        /sandbox/.openclaw/state \
        /sandbox/.openclaw/telegram \
        /sandbox/.openclaw/plugin-runtime-deps

# Enable OpenClaw's OpenAI-compatible HTTP API (POST /v1/chat/completions) on
# the gateway port, so an external caller can drive an agent turn over HTTP.
# See https://docs.openclaw.ai/gateway/openai-http-api.
#
# Auth is set to "none" because the endpoint is loopback-only inside the
# sandbox (127.0.0.1:18789). It is only reachable from outside via substrate's
# authenticated gateway (atenet-router → atunnel → actor port 80), which is
# itself mTLS-authenticated at the router. Anyone who can reach the actor HTTP
# already has a cluster-issued identity.
#
# The gateway also needs bind:"lan" so the HTTP endpoint is reachable on the
# pod's eth0 (substrate's atunnel forwards to the actor's port 80, which maps
# to the openclaw gateway port via the entrypoint's port forward). Loopback
# bind would only listen on 127.0.0.1 inside the sandbox, which atunnel can't
# reach.
COPY openclaw.json /sandbox/.openclaw/openclaw.json

ENV HOME=/sandbox

COPY run.sh /run.sh
RUN chmod +x /run.sh

ENV ACTOR_NAME=openclaw

ENTRYPOINT ["/run.sh"]
