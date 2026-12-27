package cli

import (
	"fmt"
	"maps"
	"net/url"
	"slices"
	"strings"

	"github.com/spf13/cobra"

	hepa "github.com/hepdevorg/hep-cli/pkg/approvals"

	"github.com/hepdevorg/hep-cli/internal/exit"
	"github.com/hepdevorg/hep-cli/internal/gateway"
)

// extrasFlags are --metadata and --webhook, for propose and update.
type extrasFlags struct {
	metadata []string
	webhook  string
}

func (f *extrasFlags) register(cmd *cobra.Command) {
	cmd.Flags().StringArrayVar(&f.metadata, "metadata", nil,
		"Attach your own reference as KEY=VALUE; repeat it per key (KEY= removes one; no secrets)")
	cmd.Flags().StringVar(&f.webhook, "webhook", "",
		"Call this public https URL when the proposal is approved or rejected or changes are requested (empty removes it)")
}

// parse answers what the flags change; what was not given stays.
func (f *extrasFlags) parse(cmd *cobra.Command) (hepa.Extras, error) {
	var out hepa.Extras

	for _, pair := range f.metadata {
		key, value, ok := strings.Cut(pair, "=")
		if !ok || key == "" {
			return out, exit.New(exit.Usage, "--metadata is KEY=VALUE")
		}

		if _, twice := out.Metadata[key]; twice {
			return out, exit.New(exit.Usage, "--metadata names each key once")
		}

		if out.Metadata == nil {
			out.Metadata = make(map[string]string, len(f.metadata))
		}

		out.Metadata[key] = value
	}

	if cmd.Flags().Changed("webhook") {
		if u, err := url.Parse(f.webhook); f.webhook != "" && (err != nil || u.Scheme != "https" || u.Host == "") {
			return out, exit.New(exit.Usage, "--webhook is a public https URL")
		}

		out.WebhookURL = &f.webhook
	}

	return out, nil
}

func approvalsUpdateCommand(env *Env, envName *string) *cobra.Command {
	var flags extrasFlags

	command := &cobra.Command{
		Use:   "update ID [--metadata KEY=VALUE]... [--webhook URL]",
		Short: "Change an open proposal's metadata or webhook without a new revision",
		Long: "Change what is attached to an open proposal. It needs no new capture, and an approval stands. " +
			"Metadata is your own references, such as a build or a ticket; everyone who can read the proposal " +
			"reads it. The webhook is called when the proposal is approved or rejected and when changes are requested; " +
			"`hep approvals status` shows how the last call went.",
		Example: "  hep approvals update checkout --metadata build=812 --webhook https://ci.example.com/hooks/hep\n" +
			"  hep approvals update checkout --metadata build= --webhook ''",
		Args: proposalArg,
		RunE: func(cmd *cobra.Command, args []string) error {
			extras, err := flags.parse(cmd)
			if err != nil {
				return err
			}

			if len(extras.Metadata) == 0 && extras.WebhookURL == nil {
				return exit.New(exit.Usage, "pass --metadata or --webhook")
			}

			run, err := newApprovalsRun(env, cmd, *envName)
			if err != nil {
				return err
			}

			attached, err := run.client.Update(cmd.Context(), args[0], extras)
			if err != nil {
				return apiError(err)
			}

			if jsonOutput(cmd) {
				return printJSON(cmd, attached)
			}

			var text strings.Builder

			fmt.Fprintf(&text, "Updated %s\n", args[0])
			writeAttached(&text, attached.Metadata, attached.Webhook)

			_, err = fmt.Fprint(run.out(), text.String())

			return err
		},
	}

	flags.register(command)

	return command
}

// writeAttached writes a proposal's metadata and webhook.
func writeAttached(text *strings.Builder, metadata map[string]string, webhook *hepa.Webhook) {
	for _, key := range slices.Sorted(maps.Keys(metadata)) {
		fmt.Fprintf(text, "Metadata: %s=%s\n", gateway.Clean(key, 64), gateway.Clean(metadata[key], maxText))
	}

	if webhook == nil {
		return
	}

	fmt.Fprintf(text, "Webhook: %s", gateway.Clean(webhook.Origin, maxText))

	if last := webhook.LastCall; last != nil {
		fmt.Fprintf(text, " (%s: %s, %d attempt(s)", gateway.Clean(last.Event, 64), gateway.Clean(last.State, 64),
			last.Attempts)

		if last.Status != 0 {
			fmt.Fprintf(text, ", HTTP %d", last.Status)
		}

		text.WriteString(")")
	}

	text.WriteString("\n")
}
