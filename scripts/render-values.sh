#!/usr/bin/env bash
# render-values.sh: print a deploy-time Helm values override on stdout.
#
# Keeps the chart's value structure out of CI: workflows pass generic inputs as environment
# variables and this script owns the mapping onto chart keys. Everything a deployment cannot
# express as a flat variable (issuers, environments, toolsets, agents, policies) belongs in a
# values file of your own, passed to helm before this override (deploy.sh: HELM_VALUES_FILE).
#
# Inputs (env). Only IMAGE_REPO or IMAGE_REGISTRY is required; an unset variable leaves the
# chart (or your values file) in charge of that key.
#   IMAGE_REPO            one repository, the component in the tag: <IMAGE_REPO>:<component>,
#                         e.g. ghcr.io/example/agentbox
#   IMAGE_TAG_SUFFIX      appended to those tags, e.g. "-<git sha>" for the immutable tags the
#                         Release workflow pushes
#   IMAGE_REGISTRY        instead of IMAGE_REPO: one repository per component,
#                         <IMAGE_REGISTRY>/<component>:<IMAGE_TAG>, e.g.
#                         111122223333.dkr.ecr.us-west-2.amazonaws.com/agentbox
#   IMAGE_TAG             the tag in the IMAGE_REGISTRY layout (default: latest)
#                         (both layouts: scripts/image-ref.sh)
#   HOST                  agentbox.host
#   HOST_ALIASES          agentbox.hostAliases, comma or space separated
#   SANDBOX_DOMAIN        agentbox.sandbox.domain
#   SANDBOX_SUFFIX        agentbox.sandbox.suffix (instead of SANDBOX_DOMAIN, e.g. -sbx.example.com)
#   IRSA_ROLE_ARN         agentbox.irsaRoleArn (CloudFormation output PodRoleArn)
#   SERVICE_ACCOUNT_NAME  agentbox.serviceAccount.name
#   REPLICAS              agentbox.replicas
#   REDIS_DSN             agentbox.redis.dsn (a secret: pass it from a CI secret)
#   AWS_REGION            agentbox.config.aws.region
#   CREDENTIAL_MODE       agentbox.config.aws.credential_mode (web_identity or assume_role)
#   DATA_PLANE_ROLE_ARN   agentbox.config.aws.data_plane_role_arn
#   MAINTENANCE_ROLE_ARN  agentbox.config.aws.maintenance_role_arn
#   KMS_KEY_ARN           agentbox.config.relay.kms_key_id (output SigningKeyArn)
#   RELAY_ALGORITHM       agentbox.config.relay.algorithm (RS256 or ES256)
#   INTERNAL_TLS_SECRET   enables agentbox.internal with this tlsSecretName
#   INTERNAL_CLIENT_NAMES agentbox.internal.allowedClientNames, comma or space separated
#   VIEWER_HOST           enables the viewer on this host
#   VIEWER_OIDC_DSN       viewer.oidc.dsn (a secret)
#   VIEWER_CLIENT_TLS_SECRET viewer.clientTlsSecretName
#   VIEWER_COOKIE_SECRET  viewer.cookieKey.existingSecret (a Secret with COOKIE_KEY)
#   VIEWER_DCV_SDK_IMAGE  viewer.frontend.dcvSdk.image (your image with the DCV Web Client SDK)
#   PLAYGROUND_HOST       enables the playground on this host
#   PLAYGROUND_IRSA_ROLE_ARN  playground.irsaRoleArn (a role that may invoke the Bedrock model)
#   PLAYGROUND_AUTH_SECRET    an existing Secret with APP_DEPENDENCIES_AUTH and
#                             PLAYGROUND_AGENT_SECRET (playground.oidc / .agentSecret)
#   PLAYGROUND_AGENT_ID       playground.delegation.agentId
#   PLAYGROUND_COOKIE_SECRET  playground.cookieKey.existingSecret (a Secret with COOKIE_KEY)
set -euo pipefail

# shellcheck source=scripts/image-ref.sh
. "$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)/image-ref.sh"
image_layout >/dev/null || exit 1

# q VALUE: VALUE as a double-quoted YAML scalar.
q() {
  local s="$1"
  s="${s//\\/\\\\}"
  s="${s//\"/\\\"}"
  printf '"%s"' "$s"
}

# list INDENT VALUES: a YAML block sequence from a comma or space separated list.
list() {
  local indent="$1" item
  for item in ${2//,/ }; do
    printf '%s- %s\n' "$indent" "$(q "$item")"
  done
}

case "${CREDENTIAL_MODE:-web_identity}" in
  web_identity|assume_role) ;;
  *) echo "render-values.sh: CREDENTIAL_MODE must be web_identity or assume_role" >&2; exit 1 ;;
esac
case "${RELAY_ALGORITHM:-RS256}" in
  RS256|ES256) ;;
  *) echo "render-values.sh: RELAY_ALGORITHM must be RS256 or ES256" >&2; exit 1 ;;
esac
if [ -n "${REPLICAS:-}" ] && ! [[ "${REPLICAS}" =~ ^[0-9]+$ ]]; then
  echo "render-values.sh: REPLICAS must be a number" >&2
  exit 1
fi

if [ -n "${SANDBOX_DOMAIN:-}" ] && [ -n "${SANDBOX_SUFFIX:-}" ]; then
  echo "render-values.sh: set SANDBOX_DOMAIN or SANDBOX_SUFFIX, not both" >&2
  exit 1
fi

