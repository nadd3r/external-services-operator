# External-Services

A Helm chart and Kubernetes operator that let you describe a server (or a pool of servers) living outside the cluster as an `ExternalService` resource. The operator then makes the cluster listen for that traffic and forward it to the healthy backends.

For every `ExternalService` the operator creates and maintains these resources:

| Resource | Purpose |
|---|---|
| `Service` (no selector) | Listens for traffic on a ClusterIP, NodePort or LoadBalancer IP. |
| `EndpointSlice` (one per IP family) | Holds the backend IPs, each marked ready or not ready according to its health. |
| `CronJob` per backend | Runs a TCP, HTTP or HTTPS health check against that backend. |
| `Ingress` (optional) | Routes HTTP(S) traffic to the Service through your ingress controller. |
| `HTTPRoute` (optional) | Attaches the Service to an existing Gateway API `Gateway`. |

Every one of these is owned by the `ExternalService`. Deleting the `ExternalService` removes them all.

```
             ┌──────────── ExternalService (CR) ────────────┐
             │ backends · ports · healthCheck · exposure    │
             └───────────────┬──────────────────────────────┘
                             │ reconciles
   ┌───────────┬─────────────┼──────────────┬──────────────────┐
   ▼           ▼             ▼              ▼                  ▼
 Service   EndpointSlice   CronJob/backend  Ingress        HTTPRoute
 (LB/IP)   ready=true/false   │             (optional)     (optional)
   │           ▲              ▼
   │           │        Job → probe pod ──TCP/HTTP(S)──► backend
   │           └── operator watches Job results, applies thresholds
   ▼
 kube-proxy forwards only to ready endpoints ──────────────► backends
```

## Repository layout

```
operator/                 Go operator (controller-runtime)
  api/v1alpha1/           ExternalService types (CRD source of truth)
  cmd/main.go             manager entrypoint; "manager probe" runs a health check
  internal/controller/    reconciler, resource builders, health evaluation
  internal/probe/         TCP / HTTP / HTTPS probe
  config/crd/             generated CRD
  hack/sync-crd.sh        copies the CRD into the chart
  Dockerfile, Makefile
charts/external-services/ Helm chart
examples/                 sample ExternalService manifests
```

## Install

First, build and push the operator image (one image serves as both the operator and the health-check probe):

```bash
cd operator
make docker-build docker-push IMG=registry.example.com/platform/external-services-operator:0.6.0
# or multi-arch:
make docker-buildx IMG=registry.example.com/platform/external-services-operator:0.6.0
```

`go.mod` and `go.sum` are committed, and the image builds from exactly those module versions. After changing a dependency, run `go mod tidy` and commit both files: CI fails if they are out of date.

### Published images

CI ([.github/workflows/image.yml](.github/workflows/image.yml)) publishes multi-arch (`linux/amd64`, `linux/arm64`) images to `ghcr.io/nadd3r/external-services-operator`. It pushes only after the unit tests pass and a Trivy scan finds no fixable HIGH or CRITICAL vulnerabilities and no embedded secrets.

| Git event | Image tags |
|---|---|
| Tag `v1.2.3` | `1.2.3`, `1.2`, `latest` (a pre-release such as `v1.2.3-rc.1` gets only `1.2.3-rc.1`) |
| Push to `main` | `main`, `sha-<short>` |
| Pull request | built, not pushed |

