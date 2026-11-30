package cli

import (
	"context"
	"errors"
	"fmt"
	"io"
	"iter"
	"net/http"
	"net/mail"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/hepdevorg/hepf/pkg/client"
	"github.com/spf13/cobra"

	"github.com/hepdevorg/hep-cli/internal/exit"
	"github.com/hepdevorg/hep-cli/internal/gateway"
)

// publishKeyVariable holds a scoped workspace key (hep_, accounts ADR 0015)
// that replaces Publish's sign-in, for scripts and agents.
const publishKeyVariable = "HEP_PUBLISH_API_KEY"

// PublishHooks overrides hepos Publish's compiled-in endpoints, transport and
// device clock in tests.
type PublishHooks struct {
	APIURL string
	Issuer string
	HTTP   *http.Client
	Now    func() time.Time
	// Sleep replaces the wait between device sign-in polls.
	Sleep func(context.Context, time.Duration) error
}

func publishProfile(env *Env, envName string) (gateway.Profile, error) {
	profile, err := gateway.LookupProfile(envName)
	if err != nil {
		return gateway.Profile{}, exit.With(exit.Usage, err)
	}

	if hooks := env.Publish; hooks != nil {
		if hooks.APIURL != "" {
			profile.PublishAPI = hooks.APIURL
		}

		if hooks.Issuer != "" {
			profile.Issuer = hooks.Issuer
		}
	}

	return profile.ForPublish(), nil
}

func publishSessionService(env *Env, cmd *cobra.Command) (*gateway.Service, error) {
	if hooks := env.Publish; hooks != nil {
		return productSessionService(env, cmd, hooks.HTTP, hooks.Now, hooks.Sleep)
	}

	return productSessionService(env, cmd, nil, nil, nil)
}

func publishCommand(env *Env) *cobra.Command {
	var envName string

	group := &cobra.Command{
		Use:   "publish",
		Short: "Publish pages and documents with hepos Publish",
		Long: "Publish a folder, or one .html or .md file, as a Document at its own address ({base}/{slug}/, " +
			"qa.hepvw.com on QA), and list, read, restore and unpublish the workspace's Documents. A new Document " +
			"needs --access: public (anyone with the address), workspace (every Member) or restricted (the Members " +
			"named with --viewer EMAIL, the Creator and the workspace's owners and admins). An agent asks its " +
			"person which Access to use before the first push. Later the Creator, a workspace owner or admin, or " +
			"an automation key with publish.write changes it with `hep publish access SLUG`. Run `hep login " +
			"--product publish` (device sign-in), store a scoped workspace key (hep_, from Accounts → Workspace → " +
			"API keys) with `hep login --product publish --auth key`, or set " + publishKeyVariable + " to one; the " +
			"variable wins over a stored key, which wins over the sign-in. Every command but get takes --json.\n\n" +
			"First push:  hep publish push q3-report ./site --access workspace\n\n" + publishExitCodes,
		Args: func(_ *cobra.Command, args []string) error {
			if len(args) != 0 {
				return exit.New(exit.Usage, "unknown Publish command; run `hep publish --help`")
			}

			return nil
		},
		RunE: func(cmd *cobra.Command, _ []string) error { return cmd.Help() },
	}
	group.PersistentFlags().StringVar(&envName, "env", gateway.DefaultEnv, "hepos environment (prod or qa)")

	p := publishCommands{env: env, envName: &envName}
	group.AddCommand(
		p.push(), p.access(), p.ls(), p.history(), p.get(), p.fetch(), p.restore(), p.unpublish(), p.search(),
		p.open(),
	)

	return group
}

type publishCommands struct {
	env     *Env
	envName *string
}

// publishRun is one `hep publish` command's API client.
type publishRun struct {
	env *Env
	cmd *cobra.Command
	api *client.Client
	// keys is where a person makes a new key when the command sends one;
	// empty for Publish's sign-in.
	keys string
	// login is the command that signs Publish in again.
	login string
	// envName is the hepos environment, which suggested commands keep.
	envName string
}

