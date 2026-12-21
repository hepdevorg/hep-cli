package cli

import (
	"fmt"

	"github.com/spf13/cobra"

	brainclient "github.com/hepdevorg/hep-cli/pkg/brain"

	"github.com/hepdevorg/hep-cli/internal/exit"
)

const brainDecisionTemplate = `---
# Save as %s/decisions/0000-decision-title.md; use the same number below.
kind: decision
number: 0
title: Decision title
status: proposed
---
## Context and problem statement

Describe the problem and why a decision is needed.

## Decision drivers

- Identify the requirements and constraints that matter.

## Considered options

- Describe each option and its tradeoffs.

## Decision outcome

State the chosen option and why it fits the decision drivers.

### Consequences

- Record benefits, costs, and risks.
`

func (c *brainCommands) decision() *cobra.Command {
	var scope string

	group := brainGroup("decision", "Draft Brain decisions")
	cmd := &cobra.Command{
		Use: "new", Short: "Print a proposed MADR decision template; nothing is written", Args: noArgs,
		Long: "Print a MADR template. Save personal decisions with `hep brain write`. For a shared decision, " +
			"use `hep brain capture --stdin --compare` with a shareable person_statement.",
		RunE: func(cmd *cobra.Command, _ []string) error {
			if !brainclient.ValidScope(scope) {
				return exit.New(exit.Usage, "--scope must name a Brain scope root, such as /divisions/commerce")
			}

			if jsonOutput(cmd) {
				return printBrainMarkdownJSON(cmd, fmt.Sprintf(brainDecisionTemplate, scope))
			}

			_, err := fmt.Fprintf(cmd.OutOrStdout(), brainDecisionTemplate, scope)

			return err
		},
	}
	cmd.Flags().StringVar(&scope, "scope", "/me", "Scope where the completed decision will be saved")
	group.AddCommand(cmd)

	return group
}
