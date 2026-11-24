package gateway

import (
	"fmt"
	"strings"
)

// maxDiffCells bounds the line-diff table; larger files show a summary.
const maxDiffCells = 4 << 20

// Diff renders a change as a unified diff (three lines of context). Secret
// files show only that they change.
func Diff(change *Change) string {
	switch {
	case change.Secret && change.Delete:
		return fmt.Sprintf("--- %s\n(secret file removed; not shown)\n", change.Path)
	case change.Secret:
		return fmt.Sprintf("+++ %s\n(secret file written, mode 0600; not shown)\n", change.Path)
	case change.Delete:
		return unified(change.Path, change.Before, nil, "/dev/null")
	case !change.Existed:
		return unified("/dev/null", nil, change.After, change.Path)
	default:
		return unified(change.Path, change.Before, change.After, change.Path)
	}
}

func lines(content []byte) []string {
	if len(content) == 0 {
		return nil
	}

	text := string(content)
	parts := strings.SplitAfter(text, "\n")

	if parts[len(parts)-1] == "" {
		parts = parts[:len(parts)-1]
	}

	return parts
}

type op struct {
	text string
	kind byte // ' ', '-', '+'
}

func unified(from string, before, after []byte, to string) string {
	a, b := lines(before), lines(after)

	var out strings.Builder

	fmt.Fprintf(&out, "--- %s\n+++ %s\n", from, to)

	if len(a)*len(b) > maxDiffCells {
		fmt.Fprintf(&out, "(%d lines replaced by %d lines; too large to show)\n", len(a), len(b))

		return out.String()
	}

	ops := diffOps(a, b)

	const context = 3

	for start := 0; start < len(ops); {
		// Find the next change.
		for start < len(ops) && ops[start].kind == ' ' {
			start++
		}

		if start == len(ops) {
			break
		}

		first := max(start-context, 0)
		end := start

		for end < len(ops) {
			if ops[end].kind != ' ' {
				end++

				continue
			}

			run := end
			for run < len(ops) && ops[run].kind == ' ' {
				run++
			}

			if run == len(ops) || run-end > 2*context {
				end = min(end+context, len(ops))

				break
			}

			end = run
		}

		writeHunk(&out, ops, first, end)

		start = end
	}

	return out.String()
}

func writeHunk(out *strings.Builder, ops []op, first, end int) {
	oldStart, newStart := 1, 1

	for _, o := range ops[:first] {
		if o.kind != '+' {
			oldStart++
		}

		if o.kind != '-' {
			newStart++
		}
	}

	oldCount, newCount := 0, 0

	for _, o := range ops[first:end] {
		if o.kind != '+' {
			oldCount++
		}

		if o.kind != '-' {
			newCount++
		}
	}

	fmt.Fprintf(out, "@@ -%d,%d +%d,%d @@\n", oldStart, oldCount, newStart, newCount)

	for _, o := range ops[first:end] {
		out.WriteByte(o.kind)
		out.WriteString(o.text)

		if !strings.HasSuffix(o.text, "\n") {
			out.WriteString("\n\\ No newline at end of file\n")
		}
	}
}

// diffOps is a longest-common-subsequence line diff.
func diffOps(a, b []string) []op {
	table := make([][]int, len(a)+1)
	for i := range table {
		table[i] = make([]int, len(b)+1)
	}

	for i := len(a) - 1; i >= 0; i-- {
		for j := len(b) - 1; j >= 0; j-- {
			if a[i] == b[j] {
				table[i][j] = table[i+1][j+1] + 1
			} else {
				table[i][j] = max(table[i+1][j], table[i][j+1])
			}
		}
	}

	ops := make([]op, 0, len(a)+len(b))

	i, j := 0, 0
	for i < len(a) && j < len(b) {
		switch {
		case a[i] == b[j]:
			ops = append(ops, op{text: a[i], kind: ' '})
			i++
			j++
		case table[i+1][j] >= table[i][j+1]:
			ops = append(ops, op{text: a[i], kind: '-'})
			i++
		default:
			ops = append(ops, op{text: b[j], kind: '+'})
			j++
		}
	}

	for ; i < len(a); i++ {
		ops = append(ops, op{text: a[i], kind: '-'})
	}

	for ; j < len(b); j++ {
		ops = append(ops, op{text: b[j], kind: '+'})
	}

	return ops
}
