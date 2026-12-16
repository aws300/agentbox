# agentbox Blender environment

A custom agentbox environment on **Amazon Bedrock AgentCore Runtime v2**: the
[agentbox base image](../base/README.md) plus [Blender](https://www.blender.org/) for headless
rendering on the CPU. A box of this environment runs `blender -b`, reads and writes scene files
and images through the box API, and can serve a preview on one declared port.

| | |
| --- | --- |
| Blender | Debian 13's package (4.3.2 when this was written), or a portable build you supply |
| Rendering | Cycles on the CPU. No GPU: AgentCore Runtime has none |
| Image size | 420 MB compressed in Amazon ECR, 1.6 GB unpacked (limit of Runtime v2: 10 GB compressed) |
| Runs as | The non-root user `box`; scenes and output live in `/workspace` |
| Verified | 2026-12-16, us-west-2, through agentbox: script in, `blender -b -P`, PNG out |

## Where Blender comes from

Blender publishes official Linux builds for x86-64 only, and AgentCore Runtime runs ARM64 by
default. The image therefore installs Blender in one of two ways:

| Build argument | Blender | Use it for |
| --- | --- | --- |
| none (default) | Debian's `blender` package for the image's architecture | ARM64 and x86-64, nothing to download. This is the verified path |
| `BLENDER_TARBALL`, `BLENDER_SHA256` | A portable build: a `.tar.xz` with one top-level directory, given as an `https://` URL or as the name of a file in this directory | The official x86-64 release from `https://download.blender.org/release/` on an x86-64 runtime, or an ARM64 build of your own |

A portable build is unpacked to `/opt/blender`, without its interface translations and Python's
test suite. Built this way from an ARM64 build of Blender 5.3.0 the image is 542 MB compressed;
that variant was built and rendered in Docker, not on AgentCore.

## Build and push

Build the base image first (`../base`), then this one on top of it. Both must have the CPU
architecture of the runtime: ARM64 unless the runtime is created with x86-64.

```bash
REGION=us-west-2
ACCOUNT=$(aws sts get-caller-identity --query Account --output text)
ECR=$ACCOUNT.dkr.ecr.$REGION.amazonaws.com

aws ecr create-repository --region "$REGION" --repository-name agentbox/base
aws ecr create-repository --region "$REGION" --repository-name agentbox/blender
aws ecr get-login-password --region "$REGION" | docker login --username AWS --password-stdin "$ECR"

docker buildx build --platform linux/arm64 --provenance=false \
  -t "$ECR/agentbox/base:0.3.0" --push ../base

docker buildx build --platform linux/arm64 --provenance=false \
  --build-arg BASE_IMAGE="$ECR/agentbox/base:0.3.0" \
  -t "$ECR/agentbox/blender:4.3.2-2" --push .
```

With a portable build:

```bash
docker buildx build --platform linux/amd64 --provenance=false \
  --build-arg BASE_IMAGE="$ECR/agentbox/base:0.3.0-amd64" \
  --build-arg BLENDER_TARBALL=https://download.blender.org/release/Blender5.3/blender-5.3.1-linux-x64.tar.xz \
  --build-arg BLENDER_SHA256=<sha256 of the tarball> \
  -t "$ECR/agentbox/blender:5.3.1" --push .
```

Try the image locally:

```bash
docker run --rm --entrypoint blender-smoke -v "$PWD/out:/workspace" "$ECR/agentbox/blender:4.3.2-2"
```

`blender-smoke [OUTPUT.png [WIDTH HEIGHT SAMPLES]]` renders a small scene with Cycles on the CPU
and checks that the result is a PNG image. Its scene is `/usr/local/share/agentbox/blender-smoke.py`.

## Create the runtime

The execution role only needs to pull the image and write logs; see
[the base image](../base/README.md#create-the-runtime-v2) for its policy. Code in a box can obtain
this role's credentials from the microVM's metadata service
([security best practices](../../reference/sources/aws-agentcore-devguide/runtime-security-best-practices.md)),
so give the role nothing else.

```bash
cat > runtime.json <<JSON
{
  "agentRuntimeName": "agentbox_blender",
  "agentRuntimeArtifact": {
    "containerConfiguration": { "containerUri": "$ECR/agentbox/blender:4.3.2-2" }
  },
  "roleArn": "arn:aws:iam::$ACCOUNT:role/agentbox-runtime-execution",
  "platformVersion": "V2",
  "networkConfiguration": { "networkMode": "PUBLIC" },
  "protocolConfiguration": { "serverProtocol": "HTTP" },
  "allowedPorts": [ { "port": 8000 }, { "port": 8081 } ],
  "lifecycleConfiguration": { "idleRuntimeSessionTimeout": 900, "maxLifetime": 28800 },
  "hooksConfiguration": { "build": { "warmup": { "action": { "httpPost": { "path": "/warmup" } } } } },
  "resourceConfigurations": [ { "minimumMemoryInMiB": 8192 } ],
  "tags": { "Project": "agentbox" }
}
JSON

aws bedrock-agentcore-control create-agent-runtime --region "$REGION" --cli-input-json file://runtime.json
aws bedrock-agentcore-control get-agent-runtime --region "$REGION" \
  --agent-runtime-id <agentRuntimeId from the answer> --query status   # READY after about four minutes
```

| Field | Why |
| --- | --- |
| `allowedPorts` 8000 | boxd, the daemon agentbox talks to. Never offered to callers |
| `allowedPorts` 8081 | The preview port: whatever a box serves on `0.0.0.0:8081` |
| `hooksConfiguration` | **Keep it.** A session of platform version V2 starts from a snapshot whose files are slow on their first read. The hook lets boxd run `blender-smoke` once while the runtime is prepared (`BOXD_WARMUP_COMMAND` in the Dockerfile), which makes Blender's files fast for new sessions. Measured: the first `blender --version` of a session took 69 s without the hook and 2.7 s with it |
| `resourceConfigurations` | The size of a box; see below. Omit it for the default size |
| `networkMode` | `PUBLIC` lets a box download assets and add-ons. Use a VPC configuration to restrict it |

To change the image or any setting later, call `update-agent-runtime` with the whole
configuration again, `hooksConfiguration` included: an update without it removes the hook.

## Size of a box

Cycles on the CPU uses every core it gets. The size is a property of the runtime, not of a
request ([resource configurations](../../reference/sources/aws-agentcore-devguide/runtime-how-it-works.md)):

| `resourceConfigurations` | A box gets | Billing | Use it when |
| --- | --- | --- | --- |
| omitted | 2 vCPU, 8 GB memory, 10 GB disk | Only what is used | Occasional renders, boxes that are mostly idle |
| `minimumMemoryInMiB: 4096` | up to 4 vCPU, 16 GB, 16 GB disk | A baseline of 1 vCPU and 4 GB for the whole session, more only while used | |
| `minimumMemoryInMiB: 8192` | up to 8 vCPU, 32 GB, 32 GB disk | A baseline of 2 vCPU and 8 GB for the whole session, more only while used | Boxes that mostly render. **The setting of the example above** |

Measured on 2026-12-16 with `blender-smoke`'s scene (640×360, Cycles, 16 samples, no denoising):

| | Default size | `minimumMemoryInMiB: 8192` |
| --- | --- | --- |
| What the box sees | 2 CPUs, 8 GB | 8 CPUs, 32 GB |
| Render time reported by Blender | 3.8 s | 1.1 to 1.5 s |
| The whole `blender -b -P` command | 5.3 s | 2.5 to 3.5 s |
| Create the box | 1.8 s | 2.6 s |
| First `blender --version` of a session | 2.7 s | 6 to 11 s |

The example uses 8192 because a render box spends its time rendering, and real scenes need the
memory. The price is the baseline: 2 vCPU and 8 GB are billed for as long as a box exists, also
while it sits idle, so keep `default_idle_timeout` short or omit `resourceConfigurations` if boxes
are mostly waiting. Rates are on the [AgentCore pricing page](https://aws.amazon.com/bedrock/agentcore/pricing/).

## Register the environment in agentbox

In `agentbox.yaml`:

```yaml
environments:
  - name: blender
    backend: runtime
    version: "1"                 # change it when the runtime behind the name changes
    description: Blender 4.3 for headless rendering on the CPU (blender -b). Files in /workspace.
    runtime:
      arn: arn:aws:bedrock-agentcore:us-west-2:111122223333:runtime/agentbox_blender-abcdefghij
      qualifier: DEFAULT
      auth: iam
      daemon: boxd
      daemon_port: 8000
      allowed_ports: [8000, 8081]
      ports: [8081]              # the preview port, reachable through the sandbox domain
      workdir: /workspace
    max_session_ttl: 8h
    default_idle_timeout: 15m    # not longer than the runtime's idleRuntimeSessionTimeout
```

Who may use it is decided by policy. For example, in a `.cedar` file:

```cedar
// Everyone whose token has box:use may render: create and stop boxes, run commands, move files.
@id("blender-box")
permit (
  principal,
  action in [Action::"box:create", Action::"box:stop", Action::"box:exec", Action::"box:files"],
  resource == Environment::"blender"
);

// The preview port and the interactive shell, for people only.
@id("blender-preview")
permit (
  principal,
  action in [Action::"box:port", Action::"box:shell"],
  resource == Environment::"blender"
) when { principal.kind == "user" };
```

The role agentbox calls AgentCore with needs, on the runtime and on its endpoint
(`<runtime ARN>` and `<runtime ARN>/runtime-endpoint/DEFAULT`): `bedrock-agentcore:InvokeAgentRuntime`,
`bedrock-agentcore:InvokeAgentRuntimeProxy` and `bedrock-agentcore:StopRuntimeSession`.

## Render through agentbox

```bash
BOX=$(curl -sS -H "Authorization: Bearer $TOKEN" -H 'Content-Type: application/json' \
  -d '{"environment":"blender"}' https://agentbox.example.com/v1/boxes | jq -r .box.boxId)

# Write a bpy script into the box (text, or "data" with base64 for binary files).
jq -n --rawfile s scene.py '{files:[{path:"scene.py",text:$s}]}' \
  | curl -sS -H "Authorization: Bearer $TOKEN" -H 'Content-Type: application/json' -d @- \
      https://agentbox.example.com/v1/boxes/$BOX/files:write

# Render. Output and the exit code arrive as a stream of events.
curl -sS -N -H "Authorization: Bearer $TOKEN" -H 'Content-Type: application/json' \
  -d '{"command":"blender -b --factory-startup -P scene.py -- /workspace/out.png","timeout":"600s"}' \
  https://agentbox.example.com/v1/boxes/$BOX:executeCommand

# Read the image back.
curl -sS -H "Authorization: Bearer $TOKEN" -H 'Content-Type: application/json' \
  -d '{"paths":["out.png"]}' https://agentbox.example.com/v1/boxes/$BOX/files:read \
  | jq -r '.files[0].data' | base64 -d > out.png

curl -sS -X POST -H "Authorization: Bearer $TOKEN" -d '{}' https://agentbox.example.com/v1/boxes/$BOX:stop
```

A script selects the engine and the device itself; `smoke.py` in this directory is a complete
example (`scene.render.engine = "CYCLES"`, `scene.cycles.device = "CPU"`). One command may run
for at most 3600 seconds; split longer jobs by frame. Over MCP the same steps are the tools
`box_create`, `box_write_files`, `box_execute_command` and `box_read_files`.

## Limits

- No GPU: Cycles renders on the CPU. Only Cycles was tested; EEVEE needs a graphics driver that
  the image does not set up.
- A file passes through agentbox's API in one request, held in memory: tens of megabytes, not
  gigabytes. Move large assets with a command in the box (`curl`, `aws s3 cp` after installing the
  AWS CLI in your own image).
- A box lives at most 8 hours and loses its files when it ends. Read the results back before
  stopping it.
