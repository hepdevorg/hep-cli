package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"os"
	"reflect"
	"regexp"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/bytedance/sonic"
	"github.com/bytedance/sonic/ast"
	"github.com/spf13/cobra"

	"github.com/hepdevorg/hep-cli/internal/exit"
)

// Flows commands in Chat (planning#240): the `/flow` commands a repository
// channel offers the person, and running one from a thread as them. Chat
// asks Flows as the person; hep names the command, its inputs and the
// person's confirmation, and never shows a secret input.

const (
	// chatFlowsAttempts bounds one launch's tries, all with the same
	// request ID, while Chat's answer stays uncertain.
	chatFlowsAttempts = 3
	chatMaxFlowsInput = 1 << 20
	chatMaxFieldText  = 500
	chatFlowsNothing  = "Nothing was started."
)

var chatFlowSlug = regexp.MustCompile(`^[a-z0-9]([a-z0-9-]{0,62}[a-z0-9])?$`)

// errChatFlowsLost: the request may have reached Chat, but no readable
// answer came back.
var errChatFlowsLost = errors.New("chat's answer was lost")

type chatFlowCommand struct {
	Command       string          `json:"command"`
	Slug          string          `json:"slug"`
	Name          string          `json:"name"`
	Description   string          `json:"description"`
	WorkflowID    string          `json:"workflow_id"`
	VersionID     string          `json:"version_id"`
	VersionNumber int64           `json:"version_number"`
	SideEffects   bool            `json:"side_effects"`
	InputSchema   json.RawMessage `json:"input_schema"`
}

type chatFlowReceipt struct {
	RunID      string `json:"run_id"`
	Status     string `json:"status"`
	WorkflowID string `json:"workflow_id"`
	VersionID  string `json:"version_id,omitempty"`
	Slug       string `json:"slug"`
}

// chatFlowsProblem is Chat's typed refusal of a Flows request.
type chatFlowsProblem struct {
	Code   string         `json:"code"`
	Fields []problemField `json:"fields"`
	status int
}

func (*chatFlowsProblem) Error() string { return "chat refused the Flows request" }

// uncertain: the run may exist; the same request ID answers it.
func chatFlowsUncertain(err error) bool {
	problem, ok := errors.AsType[*chatFlowsProblem](err)

	return errors.Is(err, errChatFlowsLost) || ok && problem.status >= http.StatusInternalServerError
}

// refusal is the message for a refusal without a Flows-specific one.
func (p *chatFlowsProblem) refusal() error {
	if p.Code == "channel_archived" {
		return &apiFailure{
			code: exit.Conflict, problem: p.Code, message: "the repository is archived; its channel is read-only",
		}
	}

	switch {
	case p.status == http.StatusForbidden:
		return exit.New(exit.Auth, "Chat denied access to the workspace or channel")
	case p.status == http.StatusNotFound:
		return exit.New(exit.NotFound, "Chat has no such channel or thread that you can read")
	case p.status == http.StatusBadRequest || p.status == http.StatusRequestEntityTooLarge ||
		p.status == http.StatusUnprocessableEntity:
		return exit.New(exit.Usage, "Chat rejected the request; check the channel, thread, command and inputs")
	case p.status == http.StatusConflict:
		return exit.New(exit.Conflict, "Chat could not apply the request")
	case p.status == http.StatusTooManyRequests:
		return exit.New(exit.Failure, "Chat is rate limited; retry later")
	case p.status >= 300 && p.status < 400:
		return exit.New(exit.Failure, "Chat redirects are not allowed")
	default:
		return exit.With(exit.Failure, fmt.Errorf("chat returned HTTP %d", p.status))
	}
}

func (c *chatCommands) flows() *cobra.Command {
	group := &cobra.Command{
		Use:   "flows",
		Short: "List and run a repository channel's /flow commands",
		Long: "Flows commands run hepos Flows workflows from a Chat thread as you, like `/flow <slug>` in Chat. " +
			"A command that makes changes outside Chat runs only after you review and confirm it. Agents: never " +
			"run `hep chat flows run` unless the person explicitly asked for that run.",
		RunE: func(cmd *cobra.Command, _ []string) error { return cmd.Help() },
	}
	group.AddCommand(c.flowsList(), c.flowsRun())

	return group
}