Each pushed image is signed with [cosign](https://docs.sigstore.dev/) keyless signing and carries an SBOM and SLSA provenance attestation. To check that an image was built by this repository's workflow:

```bash
cosign verify ghcr.io/nadd3r/external-services-operator:1.2.3 \
  --certificate-oidc-issuer https://token.actions.githubusercontent.com \
  --certificate-identity-regexp '^https://github.com/nadd3r/external-services-operator/\.github/workflows/image\.yml@refs/(heads/main|tags/v.+)$'

# SBOM and provenance:
docker buildx imagetools inspect ghcr.io/nadd3r/external-services-operator:1.2.3 --format '{{ json .SBOM }}'
docker buildx imagetools inspect ghcr.io/nadd3r/external-services-operator:1.2.3 --format '{{ json .Provenance }}'
```

Then install the chart:

```bash
helm install external-services ./charts/external-services \
  --namespace external-services --create-namespace \
  --set image.repository=registry.example.com/platform/external-services-operator \
  --set image.tag=0.0.6
```

To restrict the operator to specific namespaces, pass a list. The operator then watches only those namespaces and gets a `RoleBinding` in each one instead of cluster-wide permissions. The namespaces must exist before you install.

```yaml
# values override
watchNamespaces:
  - team-a
  - team-b
```

The health-check pods run in each `ExternalService`'s own namespace. If your registry is private, create the pull secret in each of those namespaces and list it under `healthCheckPods.imagePullSecrets`.

## The ExternalService resource

```yaml
apiVersion: externalservices.io/v1alpha1
kind: ExternalService
metadata:
  name: legacy-portal          # also the Service name (DNS-1035 label)
spec:
  backends:                    # 1-100; each is health checked on its own
    - name: web-1
      address: 10.20.0.11      # IPv4, IPv6 or hostname
    - name: web-2
      address: web-2.corp.example.com
      enabled: true            # false = drain (unready, not checked)
  ports:
    - name: https
      port: 443                # Service port
      targetPort: 8443         # backend port (defaults to port)
      protocol: TCP            # TCP | UDP | SCTP
  healthCheck:
    enabled: true
    type: HTTPS                # TCP | HTTP | HTTPS
    schedule: "* * * * *"      # cron; once a minute is the Kubernetes minimum
    port: 8443                 # defaults to the first port's targetPort
    path: /health
    method: GET
    host: portal.example.com   # Host header and TLS SNI
    headers: {X-Check: "1"}
    expectedStatus: "200-299,301"
    insecureSkipVerify: false
    timeoutSeconds: 5
    failureThreshold: 3        # consecutive failures before unready
    successThreshold: 1        # consecutive successes before ready again
  service:
    type: LoadBalancer         # ClusterIP | NodePort | LoadBalancer
    loadBalancerIP: 192.168.50.20
    loadBalancerClass: ""
    loadBalancerSourceRanges: [10.0.0.0/8]
    sessionAffinity: None      # None | ClientIP
    annotations: {}            # e.g. cloud LB annotations
  ingress:                     # optional
    className: nginx
    rules:
      - host: portal.example.com
        paths: [{path: /, pathType: Prefix, port: 443}]
    tls: [{hosts: [portal.example.com], secretName: portal-tls}]
  httpRoute:                   # optional, needs Gateway API CRDs
    parentRefs: [{name: public-gateway, namespace: gateway-system}]
    hostnames: [portal.example.com]
    rules: [{path: /, pathType: Prefix}]
  dnsRefreshInterval: 60s
```

`examples/00-full-reference.yaml` lists every field with a description and its default. Its active values are exactly the defaults the API server applies, and each optional setting is a commented line you can uncomment (both are checked by the integration tests). The other examples cover a LoadBalancer with HTTPS checks, an Ingress with hostname backends and a drained backend, an HTTPRoute, and an in-cluster TCP database.

Checking on a resource:

```bash
kubectl get extsvc -A
# NAME            TYPE           BACKENDS   STATUS     EXTERNAL        AGE
# legacy-portal   LoadBalancer   1/2        Degraded   192.168.50.20   5m

kubectl get extsvc -o wide              # adds a NOT SERVING column, e.g. "web-2"

kubectl describe extsvc legacy-portal   # per-backend status, last check message, events
kubectl get endpointslices -l kubernetes.io/service-name=legacy-portal -o yaml
```

`status.backends[]` reports the following for each backend: health (`Healthy`, `Unhealthy`, `Unknown`, `Disabled` or `Unchecked`), whether it is receiving traffic, its resolved IPs, its consecutive successes or failures, and the probe's last message (for example `GET https://10.20.0.11:8443/health returned HTTP 503`). `status.state` (the STATUS column) summarizes the resource as a whole:

| State | Meaning |
|---|---|
| `Pending` | No backend has passed its first health check yet, so no traffic is forwarded. |
| `Healthy` | No enabled backend is failing. Backends still waiting for their first check don't count as failing. |
| `Degraded` | Some backends are failing while others serve traffic. |
| `Unavailable` | No backend can receive traffic (all failing, drained or unresolvable). |
| `Error` | The operator could not create or update one of the owned resources; see the `Ready` condition. |

Two conditions carry the details. `Ready` is true while at least one backend is serving; while it waits for first checks its reason is `AwaitingHealthChecks`. `Degraded` is true while any enabled backend is failing. Its message lists every enabled backend not receiving traffic, marking ones still waiting for a first check as `(pending)`. The operator also emits `BackendUnhealthy` and `BackendHealthy` events.

## How health checking works

Each enabled backend gets a CronJob named `<name>-hc-<backend>`. On every run, the CronJob starts a short-lived pod that probes the backend and exits 0 (healthy) or 1 (unhealthy). That pod runs as non-root with a read-only filesystem and no service-account token. The operator watches the Jobs finish and judges each backend only on its own results.

A backend becomes unready after `failureThreshold` failed checks in a row. It becomes ready again after `successThreshold` successful checks in a row. A shorter run of results doesn't change the state, so a single blip neither drops a healthy backend nor restores a broken one. Marking a backend unready only flips that backend's endpoints to `ready: false` in the EndpointSlice. kube-proxy stops sending new connections to it, and the other backends are not touched.

**New backends start out unavailable.** A backend with no results yet is `Unknown` and receives no traffic until it passes `successThreshold` checks in a row. Its first check doesn't wait for the schedule: the operator starts it as a Job straight away, so a new backend usually serves within seconds. The Job is created from the backend's CronJob and owned by it, so it's cleaned up with the CronJob's history. This applies when an `ExternalService` is created, when a backend is added, and when a backend's `address` changes.

Changing only the check settings (path, port, type and so on) does not interrupt traffic. The backend keeps its current state until the new check produces results, and then the usual thresholds apply. Likewise, turning `healthCheck.enabled` on for backends that were serving without checks keeps them serving until a check actually fails. With health checks disabled, backends receive traffic immediately.

**Job history.** Kubernetes keeps the newest finished health-check Jobs (and their pods) for each backend and deletes older ones automatically. The defaults keep 1 successful and 2 failed, set by `healthCheckPods.successfulJobsHistoryLimit` and `failedJobsHistoryLimit` in the chart. An `ExternalService` can override them with `spec.healthCheck.successfulJobsHistoryLimit` and `failedJobsHistoryLimit`. The minimum is 1, so the newest result of each kind stays available for `kubectl describe` and the last check message. These limits don't affect health: the operator counts each result once as it finishes and keeps the running totals in `status.backends[]`, so a `failureThreshold` of 3 still works when only 2 failed Jobs are kept. If the operator is down while several checks finish, any results pruned before it comes back are skipped.

**Failed Jobs are cleared on recovery.** Once a backend passes `successThreshold` checks in a row, the operator deletes all of its failed Jobs and their pods, including Jobs left from an earlier address or check configuration. While a backend is failing, its failed Jobs are kept, up to `failedJobsHistoryLimit`, so you can inspect them. A single failure below `failureThreshold` is likewise cleared by the next successful check. The operator only deletes Jobs owned by one of its CronJobs. Running and successful Jobs are never touched.

The fastest detection time is about `failureThreshold` × 1 minute, because Kubernetes CronJobs run at most once a minute.

Hostname backends are resolved by the operator every `dnsRefreshInterval`, and every returned IP goes into the EndpointSlice. If a lookup fails, the last known IPs are kept. A hostname backend is checked as a whole (the probe connects to the hostname), so all of its IPs share one health state.

## HTTPS checks with internal CAs and client certificates

HTTPS checks trust the public CAs built into the image. For backends with certificates from your organization's own CA, give the check the CA bundle instead of turning off verification with `insecureSkipVerify`:

```yaml
healthCheck:
  type: HTTPS
  host: portal.corp.internal        # name on the certificate (SNI + verification)
  tls:
    caBundle:
      configMapName: corp-ca-bundle # or secretName: ...
      key: ca.crt                   # PEM; root and intermediates may be concatenated
    clientCertificateSecretName: probe-client-cert   # optional, for mTLS (kubernetes.io/tls Secret)
```

The bundle is trusted in addition to the public CAs. The ConfigMap or Secret must be in the `ExternalService`'s namespace. The operator never reads it: it's mounted read-only into the probe pod. If it's missing, or lacks the key, the check fails with a message naming the object (for example `CA bundle Secret "corp-ca" key "ca.crt" not found`). If a certificate doesn't verify, the message says whether to add a CA bundle or fix `healthCheck.host`. See `examples/05-https-internal-ca.yaml`.

To trust your organization's CA everywhere, set it once in the chart:

```yaml
healthCheckPods:
  defaultCABundle:
    configMapName: corp-ca-bundle
    key: ca.crt
```

Every HTTPS check that doesn't set its own `tls.caBundle` then uses it. It must exist in each namespace that has ExternalServices; cert-manager's trust-manager is a common way to copy one CA bundle into every namespace. Where it's missing, checks fall back to the public CAs only, rather than failing.

These settings cover the health checks. Traffic itself isn't affected: the Service forwards TCP connections, so TLS runs end to end between clients and the backends. If an Ingress or Gateway terminates TLS and re-encrypts to an HTTPS backend, its trust of your internal CA is configured on that component. For Ingress this is through controller-specific annotations (`spec.ingress.annotations`); for Gateway API it's a `BackendTLSPolicy`.

## Monitoring and alerting

The operator serves Prometheus metrics on port 8080 (`metrics.port`). Besides the standard controller-runtime and Go metrics, it publishes the health of every backend:

| Metric | Labels | Meaning |
|---|---|---|
| `externalservices_backend_health` | `namespace`, `externalservice`, `backend`, `state` | 1 for the backend's current state, 0 for the others: `Healthy`, `Unhealthy`, `Unknown` (awaiting first check), `Disabled` (drained), `Unchecked` (checks off). **Alert on this.** |
| `externalservices_backend_up` | ... `backend`, `address` | 1 if the backend receives traffic. Also 0 while drained or pending, so it isn't a good alert on its own. |
| `externalservices_backend_consecutive_failures` | ... `backend` | Failed checks in a row. |
| `externalservices_backend_last_check_timestamp_seconds` | ... `backend` | When the newest check finished. Absent for drained or unchecked backends. |
| `externalservices_backend_checks_total` | ... `backend`, `result` | Checks counted, `success` or `failure`. |
| `externalservices_state` | `namespace`, `externalservice`, `state` | 1 for the resource's STATUS: `Pending`, `Healthy`, `Degraded`, `Unavailable`, `Error`. |
| `externalservices_backends` / `externalservices_backends_ready` | `namespace`, `externalservice` | Backends configured / receiving traffic. |

`namespace` is the ExternalService's namespace. Series are removed when a backend or ExternalService is deleted. With more than one replica, only the leader publishes `externalservices_*`.

With the Prometheus Operator (for example kube-prometheus-stack), enable the ServiceMonitor and alert rules:

```yaml
metrics:
  serviceMonitor:
    enabled: true
    labels:
      release: kube-prometheus-stack    # whatever your Prometheus selects on
  prometheusRule:
    enabled: true
    labels:
      release: kube-prometheus-stack
    additionalAlertLabels:
      team: platform                    # optional, for Alertmanager routing
```

The ServiceMonitor uses `honorLabels: true`, so the metrics keep their `namespace` label instead of Prometheus replacing it with the operator's namespace. If you write your own scrape config, set `honor_labels: true` too.

| Alert | Default | Fires when |
|---|---|---|
| `ExternalServiceBackendUnhealthy` | warning, 5m | A backend failed `failureThreshold` checks in a row and is out of rotation. |
| `ExternalServiceUnavailable` | critical, 2m | No backend of an ExternalService can receive traffic. |
| `ExternalServiceBackendPending` | warning, 15m | A backend hasn't passed its first check (never reachable, probe pods can't start, or DNS fails). |
| `ExternalServiceHealthChecksStale` | warning, 5m | No check result for 15 minutes (`staleAfterSeconds`). Raise it if you use schedules slower than every few minutes. |
| `ExternalServiceReconcileError` | warning, 10m | The operator can't create or update an ExternalService's resources. |
| `ExternalServicesOperatorDown` | critical, 10m | Prometheus can't scrape the operator, so the other alerts can't fire. |

