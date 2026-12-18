// Command suchaq is a Woodpecker CI plugin that sends each pipeline as one
// OpenTelemetry trace.
package main

import (
	"context"
	"os"

	plugin "codeberg.org/woodpecker-plugins/go-plugin"
	"github.com/urfave/cli/v3"
)

// version is set at build time with -ldflags "-X main.version=...".
var version = "dev"

func flags() []cli.Flag {
	return []cli.Flag{
		&cli.StringFlag{Name: "otlp-endpoint", Usage: "the collector's OTLP/HTTP address; /v1/traces is added",
			Sources: cli.EnvVars("PLUGIN_OTLP_ENDPOINT", "OTEL_EXPORTER_OTLP_ENDPOINT")},
		&cli.StringFlag{Name: "otlp-traces-endpoint", Usage: "the collector's full traces URL, used as given",
			Sources: cli.EnvVars("OTEL_EXPORTER_OTLP_TRACES_ENDPOINT")},
		&cli.StringFlag{Name: "otlp-headers", Usage: "headers for the collector, k=v,k=v",
			Sources: cli.EnvVars("PLUGIN_OTLP_HEADERS", "OTEL_EXPORTER_OTLP_TRACES_HEADERS", "OTEL_EXPORTER_OTLP_HEADERS")},
		&cli.StringFlag{Name: "otlp-protocol", Usage: "http/protobuf or http/json", Value: "http/protobuf",
			Sources: cli.EnvVars("PLUGIN_OTLP_PROTOCOL", "OTEL_EXPORTER_OTLP_TRACES_PROTOCOL", "OTEL_EXPORTER_OTLP_PROTOCOL")},
		&cli.StringFlag{Name: "service-name", Usage: "the traces' service.name", Value: "woodpecker",
			Sources: cli.EnvVars("PLUGIN_SERVICE_NAME", "OTEL_SERVICE_NAME")},
		&cli.StringFlag{Name: "woodpecker-server", Usage: "Woodpecker's API address",
			Sources: cli.EnvVars("PLUGIN_WOODPECKER_SERVER", "CI_SYSTEM_URL")},
		&cli.StringFlag{Name: "woodpecker-token", Usage: "a Woodpecker API token that can read the repo's pipelines",
			Sources: cli.EnvVars("PLUGIN_WOODPECKER_TOKEN")},
		&cli.StringFlag{Name: "trace-link", Usage: "a page to print for the trace, with {trace_id} in it",
			Sources: cli.EnvVars("PLUGIN_TRACE_LINK")},
		&cli.StringFlag{Name: "log-spans", Usage: "spans read from step logs, a list of {name, start, end}",
			Sources: cli.EnvVars("PLUGIN_LOG_SPANS")},
		&cli.IntFlag{Name: "send-seconds", Usage: "the most seconds one send waits", Value: 10,
			Sources: cli.EnvVars("PLUGIN_SEND_SECONDS")},
	}
}

func main() {
	var p *plugin.Plugin
	p = plugin.New(plugin.Options{
		Name:            "suchaq",
		Description:     "Send each Woodpecker pipeline as one OpenTelemetry trace",
		Version:         version,
		Flags:           flags(),
		EnableHTTPProxy: true,
		Execute: func(ctx context.Context) error {
			c := p.App
			cfg := Config{
				Endpoint:       c.String("otlp-endpoint"),
				TracesEndpoint: c.String("otlp-traces-endpoint"),
				Headers:        c.String("otlp-headers"),
				Protocol:       c.String("otlp-protocol"),
				ServiceName:    c.String("service-name"),
				Server:         c.String("woodpecker-server"),
				Token:          c.String("woodpecker-token"),
				TraceLink:      c.String("trace-link"),
				LogSpans:       c.String("log-spans"),
				SendSeconds:    int(c.Int("send-seconds")),
			}
			return run(ctx, cfg, envFromOS(), p.HTTPClient(), os.Stdout)
		},
	})
	p.App.Commands = append(p.App.Commands, &cli.Command{
		Name:  "traceparent",
		Usage: "print the TRACEPARENT for this workflow's span (or, with --step, this step's)",
		Flags: []cli.Flag{&cli.BoolFlag{Name: "step", Usage: "use this step's span, not its workflow's"}},
		Action: func(_ context.Context, c *cli.Command) error {
			return traceparent(envFromOS(), c.Bool("step"), os.Stdout)
		},
	})
	p.Run()
}
