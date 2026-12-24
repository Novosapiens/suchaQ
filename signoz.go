package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"

	"github.com/Novosapiens/suchaq/internal/signoz"
)

// SigNozConfig is the settings of the signoz commands, after defaults.
type SigNozConfig struct {
	URL         string
	APIKey      string
	Title       string
	ServiceName string
	SlowSteps   string
	Waits       string
}

// runSigNoz runs one of the signoz commands. Unlike sending a trace, any
// failure is an error: loading is all the step is for.
func runSigNoz(ctx context.Context, command string, cfg SigNozConfig, hc *http.Client, out io.Writer) error {
	name := strings.Join(strings.Fields(command), " ")
	if name != "signoz dashboard" && name != "signoz alerts" {
		return fmt.Errorf("command %q is not one suchaq has: use \"signoz dashboard\" or \"signoz alerts\"", command)
	}
	if cfg.ServiceName == "" {
		return errors.New("service_name is empty")
	}
	client, err := signoz.New(cfg.URL, cfg.APIKey, hc)
	if err != nil {
		return err
	}

	if name == "signoz dashboard" {
		address, added, err := client.LoadDashboard(ctx, cfg.Title, cfg.ServiceName)
		if err != nil {
			return err
		}
		did := "updated"
		if added {
			did = "added"
		}
		_, err = fmt.Fprintf(out, "suchaq: %s SigNoz's dashboard %q: %s\n", did, cfg.Title, address)
		return err
	}

	slow, err := signoz.ParseSlowSteps(cfg.SlowSteps)
	if err != nil {
		return err
	}
	waits, err := signoz.ParseNames("log_span_waits", cfg.Waits)
	if err != nil {
		return err
	}
	done, err := client.LoadRules(ctx, signoz.Rules(slow, waits, cfg.ServiceName))
	if err != nil {
		return err
	}
	_, err = fmt.Fprintf(out, "suchaq: SigNoz's slow-step alert rules: %d added, %d updated, %d deleted\n", done.Added, done.Updated, done.Deleted)
	return err
}
