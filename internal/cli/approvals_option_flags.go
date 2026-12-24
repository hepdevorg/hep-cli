package cli

import (
	"strings"

	"github.com/spf13/pflag"

	"github.com/hepdevorg/hep-cli/internal/exit"
	hepa "github.com/hepdevorg/hep-cli/pkg/approvals"
)

// designFlags reads designs from the command line. Each --option starts one,
// and the --label, --description, --after and --mockup-after that follow
// describe it: --option A --label Wide --after URL --option B …
type designFlags struct {
	designs []hepa.OptionPreview
	// err is the first misuse. pflag would print the refused value, which
	// can be a URL with a credential, so validate reports it instead.
	err error
}

func (d *designFlags) refuse(text string) {
	if d.err == nil {
		d.err = exit.New(exit.Usage, text)
	}
}

// optionLetters name the designs as the console does, by their order.
const optionLetters = "ABCDEF"

// add starts the design called name, which must be the next letter.
func (d *designFlags) add(name string) {
	n := len(d.designs)
	if n == len(optionLetters) {
		d.refuse("--option: at most 6 designs, A to F")

		return
	}

	if next := optionLetters[n : n+1]; !strings.EqualFold(name, next) {
		d.refuse("--option takes the letters the console shows, in order; the next one is " + next)
	}

	var design hepa.OptionPreview

	design.ID = strings.ToLower(name)
	d.designs = append(d.designs, design)
}

// designFlag is one of those flags. single takes the value when no --option
// came before it, for a capture of one design; nil refuses that.
type designFlag struct {
	flags  *designFlags
	name   string
	single *string
	field  func(*hepa.OptionPreview) *string
}

func (f designFlag) Type() string { return "string" }

func (f designFlag) String() string {
	if f.single == nil {
		return ""
	}

	return *f.single
}

func (f designFlag) Set(value string) error {
	if f.field == nil {
		f.flags.add(value)

		return nil
	}

	if n := len(f.flags.designs); n != 0 {
		into := f.field(&f.flags.designs[n-1])
		if *into != "" {
			f.flags.refuse("--" + f.name + " is given twice for option " + optionLetters[n-1:n])
		}

		*into = value

		return nil
	}

	if f.single == nil {
		f.flags.refuse("--" + f.name + " describes the --option before it")

		return nil
	}

	*f.single = value

	return nil
}

// register adds the flags. after and mockupAfter take the values of a
// capture without --option.
func (d *designFlags) register(set *pflag.FlagSet, after, mockupAfter *string) {
	for _, flag := range []struct {
		designFlag
		usage string
	}{
		{
			designFlag{name: "option"},
			"A design to choose from, by letter: A, then B, up to F. The flags after it describe it: " +
				"--label and --after, and optionally --description and --mockup-after",
		},
		{
			designFlag{name: "label", field: func(p *hepa.OptionPreview) *string { return &p.Label }},
			"After --option: its name in words a reviewer would use (1 to 80 bytes)",
		},
		{
			designFlag{name: "description", field: func(p *hepa.OptionPreview) *string { return &p.Description }},
			"After --option: what it gains and gives up, and your recommendation (at most 512 bytes)",
		},
		{
			designFlag{name: "after", single: after, field: func(p *hepa.OptionPreview) *string { return &p.After }},
			"The loopback URL of the preview after the change; after --option, of that design",
		},
		{
			designFlag{
				name: "mockup-after", single: mockupAfter,
				field: func(p *hepa.OptionPreview) *string { return &p.MockupAfter },
			},
			"A static mockup of the after side (a directory with index.html); after --option, of that design",
		},
	} {
		flag.flags = d
		set.Var(flag.designFlag, flag.name, flag.usage)
	}
}
