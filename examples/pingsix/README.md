# PingSIX provider example

1. Set `provider.type: pingsix` in the controller configuration and set
   `APISIX_KEY_PREFIX` (default `/apisix`) to the same value as PingSIX's
   `pingsix.etcd.prefix`.
2. For cross-Pod access set `ETCD_ADAPTER_ADDR=0.0.0.0:12379` on the
   controller, apply `etcd-service.yaml` and restrict port 12379 with
   `networkpolicy.yaml`. For production prefer external etcd via
   `PINGSIX_ETCD_ENDPOINTS` (see `docs/en/latest/pingsix.md`).
3. Create the minimal PingSIX GatewayProxy with `gatewayproxy.yaml`.
4. Point PingSIX at the Service/etcd endpoint and keep PingSIX Admin API and
   `data_encryption` disabled unless you have an independent encryption layer.

The embedded adapter is in-memory and leader-only; do not treat it as durable
storage for production.

Namespaces and pod label selectors in `etcd-service.yaml` /
`networkpolicy.yaml` are placeholders: adapt the namespace to your controller
installation and the PingSIX pod labels to your PingSIX deployment.
