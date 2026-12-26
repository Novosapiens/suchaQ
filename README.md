<p align="center"><img src="icon.svg" width="96" alt="suchaQ logo"></p>

# suchaq: OpenTelemetry for Woodpecker

**suchaq** (सूचक, "the one that indicates") is a [Woodpecker CI](https://woodpecker-ci.org) plugin that sends each pipeline as one [OpenTelemetry](https://opentelemetry.io) trace.

Woodpecker shows each step's log and how long it took. It can't tell you which step got slower this week, how long workflows wait for a free agent, or how often lint fails.
suchaq runs once, after the rest of the pipeline has ended.
It reads the pipeline from Woodpecker's API and sends the trace to any OTLP collector: SigNoz, Grafana Tempo, Jaeger, Honeycomb, Datadog, the OpenTelemetry Collector, and others.
Your other workflows stay as they are.

```text
acme/app #42                                   ████████████████████████████  failure
├─ queued lint                                 ██                            waiting for an agent
├─ lint                                          ███████████                 failure  (linux-fast)
│  ├─ clone                                      ██
│  └─ lint                                         █████████                 failure  exit 1
├─ queued test                                 █
└─ test                                         ██████████████████████████   success
   ├─ clone                                     █
   └─ unit                                       ████████████████████████    success
      └─ engine wait (from the step's log)       ██
```

## Quick start

Add one workflow, for example `.woodpecker/trace.yml`:

```yaml
runs_on: [success, failure]     # run even when other workflows fail
depends_on: [lint, test, build] # list every other workflow
skip_clone: true

steps:
  - name: trace
    image: ghcr.io/novosapiens/suchaq
    settings:
      otlp_endpoint: https://collector.example:4318
      otlp_headers:
        from_secret: otlp_headers        # e.g. "x-api-key=..." for your backend
      woodpecker_token:
        from_secret: woodpecker_token    # a Woodpecker API token, see below
      trace_link: https://signoz.example/trace/{trace_id}
```

The step prints the trace's id, or a link to it when you set `trace_link`.

### The Woodpecker token

suchaq reads the pipeline from Woodpecker's API, so it needs a personal access token from Woodpecker's user settings.
The token's user must be able to read the repo.
If that user is an admin, spans also carry the agent's name.
Otherwise they carry `agent-<id>`.

Store the token as a secret that only this plugin can read:

```sh
woodpecker-cli repo secret add --repository acme/app \
  --name woodpecker_token --value <token> --image ghcr.io/novosapiens/suchaq
```

### On the local backend

Woodpecker's [local backend](https://woodpecker-ci.org/docs/administration/backends/local) runs steps as plain processes, not containers, and `image:` names an executable.
Each [release](https://github.com/Novosapiens/suchaq/releases) has a static `suchaq` binary for linux and darwin, on amd64 and arm64, with checksums.
Put it on the agent's `PATH` as `suchaq` and write `image: suchaq`:

```sh
curl -fsSLo /usr/local/bin/suchaq \
  https://github.com/Novosapiens/suchaq/releases/latest/download/suchaq_linux_amd64
chmod +x /usr/local/bin/suchaq
```

The binary needs nothing else on the machine (no shell, curl or jq), and reads its settings the same way as the image.

## What it sends

| Span | Parent | From → to |
| --- | --- | --- |
| **pipeline** (`owner/repo #N`) | none | pipeline created → its last workflow ended |
| **queued** `<workflow>` | pipeline | pipeline created → workflow started: the wait for a free agent |
| **workflow** | pipeline | workflow started → ended, on its agent |
| **step** (the clone step included) | its workflow | step started → ended |
| **log span** (optional, see [below](#spans-from-step-logs)) | its step | the times on two marker lines in the step's log |

Skipped, blocked and declined workflows and steps get no span.
suchaq's own workflow is still running, so it gets no span either.
Each span's result is `success`, `failure`, `error`, `timeout` or `cancellation` (a killed workflow or step).
`failure`, `error` and `timeout` also set the span's status to error.
The pipeline span takes its workflows' worst result.

Every span carries OpenTelemetry's [CI/CD semantic conventions](https://opentelemetry.io/docs/specs/semconv/cicd/) (checked against semconv 1.45):

| Spans | Attributes |
| --- | --- |
| all | `cicd.pipeline.name` (the event: push, pull_request, …), `cicd.pipeline.run.id`, `cicd.pipeline.run.url.full`, `vcs.ref.head.revision`, `vcs.ref.head.name`, `vcs.repository.name`, `vcs.owner.name`, `vcs.repository.url.full`, `vcs.change.id` (pull requests only) |
| pipeline | `cicd.pipeline.result` |
| queued | `cicd.pipeline.run.state: pending`, `cicd.pipeline.task.name`, `cicd.worker.name` |
| workflow, step | `cicd.pipeline.task.name`, `cicd.pipeline.task.run.id`, `cicd.pipeline.task.run.result`, `cicd.pipeline.task.run.url.full`, `cicd.worker.name`, `cicd.worker.id` (workflow) |
| step | `woodpecker.step.exit_code`, `woodpecker.step.type` (clone, commands, plugin, service), `woodpecker.workflow.name` |

## Hanging your own spans under suchaq's

Span ids are not random.
Each one is the start of a SHA-256 of a fixed text, so a step can work out its workflow's span id before suchaq has sent anything.
That lets tools that read `TRACEPARENT` hang their own spans in the right place in the trace (Dagger, Bazel with OTel, `otel-cli`, any OpenTelemetry SDK):

```yaml
steps:
  - name: build
    image: your-build-image   # with the suchaq binary in it
    commands:
      - export TRACEPARENT=$(suchaq traceparent)   # 00-<trace>-<this workflow's span>-01
      - dagger call build
```

suchaq's image has no shell, so copy the binary into your build image (`COPY --from=ghcr.io/novosapiens/suchaq /bin/suchaq /usr/local/bin/suchaq`), or download it from a release.
On the local backend, the binary on the agent's `PATH` is enough.
`suchaq traceparent --step` gives the current step's span instead.
The scheme is part of suchaq's public contract, and changing it is a breaking release:

```text
key        = "woodpecker <owner/repo> <pipeline number> <pipeline created, unix seconds>"
trace id   = sha256(key + " trace")[0:32]                                      (hex characters)
root span  = sha256(key + " root")[0:16]
workflow   = sha256(key + " workflow <workflow name>")[0:16]
queued     = sha256(key + " workflow <workflow name> queued")[0:16]
step       = sha256(key + " workflow <workflow name> step <step name>")[0:16]
service    = sha256(key + " workflow <workflow name> service <service name>")[0:16]
log span   = sha256(key + " workflow <workflow name> step <step name> log <span name>")[0:16]
```

A service may share its name with a step (Woodpecker's own pipelines have a `postgres` service and a `postgres` step), so services have their own text.
If two steps in one workflow still share a name and type, every one after the first (by pid) adds ` #<pid>` to its name.

The creation time is in the key, so a pipeline number reused after a lost database starts a new trace instead of joining an old one.

## Settings

| Setting | Meaning | Default |
| --- | --- | --- |
| `otlp_endpoint` | the collector's OTLP/HTTP address; `/v1/traces` is added | `OTEL_EXPORTER_OTLP_ENDPOINT` |
| `otlp_headers` | headers for the collector, `k=v,k=v` (values may be URL-encoded); from a secret | `OTEL_EXPORTER_OTLP_HEADERS` |
| `otlp_protocol` | `http/protobuf` or `http/json` | `http/protobuf` |
| `service_name` | the traces' `service.name` | `woodpecker` |
| `woodpecker_server` | Woodpecker's API address | `CI_SYSTEM_URL` |
| `woodpecker_token` | a Woodpecker API token that can read the repo; from a secret | **required** |
| `trace_link` | a page to print for the trace, with `{trace_id}` in it | prints the id |
| `log_spans` | spans read from step logs (below) | none |
| `send_seconds` | the most seconds the send waits | `10` |
| `log_level` | `debug`, `info`, `warn`, … | `info` |
| `skip_verify` | skip TLS verification for Woodpecker and the collector | `false` |
| `http_proxy`, `https_proxy`, `no_proxy` | proxy settings | the usual variables |

The standard `OTEL_EXPORTER_OTLP_*` variables work too (`OTEL_EXPORTER_OTLP_TRACES_ENDPOINT` is used exactly as given), so a site that already sets them needs fewer settings.

**Sending never fails your pipeline.**
If the collector can't be reached or refuses the trace, suchaq prints one line saying so and the step passes within `send_seconds`.
A wrong setting fails the step with a message that names the setting: no token, no endpoint, an endpoint that isn't http(s), an unknown protocol, or a bad `log_spans`.
suchaq never prints the token or header values.

## Spans from step logs

Woodpecker knows when a step started and ended, but not what happened inside it.
With `log_spans`, suchaq reads each step's log through Woodpecker's API and makes a span from two marker lines that the step prints.
Each pattern is a Go regular expression with a group named `t` that captures an RFC 3339 time:

```yaml
settings:
  log_spans:
    - name: engine wait
      start: 'asked the engine at (?P<t>\S+)'
      end: 'container started at (?P<t>\S+)'
      steps: [build, test]   # optional: only read these steps' logs
```

Woodpecker's agents send log lines a little after they are written, so if a log is missing a marker, suchaq waits 2 seconds once and reads it again.
If a log still has only one of the two markers, the span runs to the step's end (or from its start), has status error, and says which marker was missing.
If a log has neither marker, there is no span.
This reads every matching step's log, so use `steps:` on pipelines with large logs.

## SigNoz: a dashboard and slow-step alerts

suchaq works with any OTLP backend.
If yours is [SigNoz](https://signoz.io), two optional commands load a ready-made dashboard and alert rules into it, through its API.
They are separate from the trace step, which never calls SigNoz's API.
Run them by hand, or as steps of their own, for example on a cron:

```yaml
when:
  - event: cron
    cron: signoz
skip_clone: true

steps:
  - name: dashboard
    image: ghcr.io/novosapiens/suchaq
    settings:
      command: signoz dashboard
      signoz_url: https://signoz.example
      signoz_api_key:
        from_secret: signoz_api_key
  - name: alerts
    image: ghcr.io/novosapiens/suchaq
    settings:
      command: signoz alerts
      signoz_url: https://signoz.example
      signoz_api_key:
        from_secret: signoz_api_key
      slow_steps:
        limit_seconds: 300        # for every step and log span
        limits:                   # except these
          build: 900
          engine wait: 30
      log_span_waits: [wait for room]
```

By hand, the same settings are flags (`suchaq signoz alerts --help` lists them) or `PLUGIN_` variables, which keep the key out of the shell's history:

```sh
export PLUGIN_SIGNOZ_URL=https://signoz.example PLUGIN_SIGNOZ_API_KEY=...
suchaq signoz dashboard
suchaq signoz alerts --slow-steps '{"limit_seconds": 300}'
```

| Setting | Meaning | Default |
| --- | --- | --- |
| `command` | `signoz dashboard` or `signoz alerts`, in place of sending the trace | sends the trace |
| `signoz_url` | the address of SigNoz's own pages, not the collector's | **required** |
| `signoz_api_key` | a SigNoz API key with the Editor or Admin role; from a secret | **required** |
| `service_name` | the `service.name` your traces have: the same value as in the trace step | `woodpecker` |
| `signoz_dashboard_title` | the dashboard's title | `Woodpecker CI` |
| `slow_steps` | the alerts' limits: `limit_seconds`, and `limits` for names with their own | **required** for `signoz alerts` |
| `log_span_waits` | log spans that are waits for a machine, which no rule counts | none |

These commands fail their step when SigNoz can't be reached or refuses, and say why.
They never print the key.
They were tested against SigNoz v0.110 and v0.157, whose APIs differ.

### The dashboard

`suchaq signoz dashboard` adds a dashboard with four panels: time per step by day, failure rate per step, queue wait per lane (the agent that took the workflow), and the slowest steps per pipeline.
Run again, it replaces the dashboard with the same title, so make your own changes in a copy.

### The alert rules

`suchaq signoz alerts` adds rules that fire when a step's p75 over the last 7 days (the time 3 runs in 4 stay under) is above its limit.
SigNoz checks them every hour.

- One rule covers all steps at `limit_seconds`, and each name in `limits` has a rule of its own.
- The [log spans](#spans-from-step-logs) get the same rules, by span name. A name in `limits` counts for both a step and a log span with that name.
- Every rule's name starts with `suchaq: slow`. Run again, the command updates these rules, adds new ones, and deletes those no longer in the settings. It never touches a rule without that prefix. So use one group of settings per SigNoz: a second one would replace the first one's rules.
- Every rule has the labels `source: suchaq` and `kind: step` or `kind: log_span`. The alert also names the step in `cicd.pipeline.task.name`, or the log span in `name`.

A firing alert shows in SigNoz's list of alerts.
To send it somewhere, add a routing policy in SigNoz that matches those labels, such as `source == "suchaq"`: the rules name no notification channel of their own.

## Building and testing

```sh
go test ./...
go build -o suchaq .
docker buildx build --platform linux/amd64,linux/arm64 -t suchaq .
```

`go test` runs suchaq against a fake Woodpecker API and an in-memory collector.
It also replays 300 real pipelines, recorded from Woodpecker's own CI and from Codeberg's, and checks each trace against the pipeline's record: the span count, unique ids, parents, and results.
`go run ./testdata/real/record` records them again; it keeps only the fields suchaq reads, so author names, emails and commit messages are left out.

`e2e/run.sh` runs suchaq in a real CI system, entirely in Docker; the host needs only Docker with Compose.
It starts Forgejo (as the git forge), a Woodpecker server, one agent on the docker backend and one on the local backend, and Jaeger (as the collector).
It logs in through Forgejo's OAuth the way a browser would, and pushes the same pipeline to one repo on each backend.
The pipeline has a failing workflow, a skipped step, a step that prints its `TRACEPARENT` and log markers, and suchaq as the last workflow.
Then it checks the traces Jaeger received against what Woodpecker reports:

- the spans, their parents, and their ids;
- the results and the attributes;
- the `TRACEPARENT` the step printed;
- that the image and the binary send traces of the same shape;
- that a collector that can't be reached doesn't fail the pipeline.

It takes about two minutes.
With `KEEP=1 e2e/run.sh`, the stack stays up, so you can look at the traces at <http://localhost:16686>.

A `v*` tag publishes the binaries to GitHub Releases and the image to `ghcr.io/novosapiens/suchaq`.

## License

[Apache 2.0](LICENSE).