// command builds a Publish subcommand: argument count checks, the client and
// the error mapping live here.
func (p publishCommands) command(
	use, short string, minArgs, maxArgs int, run func(context.Context, *publishRun, []string) error,
) *cobra.Command {
	return &cobra.Command{
		Use:   use,
		Short: short,
		Args: func(cmd *cobra.Command, args []string) error {
			if len(args) < minArgs || len(args) > maxArgs {
				_, operands, _ := strings.Cut(use, " ")

				return exit.New(exit.Usage, strings.TrimSpace("usage: "+cmd.CommandPath()+" "+operands))
			}

			return nil
		},
		RunE: func(cmd *cobra.Command, args []string) error {
			r, err := newPublishRun(p.env, cmd, *p.envName)
			if err != nil {
				return err
			}

			return publishError(run(cmd.Context(), r, args), r)
		},
	}
}

func newPublishRun(env *Env, cmd *cobra.Command, envName string) (*publishRun, error) {
	profile, err := publishProfile(env, envName)
	if err != nil {
		return nil, err
	}

	// A push streams a bundle of up to 25 MiB.
	httpClient := &http.Client{Timeout: 5 * time.Minute}
	if env.Publish != nil && env.Publish.HTTP != nil {
		*httpClient = *env.Publish.HTTP
	}

	httpClient.CheckRedirect = func(*http.Request, []*http.Request) error {
		return errors.New("redirects are not allowed for Publish requests")
	}

	credential, key, err := publishCredential(env, cmd, profile)
	if err != nil {
		return nil, err
	}

	r := &publishRun{
		env: env, cmd: cmd, login: "hep login --product publish --env " + profile.Name, envName: profile.Name,
		api: client.New(profile.PublishAPI, credential, client.WithHTTPClient(httpClient)),
	}
	if key {
		r.keys = profile.KeysPage()
	}

	return r, nil
}

// publishCredential is the key in HEP_PUBLISH_API_KEY, else the key `hep
// login --product publish --auth key` stored (key is true for both), else
// hepf-api access tokens of Publish's own sign-in, every one from the sign-in
// the first came from.
func publishCredential(env *Env, cmd *cobra.Command, profile gateway.Profile) (
	option client.Option, key bool, err error,
) {
	apiKey, found, err := envAPIKey(env, publishKeyVariable, profile)
	if err != nil {
		return nil, false, err
	}

	if found {
		return client.WithAPIKey(string(apiKey)), true, nil
	}

	service, err := publishSessionService(env, cmd)
	if err != nil {
		return nil, false, err
	}

	if apiKey, found, err = storedAPIKey(service, profile, gateway.AudiencePublish); err != nil {
		return nil, false, err
	}

	if found {
		return client.WithAPIKey(string(apiKey)), true, nil
	}

	var signIn string

	return client.WithToken(func(ctx context.Context) (string, error) {
		minted, err := service.Mint(ctx, profile, gateway.AudiencePublish, signIn, "")
		if errors.Is(err, gateway.ErrSignInChanged) {
			return "", fmt.Errorf("the Publish sign-in changed; rerun the command: %w", err)
		}

		if err != nil {
			return "", err
		}

		signIn = minted.Session.ID

		return minted.Access.Token, nil
	}), false, nil
}

// print writes value as JSON with --json, else as text.
func (r *publishRun) print(value any, text func(io.Writer)) error {
	if jsonOutput(r.cmd) {
		return printJSON(r.cmd, value)
	}

	text(r.cmd.OutOrStdout())

	return nil
}