func (c *chatCommands) flowsList() *cobra.Command {
	return &cobra.Command{
		Use:   "list CHANNEL",
		Short: "List the /flow commands you can run in a repository channel (--json adds input schemas)",
		Args:  validateChatChannel,
		RunE: func(cmd *cobra.Command, args []string) error {
			r, err := c.newRun(cmd.Context(), cmd, chatPersonWorkspace)
			if err != nil {
				return err
			}

			commands, err := r.flowCommands(cmd.Context(), strings.ToLower(args[0]))
			if err != nil {
				return err
			}

			if jsonOutput(cmd) {
				return printJSON(cmd, struct {
					Items []chatFlowCommand `json:"items"`
				}{commands})
			}

			out := cmd.OutOrStdout()
			if len(commands) == 0 {
				fmt.Fprintln(out, "No Flows commands here. A workflow appears when its active version allows Chat "+
					"commands and you can run it.")
			}

			for _, command := range commands {
				marker := ""
				if command.SideEffects {
					marker = "\tMakes changes"
				}

				fmt.Fprintf(out, "%s\t%s\tversion %d%s\n", terminalText(command.Slug), terminalText(command.Name),
					command.VersionNumber, marker)

				if command.Description != "" {
					fmt.Fprintln(out, chatTerminalBody(command.Description))
				}
			}

			return nil
		},
	}
}

func validateChatFlowsRun(_ *cobra.Command, args []string) error {
	if len(args) != 3 {
		return exit.New(exit.Usage, "specify CHANNEL THREAD SLUG")
	}

	if err := validateChatChannel(nil, args[:1]); err != nil {
		return err
	}

	if !chatUUID.MatchString(strings.ToLower(args[1])) {
		return exit.New(exit.Usage, "specify the thread's root post ID from `hep chat read CHANNEL`")
	}

	if !chatFlowSlug.MatchString(args[2]) {
		return exit.New(exit.Usage, "specify the command's slug from `hep chat flows list CHANNEL`")
	}

	return nil
}

type chatFlowsRunFlags struct {
	inputs    []string
	inputJSON string
	requestID string
	yes       bool
}

func (c *chatCommands) flowsRun() *cobra.Command {
	var flags chatFlowsRunFlags

	cmd := &cobra.Command{
		Use:   "run CHANNEL THREAD SLUG",
		Short: "Run a /flow command from a thread, as you",
		Long: "Runs the channel's `/flow SLUG` command from the thread whose root post is THREAD; the run's cards " +
			"and posts come back to that thread. --input key=value sets an input; secret inputs (writeOnly or " +
			"format password) are read only from --input-json FILE or --input-json - (stdin), never from " +
			"arguments, and never shown. A command that makes changes outside Chat shows what will run and asks " +
			"for confirmation in a terminal; --yes confirms it without asking. hep keeps one request ID for the " +
			"launch and retries with it, so Flows never starts a second run for it; to retry later, pass the same " +
			"inputs and --request-id. Agents: never run this unless the person explicitly asked for that run.",
		Args: validateChatFlowsRun,
		RunE: func(cmd *cobra.Command, args []string) error {
			return c.runFlow(cmd, flags, strings.ToLower(args[0]), strings.ToLower(args[1]), args[2])
		},
	}
	f := cmd.Flags()
	f.StringArrayVar(&flags.inputs, "input", nil, "Set an input as key=value (repeatable; never a secret input)")
	f.StringVar(&flags.inputJSON, "input-json", "", "Read the inputs as one JSON object from FILE, or - for stdin")
	f.StringVar(&flags.requestID, "request-id", "", "Reuse a UUID when retrying the same run with the same inputs")
	f.BoolVar(&flags.yes, "yes", false, "Confirm a command that makes changes without asking")

	return cmd
}

