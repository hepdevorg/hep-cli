package cli

import (
	"net/http"
	"strconv"
	"strings"

	"github.com/bytedance/sonic"
	"github.com/spf13/cobra"

	brainclient "github.com/hepdevorg/hep-cli/pkg/brain"

	"github.com/hepdevorg/hep-cli/internal/exit"
)

func (c *brainCommands) promote() *cobra.Command {
	var (
		to, match        string
		stdin, keepLocal bool
	)

	cmd := &cobra.Command{
		Use: "promote <path-or-id> --to <scope> --stdin", Short: "Capture a learning or decision at a wider scope",
		Long: "Read a source and compare it at the destination. Pipe operation_id, session_id, harness, model " +
			"and a shareable person_statement for decisions as JSON. On reconsideration, resubmit the same " +
			"request with source_revision, comparison and completed considered entries.",
		Args: brainArgs(1, 1),
		RunE: func(cmd *cobra.Command, args []string) error {
			if !brainclient.ValidScope(to) || to == "/me" || strings.HasPrefix(to, "/people/") {
				return exit.New(exit.Usage, "--to must name a shared Brain scope, such as /company")
			}

			if cmd.Flags().Changed("if-match") && !brainRevision.MatchString(match) {
				return exit.New(exit.Usage, "--if-match must be a quoted Brain revision ETag")
			}

			body, err := c.memoryInput(stdin)
			if err != nil {
				return err
			}

			request := brainCapture{KeepLocal: keepLocal}
			if brainStrictJSON.Unmarshal(body, &request.brainCaptureIntent) != nil || !request.valid() ||
				!brainclient.ValidID(request.OperationID) || request.SourceRevision < 0 {
				return exit.New(exit.Usage, "provide operation_id and session_id UUIDs, harness and model")
			}

			if request.Comparison != "" && request.SourceRevision == 0 && match == "" {
				return exit.New(exit.Usage, "include source_revision or --if-match when resuming a promotion")
			}

			run, err := c.run(cmd)
			if err != nil {
				return err
			}

			if err := run.promotionSource(cmd, args[0], to, match, &request); err != nil {
				return err
			}

			if err := request.validate(true); err != nil {
				return err
			}

			return run.capture(cmd, &request, nil, true)
		},
	}
	cmd.Flags().BoolVar(&stdin, "stdin", false, "Read the capture intent as JSON from stdin")
	cmd.Flags().StringVar(&to, "to", "", "Wider destination scope root")
	cmd.Flags().StringVar(&match, "if-match", "", "Require this quoted source revision ETag")
	cmd.Flags().BoolVar(&keepLocal, "keep-local", false, "Keep the local variant after the wider entry graduates")

	return cmd
}

func (r *brainRun) promotionSource(cmd *cobra.Command, target, to, match string, req *brainCapture) error {
	byID := brainclient.ValidID(target)
	path := "/v1/items/" + target

	if !byID {
		if !brainclient.ValidPath(target) || !strings.HasSuffix(target, ".md") {
			return exit.New(exit.Usage, "provide the source UUID or Markdown vault path")
		}

		path = "/v1/vault" + target
	}

	result, err := r.jsonRequest(cmd.Context(), http.MethodGet, path, nil)
	if err != nil {
		return err
	}

	var source struct {
		brainDraft
		ID       string `json:"id"`
		Revision int64  `json:"revision"`
		Scope    struct {
			Path string `json:"path"`
		} `json:"scope"`
	}
	if sonic.Unmarshal(result.Body, &source) != nil || !brainclient.ValidID(source.ID) || source.Revision < 1 ||
		!brainclient.ValidScope(source.Scope.Path) || (byID && !strings.EqualFold(target, source.ID)) ||
		result.ETag != strconv.Quote(strconv.FormatInt(source.Revision, 10)) {
		return brainclient.ErrResponse
	}

	suffix, ok := strings.CutPrefix(source.Path, source.Scope.Path+"/")

	personal := strings.HasPrefix(source.Scope.Path, "/people/") && target == "/me/"+suffix
	if !ok || (!byID && target != source.Path && !personal) {
		return brainclient.ErrResponse
	}

	if (match != "" && result.ETag != match) || (req.SourceRevision != 0 && req.SourceRevision != source.Revision) {
		return exit.New(exit.Conflict, "the source revision changed; inspect it before starting a new promotion")
	}

	req.PromotedFrom, req.SourceRevision = source.ID, source.Revision
	req.Path, req.Document = to+"/"+suffix, source.Document

	return nil
}