// revision resolves SLUG or SLUG@N to the slug and a Revision number: the
// Current Revision without @N.
func (r *publishRun) revision(ctx context.Context, ref string) (string, int, error) {
	slug, number, pinned := strings.Cut(ref, "@")
	if !pinned {
		return r.current(ctx, slug)
	}

	n, err := strconv.Atoi(number)
	if err != nil || n < 1 {
		return "", 0, exit.New(exit.Usage, "a revision is a number from 1: SLUG@N")
	}

	return slug, n, nil
}

// current is the slug and its Document's Current Revision.
func (r *publishRun) current(ctx context.Context, slug string) (string, int, error) {
	entry, err := r.api.Document(ctx, slug)
	if err != nil {
		return "", 0, err
	}

	return slug, entry.Document.CurrentRevision, nil
}

// inheritMetadata fills the title, description and tags the command line
// left out from the Document's Current Revision, since every revision
// carries its own; a new Document's title is its slug.
func (r *publishRun) inheritMetadata(ctx context.Context, slug string, meta *client.Metadata) error {
	flags := r.cmd.Flags()
	if flags.Changed("title") && flags.Changed("description") && flags.Changed("tag") {
		return nil
	}

	current, err := r.api.Document(ctx, slug)
	if problem, ok := errors.AsType[*client.Problem](err); ok && problem.Status == http.StatusNotFound {
		current, err = client.Entry{Revision: client.Revision{Title: slug}}, nil
	}

	if err != nil {
		return err
	}

	if !flags.Changed("title") {
		meta.Title = current.Revision.Title
	}

	if !flags.Changed("description") {
		meta.Description = current.Revision.Description
	}

	if !flags.Changed("tag") {
		meta.Tags = current.Revision.Tags
	}

	return nil
}

func (p publishCommands) push() *cobra.Command {
	var (
		meta     client.Metadata
		expected int
	)

	cmd := p.command("push SLUG PATH", "Publish a folder, or one .html or .md file, as the next revision of SLUG",
		2, 2, func(ctx context.Context, r *publishRun, args []string) error {
			slug, path := args[0], args[1]

			info, err := os.Stat(path)
			if err != nil {
				return exit.New(exit.Usage, "the path to publish cannot be read")
			}

			source := client.PublishSource{Dir: path}
			if !info.IsDir() {
				if ext := strings.ToLower(filepath.Ext(path)); ext != ".html" && ext != ".md" {
					return exit.New(
						exit.Usage,
						"a single file must be .html or .md; publish a folder for anything else",
					)
				}

				source = client.PublishSource{File: path}
			}

			if err = r.inheritMetadata(ctx, slug, &meta); err != nil {
				return err
			}

			if r.cmd.Flags().Changed("expected-revision") {
				meta.ExpectedRevision = &expected
			}

			entry, err := r.api.Publish(ctx, slug, source, meta)
			if err != nil {
				return err
			}

			return r.print(entry, func(w io.Writer) {
				fmt.Fprintf(w, "Published %s revision %d: %s\nRevision %d stays at %s\n",
					terminalText(entry.Document.Slug), entry.Revision.Number, terminalText(documentURL(entry.Revision)),
					entry.Revision.Number, terminalText(entry.Revision.URL))
			})
		})
	flags := cmd.Flags()
	flags.StringVar(&meta.Title, "title", "", "Title (default: the current revision's, else the slug)")
	flags.StringVar(&meta.Description, "description", "", "Description (default: the current revision's)")
	flags.StringSliceVar(&meta.Tags, "tag", nil,
		"Tag, repeated or comma-separated (default: the current revision's tags)")
	flags.IntVar(&expected, "expected-revision", 0,
		"Publish only if the current revision is N; 0 only creates a new Document")
	flags.StringVar(&meta.Access, "access", "", "Who may read a new Document, required for one and refused for "+
		"an existing one: public, workspace or restricted; ask your person which. Later the Creator, a workspace "+
		"owner or admin, or an automation key with publish.write changes it with `hep publish access`")
	flags.StringSliceVar(&meta.Viewers, "viewer", nil,
		"Viewer email for --access restricted, a Member of the workspace; repeated or comma-separated")

	cmd.Long = "Publish a folder, or one .html or .md file, as the next revision of SLUG. A new Document needs " +
		"--access (public, workspace, or restricted with --viewer EMAIL); an agent asks its person which before " +
		"the first push. An existing Document takes no --access; change it with `hep publish access`.\n\n" +
		"First push:  hep publish push q3-report ./site --access workspace\n" +
		"Restricted:  hep publish push notes ./notes.md --access restricted --viewer ann@example.com\n" +
		"Next push:   hep publish push q3-report ./site\n\n" + publishExitCodes

	cmd.PreRunE = func(cmd *cobra.Command, _ []string) error {
		if expected < 0 {
			return exit.New(exit.Usage, "--expected-revision must be 0 or more")
		}

		return checkAccessFlags(cmd, meta.Access, meta.Viewers)
	}

	return cmd
}