func (c *chatCommands) runFlow(cmd *cobra.Command, flags chatFlowsRunFlags, channel, thread, slug string) error {
	ctx := cmd.Context()

	id := newChatRequestID()
	if cmd.Flags().Changed("request-id") {
		id = strings.ToLower(flags.requestID)
		if !chatUUID.MatchString(id) || id == "00000000-0000-0000-0000-000000000000" {
			return exit.New(exit.Usage, "--request-id must be a nonzero UUID")
		}
	}

	given, err := chatFlowsPairs(flags.inputs)
	if err != nil {
		return err
	}

	file, err := c.readFlowsInput(cmd, flags.inputJSON)
	if err != nil {
		return err
	}

	r, err := c.newRun(ctx, cmd, chatPersonWorkspace)
	if err != nil {
		return err
	}

	commands, err := r.flowCommands(ctx, channel)
	if err != nil {
		return err
	}

	var command *chatFlowCommand

	for i := range commands {
		if commands[i].Slug == slug {
			command = &commands[i]
		}
	}

	if command == nil {
		return &apiFailure{
			code: exit.NotFound,
			message: "no Flows command /flow " + slug + " here. A workflow appears when its active version allows " +
				"Chat commands and you can run it. " + chatFlowsNothing,
			next: "hep chat flows list " + channel,
		}
	}

	input, err := newChatFlowsInput(command, file, given)
	if err != nil {
		return err
	}

	if refused := input.validate(); len(refused) > 0 {
		return &apiFailure{
			code:    exit.Usage,
			message: "check these inputs. " + chatFlowsNothing + "\n" + chatFlowsFieldLines(refused),
			fields:  refused,
		}
	}

	body, err := input.body()
	if err != nil {
		return err
	}

	if command.SideEffects && !flags.yes {
		if err := c.confirmFlow(cmd, command, input, thread, flags.inputJSON == "-"); err != nil {
			return err
		}
	}

	request, err := sonic.ConfigStd.Marshal(struct {
		Action             string          `json:"action"`
		Slug               string          `json:"slug"`
		Input              json.RawMessage `json:"input,omitempty"`
		RequestID          string          `json:"request_id"`
		ConfirmSideEffects bool            `json:"confirm_side_effects"`
	}{"flow_command", slug, body, id, command.SideEffects})
	if err != nil {
		return err
	}

	receipt, err := c.launchFlow(ctx, r, chatChannelPath(channel)+"/threads/"+thread+"/flows/runs", request)
	if err != nil {
		err = r.flowsLaunchError(ctx, command, channel, err)
		if code := exit.CodeOf(err); code == exit.Failure || code == exit.Interrupted {
			return &chatPostRetry{err: err, requestID: id, run: true}
		}

		return err
	}

	defer catchChatReceiptSIGPIPE()()

	if jsonOutput(cmd) {
		err = printJSON(cmd, struct {
			chatFlowReceipt
			RequestID string `json:"request_id"`
		}{receipt, id})
	} else {
		version := ""
		if receipt.VersionID == command.VersionID {
			version = fmt.Sprintf(" (version %d)", command.VersionNumber)
		}

		_, err = fmt.Fprintf(cmd.OutOrStdout(), "Ran /flow %s%s: run %s, %s (request %s). Its run card posts in "+
			"this thread.\n", slug, version, receipt.RunID, terminalText(receipt.Status), id)
	}

	if err != nil {
		return &chatPostRetry{
			err: exit.New(
				exit.Failure,
				"the Flows run was started, but the receipt could not be written to stdout",
			),
			requestID: id,
			run:       true,
		}
	}

	return nil
}

// confirmFlow shows what a command that makes changes will run and asks the
// person in a terminal; without one, --yes is the only confirmation.
func (c *chatCommands) confirmFlow(
	cmd *cobra.Command, command *chatFlowCommand, input *chatFlowsInput, thread string, inputOnStdin bool,
) error {
	name := terminalText(command.Name)

	switch {
	case inputOnStdin:
		return &apiFailure{
			code: exit.Blocked, problem: "flow_confirmation_required",
			message: name + " makes changes outside Chat and needs your confirmation, but stdin holds the inputs: " +
				"put them in a file and run this in a terminal to review it, or pass --yes. " + chatFlowsNothing,
		}
	case c.env.Terminal == nil || !c.env.Terminal(c.env.Stdin):
		return &apiFailure{
			code: exit.Blocked, problem: "flow_confirmation_required",
			message: name + " makes changes outside Chat and needs your confirmation: run this in a terminal to " +
				"review it, or pass --yes. " + chatFlowsNothing,
		}
	}

	w := cmd.ErrOrStderr()
	fmt.Fprintf(w, "Run %s?\n%s makes changes outside Chat. Check what will run.\n\n", name, name)
	fmt.Fprintf(w, "  Workflow: %s (/flow %s)\n", name, command.Slug)
	fmt.Fprintf(w, "  Version: Version %d, the active version. A later promote or rollback doesn't change "+
		"this run.\n", command.VersionNumber)
	fmt.Fprintf(w, "  Results: Posted in this thread: %s\n", thread)
	fmt.Fprint(w, "  Runs as: The workspace's Flows service account, started by you\n\nInputs\n")

	if len(input.fields) == 0 {
		fmt.Fprintln(w, "  This workflow takes no inputs.")
	}

	for _, field := range input.fields {
		fmt.Fprintf(w, "  %s: %s\n", terminalText(field.label()), field.shown(input.values[field.name]))
	}

	fmt.Fprintf(w, "\nRun %s? [y/N] ", command.Slug)

	line, err := c.env.readLine()
	if err != nil && !errors.Is(err, io.EOF) {
		return err
	}

	if answer := strings.ToLower(strings.TrimSpace(line)); answer != "y" && answer != "yes" {
		return exit.New(exit.OK, "cancelled; nothing was started")
	}

	return nil
}