echo "agentbox:"
echo "  image:"
echo "    backend: $(q "$(image_ref backend)")"
echo "    viewerBackend: $(q "$(image_ref viewer-backend)")"
echo "    viewerFrontend: $(q "$(image_ref viewer-frontend)")"
echo "    playgroundBackend: $(q "$(image_ref playground-backend)")"
echo "    playgroundFrontend: $(q "$(image_ref playground-frontend)")"
[ -n "${HOST:-}" ] && echo "  host: $(q "$HOST")"
if [ -n "${HOST_ALIASES:-}" ]; then
  echo "  hostAliases:"
  list "    " "$HOST_ALIASES"
fi
if [ -n "${SANDBOX_DOMAIN:-}" ]; then
  echo "  sandbox:"
  echo "    domain: $(q "$SANDBOX_DOMAIN")"
elif [ -n "${SANDBOX_SUFFIX:-}" ]; then
  echo "  sandbox:"
  echo "    suffix: $(q "$SANDBOX_SUFFIX")"
fi
[ -n "${IRSA_ROLE_ARN:-}" ] && echo "  irsaRoleArn: $(q "$IRSA_ROLE_ARN")"
if [ -n "${SERVICE_ACCOUNT_NAME:-}" ]; then
  echo "  serviceAccount:"
  echo "    name: $(q "$SERVICE_ACCOUNT_NAME")"
fi
[ -n "${REPLICAS:-}" ] && echo "  replicas: ${REPLICAS}"
if [ -n "${REDIS_DSN:-}" ]; then
  echo "  redis:"
  echo "    dsn: $(q "$REDIS_DSN")"
fi
if [ -n "${INTERNAL_TLS_SECRET:-}" ]; then
  echo "  internal:"
  echo "    enabled: true"
  echo "    tlsSecretName: $(q "$INTERNAL_TLS_SECRET")"
  if [ -n "${INTERNAL_CLIENT_NAMES:-}" ]; then
    echo "    allowedClientNames:"
    list "      " "$INTERNAL_CLIENT_NAMES"
  fi
fi

# agentbox.config: only the keys that were given, so Helm merges them into your values file.
aws_keys=()
[ -n "${AWS_REGION:-}" ]           && aws_keys+=("region: $(q "$AWS_REGION")")
[ -n "${CREDENTIAL_MODE:-}" ]      && aws_keys+=("credential_mode: $(q "$CREDENTIAL_MODE")")
[ -n "${DATA_PLANE_ROLE_ARN:-}" ]  && aws_keys+=("data_plane_role_arn: $(q "$DATA_PLANE_ROLE_ARN")")
[ -n "${MAINTENANCE_ROLE_ARN:-}" ] && aws_keys+=("maintenance_role_arn: $(q "$MAINTENANCE_ROLE_ARN")")
relay_keys=()
[ -n "${KMS_KEY_ARN:-}" ]     && relay_keys+=("kms_key_id: $(q "$KMS_KEY_ARN")")
[ -n "${RELAY_ALGORITHM:-}" ] && relay_keys+=("algorithm: $(q "$RELAY_ALGORITHM")")
if [ ${#aws_keys[@]} -gt 0 ] || [ ${#relay_keys[@]} -gt 0 ]; then
  echo "  config:"
  if [ ${#aws_keys[@]} -gt 0 ]; then
    echo "    aws:"
    printf '      %s\n' "${aws_keys[@]}"
  fi
  if [ ${#relay_keys[@]} -gt 0 ]; then
    echo "    relay:"
    printf '      %s\n' "${relay_keys[@]}"
  fi
fi

if [ -n "${VIEWER_HOST:-}" ]; then
  echo "viewer:"
  echo "  enabled: true"
  echo "  host: $(q "$VIEWER_HOST")"
  [ -n "${VIEWER_CLIENT_TLS_SECRET:-}" ] && echo "  clientTlsSecretName: $(q "$VIEWER_CLIENT_TLS_SECRET")"
  if [ -n "${VIEWER_COOKIE_SECRET:-}" ]; then
    echo "  cookieKey:"
    echo "    existingSecret: $(q "$VIEWER_COOKIE_SECRET")"
  fi
  if [ -n "${VIEWER_OIDC_DSN:-}" ]; then
    echo "  oidc:"
    echo "    dsn: $(q "$VIEWER_OIDC_DSN")"
  fi
  if [ -n "${VIEWER_DCV_SDK_IMAGE:-}" ]; then
    echo "  frontend:"
    echo "    dcvSdk:"
    echo "      image: $(q "$VIEWER_DCV_SDK_IMAGE")"
  fi
fi

if [ -n "${PLAYGROUND_HOST:-}" ]; then
  echo "playground:"
  echo "  enabled: true"
  echo "  host: $(q "$PLAYGROUND_HOST")"
  [ -n "${PLAYGROUND_IRSA_ROLE_ARN:-}" ] && echo "  irsaRoleArn: $(q "$PLAYGROUND_IRSA_ROLE_ARN")"
  if [ -n "${PLAYGROUND_AUTH_SECRET:-}" ]; then
    echo "  oidc:"
    echo "    existingSecret: $(q "$PLAYGROUND_AUTH_SECRET")"
    echo "  agentSecret:"
    echo "    existingSecret: $(q "$PLAYGROUND_AUTH_SECRET")"
  fi
  if [ -n "${PLAYGROUND_AGENT_ID:-}" ]; then
    echo "  delegation:"
    echo "    agentId: $(q "$PLAYGROUND_AGENT_ID")"
  fi
  if [ -n "${PLAYGROUND_COOKIE_SECRET:-}" ]; then
    echo "  cookieKey:"
    echo "    existingSecret: $(q "$PLAYGROUND_COOKIE_SECRET")"
  fi
fi
