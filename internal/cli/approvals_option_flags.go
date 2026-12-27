package cli

import (
	"strconv"
	"strings"

	"github.com/spf13/pflag"

	"github.com/hepdevorg/hep-cli/internal/exit"
	hepa "github.com/hepdevorg/hep-cli/pkg/approvals"
	"github.com/hepdevorg/hep-cli/pkg/approvals/manifest"
)

// screenPreview pairs a screen with its local capture inputs. Its designs
// are the options an approval of it chooses from.
type screenPreview struct {
	manifest.Screen

	before, after, mockupBefore, mockupAfter string
	designs                                  []hepa.OptionPreview
}

// designFlags reads designs from the command line. Each --option starts one,
// and the --label, --description, --after and --mockup-after that follow
// describe it: --option A --label Wide --after URL --option B …
// Each --screen starts a screen the same way, with its own --before, and the
// options after it are designs of that screen.
type designFlags struct {
	designs []hepa.OptionPreview
	screens []screenPreview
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

// addScreen starts the screen called id.
func (d *designFlags) addScreen(id string) {
	if len(d.designs) != 0 {
		d.refuse("--option goes after the --screen it is a design of")
	}

	if len(d.screens) == manifest.MaxScreens {
		d.refuse("--screen: at most " + strconv.Itoa(manifest.MaxScreens) + " screens")

		return
	}

	if !manifest.IsOptionID(id) {
		d.refuse("--screen takes a short ID: a lowercase letter, then up to 31 lowercase letters, digits or dashes")
	}

	d.screens = append(d.screens, screenPreview{Screen: manifest.Screen{ID: id}})
}

// open is the list of designs --option adds to: the last screen's, if any.
func (d *designFlags) open() *[]hepa.OptionPreview {
	if n := len(d.screens); n != 0 {
		return &d.screens[n-1].designs
	}

	return &d.designs
}

// add starts the design called name, which must be the next letter.
func (d *designFlags) add(name string) {
	designs := d.open()

	n := len(*designs)
	if n == len(optionLetters) {
		d.refuse("--option: at most 6 designs, A to F")

		return
	}

	if next := optionLetters[n : n+1]; !strings.EqualFold(name, next) {
		d.refuse("--option takes the letters the console shows, in order; the next one is " + next)
	}

	var design hepa.OptionPreview

	design.ID = strings.ToLower(name)
	*designs = append(*designs, design)
}

// designFlag is one of those flags. single takes the value when no --option
// came before it, for a capture of one design; nil refuses that.
type designFlag struct {
	flags  *designFlags
	name   string
	single *string
	field  func(*hepa.OptionPreview) *string
	// screen is where the flag goes on a screen without designs before it.
	screen func(*screenPreview) *string
}

func (f designFlag) Type() string { return "string" }

func (f designFlag) String() string {
	if f.single == nil {
		return ""
	}

	return *f.single
}

func (f designFlag) Set(value string) error {
	switch f.name {
	case "option":
		f.flags.add(value)

		return nil
	case "screen":
		f.flags.addScreen(value)

		return nil
	}

	designs := *f.flags.open()
	if n := len(designs); n != 0 && f.field != nil {
		into := f.field(&designs[n-1])
		if *into != "" {
			f.flags.refuse("--" + f.name + " is given twice for option " + optionLetters[n-1:n])
		}

		*into = value

		return nil
	}

	if n := len(f.flags.screens); n != 0 {
		into := f.screen(&f.flags.screens[n-1])
		if *into != "" {
			f.flags.refuse("--" + f.name + " is given twice for screen " + f.flags.screens[n-1].ID)
		}

		*into = value

		return nil
	}

	if f.single == nil {
		f.flags.refuse("--" + f.name + " describes the --option or --screen before it")

		return nil
	}

	*f.single = value

	return nil
}

// register adds the flags. The strings take the values of a capture without
// --option and --screen.
func (d *designFlags) register(set *pflag.FlagSet, before, after, mockupBefore, mockupAfter *string) {
	for _, flag := range []struct {
		designFlag
		usage string
	}{
		{
			designFlag{name: "screen"},
			"One of 2 to 12 screens that change together, by a short ID such as basket; the reviewer decides each. " +
				"The flags after it describe it: --label, --before and --after, and optionally --description, " +
				"--mockup-before and --mockup-after, or --option for designs of it",
		},
		{
			designFlag{
				name: "before", single: before,
				screen: func(p *screenPreview) *string { return &p.before },
			},
			"The loopback URL of the preview before the change; after --screen, of that screen",
		},
		{
			designFlag{
				name: "mockup-before", single: mockupBefore,
				screen: func(p *screenPreview) *string { return &p.mockupBefore },
			},
			"A static mockup of the before side (a directory with index.html); after --screen, of that screen",
		},
		{
			designFlag{name: "option"},
			"A design to choose from, by letter: A, then B, up to F. The flags after it describe it: " +
				"--label and --after, and optionally --description and --mockup-after",
		},
		{
			designFlag{
				name: "label", field: func(p *hepa.OptionPreview) *string { return &p.Label },
				screen: func(p *screenPreview) *string { return &p.Label },
			},
			"After --option or --screen: its name in words a reviewer would use (1 to 80 bytes)",
		},
		{
			designFlag{
				name: "description", field: func(p *hepa.OptionPreview) *string { return &p.Description },
				screen: func(p *screenPreview) *string { return &p.Description },
			},
			"After --option: what it gains and gives up, and your recommendation; after --screen: what changes on it " +
				"(at most 512 bytes)",
		},
		{
			designFlag{
				name: "after", single: after, field: func(p *hepa.OptionPreview) *string { return &p.After },
				screen: func(p *screenPreview) *string { return &p.after },
			},
			"The loopback URL of the preview after the change; after --option or --screen, of that one",
		},
		{
			designFlag{
				name: "mockup-after", single: mockupAfter,
				field:  func(p *hepa.OptionPreview) *string { return &p.MockupAfter },
				screen: func(p *screenPreview) *string { return &p.mockupAfter },
			},
			"A static mockup of the after side (a directory with index.html); after --option or --screen, of that one",
		},
	} {
		flag.flags = d
		set.Var(flag.designFlag, flag.name, flag.usage)
	}
}