// launchFlow asks Chat to start the run, retrying an uncertain answer with
// the same request (and so the same request ID).
func (c *chatCommands) launchFlow(ctx context.Context, r *chatRun, path string, body []byte) (chatFlowReceipt, error) {
	sleep := sleepContext
	if hooks := c.env.Chat; hooks != nil && hooks.Sleep != nil {
		sleep = hooks.Sleep
	}

	var receipt chatFlowReceipt

	for attempt := 1; ; attempt++ {
		_, err := r.authorized(ctx, func(token string) error {
			receipt = chatFlowReceipt{}
			if err := r.flowsRequest(ctx, token, http.MethodPost, path, body, &receipt); err != nil {
				return err
			}

			if !chatUUID.MatchString(receipt.RunID) {
				return errChatFlowsLost
			}

			return nil
		})
		if err == nil || !chatFlowsUncertain(err) || attempt == chatFlowsAttempts {
			return receipt, err
		}

		if err := sleep(ctx, time.Duration(attempt)*time.Second); err != nil {
			return receipt, err
		}
	}
}

// flowsLaunchError says what a launch's refusal means for the person.
func (r *chatRun) flowsLaunchError(ctx context.Context, command *chatFlowCommand, channel string, err error) error {
	name := terminalText(command.Name)

	problem, ok := errors.AsType[*chatFlowsProblem](err)

	switch {
	case chatFlowsUncertain(err):
		failure := &apiFailure{
			code: exit.Failure,
			message: "Flows didn't answer. Chat couldn't confirm whether the run started. Try again with the same " +
				"inputs: Flows recognizes the request and won't start a second run",
		}
		if ok && problem.Code == "flows_unavailable" {
			failure.problem = problem.Code
		}

		return failure
	case !ok:
		return err
	}

	switch problem.Code {
	case "flow_not_eligible":
		return &apiFailure{
			code: exit.NotFound, problem: problem.Code,
			message: name + " can't run from Chat now. Its active version no longer offers it as a Chat command, " +
				"or the workflow was paused. " + chatFlowsNothing,
		}
	case "flow_confirmation_required":
		return &apiFailure{
			code: exit.Blocked, problem: problem.Code,
			message: name + " now makes changes outside Chat: run the command again to review it. " +
				chatFlowsNothing,
		}
	case "flow_access_denied":
		return &apiFailure{
			code: exit.Auth, problem: problem.Code,
			message: "You can't run " + name + ". Running it from this channel needs run access in Flows and " +
				"access to " + r.channelRepository(ctx, channel) + ". " + chatFlowsNothing,
		}
	case "flow_input_invalid":
		fields := make([]problemField, 0, len(problem.Fields))
		for _, field := range problem.Fields {
			fields = append(fields, problemField{
				Path: terminalText(field.Path), Message: terminalText(chatTruncate(field.Message, chatMaxFieldText)),
			})
		}

		return &apiFailure{
			code: exit.Usage, problem: problem.Code, fields: fields,
			message: fmt.Sprintf("Flows refused these inputs. Version %d checked them against its input "+
				"schema. Fix these fields. %s\n%s", command.VersionNumber, chatFlowsNothing,
				chatFlowsFieldLines(fields)),
		}
	case "channel_archived":
		return &apiFailure{
			code: exit.Conflict, problem: problem.Code,
			message: "the repository is archived; its channel is read-only. " + chatFlowsNothing,
		}
	}

	return problem.refusal()
}

