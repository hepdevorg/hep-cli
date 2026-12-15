package cli

import (
	"context"
	"errors"
	"fmt"
	"io"
	"strconv"
	"strings"

	"github.com/spf13/cobra"

	"github.com/hepdevorg/hep-cli/internal/exit"
	"github.com/hepdevorg/hep-cli/internal/gateway"
)

// product is one hepos product `hep install` sets up in coding harnesses.
type product struct {
	// install sets the product up with the shared install flags.
	install func(ctx context.Context, env *Env, cmd *cobra.Command, flags installFlags) error
	// status reports what is installed for the environment: report is the
	// product's JSON status, print shows it as text.
	status func(ctx context.Context, env *Env, cmd *cobra.Command, envName string) (report any, show func(), err error)
	// installCommand and uninstallCommand are `hep install <id>` and
	// `hep uninstall <id>`.
	installCommand   func(env *Env) *cobra.Command
	uninstallCommand func(env *Env) *cobra.Command
	// cannotPick, when set, reports that the product would skip this run
	// for want of picks, so --key-stdin reads no key line for it.
	cannotPick      func(env *Env, flags installFlags) bool
	id, name, about string
}

// products lists what `hep install` offers, in picker order.
func products() []product {
	return []product{{
		id:      "gateway",
		name:    "hepos Gateway",
		about:   "models in every harness (subscriptions, credits)",
		install: runInstall,
		status: func(ctx context.Context, env *Env, cmd *cobra.Command, envName string) (any, func(), error) {
			run, err := newGatewayRun(env, cmd, envName)
			if err != nil {
				return nil, nil, err
			}

			report, err := run.collectStatus(ctx)
			if err != nil {
				return nil, nil, err
			}

			return report, func() { run.printStatus(report) }, nil
		},
		installCommand:   gatewayInstallCommand,
		uninstallCommand: gatewayUninstallCommand,
	}, hepm.product(), registryProduct()}
}

func productIDs() string {
	ids := make([]string, 0, len(products()))
	for _, p := range products() {
		ids = append(ids, p.id)
	}

	return strings.Join(ids, ", ")
}

// ---------------------------------------------------------------- install

func installCommand(env *Env) *cobra.Command {
	var flags installFlags

	command := &cobra.Command{
		Use:   "install",
		Short: "Set up hepos products in your coding harnesses",
		Long: "Without a product, asks which hepos products to set up (in a terminal; --yes sets up every one), " +
			"installs each into the harnesses you pick, and shows what is installed. `hep install <product>` " +
			"sets up one product with that product's flags. Products: " + productIDs() + ".",
		PersistentPreRunE: func(cmd *cobra.Command, _ []string) error {
			return refuseOverrides(env, cmd, "hep install writes harness configuration that runs hep later without "+
				"this environment, with the compiled --env hosts")
		},
		RunE: func(cmd *cobra.Command, _ []string) error {
			if err := runInstallProducts(cmd.Context(), env, cmd, flags); err != nil {
				return err
			}

			if !flags.dryRun && !flags.yes {
				offerBrain(env, cmd, flags.envName)
			}

			return nil
		},
	}

	addInstallFlags(command, &flags)

	for _, p := range products() {
		child := p.installCommand(env)
		child.Use = p.id
		child.Short = "Set up " + p.name + ": " + p.about
		command.AddCommand(child)
	}

	return command
}

func runInstallProducts(ctx context.Context, env *Env, cmd *cobra.Command, flags installFlags) error {
	// One document per run: a picked or declined product could print none.
	if jsonOutput(cmd) {
		return exit.New(
			exit.Usage,
			"--json prints one product's result; name the product (hep install <product> --json)",
		)
	}

	// Refuse bad flags before asking anything.
	if err := flags.check(); err != nil {
		return err
	}

	if err := flags.checkKeyStdin(env); err != nil {
		return err
	}

	if _, err := lookupProfile(env, cmd, flags.envName); err != nil {
		return err
	}

	all := products()

	var chosen []product

	switch {
	case flags.yes:
		chosen = all
	case env.Terminal != nil && env.Terminal(env.Stdin):
		picked, err := pickProducts(env, cmd.ErrOrStderr(), all)
		if err != nil {
			return err
		}

		chosen = picked
	default:
		return exit.New(exit.Usage, "name a product (hep install "+strings.ReplaceAll(productIDs(), ", ", "|")+
			"), use --yes for every product, or run in a terminal to pick them")
	}

	// With --key-stdin every product's key line is read and checked before
	// any product runs, so a product that fails early can never leave its
	// line for the next one to store. A product that will skip for want of
	// picks has no line.
	keys := make([][]byte, len(chosen))

	if flags.keyStdin {
		for i, p := range chosen {
			if p.cannotPick != nil && p.cannotPick(env, flags) {
				continue
			}

			key, err := readKeyLine(env, p.name)
			if err != nil {
				return err
			}

			keys[i] = key
		}
	}

	var (
		errs      []error
		installed []product
	)

	for i, p := range chosen {
		if len(chosen) > 1 {
			fmt.Fprintf(cmd.ErrOrStderr(), "\n== %s\n", p.name)
		}

		own := flags
		own.key = keys[i]

		err := p.install(ctx, env, cmd, own)

		switch {
		case err == nil:
			installed = append(installed, p)
		case exit.CodeOf(err) == exit.OK:
			// A declined product leaves the others to go on.
			fmt.Fprintln(cmd.ErrOrStderr(), "hep: "+p.name+": "+err.Error())
		default:
			errs = append(errs, fmt.Errorf("%s: %w", p.name, err))
		}
	}

	if err := errors.Join(errs...); err != nil {
		// Usage promises nothing changed, which is untrue once another
		// product was installed.
		if len(installed) > 0 && exit.CodeOf(err) == exit.Usage {
			return exit.With(exit.Failure, err)
		}

		return err
	}

	// Only what was installed, and nothing for a dry run.
	if flags.dryRun || len(installed) == 0 {
		return nil
	}

	fmt.Fprintln(cmd.OutOrStdout(), "\nInstalled:")

	return showStatus(ctx, env, cmd, flags.envName, installed)
}