// publishExitCodes is the exit code list of the commands that set Access.
const publishExitCodes = "Exit codes: 2 invalid input, a new Document without --access (access_required), " +
	"--access on an existing one (access_on_existing_document), an invalid Access (access_invalid) or a Viewer " +
	"who is not a Member (viewer_not_member); 3 not found; 4 a revision conflict or a slug another workspace " +
	"owns; 5 sign-in or key refused, or an Access change by someone who is not the Creator, a workspace owner " +
	"or admin, or an automation key with publish.write (access_change_forbidden); 6 Publish off, being set " +
	"up, or the Document taken down."

// checkAccessFlags refuses, before any request, an --access that is not
// public, workspace or restricted, --viewer without --access restricted,
// restricted without a Viewer and a Viewer that is not a plain email. The
// values are never echoed.
func checkAccessFlags(cmd *cobra.Command, access string, viewers []string) error {
	flags := cmd.Flags()
	viewerGiven := flags.Changed("viewer")

	switch {
	case !flags.Changed("access") && !viewerGiven:
		return nil
	case access != client.AccessPublic && access != client.AccessWorkspace && access != client.AccessRestricted:
		if !flags.Changed("access") {
			return exit.New(exit.Usage, "--viewer names the Viewers of --access restricted only")
		}

		return exit.New(exit.Usage, "--access must be public, workspace or restricted")
	case access != client.AccessRestricted && viewerGiven:
		return exit.New(exit.Usage, "--viewer names the Viewers of --access restricted only")
	case access == client.AccessRestricted && len(viewers) == 0:
		return exit.New(exit.Usage, "--access restricted needs at least one --viewer EMAIL")
	}

	for _, viewer := range viewers {
		if address, err := mail.ParseAddress(viewer); err != nil || address.Name != "" || address.Address != viewer {
			return exit.New(exit.Usage, "each --viewer must be a plain email address, such as ann@example.com")
		}
	}

	return nil
}