// channelRepository names the channel's repository for a refusal, when
// Chat still shows it.
func (r *chatRun) channelRepository(ctx context.Context, channel string) string {
	var found chatChannel

	_, err := r.authorized(ctx, func(token string) error {
		return r.request(ctx, token, http.MethodGet, chatChannelPath(channel), nil, http.StatusOK, &found)
	})
	if err != nil || found.Repository == nil || found.Repository.FullName == "" {
		return "this channel's repository"
	}

	return terminalText(found.Repository.FullName)
}

// flowCommands lists the channel's commands the person may run now.
func (r *chatRun) flowCommands(ctx context.Context, channel string) ([]chatFlowCommand, error) {
	var page struct {
		Items []chatFlowCommand `json:"items"`
	}

	_, err := r.authorized(ctx, func(token string) error {
		return r.flowsRequest(ctx, token, http.MethodGet, chatChannelPath(channel)+"/flows/commands", nil, &page)
	})

	problem, ok := errors.AsType[*chatFlowsProblem](err)

	switch {
	case errors.Is(err, errChatFlowsLost):
		return nil, exit.New(exit.Failure, "could not reach Chat or read its answer")
	case ok && (problem.Code == "flows_unavailable" || problem.status >= http.StatusInternalServerError):
		failure := &apiFailure{
			code: exit.Failure, message: "Flows didn't answer, so Chat can't list its commands. Try again.",
		}
		if problem.Code == "flows_unavailable" {
			failure.problem = problem.Code
		}

		return nil, failure
	case ok:
		return nil, problem.refusal()
	case err != nil:
		return nil, err
	case page.Items == nil:
		return nil, exit.New(exit.Failure, "Chat returned no items array")
	}

	return page.Items, nil
}

// flowsRequest sends one Flows request to Chat. Any answer other than the
// expected one is a typed problem; a lost or unreadable one is
// errChatFlowsLost.
func (r *chatRun) flowsRequest(ctx context.Context, token, method, path string, body []byte, out any) error {
	req, err := http.NewRequestWithContext(ctx, method, r.api+"/v1"+path, bytes.NewReader(body))
	if err != nil {
		return exit.New(exit.Failure, "could not prepare Chat request")
	}

	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("Accept", "application/json")

	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}

	res, err := r.http.Do(req)
	if err != nil {
		if ctx.Err() != nil {
			return ctx.Err()
		}

		return errChatFlowsLost
	}
	defer res.Body.Close() //nolint:errcheck // A read-only response close cannot change the answer already read.

	data, err := io.ReadAll(io.LimitReader(res.Body, chatMaxResponse+1))
	readable := err == nil && len(data) <= chatMaxResponse

	switch {
	case res.StatusCode == http.StatusUnauthorized:
		return errChatUnauthorized
	case res.StatusCode == http.StatusOK || res.StatusCode == http.StatusCreated && method == http.MethodPost:
		if !readable || sonic.ConfigStd.Unmarshal(data, out) != nil {
			return errChatFlowsLost
		}

		return nil
	}

	problem := &chatFlowsProblem{status: res.StatusCode}
	if !readable || sonic.ConfigStd.Unmarshal(data, problem) != nil {
		problem.Code, problem.Fields = "", nil
	}

	return problem
}

type chatFlowsPair struct{ key, value string }

// chatFlowsPairs parses --input key=value, never repeating a value.
func chatFlowsPairs(inputs []string) ([]chatFlowsPair, error) {
	pairs := make([]chatFlowsPair, 0, len(inputs))

	for _, input := range inputs {
		key, value, ok := strings.Cut(input, "=")
		if !ok || key == "" {
			return nil, exit.New(exit.Usage, "--input takes key=value")
		}

		for _, pair := range pairs {
			if pair.key == key {
				return nil, exit.New(exit.Usage, "--input names "+strconv.Quote(key)+" twice")
			}
		}

		pairs = append(pairs, chatFlowsPair{key, value})
	}

	return pairs, nil
}

