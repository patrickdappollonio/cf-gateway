kubectl create namespace cf-gateway
kubectl -n cf-gateway create secret generic cloudflare-credentials \
  --from-file=api-token="${CF_TOKEN_FILE:?}"