func (p publishCommands) access() *cobra.Command {
	var set client.SetAccess

	cmd := p.command("access SLUG", "Show who may read a Document, or replace it with --access and --viewer", 1, 1,
		func(ctx context.Context, r *publishRun, args []string) error {
			var (
				view client.DocumentAccess
				err  error
			)

			if r.cmd.Flags().Changed("access") {
				view, err = r.api.SetDocumentAccess(ctx, args[0], set)
			} else {
				view, err = r.api.DocumentAccess(ctx, args[0])
			}

			if err != nil {
				return err
			}

			return r.print(view, func(w io.Writer) {
				viewers := make([]string, 0, len(view.Viewers))
				for _, viewer := range view.Viewers {
					viewers = append(viewers, personText(viewer))
				}

				if len(viewers) == 0 {
					viewers = append(viewers, "none")
				}

				creator := "none"
				if view.Creator != nil {
					creator = personText(*view.Creator)
				}

				by := view.ChangedBy

				actor := personText(client.Person{UserID: by.UserID, Email: by.Email, Name: by.Name})
				if by.Kind == "key" {
					actor = "key " + terminalText(by.KeyID) + " (" + terminalText(by.KeyKind) + ")"
				}

				fmt.Fprintf(w, "Access: %s\nViewers: %s\nCreator: %s\nChanged: %s by %s\n", terminalText(view.Access),
					strings.Join(viewers, ", "), creator, view.ChangedAt.UTC().Format("2006-01-02 15:04 UTC"), actor)
			})
		})
	cmd.Flags().StringVar(&set.Access, "access", "", "Replace the Access: public, workspace or restricted; the "+
		"Creator, a workspace owner or admin, or an automation key with publish.write may")
	cmd.Flags().StringSliceVar(&set.Viewers, "viewer", nil,
		"Viewer email for --access restricted, replacing the whole list; repeated or comma-separated")
	cmd.Long = "Without flags, print the Document's Access, its Viewers, its Creator and the last change. With " +
		"--access, replace the Access and, for restricted, the whole Viewer list with the --viewer emails, each a " +
		"Member of the workspace. A public Document is read by anyone with its address, a workspace one by every " +
		"Member, and a restricted one by its Viewers, its Creator and the workspace's owners and admins. The " +
		"Creator, a workspace owner or admin, or an automation key with publish.write may change it.\n\n" +
		"Show:        hep publish access q3-report\n" +
		"Workspace:   hep publish access q3-report --access workspace\n" +
		"Restricted:  hep publish access q3-report --access restricted --viewer ann@example.com\n\n" +
		publishExitCodes
	cmd.PreRunE = func(cmd *cobra.Command, _ []string) error { return checkAccessFlags(cmd, set.Access, set.Viewers) }

	return cmd
}

// personText is "Name <email>", the email or the name alone when the other
// is missing, or the user ID when the person's profile is gone.
func personText(person client.Person) string {
	switch {
	case person.Name != "" && person.Email != "":
		return terminalText(person.Name) + " <" + terminalText(person.Email) + ">"
	case person.Email != "":
		return terminalText(person.Email)
	case person.Name != "":
		return terminalText(person.Name)
	default:
		return terminalText(person.UserID)
	}
}

func (p publishCommands) ls() *cobra.Command {
	var options client.ListOptions

	cmd := p.command("ls", "List the workspace's Documents", 0, 0,
		func(ctx context.Context, r *publishRun, _ []string) error {
			entries, err := collect(r.api.Documents(ctx, options))
			if err != nil {
				return err
			}

			return r.print(entries, func(w io.Writer) {
				if len(entries) == 0 {
					fmt.Fprintln(w, "No Documents.")
				}

				for _, e := range entries {
					fmt.Fprintf(w, "%s  r%d  %s  %s  %s\n", terminalText(e.Document.Slug), e.Document.CurrentRevision,
						terminalText(e.Document.State), terminalText(e.Document.Access), terminalText(e.Document.URL))
				}
			})
		})
	cmd.Flags().StringVar(&options.State, "state", "", "published (default), unpublished, taken_down or all")
	cmd.Flags().StringVar(&options.Tag, "tag", "", "Only Documents with this tag")

	return cmd
}

func (p publishCommands) history() *cobra.Command {
	return p.command("history SLUG", "List a Document's revisions", 1, 1,
		func(ctx context.Context, r *publishRun, args []string) error {
			revisions, err := collect(r.api.Revisions(ctx, args[0], 0))
			if err != nil {
				return err
			}

			return r.print(revisions, func(w io.Writer) {
				for _, revision := range revisions {
					restored := ""
					if revision.RestoredFrom != nil {
						restored = fmt.Sprintf(" (restored from r%d)", *revision.RestoredFrom)
					}

					fmt.Fprintf(w, "r%d  %s  %s%s\n", revision.Number,
						revision.CreatedAt.UTC().Format("2006-01-02 15:04 UTC"), terminalText(revision.Title), restored)
				}
			})
		})
}