// readFlowsInput reads --input-json: one JSON object from a file or stdin.
func (c *chatCommands) readFlowsInput(cmd *cobra.Command, name string) (map[string]json.RawMessage, error) {
	if !cmd.Flags().Changed("input-json") {
		return nil, nil
	}

	if name == "" {
		return nil, exit.New(exit.Usage, "--input-json takes a file, or - for stdin")
	}

	source := cmd.InOrStdin()

	if name != "-" {
		path, err := c.env.path(name)
		if err != nil {
			return nil, exit.New(exit.Usage, "could not read the --input-json file")
		}

		file, err := os.Open(path) //nolint:gosec // G304: the --input-json file the person named.
		if err != nil {
			return nil, exit.New(exit.Usage, "could not read the --input-json file")
		}
		defer file.Close() //nolint:errcheck // A read-only close cannot change the inputs already read.

		source = file
	}

	data, err := io.ReadAll(io.LimitReader(source, chatMaxFlowsInput+1))
	if err != nil {
		return nil, exit.New(exit.Usage, "could not read the --input-json inputs")
	}

	if len(data) > chatMaxFlowsInput {
		return nil, exit.New(exit.Usage, "--input-json holds more than 1 MiB")
	}

	var values map[string]json.RawMessage
	if sonic.ConfigStd.Unmarshal(data, &values) != nil || values == nil {
		return nil, exit.New(exit.Usage, "--input-json must hold one JSON object of inputs")
	}

	return values, nil
}

// chatFlowsProperty is the part of an input's JSON Schema hep checks before
// Flows does, as Chat's run form does.
type chatFlowsProperty struct {
	Type      json.RawMessage   `json:"type"`
	Title     string            `json:"title"`
	Format    string            `json:"format"`
	Pattern   string            `json:"pattern"`
	Enum      []json.RawMessage `json:"enum"`
	Examples  []json.RawMessage `json:"examples"`
	Default   json.RawMessage   `json:"default"`
	MaxLength *int              `json:"maxLength"`
	Minimum   *float64          `json:"minimum"`
	Maximum   *float64          `json:"maximum"`
	WriteOnly bool              `json:"writeOnly"`
}

type chatFlowsField struct {
	schema   chatFlowsProperty
	name     string
	kind     string
	required bool
}

func (f *chatFlowsField) secret() bool { return f.schema.WriteOnly || f.schema.Format == "password" }

func (f *chatFlowsField) label() string { return first(f.schema.Title, f.name) }

// chatFlowsInput is a run's input, its fields in the schema's order.
type chatFlowsInput struct {
	values map[string]json.RawMessage
	fields []chatFlowsField
	none   bool
}

func newChatFlowsInput(
	command *chatFlowCommand, file map[string]json.RawMessage, given []chatFlowsPair,
) (*chatFlowsInput, error) {
	in := &chatFlowsInput{values: make(map[string]json.RawMessage, len(file)+len(given))}

	if len(command.InputSchema) == 0 || string(command.InputSchema) == "null" {
		if len(file) > 0 || len(given) > 0 {
			return nil, exit.New(exit.Usage, terminalText(command.Name)+" takes no inputs")
		}

		in.none = true

		return in, nil
	}

	if err := in.readSchema(command.InputSchema); err != nil {
		return nil, err
	}

	index := make(map[string]int, len(in.fields))
	for i, field := range in.fields {
		index[field.name] = i
	}

	unknown := func(key string) error {
		return exit.New(exit.Usage, terminalText(command.Name)+" has no input named "+strconv.Quote(key))
	}

	for key, raw := range file {
		if _, ok := index[key]; !ok {
			return nil, unknown(key)
		}

		in.values[key] = raw
	}

	for _, pair := range given {
		i, ok := index[pair.key]
		if !ok {
			return nil, unknown(pair.key)
		}

		field := &in.fields[i]
		if field.secret() {
			return nil, exit.New(exit.Usage, strconv.Quote(pair.key)+" is secret: put it in the --input-json "+
				"file, or write the inputs to stdin with --input-json -; never pass it as an argument. "+
				chatFlowsNothing)
		}

		raw, problem := field.parse(pair.value)
		if problem != "" {
			return nil, exit.New(exit.Usage, "--input "+strconv.Quote(pair.key)+": "+problem)
		}

		in.values[pair.key] = raw
	}

	// Like Chat's run form: unset inputs take their defaults, switches off.
	for _, field := range in.fields {
		if _, ok := in.values[field.name]; ok {
			continue
		}

		switch {
		case len(field.schema.Default) > 0 && string(field.schema.Default) != "null":
			in.values[field.name] = field.schema.Default
		case field.kind == "boolean":
			in.values[field.name] = json.RawMessage("false")
		}
	}

	return in, nil
}

