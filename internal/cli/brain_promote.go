package cli

import (
	"fmt"
	"net/http"
	"strings"

	"github.com/bytedance/sonic"
	"github.com/spf13/cobra"

	brainclient "github.com/hepdevorg/hep-cli/pkg/brain"

	"github.com/hepdevorg/hep-cli/internal/exit"
)

// brainPromotion is an entry to capture at a wider scope: `hep brain capture
// --from`.
type brainPromotion struct {
	from, to, match string
	keepLocal       bool
}

// promote captures p's source, as Brain has it, at the wider scope.
func (c *brainCommands) promote(cmd *cobra.Command, p *brainPromotion, stdin bool) error {
	if !brainclient.ValidScope(p.to) || p.to == "/me" || strings.HasPrefix(p.to, "/people/") {
		return exit.New(exit.Usage, "--to must name a shared Brain scope, such as /company")
	}

	match := ""

	if cmd.Flags().Changed("if-match") {
		var ok bool
		if match, ok = brainclient.QuotedETag(p.match); !ok {
			return errBrainIfMatch
		}
	}

	body, err := c.memoryInput(stdin)
	if err != nil {
		return err
	}

	request := brainCapture{KeepLocal: p.keepLocal}
	if brainStrictJSON.Unmarshal(body, &request.brainCaptureIntent) != nil || !request.valid() ||
		!brainclient.ValidID(request.OperationID) || request.SourceRevision < 0 {
		return exit.New(exit.Usage, "with --from, provide operation_id and session_id UUIDs, harness and model, and "+
			"leave path and document out")
	}

	if request.Comparison != "" && request.SourceRevision == 0 && match == "" {
		return exit.New(exit.Usage, "include source_revision or --if-match when resuming a promotion")
	}

	run, err := c.run(cmd)
	if err != nil {
		return err
	}

	// Never promote text the author may not have read: without a stated
	// revision, hep only names the one it read and compares it.
	unstated := match == "" && request.SourceRevision == 0

	if err := run.promotionSource(cmd, p.from, p.to, match, &request); err != nil {
		return err
	}

	if err := request.validate(true); err != nil {
		return err
	}

	if unstated {
		return run.promotionUnread(cmd, p.from, &request)
	}

	return run.capture(cmd, &request, nil, true)
}

// promotionUnread compares the source revision hep read and returns it as a
// reconsideration: the author resubmits once they have read that revision.
func (r *brainRun) promotionUnread(cmd *cobra.Command, target string, req *brainCapture) error {
	page, err := r.compare(cmd, &req.brainDraft)
	if err != nil {
		return err
	}

	if err := page.print(cmd, req.Document, req); err != nil {
		return err
	}

	return exit.New(exit.Conflict, fmt.Sprintf("nothing was saved: hep read %s at revision %d and compared it. "+
		"Promote only text you have read: check it with `hep brain show %s`, then resubmit with source_revision "+
		"%d, the comparison and your considered entries", target, req.SourceRevision, target, req.SourceRevision))
}

func (r *brainRun) promotionSource(cmd *cobra.Command, target, to, match string, req *brainCapture) error {
	byID := brainclient.ValidID(target)
	path := "/v1/items/" + target

	if !byID {
		if !brainclient.ValidPath(target) || !strings.HasSuffix(target, ".md") {
			return exit.New(exit.Usage, "provide the source UUID or Markdown vault path")
		}

		if !brainclient.ValidVaultPath(target) {
			return errBrainVaultPath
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
		Head     string `json:"head"`
		Scope    struct {
			Path string `json:"path"`
		} `json:"scope"`
	}
	if sonic.Unmarshal(result.Body, &source) != nil || !brainclient.ValidID(source.ID) || source.Revision < 1 ||
		!brainclient.ValidScope(source.Scope.Path) || (byID && !strings.EqualFold(target, source.ID)) ||
		!brainclient.SameETag(result.ETag, source.Head) {
		return brainclient.ErrResponse
	}

	suffix, ok := strings.CutPrefix(source.Path, source.Scope.Path+"/")

	personal := strings.HasPrefix(source.Scope.Path, "/people/") && target == "/me/"+suffix
	if !ok || (!byID && target != source.Path && !personal) {
		return brainclient.ErrResponse
	}

	if match != "" && result.ETag != match {
		return errBrainTagDiffers(target)
	}

	if req.SourceRevision != 0 && req.SourceRevision != source.Revision {
		return errBrainMoved(target)
	}

	req.PromotedFrom, req.SourceRevision = source.ID, source.Revision
	req.Path, req.Document = to+"/"+suffix, source.Document

	return nil
}
