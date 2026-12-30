kubectl -n cf-gateway-demo describe httproute notes
kubectl -n cf-gateway-demo describe gateway public
kubectl -n cf-gateway logs deployment/cf-gateway-cf-gateway --all-pods=true --prefix
gateway_uid=$(kubectl -n cf-gateway-demo get gateway public -o jsonpath='{.metadata.uid}')
selector="cf-gateway.dev/gateway-uid=${gateway_uid:?}"
kubectl -n cf-gateway get deployments,pods -l "$selector"
kubectl -n cf-gateway logs -l "$selector" -c cloudflared --prefix --tail=100
kubectl -n cf-gateway-demo get service notes
kubectl -n cf-gateway-demo get endpointslices -l kubernetes.io/service-name=notes
