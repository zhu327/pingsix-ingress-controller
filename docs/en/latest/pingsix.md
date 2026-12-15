---
title: PingSIX Provider
keywords:
  - APISIX Ingress
  - PingSIX
  - Provider
  - etcd
description: Run the APISIX Ingress Controller with PingSIX as the data plane
---
<!--
#
# Licensed to the Apache Software Foundation (ASF) under one or more
# contributor license agreements.  See the NOTICE file distributed with
# this work for additional information regarding copyright ownership.
# The ASF licenses this file to You under the Apache License, Version 2.0
# (the "License"); you may not use this file except in compliance with
# the License.  You may obtain a copy of the License at
#
#     http://www.apache.org/licenses/LICENSE-2.0
#
# Unless required by applicable law or agreed to in writing, software
# distributed under the License is distributed on an "AS IS" BASIS,
# WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
# See the License for the specific language governing permissions and
# limitations under the License.
#
-->

The `pingsix` provider translates Kubernetes resources into the PingSIX etcd
configuration graph (`routes`, `services`, `upstreams`, `ssls`, `global_rules`).
Unlike the APISIX provider, there is no ADC/Admin HTTP server in this path.

## Configuration

Set the controller provider type to `pingsix`:

```yaml
provider:
  type: "pingsix"
  sync_period: 1h
  init_sync_delay: 20m
```

GatewayProxy resources in pingsix mode only need `mode: pingsix`, set
explicitly: the CRD requires `auth` unless `mode` is `pingsix`, so a
credential-less GatewayProxy must spell the mode out even when the controller
provider type is already `pingsix` (an empty mode is defaulted by the
translator only when `auth` is present). No Admin API token, endpoints or
control-plane Service is required:

```yaml
apiVersion: apisix.apache.org/v1alpha1
kind: GatewayProxy
metadata:
  name: pingsix
  namespace: default
spec:
  provider:
    type: ControlPlane
    controlPlane:
      mode: pingsix
```

## Storage backends

### Embedded in-process adapter (default)

By default the leader controller starts an in-process etcd-compatible adapter
on `127.0.0.1:12379`. Configure it with:

| Environment variable | Default | Description |
| --- | --- | --- |
| `ETCD_ADAPTER_ADDR` | `127.0.0.1:12379` | Listen address of the embedded adapter. Use `0.0.0.0:12379` only when PingSIX runs in another Pod and the port is protected by NetworkPolicy. |
| `APISIX_KEY_PREFIX` | `/apisix` | etcd namespace. Must match PingSIX `pingsix.etcd.prefix`. Trailing/duplicate slashes are normalized. |
| `POD_NAME`, `POD_NAMESPACE` | - | Required to patch the leader Pod with `ingress.pingsix.io/etcd-serving=true` after the first successful sync. |

The embedded adapter is leader-only and **in-memory**: its contents are lost on
controller restart or leader failover and are repopulated from Kubernetes on
the next successful sync. For high availability use the external etcd mode
below.

Point PingSIX at the controller's etcd-serving Service (selector
`ingress.pingsix.io/etcd-serving: "true"`, see `examples/pingsix/`) and configure
`pingsix.etcd.prefix` to the same value as `APISIX_KEY_PREFIX`.

### External etcd (recommended for production)

Set `PINGSIX_ETCD_ENDPOINTS` to write the configuration graph directly to an
external etcd cluster. The controller then stops starting the embedded adapter
and commits each sync guarded by the PingSIX `.pingsix_graph_revision` CAS
key. A sync that fits in one transaction (100 operations) lands atomically in
a single watch revision; larger graphs commit in dependency order across
several chunk transactions (dependencies such as upstreams and SSLs before
the services and routes referencing them, deletes last), so PingSIX may see
intermediate revisions for very large graphs. Such an intermediate graph that
fails PingSIX's whole-graph validation leaves the last valid snapshot
serving, and the remaining chunks complete the same sync round.

| Environment variable | Description |
| --- | --- |
| `PINGSIX_ETCD_ENDPOINTS` | Comma-separated etcd endpoints. Enables external etcd mode when non-empty. |
| `PINGSIX_ETCD_USER`, `PINGSIX_ETCD_PASSWORD` | Optional etcd basic auth (set together). |
| `PINGSIX_ETCD_TLS_CA_CERT` | CA certificate file for etcd TLS (required when any TLS variable is set). |
| `PINGSIX_ETCD_TLS_CLIENT_CERT`, `PINGSIX_ETCD_TLS_CLIENT_KEY` | Optional mTLS client certificate/key pair. |
| `PINGSIX_STATUS_URLS` | Optional comma-separated PingSIX status base URLs (for example `http://pingsix-0:7085`). When set, every sync waits until all data planes report `observed_revision` at or beyond the written revision; a data plane reporting any `error_kind` (such as `candidate_invalid`) for an observed revision fails the sync with its reported error. Strongly recommended in production: without it the controller cannot tell a PingSIX-side rejection from a successful publish. |
| `PINGSIX_STATUS_API_KEY` | Sent as `x-api-key` when fetching `/status/config` on a non-loopback protected status listener. |
| `PINGSIX_STATUS_TIMEOUT` | Timeout for publish-confirmation polling (default `15s`). |

