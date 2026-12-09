package cli

import (
	"fmt"
	"strings"

	"github.com/spf13/cobra"

	"github.com/hepdevorg/hep-cli/internal/credentials"
	"github.com/hepdevorg/hep-cli/internal/exit"
	"github.com/hepdevorg/hep-cli/internal/gateway"
)

func keyCommand(env *Env) *cobra.Command {
	var (
		envName             string
		allowFile, keyStdin bool
	)

	group := &cobra.Command{
		Use:   "key",
		Short: "Manage local scoped workspace keys for Todo, Approvals and Publish",
		RunE:  func(cmd *cobra.Command, _ []string) error { return cmd.Help() },
	}
	group.PersistentFlags().StringVar(&envName, "env", gateway.DefaultEnv, "hepos environment: qa or prod")

	command := func(use, short string, run func(*cobra.Command, productKeyStore) error) *cobra.Command {
		return &cobra.Command{
			Use: use + " PRODUCT", Short: short,
			Args: func(cmd *cobra.Command, args []string) error {
				if len(args) != 1 {
					return exit.New(exit.Usage, "usage: "+cmd.CommandPath()+" todo|approvals|publish")
				}

				return nil
			},
			RunE: func(cmd *cobra.Command, args []string) error {
				key, err := newProductKeyStore(env, cmd, envName, args[0])
				if err != nil {
					return err
				}

				return run(cmd, key)
			},
		}
	}

	store := command("store", "Store a scoped workspace key from Accounts for one product",
		func(cmd *cobra.Command, key productKeyStore) error {
			return key.store(env, cmd, keyStdin, allowFile)
		})
	store.Flags().
		BoolVar(&keyStdin, "key-stdin", false, "Read the hep_ key from piped stdin instead of a no-echo prompt")
	store.Flags().BoolVar(&allowFile, "allow-file-storage", false,
		"Without an OS credential store, keep the key in a private mode-0600 file")
	group.AddCommand(store, command("remove", "Remove a locally stored key without revoking it in Accounts",
		func(cmd *cobra.Command, key productKeyStore) error { return key.remove(cmd) }))

	return group
}

type productKeyStore struct {
	profile gateway.Profile
	service *gateway.Service
	id      string
	name    string
}

func newProductKeyStore(env *Env, cmd *cobra.Command, envName, product string) (productKeyStore, error) {
	var name string

	switch product {
	case gateway.AudienceTodo:
		name = "Todo"
	case gateway.AudienceApprovals:
		name = "Approvals"
	case gateway.AudiencePublish:
		name = "Publish"
	default:
		return productKeyStore{}, exit.New(exit.Usage, "unknown product; choose todo, approvals or publish")
	}

	profile, err := lookupProfile(env, envName)
	if err != nil {
		return productKeyStore{}, err
	}

	service, err := newHepService(env, cmd, "", "")
	if err != nil {
		return productKeyStore{}, err
	}

	return productKeyStore{profile: profile, service: service, id: product, name: name}, nil
}

// envAPIKey is the scoped workspace key in variable; found is false when it
// is unset. A set variable is explicit: anything but a hep_ key, blank
// included, is refused unsent and never falls back to another credential.
func envAPIKey(env *Env, variable string, profile gateway.Profile) (key []byte, found bool, err error) {
	value, set := env.Source[variable]
	if !set {
		return nil, false, nil
	}

	value = strings.TrimSpace(value)

	if !gateway.ScopedKeyShape([]byte(value)) {
		return nil, false, exit.New(exit.Auth, variable+" is not a hep_ key (hep-v1- keys are retired); create "+
			"one in "+profile.KeysPage())
	}

	return []byte(value), true, nil
}

// storedAPIKey is the key `hep key store` stored for the product and
// environment. A key that may sit in an unreachable OS credential store is
// an error, never a reason to fall back to the human sign-in.
func storedAPIKey(service *gateway.Service, profile gateway.Profile, product string) ([]byte, bool, error) {
	key, found, err := service.LoadKey(product + "-" + profile.StoreName())

	switch {
	case err != nil || !found:
		return nil, false, err
	case !gateway.ScopedKeyShape(key):
		return nil, false, exit.New(exit.Auth, "the stored "+product+" key for --env "+profile.Name+" is not a "+
			"hep_ key; store a new one with `hep key store "+product+" --env "+profile.Name+"`")
	}

	return key, true, nil
}

// store reads one line of piped stdin or a no-echo prompt. The key is checked
// by shape only and never echoed.
func (a productKeyStore) store(env *Env, cmd *cobra.Command, keyStdin, allowFile bool) error {
	terminal := env.Terminal != nil && env.Terminal(env.Stdin)
	label := "hepos " + a.name

	var (
		key []byte
		err error
	)

	switch {
	case keyStdin && terminal:
		return exit.New(exit.Usage, "--key-stdin reads a piped key (hep key store "+a.id+" --env "+a.profile.Name+
			" --key-stdin < key.txt); in a terminal leave it out and paste the key at the no-echo prompt")
	case keyStdin:
		key, err = readKeyLine(env, label)
	case terminal && env.ReadSecret != nil:
		var body []byte
		if body, err = env.ReadSecret("Paste your " + label + " hep_ key from " + a.profile.KeysPage() +
			": "); err == nil {
			key, err = validKey(body, label)
		}
	default:
		return exit.New(exit.Blocked, "no terminal for the key prompt; pipe the key: hep key store "+a.id+
			" --env "+a.profile.Name+" --key-stdin < key.txt")
	}

	if err != nil {
		return err
	}

	location, err := a.service.SaveKey(a.id+"-"+a.profile.StoreName(), key, allowFile)
	if err != nil {
		return err
	}

	if location == credentials.InFile {
		fmt.Fprintf(cmd.ErrOrStderr(), "hep: the %s key is in a private mode-0600 file (no OS credential store).\n",
			a.name)
	}

	if jsonOutput(cmd) {
		return printJSON(cmd, struct {
			Env     string               `json:"env"`
			Product string               `json:"product"`
			Auth    string               `json:"auth"`
			Storage credentials.Location `json:"storage"`
		}{Env: a.profile.Name, Product: a.id, Auth: gateway.AuthKey, Storage: location})
	}

	fmt.Fprintf(cmd.OutOrStdout(), "Stored the %s key (%s); `hep %s` commands that take a key use it instead of "+
		"the hepos sign-in unless the key environment variable is set.\n", a.name, a.profile.Name, a.id)

	return nil
}

func (a productKeyStore) remove(cmd *cobra.Command) error {
	deleted, err := a.service.DeleteKey(a.id + "-" + a.profile.StoreName())
	if err != nil {
		return err
	}

	if jsonOutput(cmd) {
		return printJSON(cmd, struct {
			Env        string `json:"env"`
			Product    string `json:"product"`
			KeyDeleted bool   `json:"key_deleted"`
		}{Env: a.profile.Name, Product: a.id, KeyDeleted: deleted})
	}

	if deleted {
		fmt.Fprintf(cmd.OutOrStdout(), "Deleted the stored %s key (%s); it stays valid until you revoke it in %s.\n",
			a.name, a.profile.Name, a.profile.KeysPage())
	} else {
		fmt.Fprintf(cmd.OutOrStdout(), "No stored %s key (%s).\n", a.name, a.profile.Name)
	}

	return nil
}
