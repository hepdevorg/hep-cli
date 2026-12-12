package cli

import (
	"fmt"

	"github.com/spf13/cobra"

	"github.com/hepdevorg/hep-cli/internal/brainclient"
	"github.com/hepdevorg/hep-cli/internal/exit"
)

const brainDecisionTemplate = `---
# Save as %s/decisions/0000-decision-title.md; use the same number below.
kind: decision
number: 0
title: Decision title
status: proposed
decision-makers: ["@handle"]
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

	group := &cobra.Command{Use: "decision", Short: "Draft Brain decisions"}
	cmd := &cobra.Command{
		Use: "new", Short: "Print a proposed MADR decision template; nothing is written", Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			if !brainclient.ValidScope(scope) {
				return exit.New(exit.Usage, "--scope must name a Brain scope root, such as /divisions/commerce")
			}

			_, err := fmt.Fprintf(cmd.OutOrStdout(), brainDecisionTemplate, scope)
			return err
		},
	}
	cmd.Flags().StringVar(&scope, "scope", "/me", "Scope where the completed decision will be saved")
	group.AddCommand(cmd)

	return group
}