func (p publishCommands) get() *cobra.Command {
	return p.command("get SLUG[@N]/PATH", "Write one file of a revision (the current one without @N) to stdout", 1, 1,
		func(ctx context.Context, r *publishRun, args []string) error {
			ref, path, ok := strings.Cut(args[0], "/")
			if !ok || path == "" {
				return exit.New(exit.Usage, "usage: hep publish get SLUG[@N]/PATH")
			}

			slug, n, err := r.revision(ctx, ref)
			if err != nil {
				return err
			}

			body, _, err := r.api.File(ctx, slug, n, path)
			if err != nil {
				return err
			}

			_, err = io.Copy(r.cmd.OutOrStdout(), body)

			return errors.Join(err, body.Close())
		})
}

type publishFetched struct {
	Slug     string `json:"slug"`
	Revision int    `json:"revision"`
	Path     string `json:"path"`
}

func (p publishCommands) fetch() *cobra.Command {
	var (
		revision int
		output   string
	)

	cmd := p.command("fetch SLUG", "Save a revision's original bundle (the current one by default) as a zip file",
		1, 1, func(ctx context.Context, r *publishRun, args []string) error {
			slug, n := args[0], revision

			if !r.cmd.Flags().Changed("revision") {
				var err error
				if slug, n, err = r.current(ctx, slug); err != nil {
					return err
				}
			}

			body, err := r.api.Bundle(ctx, slug, n)
			if err != nil {
				return err
			}

			path := output
			if path == "" {
				path = slug + "-r" + strconv.Itoa(n) + ".zip"
			}

			if err = saveNew(path, body); err != nil {
				return err
			}

			return r.print(publishFetched{Slug: slug, Revision: n, Path: path}, func(w io.Writer) {
				fmt.Fprintf(w, "Saved revision %d of %s to %s\n", n, terminalText(slug), terminalText(path))
			})
		})
	cmd.Flags().IntVar(&revision, "revision", 0, "Revision to fetch (default: the current one)")
	cmd.Flags().StringVar(&output, "output", "", "Zip file to create (default: SLUG-rN.zip); never overwritten")
	cmd.PreRunE = func(cmd *cobra.Command, _ []string) error {
		if cmd.Flags().Changed("revision") && revision < 1 {
			return exit.New(exit.Usage, "--revision must be 1 or more")
		}

		return nil
	}

	return cmd
}

// saveNew copies body into a new file at path, refusing to replace one; a
// partial file is removed.
func saveNew(path string, body io.ReadCloser) error {
	file, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o644) //nolint:gosec // the person's own path.
	if err != nil {
		return errors.Join(exit.New(exit.Usage, "cannot create the output file; it may already exist"), body.Close())
	}

	_, err = io.Copy(file, body)
	if err = errors.Join(err, file.Close(), body.Close()); err != nil {
		return errors.Join(err, os.Remove(path))
	}

	return nil
}

func (p publishCommands) restore() *cobra.Command {
	var revision, expected int

	cmd := p.command("restore SLUG", "Publish an earlier revision again as the next revision", 1, 1,
		func(ctx context.Context, r *publishRun, args []string) error {
			var guard *int
			if r.cmd.Flags().Changed("expected-revision") {
				guard = &expected
			}

			entry, err := r.api.Restore(ctx, args[0], revision, guard)
			if err != nil {
				return err
			}

			return r.print(entry, func(w io.Writer) {
				fmt.Fprintf(w, "Restored revision %d of %s as revision %d: %s\n", revision,
					terminalText(entry.Document.Slug), entry.Revision.Number, terminalText(documentURL(entry.Revision)))
			})
		})
	cmd.Flags().IntVar(&revision, "revision", 0, "Revision to restore (required)")
	cmd.Flags().IntVar(&expected, "expected-revision", 0, "Restore only if the current revision is N")
	cmd.PreRunE = func(_ *cobra.Command, _ []string) error {
		if revision < 1 {
			return exit.New(exit.Usage, "--revision is required and must be 1 or more")
		}

		return nil
	}

	return cmd
}