External etcd mode requires a dedicated prefix for PingSIX: keys of unsupported
resource kinds under the prefix are rejected instead of being silently ignored
by PingSIX. The controller updates `.pingsix_graph_revision` on every change,
so concurrent PingSIX Admin API writes participate in the same CAS protocol;
the controller remains authoritative and reverts out-of-band changes on the
next sync. Disable the PingSIX Admin API unless you need it for emergency
editing.

## Security and secrets

- PingSIX `data_encryption` is **not** implemented by the controller. The
  controller writes plaintext secret fields to etcd. Either keep
  `data_encryption.enable=false` and protect the etcd store with TLS/auth and
  NetworkPolicy, or use an encrypted etcd volume/storage layer. Do not expose
  the embedded adapter port to untrusted workloads.
- When PingSIX runs in a separate Pod, restrict the etcd port with a
  NetworkPolicy limited to PingSIX pods. The embedded adapter has no etcd
  auth/TLS support.
- Kubernetes secrets referenced by Ingress/ApisixTls/Gateway resources are
  translated into SSL/plugin configuration. Controller logs redact resource
  bodies.

## Supported/unsupported contract

The controller validates translated resources before writing them wherever
PingSIX's schema is stricter, and fails closed for features PingSIX cannot
represent instead of silently dropping them:

- Route predicates `vars` (header/query/regex/Nginx vars, including the
  translator-injected `server_port` vars used for explicit listener matching),
  `remote_addrs` and `filter_func` are rejected; APISIX URI suffix `/*` is
  converted to PingSIX matchit `/{*p}` and matcher conflicts are rejected.
  The Gateway API route-priority bitfield is compressed monotonically into
  PingSIX's u32 priority (for GRPCRoute this ties rules differing only in the
  lowest rule-index bits).
- Downstream mTLS client CA, `ssl_protocols`, client SSL resources and multiple
  certificates sharing one SNI are rejected.
- Consumers, ConsumerGroups and PluginMetadata are rejected. Auth plugins must
  carry inline credentials (`basic-auth` username/password, `key-auth`
  key/keys, `jwt-auth` secret/public_key, `csrf` key).
- Stream routes (TCP/UDP/TLS Gateway API routes, ApisixRoute stream) are
  rejected.
- Upstream load-balancer types, discovery fields and hash_on values not
  supported by PingSIX are rejected. Upstream mTLS client certificates and node
  priorities are forwarded.
- Only PingSIX's built-in plugins are accepted; the APISIX `cache` plugin name
  is mapped to `proxy-cache`.
- Timeouts must be complete (all of connect/send/read set) and within
  1..86400 seconds, including timeouts coming from policies and annotations
  that set only some fields; sub-second values are rounded up to the next
  whole second by PingSIX's schema.

PingSIX validates the whole configuration graph at once. A rejected graph keeps
the last-known-good snapshot serving traffic; validation failures are surfaced
on the owning Kubernetes/GatewayProxy status conditions and counted in
`apisix_ingress_pingsix_validation_errors_total` /
`apisix_ingress_pingsix_sync_failures_total`.

Failure model: all GatewayProxy configurations merge into one graph per data
plane, so a single unsupported resource (for example one route using header
matches) blocks that whole sync round for every GatewayProxy until it is
fixed or removed — unrelated resources keep serving from the last successful
graph, but receive no updates meanwhile. Enable the admission webhook so
unsupported resources are rejected at apply time instead of silently freezing
the data plane, and note that resources created before an upgrade (or while
the webhook was bypassed) only surface this way on the next sync.

## Health and readiness

- Non-leader controller replicas remain Ready so Deployments can roll; only the
  leader is added to the etcd-serving Service via the Pod label.
- The leader removes the etcd-serving label if its backend becomes unhealthy
  and retries the initial sync with backoff if it fails. In external-etcd mode
  health is probed against etcd itself (cached, single-key read), so an etcd
  outage is detected even between syncs.
- Deleting the last GatewayProxy pushes the empty graph so its routes stop
  being served. A freshly started controller that has not synced any graph yet
  does not clear a pre-existing external-etcd graph while it has zero
  GatewayProxies, so a leader restart cannot blank the data plane before the
  first reconcile lands.
- If `POD_NAME`/`POD_NAMESPACE` are missing or Pod patching fails, the label is
  retried on subsequent sync rounds; ensure RBAC allows `pods` `patch` (the
  bundled role does).