func (in *chatFlowsInput) readSchema(schema json.RawMessage) error {
	unreadable := exit.New(exit.Failure, "Chat returned an unreadable input schema")

	var top struct {
		Required []string `json:"required"`
	}
	if sonic.ConfigStd.Unmarshal(schema, &top) != nil {
		return unreadable
	}

	properties, err := sonic.Get(schema, "properties")
	if err != nil || !properties.Exists() {
		return nil //nolint:nilerr // A schema without properties names no inputs.
	}

	iterator, err := properties.Properties()
	if err != nil {
		return unreadable
	}

	var pair ast.Pair
	for iterator.Next(&pair) {
		raw, err := pair.Value.Raw()
		if err != nil {
			return unreadable
		}

		field := chatFlowsField{name: pair.Key}
		if sonic.ConfigStd.UnmarshalFromString(raw, &field.schema) != nil {
			return unreadable
		}

		if sonic.ConfigStd.Unmarshal(field.schema.Type, &field.kind) != nil {
			field.kind = ""
		}

		for _, name := range top.Required {
			field.required = field.required || name == pair.Key
		}

		in.fields = append(in.fields, field)
	}

	return nil
}

// parse reads an --input value as the field's JSON type.
func (f *chatFlowsField) parse(value string) (json.RawMessage, string) {
	switch f.kind {
	case "string":
		raw, err := sonic.ConfigStd.Marshal(value)
		if err != nil {
			return nil, "Enter valid UTF-8 text."
		}

		return raw, ""
	case "integer":
		n, err := strconv.ParseInt(value, 10, 64)
		if err != nil {
			return nil, "Enter a whole number."
		}

		return json.RawMessage(strconv.FormatInt(n, 10)), ""
	case "number":
		n, err := strconv.ParseFloat(value, 64)
		if err != nil || math.IsInf(n, 0) || math.IsNaN(n) {
			return nil, "Enter a number."
		}

		return json.RawMessage(strconv.FormatFloat(n, 'g', -1, 64)), ""
	case "boolean":
		b, err := strconv.ParseBool(value)
		if err != nil {
			return nil, "Enter true or false."
		}

		return json.RawMessage(strconv.FormatBool(b)), ""
	case "":
		if !sonic.ValidString(value) {
			raw, err := sonic.ConfigStd.Marshal(value)
			if err != nil {
				return nil, "Enter valid UTF-8 text."
			}

			return raw, ""
		}
	}

	if !sonic.ValidString(value) {
		return nil, "Enter JSON."
	}

	return json.RawMessage(value), ""
}

// validate checks the inputs as Chat's run form does, so a mistake is
// caught before anything is sent; Flows checks them again.
func (in *chatFlowsInput) validate() []problemField {
	var refused []problemField

	for i := range in.fields {
		field := &in.fields[i]
		if message := field.check(in.values[field.name]); message != "" {
			pointer := strings.ReplaceAll(strings.ReplaceAll(field.name, "~", "~0"), "/", "~1")
			refused = append(refused, problemField{Path: "/" + terminalText(pointer), Message: message})
		}
	}

	return refused
}

func chatFlowsEmpty(raw json.RawMessage) bool {
	raw = bytes.TrimSpace(raw)

	return len(raw) == 0 || string(raw) == "null" || string(raw) == `""`
}

func (f *chatFlowsField) check(raw json.RawMessage) string {
	s := &f.schema
	label := strings.ToLower(terminalText(f.label()))

	if f.kind == "boolean" {
		return ""
	}

	if chatFlowsEmpty(raw) {
		switch {
		case !f.required:
			return ""
		case len(s.Enum) > 0:
			return "Choose a " + label + "."
		default:
			return "Enter a " + label + "."
		}
	}

	if f.kind == "integer" || f.kind == "number" {
		return f.checkNumber(raw)
	}

	if len(s.Enum) > 0 && !chatFlowsOneOf(raw, s.Enum) {
		return "Choose one of: " + chatFlowsList(s.Enum) + "."
	}

	var text string
	if sonic.ConfigStd.Unmarshal(raw, &text) != nil {
		return ""
	}

	if s.Pattern != "" {
		pattern, err := regexp.Compile(s.Pattern)
		if err != nil || pattern.MatchString(text) {
			return ""
		}

		if len(s.Examples) > 0 {
			return "Use the format " + chatFlowsList(s.Examples[:1]) + "."
		}

		return "This doesn't match the format the workflow expects."
	}

	if s.MaxLength != nil && utf8.RuneCountInString(text) > *s.MaxLength {
		return "Use at most " + strconv.Itoa(*s.MaxLength) + " characters."
	}

	return ""
}