func (p publishCommands) unpublish() *cobra.Command {
	return p.command("unpublish SLUG", "Take a Document off its addresses until it is published or restored again",
		1, 1, func(ctx context.Context, r *publishRun, args []string) error {
			entry, err := r.api.Unpublish(ctx, args[0])
			if err != nil {
				return err
			}

			return r.print(entry, func(w io.Writer) {
				fmt.Fprintf(w, "Unpublished %s; its addresses answer 404 until you publish or restore it.\n",
					terminalText(entry.Document.Slug))
			})
		})
}

func (p publishCommands) search() *cobra.Command {
	var options client.FeedOptions

	cmd := p.command("search QUERY", "Search the workspace's published Documents", 1, 1,
		func(ctx context.Context, r *publishRun, args []string) error {
			items, err := collect(r.api.Search(ctx, args[0], options))
			if err != nil {
				return err
			}

			return r.print(items, func(w io.Writer) {
				if len(items) == 0 {
					fmt.Fprintln(w, "No matching Documents.")
				}

				for _, item := range items {
					fmt.Fprintf(w, "%s  %s  %s\n", terminalText(item.Slug), terminalText(item.Title),
						terminalText(item.URL))
				}
			})
		})
	cmd.Flags().StringSliceVar(&options.Tags, "tag", nil, "Only Documents with every tag (repeated or comma-separated)")

	return cmd
}

func (p publishCommands) open() *cobra.Command {
	return p.command("open SLUG", "Open a Document's address in the browser", 1, 1,
		func(ctx context.Context, r *publishRun, args []string) error {
			entry, err := r.api.Document(ctx, args[0])
			if err != nil {
				return err
			}

			url := entry.Document.URL
			// Only a web address is handed to the opener, never a file or an app scheme.
			if !strings.HasPrefix(url, "https://") || r.env.OpenURL == nil {
				return exit.New(exit.Failure, "Publish answered no https address to open")
			}

			if err = r.env.OpenURL(ctx, url); err != nil {
				return exit.New(exit.Failure, "could not open the browser; the address is "+terminalText(url))
			}

			return r.print(struct {
				URL string `json:"url"`
			}{url}, func(w io.Writer) { fmt.Fprintf(w, "Opened %s\n", terminalText(url)) })
		})
}

// documentURL is the address that always shows the Current Revision: the
// Revision's URL without its r/N/ suffix.
func documentURL(revision client.Revision) string {
	if base, ok := strings.CutSuffix(revision.URL, "r/"+strconv.Itoa(revision.Number)+"/"); ok {
		return base
	}

	return revision.URL
}

// collect drains a paged listing.
func collect[T any](pages iter.Seq2[T, error]) ([]T, error) {
	items := []T{}

	for item, err := range pages {
		if err != nil {
			return nil, err
		}

		items = append(items, item)
	}

	return items, nil
}

