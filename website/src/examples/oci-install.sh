helm upgrade --install cf-gateway \
  oci://ghcr.io/patrickdappollonio/charts/cf-gateway \
  --version "${CF_GATEWAY_VERSION:?Set CF_GATEWAY_VERSION to a tag from GitHub Releases without the leading v}" --namespace cf-gateway -f values-private.yaml --wait
