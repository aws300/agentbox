# Deploying agentbox on AWS

agentbox runs on Amazon EKS, behind a Gateway API implementation (Envoy Gateway by default). It
needs a few AWS resources in the same account and region as every AgentCore resource it uses.
`cloudformation/agentbox.yaml` creates them. The Helm chart in `../charts` deploys the service.

| Piece | Where |
|---|---|
| Signing key, IAM OIDC provider, IAM roles, optional S3 bucket | `cloudformation/agentbox.yaml` (this directory) |
| agentbox, the optional view page, the optional playground, routes, policies, configuration | `../charts` (values in `../charts/values.yaml`, examples in `../charts/examples/`) |
| Redis | Bring your own (see [Redis](#redis)); the chart takes a DSN. `examples/redis.yaml` is a minimal one for a first install |
| Starting points for a first install | `examples/`: `redis.yaml`, `internal-mtls.sh` (certificates of the internal listener), `dcv-sdk/Dockerfile` (your copy of the DCV Web Client SDK as an image) |
| AgentCore interpreters, browsers, runtimes, gateways, harnesses | Create them yourself, then list them in `agentbox.config.environments`, `toolsets` and `agents` |

## What the stack creates

| Resource | Purpose |
|---|---|
| KMS key (`RSA_2048` by default, `SIGN_VERIFY`) and alias | Signs relay tokens, the short-lived JWTs agentbox presents to STS and to AgentCore. The private key never leaves KMS. The key policy lets only the pod role call `kms:Sign` (with the matching signing algorithm) and `kms:GetPublicKey` |
| IAM OIDC provider `https://<PublicHost>/relay`, audience `sts.amazonaws.com` | Lets STS trust relay tokens. Created only when `CreateRelayOidcProvider=true` |
| Data-plane role `<stack>-data-plane` | Assumed once per principal, with session tags and a source identity, so CloudTrail shows who acted. Holds the AgentCore data-plane permissions: Code Interpreter sessions and invoke, Browser sessions and streams, browser profiles (create, list, save a session), Web Search, Runtime invoke/command/shell/stop, Harness invoke |
| Maintenance role `<stack>-maintenance` | Assumed only by the background reaper. Get, list and stop sessions; cannot create or run anything. With `WorkspaceFileSystemId` it may also invoke the runtimes (see "A shared workspace") |
| Workspace mount role `<stack>-workspace-mount` (optional, with `WorkspaceFileSystemId`) | What a box mounts a shared workspace with. Mount and write through any access point of the one file system, never its root; agentbox narrows every session to one access point |
| Pod role `<stack>-pod` (IRSA) | The backend pod's own identity. In `web_identity` mode it can only sign; it cannot call AgentCore, so a code path that forgets the caller's identity fails instead of acting as the service |
| S3 bucket (optional) | Browser recordings and file exports. Private, KMS-encrypted, TLS only, with expiry |

### Credential modes

| `CredentialMode` | How agentbox gets AWS credentials for a call | Who vouches for the identity |
|---|---|---|
| `web_identity` (default) | Signs a relay token (`aud` `sts.amazonaws.com`, `sub` `p_<hex>`, session tags and source identity as claims) and calls `AssumeRoleWithWebIdentity` for 900 s. The trust policy requires `<issuer>:aud = sts.amazonaws.com` and `<issuer>:sub` like `p_*` (data plane) or `= background` (maintenance) | AWS verifies the signature |
| `assume_role` | The pod role calls `sts:AssumeRole` on exactly the two roles, passing tags and source identity (`o_*` for the data plane, `bg_*` for maintenance, enforced in the trust policies) | The pod |

`assume_role` is the fallback of architecture §5.7 for the case where the web identity path does
not work in your account. Set the same value in the Helm value `agentbox.config.aws.credential_mode`.

## Order of operations

IAM fetches the relay discovery document when the OIDC provider is created, and agentbox can only
publish it once it runs with the signing key. So the stack is applied twice:

1. **Create the stack** with `CreateRelayOidcProvider=false`. It creates the key and the pod role
   (and, in `assume_role` mode, the two roles as well).

   ```sh
   aws cloudformation deploy \
     --stack-name agentbox \
     --template-file deploy/cloudformation/agentbox.yaml \
     --capabilities CAPABILITY_NAMED_IAM \
     --parameter-overrides \
       PublicHost=agentbox.example.com \
       EksOidcProviderUrl=oidc.eks.us-west-2.amazonaws.com/id/EXAMPLED539D4633E53DE1B71EXAMPLE \
       Namespace=agentbox ServiceAccountName=agentbox
   ```

2. **Install the chart** with the outputs `PodRoleArn`, `SigningKeyArn`, `RelayAlgorithm` and
   `Region`, and your issuers. agentbox refuses to start without
   `agentbox.config.aws.data_plane_role_arn`, and the role does not exist yet: set it (and
   `maintenance_role_arn`) to the names the stack will create,
   `arn:aws:iam::<account>:role/<stack name>-data-plane` and `...-maintenance`. Until step 3
   every AgentCore call fails at STS; the relay documents are served regardless. Then check
   that AWS can read the discovery document and the keys:

   ```sh
   curl -fsS https://agentbox.example.com/relay/.well-known/openid-configuration
   curl -fsS https://agentbox.example.com/relay/jwks.json
   ```

   Both must be reachable from the internet without a token, with a publicly trusted
   certificate. The `issuer` in the document must be exactly `https://<PublicHost>/relay`.

3. **Update the stack** with `CreateRelayOidcProvider=true` (or `ExistingRelayOidcProviderArn`).
   The data-plane and maintenance roles are created now.

4. **Upgrade the release** with `DataPlaneRoleArn` and `MaintenanceRoleArn`.

The stack outputs map one to one onto chart values:

| Output | Helm value |
|---|---|
| `PodRoleArn` | `agentbox.irsaRoleArn` |
| `ServiceAccountName` | `agentbox.serviceAccount.name` |
| `Namespace` | `helm --namespace` |
| `PublicHost` | `agentbox.host` |
| `SigningKeyArn` | `agentbox.config.relay.kms_key_id` |
| `RelayAlgorithm` | `agentbox.config.relay.algorithm` |
| `Region` | `agentbox.config.aws.region` |
| `CredentialMode` | `agentbox.config.aws.credential_mode` |
| `DataPlaneRoleArn` | `agentbox.config.aws.data_plane_role_arn` |
| `MaintenanceRoleArn` | `agentbox.config.aws.maintenance_role_arn` |
| `WorkspaceMountRoleArn` | `workspace.mount_role_arn` of each environment with a workspace |
| `RelayIssuer` | none: it must equal `<public URL>/relay`, which agentbox derives |
| `BucketName` | none yet: configure it on the AgentCore browser resource for recordings |

**Verified once (architecture §12 item 1).** The `web_identity` path was run end to end on
2026-12-16 in one account (us-west-2): IAM accepted an OIDC provider whose URL has a path
(`/relay`), the `<host>/relay:aud` and `<host>/relay:sub` condition keys matched, STS accepted
RS256 relay tokens signed by KMS, and CloudTrail's `AssumeRoleWithWebIdentity` record carried the
session tags and the source identity. Code Interpreter and Runtime v2 calls then succeeded with
those credentials. Not measured: latency, and behaviour in other partitions. If it fails in your
account, switch both the stack and the chart to `assume_role`; agentbox never falls back to the
pod's own credentials on its own.

**Verify before use.** The IAM action names in the template are taken from the AgentCore developer
guide (each statement names its page under `reference/sources/aws-agentcore-devguide/`). The
resource ARN forms for runtimes are not stated there; check them against the Service
Authorization Reference for Amazon Bedrock AgentCore. Pass your runtimes as the stack parameter
`RuntimeArns` (comma separated): the roles are then limited to those runtimes and their
endpoints (`<runtime ARN>/runtime-endpoint/*`), a form that worked for create, command and stop
on 2026-12-16. Narrow every other `*` to the interpreters, browsers and harnesses you register.

## A shared workspace

Only for environments whose boxes mount a shared project directory
([`../docs/usage.md`](../docs/usage.md), "A shared workspace"). Skip it otherwise.

You bring: an EFS file system in the stack's account and region, one access point per project
(created by the product that signs the grants), and a Runtime v2 whose image has `boxd-init`
(`images/base` 0.7.0 or later). The runtime stays in public network mode; the mount goes
through EFS Endpoints on port 443, so the file system needs no mount target for it. The
runtime's execution role needs nothing for EFS: a box mounts with the credentials agentbox
hands it.

Set the stack parameter `WorkspaceFileSystemId`. It adds two things:

1. **The mount role.** agentbox assumes it once per box and again at half of the credentials'
   life, in the background, so the trust is the same as the maintenance role's: the relay
   subject `background` (`web_identity`) or the pod role with a source identity `ws_*`
   (`assume_role`). Every session carries a session policy for one access point.

   Trust policy (`web_identity`):

   ```json
   {
     "Version": "2012-10-17",
     "Statement": [{
       "Effect": "Allow",
       "Principal": {"Federated": "arn:aws:iam::<account>:oidc-provider/<PublicHost>/relay"},
       "Action": ["sts:AssumeRoleWithWebIdentity", "sts:SetSourceIdentity"],
       "Condition": {"StringEquals": {
         "<PublicHost>/relay:aud": "sts.amazonaws.com",
         "<PublicHost>/relay:sub": "background"
       }}
     }]
   }
   ```

   Trust policy (`assume_role`; the pod role also gets `sts:AssumeRole` and
   `sts:SetSourceIdentity` on this role):

   ```json
   {
     "Version": "2012-10-17",
     "Statement": [{
       "Effect": "Allow",
       "Principal": {"AWS": "arn:aws:iam::<account>:role/<stack>-pod"},
       "Action": ["sts:AssumeRole", "sts:SetSourceIdentity"],
       "Condition": {"StringLike": {"sts:SourceIdentity": "ws_*"}}
     }]
   }
   ```

   Permissions (the role holds nothing else, because its credentials go into a box):

   ```json
   {
     "Version": "2012-10-17",
     "Statement": [
       {
         "Sid": "MountSession",
         "Effect": "Allow",
         "Action": "elasticfilesystem:CreateMountSession",
         "Resource": "arn:aws:elasticfilesystem:<region>:<account>:file-system/<fs-id>"
       },
       {
         "Sid": "ClientThroughAnAccessPointOnly",
         "Effect": "Allow",
         "Action": [
           "elasticfilesystem:ClientMount", "elasticfilesystem:ClientWrite",
           "elasticfilesystem-endpoint:ClientMount", "elasticfilesystem-endpoint:ClientWrite"
         ],
         "Resource": "arn:aws:elasticfilesystem:<region>:<account>:file-system/<fs-id>",
         "Condition": {"ArnLike": {
           "elasticfilesystem:AccessPointArn": "arn:aws:elasticfilesystem:<region>:<account>:access-point/*"
         }}
       }
     ]
   }
   ```

   The session policy agentbox adds is the same document with `ArnEquals` and the one access
   point of the grant. `CreateMountSession` carries no access point (measured), so it has no
   condition; it gives no access to files by itself.

2. **`bedrock-agentcore:InvokeAgentRuntime` for the maintenance role**, on the same runtimes
   it may stop. Replacing a box's credentials and flushing it before it stops are invocations
   made in the background. Inside the box only `boxd-init` answers them, and only with the
   box's own key. This is why a workspace needs `runtime.auth: iam`.

A file system policy is not needed for the mount, and one may be present. In the file
system's own account the mount role's identity policy is enough: the policy does not have to
name the role (measured 2026-12-18, us-west-2, with a policy that allows mount-target clients,
denies every client without an access point, and denies mount-target clients without TLS; the
box image mounted its access point through EFS Endpoints, and another access point and the
root were refused). The policy must not deny what the role uses: the four client actions
above, through an access point, over EFS Endpoints. A file system in another account does
need a policy that allows the role.

In `assume_role` mode (and `ambient`) a session lasts one hour at most, so keep
`credential_duration` at its default.

Not verified: the mount role created by the stack (the template passes `cfn-lint`; the live
tests used a role made by hand with the same permissions, assumed with `sts:AssumeRole`), and
the `web_identity` path to the mount role.

## Rotating the relay key

Tokens are signed with `relay.kms_key_id`; `relay.additional_kms_key_ids` lists keys whose public
halves are also published in `/relay/jwks.json` and are never signed with. To replace key A with B:

1. Create B (`SIGN_VERIFY`, same spec), allow the pod role `kms:GetPublicKey` on it, set
   `additional_kms_key_ids: [B]`, roll out.
2. Wait until verifiers have refetched the key set: at least 5 minutes, in practice an hour or
   more, since the refresh interval of STS and the AgentCore authorizers is not documented.
3. Allow `kms:Sign` on B, set `kms_key_id: B` and `additional_kms_key_ids: [A]`, roll out.
4. Wait `relay.max_ttl` plus a minute after the last old pod stops.
5. Remove A from the list, roll out, then remove the pod role's access to A and schedule its
   deletion.

Step 3 can be reverted any time before step 5.

The stack parameter `AdditionalSigningKeyArns` gives the pod role `kms:GetPublicKey` on the keys
it lists (steps 1 and 3 to 4). The stack creates and manages only its own signing key: B is
created outside it, and `kms:Sign` for the pod role on B (step 3) is granted in B's key policy,
limited to the signing algorithm as in the template's key policy.

## Redis

One replica keeps its state in memory. More than one replica needs a shared Redis for resource
records, creations, quota reservations and one-time tickets; the chart refuses to render
`replicas > 1` without `agentbox.redis.dsn`.

- Use Amazon ElastiCache for Valkey or Redis OSS (or MemoryDB if you want durable writes), in the
  cluster's VPC, with in-transit encryption and an AUTH token: `rediss://:<token>@<primary endpoint>:6379`.
- Set `maxmemory-policy` to `noeviction` in the parameter group. An evicted key is a lost quota
  reservation or a ticket that can be redeemed twice.
- Turn persistence and Multi-AZ automatic failover on. After a failover agentbox may have lost the
  most recent writes; architecture §9.1 describes what to check before reopening creation.
- The DSN ends up in a Kubernetes Secret rendered by the chart. To keep it out of Helm values,
  create the Secret yourself and set `agentbox.serverConfig.existingSecret`.

For a first install or a test cluster, [`examples/redis.yaml`](examples/redis.yaml) is a
single-replica Valkey with a persistent volume, `appendonly yes`, `maxmemory-policy noeviction`
and a password from a Secret. It has no replica, no failover and no backup: it is an example, not
a production setup.

```sh
kubectl -n agentbox create secret generic agentbox-redis --from-literal=password="$(openssl rand -hex 24)"
kubectl -n agentbox apply -f deploy/examples/redis.yaml
kubectl -n agentbox rollout status statefulset/agentbox-redis
# agentbox.redis.dsn: redis://:<password>@agentbox-redis.agentbox.svc.cluster.local:6379
```

## TLS and DNS

| Name | Certificate | Route |
|---|---|---|
| `agentbox.host` | Any publicly trusted certificate (AWS reads `/relay` through it) | HTTPRoutes `<release>`, `-streams`, `-ws` |
| `*.<agentbox.sandbox.domain>` | Wildcard certificate on a Gateway listener; ideally a separate Gateway (`agentbox.sandbox.gateway`) | HTTPRoute `-sandbox`, only when the domain is set |
| `<port>-<box id><agentbox.sandbox.suffix>` | The wildcard certificate of the suffix's parent domain, which you already have | HTTPRoute `-sandbox` on `*.<parent domain>` with a `Host` expression, only when the suffix is set |
| `viewer.host` | Publicly trusted certificate | HTTPRoute `-viewer`, only with the viewer |
| `playground.host` | Publicly trusted certificate | HTTPRoute `-playground`, only with the playground |

The sandbox domain must be a different registrable domain from the main host: content served from
a port inside a box is untrusted web content and must not share cookies or origin with agentbox.

### The sandbox suffix form

`agentbox.sandbox.domain` needs a second domain with its own wildcard certificate. Where that is
not available, `agentbox.sandbox.suffix` (for example `-sbx.example.com`) serves a port as
`https://<port>-<box id>-sbx.example.com`: one label under `example.com`, covered by the
certificate for `*.example.com` and by a wildcard DNS record. Set one form or the other, never
both. `charts/examples/values-sandbox-suffix.yaml` is a complete example.

**It is the weaker form, and a separate domain remains the recommendation:**

- Box content shares the registrable domain with everything else under the parent. Browsers treat
  the two as the same site, and a box receives every cookie set with `Domain=<parent domain>`.
  Applications under the parent domain must use host-only cookies (no `Domain` attribute).
- It cannot serve the E2B compatibility layer: the E2B SDK builds `<port>-<id>.<domain>` itself.
  Rendering fails with `config.e2b.enabled` and a suffix.

**Why the route's expression is anchored.** A box host is a direct child of the parent domain, so
the sandbox HTTPRoute has to be on the hostname `*.<parent domain>`, which other applications on
the same Gateway use as well. A rule with only a path match there would compete for the traffic of
every host under the parent domain. The route therefore has exactly one rule, `PathPrefix /`
**and** a `Host` header match of type `RegularExpression`, built by the chart from the suffix:

```
^[1-9][0-9]{0,4}-[0-9a-f]{32}-sbx\.example\.com(:[0-9]+)?$
```

It is anchored at both ends, quotes every dot of the suffix, and accepts exactly what agentbox
itself accepts as a box host (a port, `-`, the 32 hex digits of a box id, the suffix, an optional
port). Do not loosen it, and do not add a second rule to that route. `scripts/check-chart-config.sh`
checks the rendered expression against the hosts the backend builds and against a list of hosts
it must not match.

`RegularExpression` header matching is an optional (implementation-specific) part of the Gateway
API. It was verified with Envoy Gateway, where a rule with a path and a header match also takes
precedence over a path-only rule of another route on the same hostname; it is **unverified** with
any other implementation. Before and after creating the route, check both directions:

```sh
# before: an unrelated host under the parent domain, and note what it answers
curl -sS -o /dev/null -w '%{http_code}\n' https://some-other-app.example.com/
# create the route (helm upgrade), then:
curl -sS -o /dev/null -w '%{http_code}\n' https://some-other-app.example.com/        # unchanged
curl -sS -o /dev/null -w '%{http_code}\n' \
  https://8080-0123456789abcdef0123456789abcdef-sbx.example.com/                   # answered by agentbox (404: no such box)
```

## The internal listener and the view page

The internal mTLS listener (`agentbox.internal`) serves the view page's backend. It has its own
ClusterIP Service, no route, and a NetworkPolicy that admits only the viewer's backend pods
(enforced only if your CNI enforces NetworkPolicy; on EKS enable network policy in the VPC CNI).

Both sides read their certificates from Secrets with the keys `tls.crt`, `tls.key` and `ca.crt`.
[cert-manager](https://cert-manager.io) produces exactly that shape, renews the certificates, and
is the production path; any process that writes such a Secret works. For a first install or a
test cluster, [`examples/internal-mtls.sh`](examples/internal-mtls.sh) writes both Secrets from a
self-signed CA made with `openssl`; nothing renews those certificates, so they are a starting
point only. A sketch with a private CA issuer of cert-manager:

```yaml
apiVersion: cert-manager.io/v1
kind: Certificate
metadata: {name: agentbox-internal, namespace: agentbox}
spec:
  secretName: agentbox-internal-tls          # agentbox.internal.tlsSecretName
  dnsNames: [agentbox-internal.agentbox.svc.cluster.local]
  usages: [server auth]
  issuerRef: {name: agentbox-ca, kind: Issuer}
---
apiVersion: cert-manager.io/v1
kind: Certificate
metadata: {name: agentbox-viewer-client, namespace: agentbox}
spec:
  secretName: agentbox-viewer-client-tls     # viewer.clientTlsSecretName
  commonName: agentbox-viewer                # agentbox.internal.allowedClientNames
  usages: [client auth]
  issuerRef: {name: agentbox-ca, kind: Issuer}
```

The view page itself (`viewer.*`, see `viewer/README.md`) needs, besides the client certificate:

- an OIDC client at your authorization server whose scope includes `browser:view`, with the
  redirect URIs `https://<viewer host>/auth/oidc/callback` and `https://<viewer host>/auth/oidc/logout`
  (`viewer.oidc.dsn`);
- a session cookie key, base64 of 32 random bytes (`openssl rand -base64 32`), in a Secret
  (`viewer.cookieKey`); required with more than one replica;
- the **AWS DCV Web Client SDK**, which AgentCore's Live View stream needs in the browser. It is not
  redistributable, so it is not in this repository or in any image: download it from the Amazon DCV
  website, accept its licence, and provide the contents of its `dcvjs-esm` directory through
  `viewer.frontend.dcvSdk` (a volume such as a PVC, or an image of your own copied in by an
  initContainer; [`examples/dcv-sdk/Dockerfile`](examples/dcv-sdk/Dockerfile) builds such an
  image for your private registry). Without it the page says that the live view component is not
  installed.

## The playground

The playground (`playground.*`, see `playground/README.md`) is a demo application: a signed-in user
chats with a Claude-based agent that works through agentbox as that user. It is optional and
agentbox does not depend on it. Besides a hostname it needs:

- at your authorization server, an OIDC client (redirect URIs
  `https://<playground host>/auth/oidc/callback` and `.../auth/oidc/logout`) and an agent
  registration that may exchange a user's token for one whose audience is agentbox. Their secrets
  come from an existing Secret: the whole OIDC DSN (`playground.oidc.existingSecret`) and the
  agent's secret (`playground.agentSecret.existingSecret`);
- a session cookie key in a Secret (`playground.cookieKey`), as for the view page;
- an IAM role for its own ServiceAccount (`playground.irsaRoleArn`) that may call
  `bedrock:InvokeModel` and `bedrock:InvokeModelWithResponseStream` on `playground.agent.model`.
  It needs no AgentCore permission. Do not give it agentbox's pod role, and the stack in
  `cloudformation/` does not create this role;
- in agentbox, the environments named by `playground.scenarios` and a policy that lets delegated
  callers use them.

It runs as **one replica** (conversations and artifacts are in the memory of one process; rendering
fails for more) with a read-only root file system and an `emptyDir` at `/tmp`. Its route gets a
`BackendTrafficPolicy` without a request timeout, because a chat turn is one response stream that
stays open for up to `playground.agent.turnTimeout`. The two images are not published by the
Release workflow: build them with `scripts/deploy.sh images`.

## Images and registries

`scripts/deploy.sh images` builds and pushes the images; `scripts/render-values.sh` names the
same images for the chart. Two layouts (`scripts/image-ref.sh`):

| Variables | Image of a component | Typical for |
|---|---|---|
| `IMAGE_REPO`, `IMAGE_TAG_SUFFIX` | `<IMAGE_REPO>:<component><suffix>` | One repository, as the Release workflow publishes to GHCR |
| `IMAGE_REGISTRY`, `IMAGE_TAG` | `<IMAGE_REGISTRY>/<component>:<IMAGE_TAG>` | Amazon ECR with one repository per component (create the repositories first) |

Components: `backend`, `viewer-backend`, `viewer-frontend`, `playground-backend`,
`playground-frontend`; `IMAGE_COMPONENTS` selects a subset.

## Streaming and WebSockets

CDP, the shell, MCP, A2A and Connect server streams are long-lived. With `global.envoyGateway: true`
the chart attaches Envoy Gateway `BackendTrafficPolicy` resources that remove the request timeout
on those routes and close idle connections after `agentbox.routes.streamIdleTimeout`. WebSocket
routes use a Service port declared as HTTP/1.1, so the upgrade is forwarded as is. The two
bidirectional calls of `BoxService` (`Shell`, `ExecuteCommandStream`) are on that port only when the
request is a WebSocket handshake (the route matches the exact path and `Upgrade: websocket`); as
gRPC or Connect over HTTP/2 they stay on the h2c port. Other web origins that may open them are
listed in `agentbox.backend.serverConfig.apis.webSocket.allowedOrigins`. With another
Gateway API implementation set `global.envoyGateway: false` and configure equivalent timeouts
there. The longest-lived browser automation stream AgentCore allows is still unverified
(architecture §12 item 7).

## Validating the template

```sh
aws cloudformation validate-template --template-body file://deploy/cloudformation/agentbox.yaml
cfn-lint deploy/cloudformation/agentbox.yaml
```

Neither creates anything.