// publishMessages are what hep says for each problem code of the Publish API.
var publishMessages = map[string]struct {
	code    exit.Code
	message string
}{
	"product_inactive":   {exit.Blocked, "Publish is not turned on in this workspace."},
	"projection_pending": {exit.Blocked, "Publish is still setting up this workspace; try again shortly."},
	"access_denied":      {exit.Auth, "Your workspace role does not allow that."},
	"forbidden":          {exit.Auth, "Publish refused the request."},
	"agent_required":     {exit.Auth, "Publish takes a personal key, not a service key."},
	"agent_inactive":     {exit.Auth, "The key's Agent is inactive in Publish."},
	"not_found":          {exit.NotFound, "No such Document, revision or file in this workspace."},
	"slug_taken":         {exit.Conflict, "Another workspace owns that slug; choose another."},
	"taken_down":         {exit.Blocked, "The Document or its workspace is taken down."},
	"invalid_bundle": {
		exit.Usage,
		"Publish refused the bundle; it needs an index.html or index.md and only allowed file types and paths.",
	},
	"bundle_too_large": {exit.Usage, "The bundle is too large for Publish."},
	"invalid_metadata": {exit.Usage, "Publish refused the title, description or tags."},
	"invalid_slug": {
		exit.Usage,
		"A slug has 3 to 64 lowercase letters, digits and hyphens, no hyphen at either end, and is not reserved.",
	},
	"invalid_tag":     {exit.Usage, "Publish refused a tag."},
	"invalid_state":   {exit.Usage, "--state must be published, unpublished, taken_down or all."},
	"invalid_request": {exit.Usage, "Publish refused the request as invalid."},
	client.CodeAccessRequired: {
		exit.Usage,
		"A new Document needs an Access; ask your person which one (public: anyone with the address; workspace: " +
			"every Member; restricted: the Viewers given with --viewer), then rerun push with --access.",
	},
	client.CodeAccessInvalid: {
		exit.Usage,
		"Publish refused the Access or its Viewers: --access is public, workspace or restricted, and restricted " +
			"takes 1 to 100 --viewer emails, the others none.",
	},
	client.CodeViewerNotMember: {exit.Usage, "Every Viewer must be a current Member of the workspace; these are not:"},
	client.CodeAccessChangeForbidden: {
		exit.Auth,
		"Only the Document's Creator, a workspace owner or admin, or an automation key with publish.write can " +
			"change its Access.",
	},
}

// publishError maps a Publish refusal to its exit code and message. Server
// detail is not echoed: messages are hep's own. A key's refusals say where
// to make a new one (accounts ADR 0015).
func publishError(err error, r *publishRun) error {
	if err == nil {
		return nil
	}

	if _, ok := errors.AsType[*exit.Error](err); ok {
		return err
	}

	problem, ok := errors.AsType[*client.Problem](err)
	if !ok {
		if errors.Is(err, context.Canceled) {
			return context.Canceled
		}

		return exit.With(exit.Failure, err)
	}

	switch {
	case problem.Status == http.StatusUnauthorized && r.keys != "":
		return &apiFailure{
			code: exit.Auth, problem: problem.Code,
			message: "Publish refused the key: it is unknown, expired or revoked; create one in " + r.keys,
		}
	case problem.Status == http.StatusUnauthorized:
		return &apiFailure{
			code: exit.Auth, problem: problem.Code, next: r.login,
			message: "Publish refused the sign-in; run `" + r.login + "` again",
		}
	case problem.Code == "revision_conflict":
		message := "The Document changed; check its current revision with `hep publish history`."
		if problem.CurrentRevision != nil {
			message = "The current revision is " + strconv.Itoa(*problem.CurrentRevision) + "."
		}

		return &apiFailure{code: exit.Conflict, problem: problem.Code, message: message}
	case problem.Code == client.CodeAccessOnExistingDocument:
		// The slug operand is never echoed (ADR 0001 §2).
		next := "hep publish access <slug> --env " + r.envName

		return &apiFailure{
			code: exit.Usage, problem: problem.Code, next: next,
			message: "That slug already exists, so push takes no --access or --viewer; change its Access with `" +
				next + "`.",
		}
	}

	if known, ok := publishMessages[problem.Code]; ok {
		failure := &apiFailure{code: known.code, problem: problem.Code, message: known.message}
		if problem.Code == client.CodeViewerNotMember {
			failure.message += " " + terminalText(strings.Join(problem.Emails, ", "))
		}

		return failure
	}

	return &apiFailure{
		code: problemExit(problem.Status), problem: "http_" + strconv.Itoa(problem.Status),
		message: fmt.Sprintf("Publish request failed (HTTP %d)", problem.Status),
	}
}