func (f *chatFlowsField) checkNumber(raw json.RawMessage) string {
	s := &f.schema

	n, err := strconv.ParseFloat(string(bytes.TrimSpace(raw)), 64)
	if err != nil || f.kind == "integer" && n != math.Trunc(n) {
		if f.kind == "integer" {
			return "Enter a whole number."
		}

		return "Enter a number."
	}

	low, high := s.Minimum != nil && n < *s.Minimum, s.Maximum != nil && n > *s.Maximum
	number := func(v float64) string { return strconv.FormatFloat(v, 'f', -1, 64) }

	switch {
	case (low || high) && s.Minimum != nil && s.Maximum != nil:
		return "Enter a number from " + number(*s.Minimum) + " to " + number(*s.Maximum) + "."
	case low:
		return "Enter a number of at least " + number(*s.Minimum) + "."
	case high:
		return "Enter a number of at most " + number(*s.Maximum) + "."
	}

	return ""
}

func chatFlowsOneOf(raw json.RawMessage, options []json.RawMessage) bool {
	var value any
	if sonic.ConfigStd.Unmarshal(raw, &value) != nil {
		return false
	}

	for _, option := range options {
		var want any
		if sonic.ConfigStd.Unmarshal(option, &want) == nil && reflect.DeepEqual(value, want) {
			return true
		}
	}

	return false
}

// chatFlowsList shows schema values: strings bare, other values as JSON.
func chatFlowsList(values []json.RawMessage) string {
	shown := make([]string, 0, len(values))
	for _, raw := range values {
		shown = append(shown, chatFlowsValue(raw))
	}

	return strings.Join(shown, ", ")
}

func chatFlowsValue(raw json.RawMessage) string {
	var text string
	if sonic.ConfigStd.Unmarshal(raw, &text) == nil {
		return terminalText(text)
	}

	return terminalText(string(bytes.TrimSpace(raw)))
}

// shown is how the review shows an input; a secret one never.
func (f *chatFlowsField) shown(raw json.RawMessage) string {
	switch {
	case f.secret() && chatFlowsEmpty(raw):
		return "Not set"
	case f.secret():
		return "Provided, not shown"
	case f.kind == "boolean" && string(bytes.TrimSpace(raw)) == "true":
		return "Yes"
	case f.kind == "boolean":
		return "No"
	case chatFlowsEmpty(raw):
		return "Not set"
	}

	return chatFlowsValue(raw)
}

// body is the run input as one JSON object, its fields in schema order;
// nil for a workflow that takes no input.
func (in *chatFlowsInput) body() (json.RawMessage, error) {
	if in.none {
		return nil, nil
	}

	var b bytes.Buffer

	b.WriteByte('{')

	for _, field := range in.fields {
		raw, ok := in.values[field.name]
		if !ok {
			continue
		}

		key, err := sonic.ConfigStd.Marshal(field.name)
		if err != nil {
			return nil, err
		}

		if b.Len() > 1 {
			b.WriteByte(',')
		}

		b.Write(key)
		b.WriteByte(':')
		b.Write(raw)
	}

	b.WriteByte('}')

	return b.Bytes(), nil
}

func chatFlowsFieldLines(fields []problemField) string {
	var b strings.Builder

	for _, field := range fields {
		if b.Len() > 0 {
			b.WriteByte('\n')
		}

		name := strings.ReplaceAll(strings.ReplaceAll(strings.TrimPrefix(field.Path, "/"), "~1", "/"), "~0", "~")
		b.WriteString("  " + first(name, "input") + ": " + field.Message)
	}

	return b.String()
}

func chatTruncate(text string, limit int) string {
	if utf8.RuneCountInString(text) <= limit {
		return text
	}

	return string([]rune(text)[:limit]) + "…"
}
