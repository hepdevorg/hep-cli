package cli

import (
	"bufio"
	"fmt"
	"strings"

	"github.com/bytedance/sonic"
	"github.com/spf13/cobra"

	brainclient "github.com/hepdevorg/hep-cli/pkg/brain"
)

type brainSearchItem struct {
	ID           string   `json:"id"`
	Path         string   `json:"path"`
	Kind         string   `json:"kind"`
	State        string   `json:"state"`
	Revision     int64    `json:"revision"`
	Origin       string   `json:"origin"`
	Enforcement  string   `json:"enforcement"`
	Effective    *bool    `json:"effective"`
	Reason       string   `json:"reason"`
	OverriddenBy string   `json:"overridden_by"`
	Supersedes   []string `json:"supersedes"`
	Overrides    []string `json:"overrides"`
	Provenance   struct {
		User    string `json:"user"`
		Client  string `json:"client"`
		Session string `json:"session"`
		Key     string `json:"key"`
		Agent   string `json:"agent"`
	} `json:"provenance"`
	Score brainSearchScore `json:"score"`
}

type brainSearchScore struct {
	KeywordRank *int     `json:"keyword_rank,omitempty"`
	VectorRank  *int     `json:"vector_rank,omitempty"`
	Cosine      *float64 `json:"cosine,omitempty"`
	RRF         *float64 `json:"rrf,omitempty"`
}

func printBrainSearch(cmd *cobra.Command, result brainclient.JSONResult) error {
	var page struct {
		Text  *string           `json:"text"`
		Items []brainSearchItem `json:"items"`
		Next  string            `json:"next_cursor"`
	}
	if sonic.Unmarshal(result.Body, &page) != nil || page.Text == nil {
		return brainclient.ErrResponse
	}

	for i := range page.Items {
		item := &page.Items[i]
		if !brainclient.ValidID(item.ID) || item.Revision < 1 || item.Effective == nil || item.Score.RRF == nil {
			return brainclient.ErrResponse
		}
	}

	out := bufio.NewWriter(cmd.OutOrStdout())

	for line := range strings.SplitAfterSeq(*page.Text, "\n") {
		fmt.Fprint(out, terminalText(strings.TrimSuffix(line, "\n")))

		if strings.HasSuffix(line, "\n") {
			fmt.Fprintln(out)
		}
	}

	if *page.Text != "" && !strings.HasSuffix(*page.Text, "\n") {
		fmt.Fprintln(out)
	}

	for i := range page.Items {
		page.Items[i].writeDetails(out)
	}

	if page.Next != "" {
		fmt.Fprintf(out, "Next cursor: %s\n", terminalText(page.Next))
	}

	return out.Flush()
}

func (item *brainSearchItem) writeDetails(out *bufio.Writer) {
	fmt.Fprintf(out, "%s  %s  revision %d  %s  %s\n", item.ID, terminalText(item.Kind), item.Revision,
		terminalText(item.Path), terminalText(item.State))
	fmt.Fprintf(out, "  effective=%t  %s\n", *item.Effective, terminalText(item.Reason))
	fmt.Fprintf(out, "  origin=%s", terminalText(item.Origin))

	field := func(label, value string) {
		if value != "" {
			fmt.Fprintf(out, "  %s=%s", label, terminalText(value))
		}
	}
	field("enforcement", item.Enforcement)
	field("overridden_by", item.OverriddenBy)
	field("author", item.Provenance.User)
	field("client", item.Provenance.Client)
	field("session", item.Provenance.Session)
	field("key", item.Provenance.Key)
	field("agent", item.Provenance.Agent)
	field("supersedes", strings.Join(item.Supersedes, ","))
	field("overrides", strings.Join(item.Overrides, ","))
	fmt.Fprintf(out, "\n  rrf=%g", *item.Score.RRF)

	if rank := item.Score.KeywordRank; rank != nil {
		fmt.Fprintf(out, "  keyword_rank=%d", *rank)
	}

	if rank := item.Score.VectorRank; rank != nil {
		fmt.Fprintf(out, "  vector_rank=%d", *rank)
	}

	if cosine := item.Score.Cosine; cosine != nil {
		fmt.Fprintf(out, "  cosine=%g", *cosine)
	}

	fmt.Fprintln(out)
}