Each alert can be turned off or retuned under `metrics.prometheusRule.alerts`, and extra rules can go in `additionalRules`. Alerts aggregate away the operator pod's labels, so they don't reset when the operator restarts or fails over. Drained backends never alert. `make test-alerts` runs promtool unit tests for every alert (see `test/alerts/alerts_test.yaml`).

## Chart values

| Value | Default | Description |
|---|---|---|
| `image.repository` / `image.tag` | `ghcr.io/example/external-services-operator` / appVersion | Operator image (also used by probes). |
| `watchNamespaces` | `[]` | Empty = all namespaces (ClusterRoleBinding); a list = only those (RoleBindings). |
| `crds.install` / `crds.keep` | `true` / `true` | Install the CRD with the chart; keep it on uninstall so ExternalServices survive. |
| `replicaCount`, `leaderElection.enabled` | `1`, `true` | More than one replica requires leader election. |
| `logLevel` | `info` | `debug`, `info` or `error`. |
| `dnsRefreshInterval`, `resyncInterval` | `60s`, `5m` | Operator-wide defaults. |
| `healthCheckPods.successfulJobsHistoryLimit` / `failedJobsHistoryLimit` | `1` / `2` | Finished health-check Jobs kept per backend (minimum 1); older ones are deleted. Overridable per ExternalService. |
| `healthCheckPods.defaultCABundle` | unset | Organization CA bundle (ConfigMap or Secret + key) trusted by HTTPS checks that don't set `tls.caBundle`. |
| `healthCheckPods.*` | see values.yaml | Image override, pull secrets, resources, nodeSelector, tolerations, affinity, priorityClassName, labels/annotations, service account for probe pods. |
| `metrics.enabled`, `metrics.service.enabled` | `true`, `false` | Prometheus metrics on `:8080`, optional Service (created automatically for the ServiceMonitor). |
| `metrics.serviceMonitor.*` | disabled | Prometheus Operator ServiceMonitor: `labels`, `interval`, `scrapeTimeout`, `relabelings`, `metricRelabelings`, `namespace`. |
| `metrics.prometheusRule.*` | disabled | Alert rules (table above): per-alert `enabled`/`for`/`severity`, `labels`, `additionalAlertLabels`, `additionalRules`, `namespace`. |
| `resources`, `podSecurityContext`, `securityContext`, `nodeSelector`, `tolerations`, `affinity` | hardened defaults | Operator pod settings. |

