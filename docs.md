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

## Security

suchaq has no setting that runs commands or reads files from the workspace.
It never prints the token or header values.
To keep other images from reading the token, limit its secret to suchaq's image (`--image ghcr.io/novosapiens/suchaq`).
