#!/usr/bin/env bash

# Copyright 2026 Google LLC
#
# Licensed under the Apache License, Version 2.0 (the "License");
# you may not use this file except in compliance with the License.
# You may obtain a copy of the License at
#
#      http://www.apache.org/licenses/LICENSE-2.0
#
# Unless required by applicable law or agreed to in writing, software
# distributed under the License is distributed on an "AS IS" BASIS,
# WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
# See the License for the specific language governing permissions and
# limitations under the License.
#
# This is sourced as part of install-ate.sh. Do not run directly.

ATE_DEMOS+=(demo-openclaw-multiplex) # register demo-openclaw-multiplex

demo-openclaw-multiplex_cmdline() {
  case "${1}" in
    --deploy-demo-openclaw-multiplex) demo-openclaw-multiplex_deploy ;;
    --delete-demo-openclaw-multiplex) demo-openclaw-multiplex_delete ;;
    *)
      return 1
      ;;
  esac
  return 0
}

# Build the workload image, push to ${KO_DOCKER_REPO}, and echo the resolved
# digest-pinned reference (e.g. gcr.io/.../openclaw-multiplex-demo-workload@sha256:...).
# The workload is a Dockerfile-based Node+OpenClaw wrapper (not a Go binary),
# so it uses docker buildx rather than ko.
demo-openclaw-multiplex_build_workload() {
  local repo="${KO_DOCKER_REPO}/openclaw-multiplex-demo-workload"
  # shellcheck disable=SC2155 # safe initialization
  local stage_tag="${repo}:build-$(date +%s)"
  docker buildx build \
    --platform=linux/amd64 \
    --push \
    -t "${stage_tag}" \
    demos/openclaw-multiplex/workload >&2
  local digest
  digest=$(docker buildx imagetools inspect "${stage_tag}" --format '{{json .}}' \
             | jq -r '.manifest.digest')
  if [[ -z "${digest}" || "${digest}" == "null" ]]; then
    echo "Failed to resolve workload image digest from ${stage_tag}" >&2
    return 1
  fi
  echo "${repo}@${digest}"
}

demo-openclaw-multiplex_deploy() {
  log_step "demo-openclaw-multiplex_deploy"
  if [[ -z "${OPENAI_BASE_URL:-}" ]]; then
    echo "OPENAI_BASE_URL must be set (OpenAI-compatible endpoint, e.g. http://vllm.models.svc.cluster.local:8000/v1)" >&2
    return 1
  fi
  # OPENAI_API_KEY is optional for no-auth self-hosted servers; default to a
  # placeholder so OpenClaw's OpenAI provider has a non-empty key.
  : "${OPENAI_API_KEY:=self-hosted-no-auth}"
  if [[ -z "${OPENCLAW_MODEL_ID:-}" ]]; then
    echo "OPENCLAW_MODEL_ID must be set (model id served by the endpoint, e.g. glm-5.2-nvfp4)" >&2
    return 1
  fi
  # OPENCLAW_MODEL_NAME is a display label; default to the id when unset.
  : "${OPENCLAW_MODEL_NAME:=${OPENCLAW_MODEL_ID}}"
  if [[ -z "${BUCKET_NAME:-}" ]]; then
    echo "BUCKET_NAME must be set" >&2
    return 1
  fi
  if [[ -z "${KO_DOCKER_REPO:-}" ]]; then
    echo "KO_DOCKER_REPO must be set (see hack/ate-dev-env.sh.example)" >&2
    return 1
  fi

  local workload_image
  workload_image=$(demo-openclaw-multiplex_build_workload)
  if [[ -z "${workload_image}" ]]; then
    return 1
  fi
  log_step "  workload image: ${workload_image}"

  local route_timeout="5m"
  local router=atenet-router
  local current_args
  current_args=$(kubectl -n ate-system get deploy "${router}" -o jsonpath='{.spec.template.spec.containers[0].args}' 2>/dev/null || true)
  if [[ "${current_args}" =~ route-timeout ]]; then
    log_step "  ${router} already has a route-timeout: ${current_args}"
  else
    log_step "  ${router}: appending --route-timeout=${route_timeout} (raised for long agent turns)"
    kubectl -n ate-system patch deploy "${router}" \
      --type='json' "--patch=[{\"op\":\"add\",\"path\":\"/spec/template/spec/containers/0/args/-\",\"value\":\"--route-timeout=${route_timeout}\"}]"
    kubectl -n ate-system rollout status deploy/"${router}" --timeout=60s >/dev/null
  fi

  sed -e "s|\${BUCKET_NAME}|${BUCKET_NAME}|g" \
      -e "s|\${OPENAI_API_KEY}|${OPENAI_API_KEY}|g" \
      -e "s|\${OPENAI_BASE_URL}|${OPENAI_BASE_URL}|g" \
      -e "s|\${OPENCLAW_MODEL_ID}|${OPENCLAW_MODEL_ID}|g" \
      -e "s|\${OPENCLAW_MODEL_NAME}|${OPENCLAW_MODEL_NAME}|g" \
      -e "s|\${WORKLOAD_IMAGE}|${workload_image}|g" \
      demos/openclaw-multiplex/openclaw-multiplex.yaml.tmpl \
    | run_ko apply -f -
}

demo-openclaw-multiplex_delete() {
  log_step "demo-openclaw-multiplex_delete"
  delete_demo_actors \
    openclaw-multiplex-demo lobster-luna \
    openclaw-multiplex-demo lobster-mars \
    openclaw-multiplex-demo lobster-orion
  # Delete-time substitution doesn't need a real image — k8s identifies
  # resources by metadata, not container spec. Use placeholders so sed
  # produces valid YAML even when the env vars aren't set.
  sed -e "s|\${BUCKET_NAME}|${BUCKET_NAME:-placeholder}|g" \
      -e "s|\${OPENAI_API_KEY}|${OPENAI_API_KEY:-placeholder}|g" \
      -e "s|\${OPENAI_BASE_URL}|${OPENAI_BASE_URL:-placeholder}|g" \
      -e "s|\${OPENCLAW_MODEL_ID}|${OPENCLAW_MODEL_ID:-placeholder}|g" \
      -e "s|\${OPENCLAW_MODEL_NAME}|${OPENCLAW_MODEL_NAME:-placeholder}|g" \
      -e "s|\${WORKLOAD_IMAGE}|placeholder|g" \
      demos/openclaw-multiplex/openclaw-multiplex.yaml.tmpl \
    | run_kubectl delete --ignore-not-found -f -
}

demo-openclaw-multiplex_usage() {
  echo ""
  echo "  Required env: OPENAI_BASE_URL, OPENCLAW_MODEL_ID, BUCKET_NAME, KO_DOCKER_REPO"
  echo "  Optional env: OPENAI_API_KEY (defaults to a placeholder for no-auth self-hosted servers),"
  echo "               OPENCLAW_MODEL_NAME (defaults to OPENCLAW_MODEL_ID)"
  echo "  See demos/openclaw-multiplex/README.md for the walkthrough."
}
