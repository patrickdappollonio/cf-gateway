#!/usr/bin/env bash
set -euo pipefail

: "${E2E_KUBECONFIG:?Set E2E_KUBECONFIG to an explicit kubeconfig file.}"
: "${E2E_KIND_CLUSTER:?Set E2E_KIND_CLUSTER to the kind cluster name.}"
: "${E2E_HOST:?Set E2E_HOST to an unused hostname in a configured Cloudflare zone.}"

fail() {
  printf '%s\n' "$*" >&2
  exit 1
}

[[ -f "$E2E_KUBECONFIG" && -r "$E2E_KUBECONFIG" ]] ||
  fail "Cannot read kubeconfig $E2E_KUBECONFIG"
dns_label='[a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?'
[[ ${#E2E_HOST} -le 253 && "$E2E_HOST" =~ ^$dns_label(\.$dns_label)+$ ]] ||
  fail 'E2E_HOST must be a lowercase DNS hostname without a scheme, port, or wildcard.'
doh_args=()
if [[ -n ${E2E_DOH_URL:-} ]]; then
  [[ "$E2E_DOH_URL" =~ ^https://[^/?#[:space:]]+[^[:space:]]*$ ]] ||
    fail 'E2E_DOH_URL must be an HTTPS URL.'
  doh_args=(--doh-url "$E2E_DOH_URL")
fi
for command in kind kubectl curl; do
  command -v "$command" >/dev/null || fail "Missing command $command"
done

[[ "$E2E_KIND_CLUSTER" =~ ^$dns_label$ ]] || fail 'E2E_KIND_CLUSTER must be a lowercase cluster name.'
context="kind-$E2E_KIND_CLUSTER"
release_namespace="${E2E_RELEASE_NAMESPACE:-cf-gateway}"
release="${E2E_HELM_RELEASE:-cf-gateway}"
gateway_class="${E2E_GATEWAY_CLASS:-cf-gateway}"
[[ "$gateway_class" =~ ^$dns_label(\.$dns_label)*$ ]] ||
  fail 'E2E_GATEWAY_CLASS must be a lowercase DNS subdomain name.'

kube() {
  kubectl --kubeconfig "$E2E_KUBECONFIG" --context "$context" --request-timeout=30s "$@"
}

server_path='jsonpath={.clusters[0].cluster.server}'
kind_server=$(kind get kubeconfig --name "$E2E_KIND_CLUSTER" |
  kubectl --kubeconfig /dev/stdin config view --minify -o "$server_path")
selected_server=$(kube config view --minify -o "$server_path")
[[ -n "$kind_server" && "$selected_server" == "$kind_server" ]] ||
  fail "Kubeconfig context $context does not target the API server for kind cluster $E2E_KIND_CLUSTER."
class_owner=$(kube get gatewayclass "$gateway_class" \
  -o 'jsonpath={.spec.controllerName}{" "}{.metadata.annotations.meta\.helm\.sh/release-name}{" "}{.metadata.annotations.meta\.helm\.sh/release-namespace}')
[[ "$class_owner" == "cf-gateway.dev/controller $release $release_namespace" ]] ||
  fail "GatewayClass $gateway_class must be owned by Helm release $release_namespace/$release."
controller=$(kube -n "$release_namespace" get deployments \
  -l "app.kubernetes.io/instance=$release,app.kubernetes.io/managed-by=Helm" -o name)
[[ "$controller" == deployment.apps/* && "$controller" != *$'\n'* ]] ||
  fail "Expected one controller Deployment for Helm release $release_namespace/$release."
kube -n "$release_namespace" rollout status "$controller" --timeout=120s
kube wait --for=condition=Accepted --timeout=120s "gatewayclass/$gateway_class"

namespace=

test_kube() {
  kube -n "$namespace" "$@"
}

delete_gateway() {
  test_kube delete gateway public --ignore-not-found --wait=true --timeout=180s
}

cleanup() {
  local result=$?
  trap - EXIT
  trap '' INT TERM
  if [[ ! "$namespace" =~ ^cfg-e2e-[a-z0-9]+$ ]]; then
    exit "$result"
  fi
  if (( result != 0 )); then
    test_kube get gateway,httproute,pod --request-timeout=10s || true
  fi
  if ! delete_gateway ||
    ! kube delete namespace "$namespace" --ignore-not-found --timeout=120s; then
    printf 'Cleanup stalled in %s. Inspect the Gateway and controller before deleting the namespace.\n' "$namespace" >&2
    result=1
  fi
  exit "$result"
}

trap cleanup EXIT
trap 'exit 130' INT
trap 'exit 143' TERM

namespace=$(
  kube create -f - -o 'jsonpath={.metadata.name}' <<'YAML'
apiVersion: v1
kind: Namespace
metadata:
  generateName: cfg-e2e-
YAML
)
[[ "$namespace" =~ ^cfg-e2e-[a-z0-9]+$ ]] || fail 'Failed to allocate a test namespace.'
printf 'Testing https://%s with namespace %s\n' "$E2E_HOST" "$namespace"

test_kube create -f - <<YAML
apiVersion: v1
kind: ConfigMap
metadata:
  name: echo
data:
  default.conf: |
    server {
      listen 8080;
      location / {
        add_header Cache-Control "no-store";
        return 200 "$namespace \$uri";
      }
    }
---
apiVersion: apps/v1
kind: Deployment
metadata:
  name: echo
spec:
  selector:
    matchLabels:
      app: echo
  template:
    metadata:
      labels:
        app: echo
    spec:
      automountServiceAccountToken: false
      containers:
        - name: nginx
          image: nginx:1.28-alpine
          ports:
            - containerPort: 8080
          readinessProbe:
            httpGet:
              path: /healthz
              port: 8080
          volumeMounts:
            - name: config
              mountPath: /etc/nginx/conf.d/default.conf
              subPath: default.conf
              readOnly: true
      volumes:
        - name: config
          configMap:
            name: echo
---
apiVersion: v1
kind: Service
metadata:
  name: echo
spec:
  selector:
    app: echo
  ports:
    - port: 8080
YAML
test_kube rollout status deployment/echo --timeout=120s

test_kube create -f - <<YAML
apiVersion: gateway.networking.k8s.io/v1
kind: Gateway
metadata:
  name: public
spec:
  gatewayClassName: $gateway_class
  listeners:
    - name: http
      protocol: HTTP
      port: 80
---
apiVersion: gateway.networking.k8s.io/v1
kind: HTTPRoute
metadata:
  name: probe
spec:
  parentRefs:
    - name: public
      sectionName: http
  hostnames:
    - "$E2E_HOST"
  rules:
    - matches:
        - path:
            type: PathPrefix
            value: /match
      backendRefs:
        - name: echo
          port: 8080
---
apiVersion: gateway.networking.k8s.io/v1
kind: HTTPRoute
metadata:
  name: health
spec:
  parentRefs:
    - name: public
      sectionName: http
  hostnames:
    - "$E2E_HOST"
  rules:
    - matches:
        - path:
            type: Exact
            value: /healthz
      backendRefs:
        - name: echo
          port: 8080
YAML

test_kube wait --for=condition=Programmed --timeout=240s gateway/public
gateway_uid=$(test_kube get gateway public -o 'jsonpath={.metadata.uid}')
finalizers=$(test_kube get gateway public -o 'jsonpath={.metadata.finalizers[*]}')
[[ -n "$gateway_uid" && " $finalizers " == *' cf-gateway.dev/tunnel '* ]] ||
  fail 'Expected the Gateway UID and tunnel cleanup finalizer.'

expect_https() {
  local path=$1 status=$2 expected_body=${3:-}
  local deadline=$((SECONDS + 180)) response code=unavailable body
  while (( SECONDS < deadline )); do
    if response=$(curl --disable --silent --connect-timeout 5 --max-time 10 "${doh_args[@]}" \
      --write-out '\n%{http_code}' -- "https://$E2E_HOST$path?run=$namespace"); then
      code=${response##*$'\n'}
      body=${response%$'\n'*}
      if [[ "$code" == "$status" && ( -z "$expected_body" || "$body" == "$expected_body" ) ]]; then
        printf 'HTTPS %s %s\n' "$code" "$path"
        return
      fi
    fi
    sleep 3
  done
  fail "HTTPS $path did not return $status with the expected response (last status: $code)."
}

expect_https /match 200 "$namespace /match"
expect_https /match/child 200 "$namespace /match/child"
expect_https /matches 404

test_kube patch httproute probe --type=json \
  -p '[{"op":"replace","path":"/spec/rules/0/matches/0/path/value","value":"/updated"}]'
expect_https /updated/child 200 "$namespace /updated/child"
expect_https /match/child 404

test_kube delete httproute probe --timeout=60s
expect_https /updated/child 404
expect_https /healthz 200 "$namespace /healthz"

delete_gateway
deadline=$((SECONDS + 120))
while true; do
  remaining=$(kube -n "$release_namespace" get \
    "deployment/cfg-$gateway_uid" "secret/cfg-$gateway_uid" "pdb/cfg-$gateway_uid" --ignore-not-found -o name)
  [[ -n "$remaining" ]] || break
  (( SECONDS < deadline )) || fail "Connector resources remain after Gateway finalization: $remaining"
  sleep 3
done
printf 'Gateway finalized and connector resources removed.\n'
