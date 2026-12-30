kubectl apply -f notes.yaml
kubectl -n cf-gateway-demo rollout status deployment/notes --timeout=2m
kubectl -n cf-gateway-demo wait --for=condition=Programmed gateway/public --timeout=5m
kubectl -n cf-gateway-demo describe httproute notes
curl --fail --silent --show-error https://notes.example.com/notes