// showStatus prints the status of list: text, or with --json one document
// keyed by product ID.
func showStatus(ctx context.Context, env *Env, cmd *cobra.Command, envName string, list []product) error {
	var errs []error

	reports := make(map[string]any, len(list))

	for _, p := range list {
		report, show, err := p.status(ctx, env, cmd, envName)
		if err != nil {
			errs = append(errs, fmt.Errorf("%s: %w", p.name, err))

			continue
		}

		reports[p.id] = report

		if !jsonOutput(cmd) {
			show()
		}
	}

	if err := errors.Join(errs...); err != nil {
		return err
	}

	if jsonOutput(cmd) {
		return printJSON(cmd, reports)
	}

	return nil
}

// pickProducts is the interactive product multi-select; every product starts
// ticked.
func pickProducts(env *Env, w io.Writer, all []product) ([]product, error) {
	ticked := make([]bool, len(all))
	for i := range ticked {
		ticked[i] = true
	}

	for {
		fmt.Fprintln(w, "Set up these hepos products:")

		for i, p := range all {
			box := "[ ]"
			if ticked[i] {
				box = "[x]"
			}

			fmt.Fprintf(w, "  %d. %s %s: %s\n", i+1, box, p.name, p.about)
		}

		fmt.Fprint(w, "Type numbers to toggle (e.g. \"2 4\"), Enter to continue, q to cancel: ")

		line, err := env.readLine()
		if err != nil && !errors.Is(err, io.EOF) {
			return nil, err
		}

		answer := strings.TrimSpace(line)

		switch {
		case answer == "q" || (answer == "" && errors.Is(err, io.EOF) && line == ""):
			return nil, exit.New(exit.Usage, "cancelled; nothing was changed")
		case answer == "":
			var chosen []product

			for i, p := range all {
				if ticked[i] {
					chosen = append(chosen, p)
				}
			}

			if len(chosen) > 0 {
				return chosen, nil
			}

			fmt.Fprintln(w, "Tick at least one product, or q to cancel.")

			continue
		}

		for field := range strings.FieldsSeq(strings.ReplaceAll(answer, ",", " ")) {
			n, convErr := strconv.Atoi(field)
			if convErr != nil || n < 1 || n > len(all) {
				fmt.Fprintln(w, "Numbers between 1 and", len(all), "only.")

				continue
			}

			ticked[n-1] = !ticked[n-1]
		}
	}
}

// ---------------------------------------------------------------- uninstall

func uninstallCommand(env *Env) *cobra.Command {
	command := &cobra.Command{
		Use:   "uninstall",
		Short: "Remove a hepos product from your coding harnesses",
		Long:  "Products: " + productIDs() + ".",
		PersistentPreRunE: func(cmd *cobra.Command, _ []string) error {
			return refuseOverrides(env, cmd, "hep uninstall changes what hep installed for the compiled --env hosts, "+
				"and --logout signs out sign-ins made for them")
		},
		RunE: func(cmd *cobra.Command, _ []string) error { return cmd.Help() },
	}

	for _, p := range products() {
		child := p.uninstallCommand(env)
		child.Use = p.id
		child.Short = "Remove " + p.name + " and restore what was there before"
		command.AddCommand(child)
	}

	return command
}

// ---------------------------------------------------------------- status

func statusCommand(env *Env) *cobra.Command {
	var envName string

	command := &cobra.Command{
		Use:   "status",
		Short: "Show every hepos product hep installed, per harness",
		RunE: func(cmd *cobra.Command, _ []string) error {
			return showStatus(cmd.Context(), env, cmd, envName, products())
		},
	}

	command.Flags().StringVar(&envName, "env", gateway.DefaultEnv, "hepos environment: qa or prod")

	return command
}