## Things to know

- **Traffic policy and UDP checks.** `externalTrafficPolicy` is always `Cluster`. With `Local`, no traffic would reach the backends, because external endpoints aren't on any node. UDP ports are forwarded fine, but TCP and HTTP checks don't fit UDP-only backends, so set `healthCheck.enabled: false` for those.
- **Shared ports.** Every backend receives traffic on the same `targetPort`s.
- **Gateway API.** Support is detected when the operator starts. If you install the Gateway API CRDs later, restart the operator. Until then, an `ExternalService` with `httpRoute` set reports `Ready=False` with reason `ReconcileError`.
- **Name collisions.** The operator never takes over objects it didn't create. If a Service, Ingress or other object with the same name already exists, the `ExternalService` reports the conflict in its `Ready` condition.
- **NetworkPolicies.** Probe pods need egress to the backends. They carry the labels `app.kubernetes.io/component: healthcheck` and `externalservices.io/name: <name>`, which you can use in a policy.
- **Uninstalling.** Removing the chart keeps the CRD by default (`crds.keep`), so existing ExternalServices and their traffic keep working until you delete them. The operator is gone at that point, though, so health checking and endpoint updates stop.

## Security scanning

The repository is set up for [Trivy](https://trivy.dev). `make trivy-config` scans the Dockerfile and Helm chart for misconfigurations, and `make trivy-image IMG=...` scans the built image for vulnerabilities and embedded secrets. Both exit non-zero on findings, so they can gate a CI pipeline. Accepted chart and Dockerfile findings are listed with their reasons in `.trivyignore.yaml`; review it when the chart changes.

The image is distroless (no shell or package manager), so image findings will almost always be in the operator binary (Trivy target `manager`, type `gobinary`), not the base image. Changing the base image or adding packages in the Dockerfile won't fix them. Instead:

- **Go standard library** (library `stdlib`): rebuild. `make docker-build` pulls the latest `golang:1.26` patch release.
- **A Go module** (e.g. `golang.org/x/net`): raise it to at least the "Fixed Version", then rebuild:

  ```bash
  cd operator
  go get golang.org/x/net@v0.62.0   # version from the scan's Fixed Version column
  go mod tidy && make test
  go version -m bin/manager | grep golang.org/x/net   # after make build: confirms the version compiled in
  ```

  Prefer a release that has been out for a couple of weeks over one published days ago.

## Development

```bash
cd operator
make generate manifests   # after changing api/v1alpha1 types (regenerates CRD + chart copy)
make test                 # unit tests: health logic, probes, full reconcile against a fake API server
make test-integration     # real kube-apiserver + Job/CronJob controllers (see the Makefile for env vars)
make test-alerts          # promtool unit tests for the PrometheusRule alerts
make run                  # run locally against your kubeconfig
make helm-lint
```
