#!/usr/bin/env bash
# Redeploy the Tripwire backend to Azure Container Apps.
#
# Usage:  ./deploy.sh
#
# Reads secrets from ./.env (gitignored) — edit that file to rotate keys,
# no need to touch this script. Requires: az CLI logged in (az login),
# Dockerfile present, and the Container App already created once via
# `az containerapp up` (this script reuses the same app name/RG).
set -euo pipefail
cd "$(dirname "$0")"

# shellcheck disable=SC1091
set -a; source ./.env; set +a

APP_NAME="${CONTAINERAPP_NAME:-tripwire-backend}"
RESOURCE_GROUP="${AZ_RESOURCE_GROUP:-tripwire-rg}"
LOCATION="${AZ_LOCATION:-spaincentral}"
ENV_NAME="${CONTAINERAPP_ENVIRONMENT:-tripwire-env}"

# .env uses APP_ENV=development for local runs; production deploys must
# force APP_ENV=production so the dev-tenant fallback is disabled — that
# is passed explicitly in --env-vars below.
az containerapp up \
  --name "$APP_NAME" \
  --resource-group "$RESOURCE_GROUP" \
  --location "$LOCATION" \
  --environment "$ENV_NAME" \
  --source . \
  --target-port 8080 \
  --ingress external \
  --env-vars \
    APP_ENV=production \
    "MONGODB_URI=$MONGODB_URI" \
    "MONGODB_DATABASE=$MONGODB_DATABASE" \
    "GEMINI_API_KEY=$GEMINI_API_KEY" \
    "GEMINI_MODEL=$GEMINI_MODEL" \
    "FORGE_SHARED_SECRET=$FORGE_SHARED_SECRET" \
    "SMTP_HOST=$SMTP_HOST" \
    "SMTP_PORT=$SMTP_PORT" \
    "SMTP_USERNAME=$SMTP_USERNAME" \
    "SMTP_PASSWORD=$SMTP_PASSWORD" \
    "SMTP_FROM=$SMTP_FROM" \
    "SMTP_FROM_NAME=$SMTP_FROM_NAME"

echo
echo "Deployed. URL:"
az containerapp show -n "$APP_NAME" -g "$RESOURCE_GROUP" \
  --query properties.configuration.ingress.fqdn -o tsv | sed 's/^/  https:\/\//'
