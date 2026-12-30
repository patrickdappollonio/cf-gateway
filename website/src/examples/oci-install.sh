helm upgrade --install cf-gateway \
  oci://ghcr.io/patrickdappollonio/charts/cf-gateway \
  --version "$CF_GATEWAY_VERSION" --namespace cf-gateway -f values-private.yaml --wait
