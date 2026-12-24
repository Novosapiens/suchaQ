---
name: suchaq (OpenTelemetry traces)
icon: https://raw.githubusercontent.com/Novosapiens/suchaq/main/icon.svg
description: Sends each pipeline as one OpenTelemetry trace, with spans for workflows, steps and queue waits.
author: Novosapiens
tags: [opentelemetry, otel, tracing, observability, otlp]
containerImage: ghcr.io/novosapiens/suchaq
containerImageUrl: https://github.com/Novosapiens/suchaq/pkgs/container/suchaq
url: https://github.com/Novosapiens/suchaq
---

# suchaq

suchaq runs once, after the rest of the pipeline has ended.
It reads the pipeline from Woodpecker's API and sends one OpenTelemetry trace to any OTLP/HTTP collector.
The trace has a root span for the pipeline, a span for each workflow and its wait for an agent, and a span for each step.
Spans carry OpenTelemetry's CI/CD semantic conventions (`cicd.*`, `vcs.*`).

Span ids follow a fixed, documented scheme, so a step can hang its own spans under its workflow's span by running `suchaq traceparent`.
On the local backend, use the release binary: put it on the agent's `PATH` as `suchaq` and write `image: suchaq`.
For the full guide, see the [README](https://github.com/Novosapiens/suchaq#readme).

## Settings

| Name | Default | Description |
| --- | --- | --- |
| `otlp_endpoint` | `OTEL_EXPORTER_OTLP_ENDPOINT` | the collector's OTLP/HTTP address; `/v1/traces` is added |
| `otlp_headers` | `OTEL_EXPORTER_OTLP_HEADERS` | headers for the collector, `k=v,k=v`; use a secret |
| `otlp_protocol` | `http/protobuf` | `http/protobuf` or `http/json` |
| `service_name` | `woodpecker` | the traces' `service.name` |
| `woodpecker_server` | `CI_SYSTEM_URL` | Woodpecker's API address |
| `woodpecker_token` | none (required) | a Woodpecker API token that can read the repo; use a secret |
| `trace_link` | none | a page to print, with `{trace_id}` in it |
| `log_spans` | none | spans made from marker lines in step logs: a list of `{name, start, end, steps}` |
| `send_seconds` | `10` | the most seconds the send waits |

If the collector can't be reached, suchaq prints one line and the step still passes.
A wrong setting fails the step and names the setting.

## Example

```yaml
runs_on: [success, failure]
depends_on: [lint, test, build]
skip_clone: true

steps:
  - name: trace
    image: ghcr.io/novosapiens/suchaq
    settings:
      otlp_endpoint: https://collector.example:4318
      otlp_headers:
        from_secret: otlp_headers
      woodpecker_token:
        from_secret: woodpecker_token
      trace_link: https://signoz.example/trace/{trace_id}
```

## SigNoz commands (optional)

With SigNoz as the backend, `command` makes a step load a CI dashboard or slow-step alert rules into it, instead of sending the trace.
This works with SigNoz only; the trace step itself works with any OTLP backend and never calls SigNoz's API.

- `signoz dashboard` adds a dashboard with the time and failure rate per step, the queue wait, and the slowest steps. Run again, it updates the one with the same title.
- `signoz alerts` adds rules that fire when the p75 of a step, or of a span from `log_spans`, is above its limit over 7 days. Run again, it updates them and deletes those no longer in the settings. It only touches rules whose name starts with `suchaq: slow`. Alerts have the labels `source: suchaq` and `kind: step` or `kind: log_span`, for SigNoz's routing policies to match.

| Name | Default | Description |
| --- | --- | --- |
| `command` | none (sends the trace) | `signoz dashboard` or `signoz alerts` |
| `signoz_url` | none (required) | the address of SigNoz's own pages |
| `signoz_api_key` | none (required) | a SigNoz API key with the Editor or Admin role; use a secret |
| `service_name` | `woodpecker` | the traces' `service.name`, as in the trace step |
| `signoz_dashboard_title` | `Woodpecker CI` | the dashboard's title |
| `slow_steps` | none (required for alerts) | `limit_seconds`, and `limits` as a map of name to seconds |
| `log_span_waits` | none | a list of log spans that are waits, which no rule counts |

```yaml
steps:
  - name: alerts
    image: ghcr.io/novosapiens/suchaq
    settings:
      command: signoz alerts
      signoz_url: https://signoz.example
      signoz_api_key:
        from_secret: signoz_api_key
      slow_steps:
        limit_seconds: 300
        limits:
          build: 900
```

## Security

suchaq has no setting that runs commands or reads files from the workspace.
It never prints the token, the SigNoz key or header values.
To keep other images from reading the token, limit its secret to suchaq's image (`--image ghcr.io/novosapiens/suchaq`).
