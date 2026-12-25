package cli

import (
	"context"
	"net/url"
	"strings"
	"time"

	"github.com/spf13/cobra"

	"github.com/hepdevorg/hep-cli/internal/gateway"
)

const usageSchema = "hep.usage/v1"

// usageReport is what `hep usage --json` prints. As in overviewReport, a field
// that was not read is absent.
type usageReport struct {
	Schema    string             `json:"schema"`
	Env       string             `json:"env"`
	CheckedAt time.Time          `json:"checked_at"`
	Workspace *overviewWorkspace `json:"workspace,omitempty"`
	State     string             `json:"state"`
	// AsOf is the Gateway's clock at its answer.
	AsOf   *time.Time    `json:"as_of,omitempty"`
	Limits []usageSource `json:"limits,omitzero"`
	// Activity is the last 365 UTC days.
	Activity *gateway.UsageActivity `json:"activity,omitempty"`
	URL      string                 `json:"url"`
	// noWorkspace is a sign-in without a workspace.
	noWorkspace bool
}

// usageSource is a gateway.LimitSource to show: who sets the limits, under a
// short name, and never whose account it is.
type usageSource struct {
	Provider string          `json:"provider"`
	Name     string          `json:"name"`
	Plan     string          `json:"plan,omitempty"`
	Status   string          `json:"status"`
	ReadAt   *time.Time      `json:"read_at,omitempty"`
	Limits   []gateway.Limit `json:"limits"`
}

// heposSource is the provider of the limits hepos itself sets.
const heposSource = "hepos"

// usageProviders are the short names of the providers the Gateway knows; a
// custom one has the name its owner gave it.
var usageProviders = map[string]string{
	"anthropic": "Claude", "openai": "ChatGPT", "openrouter": "OpenRouter", "huggingface": "Hugging Face",
	heposSource: "hepos",
}

// usageSources is sources to show, nil when there is nothing to tell from.
func usageSources(sources []gateway.LimitSource) []usageSource {
	if sources == nil {
		return nil
	}

	out := make([]usageSource, len(sources))

	for i := range sources {
		source := &sources[i]
		out[i] = usageSource{
			Provider: source.Provider, Name: usageProviders[source.Provider], Status: source.Status,
			ReadAt: source.ReadAt, Limits: source.Limits,
		}

		if out[i].Name == "" {
			out[i].Name = first(overviewText(source.Name), "Custom provider")
		}

		// A plan's name is a word or two: an address in it is the account's.
		if source.Account != nil && !strings.Contains(source.Account.Plan, "@") {
			out[i].Plan = overviewText(source.Account.Plan)
		}

		for j := range out[i].Limits {
			out[i].Limits[j].Name = overviewText(out[i].Limits[j].Name)
		}
	}

	return out
}

func usageCommand(env *Env) *cobra.Command {
	var envName string

	command := &cobra.Command{
		Use:   "usage",
		Short: "Show what is left on your limits and what you used in the last year",
		Long: "Show what is left on every limit that can stop your requests on hepos Gateway: your own " +
			"subscriptions and keys, and hepos's quotas, budgets and credits. Below it, your requests of the last " +
			"365 days. A provider's figures are from its last answer to a request of yours; hep and hepos do not ask " +
			"it. It changes nothing, never starts a sign-in and uses hep's sign-in (`hep login`) only.",
		Args: noArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			return runUsage(cmd.Context(), env, cmd, envName)
		},
	}
	command.Flags().StringVar(&envName, "env", gateway.DefaultEnv, "hepos environment: qa or prod")

	return command
}

func runUsage(ctx context.Context, env *Env, cmd *cobra.Command, envName string) error {
	profile, err := lookupProfile(env, cmd, envName)
	if err != nil {
		return err
	}

	service, err := newHepService(env, cmd, "", "")
	if err != nil {
		return err
	}

	run := &overviewRun{env: env, service: service, profile: profile, now: service.Now().UTC().Truncate(time.Second)}
	report := &usageReport{Schema: usageSchema, Env: profile.Name, CheckedAt: run.now, State: overviewUnavailable}

	return gatherSections(ctx, run, report, func(state string) { report.State = state }, func() error {
		query := url.Values{"section": {"usage"}}

		report.Workspace, report.noWorkspace = run.workspace()
		if report.Workspace != nil {
			query.Set("workspace", report.Workspace.ID)
		}

		report.URL = profile.Console + "/?" + query.Encode()

		return env.printUsage(cmd, report)
	}, run.usage)
}

func (o *overviewRun) usage(ctx context.Context) func(*usageReport) {
	read, err := overviewRead(ctx, o, gateway.AudienceGateway, func(token string) (gateway.MyUsage, error) {
		return o.service.MyUsage(ctx, o.profile, token)
	})

	return func(report *usageReport) {
		report.State = overviewState(err)
		if err == nil {
			report.AsOf, report.Limits, report.Activity = &read.AsOf, usageSources(read.Limits), read.Activity
		}
	}
}
