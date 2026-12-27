package gateway

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"regexp"
	"time"

	"github.com/bytedance/sonic"
)

// LimitSource is where limits come from: a provider connection of the
// person's own, or hepos. The Gateway also tells the account's email address,
// which is private to its owner: hep does not read it, so nothing can show it.
type LimitSource struct {
	// Provider is openai, anthropic, openrouter, huggingface, hepos, or a
	// custom provider's ID; Name is text to be cleaned before it is shown.
	Provider string `json:"provider"`
	Name     string `json:"name"`
	// Status is active, reauthorization_required or failing.
	Status  string     `json:"status"`
	ReadAt  *time.Time `json:"read_at"`
	Account *struct {
		Plan string `json:"plan"`
	} `json:"account"`
	Limits []Limit `json:"limits"`
}

// The readings and a status of limits that change what hep says; see Limit.
const (
	LimitRead        = "read"
	LimitNever       = "never"
	LimitResetPassed = "reset_passed"
	LimitNotReported = "not_reported"
	LimitAvailable   = "available"
	LimitNeverFunded = "never_funded"

	SourceSignedOut = "reauthorization_required"
)

// Limit is one limit as the Gateway tells it. LeftPercent is nil when what is
// left is not known, whatever Reading says: that is never zero.
type Limit struct {
	// Kind is window, key_limit, account, quota, budget or credits.
	Kind string `json:"kind"`
	// Name is the person's own quota's.
	Name          string `json:"name,omitempty"`
	Models        string `json:"models,omitempty"`
	WindowSeconds *int64 `json:"window_seconds,omitempty"`
	Period        string `json:"period,omitempty"`
	// Action is what a used-up quota does: hard, soft or fallback.
	Action      string `json:"action,omitempty"`
	Reading     string `json:"reading"`
	LeftPercent *int64 `json:"left_percent,omitempty"`
	// Rounded is whether LeftPercent is rounded down to 5 points.
	Rounded *bool `json:"rounded"`
	// Reached is whether the limit is used up.
	Reached     *bool  `json:"reached"`
	LeftMicros  *int64 `json:"left_micros,omitempty"`
	LimitMicros *int64 `json:"limit_micros,omitempty"`
	// UnknownCharges counts the charges LeftPercent and LeftMicros leave out;
	// with any, they are the most that can be left.
	UnknownCharges *int64     `json:"unknown_charges"`
	ResetsAt       *time.Time `json:"resets_at,omitempty"`
	ReadAt         *time.Time `json:"read_at,omitempty"`
}

// maxLimits is far above any real number of sources, or of one's limits.
const maxLimits = 100

// limitWord is a word of the Gateway's fixed lists, or one it may add.
var limitWord = regexp.MustCompile(`^[a-z0-9_-]{1,64}$`)

func (l *Limit) valid() bool {
	for _, word := range [...]string{l.Models, l.Period, l.Action} {
		if word != "" && !limitWord.MatchString(word) {
			return false
		}
	}

	for _, micros := range [...]*int64{l.LeftMicros, l.LimitMicros} {
		if micros != nil && (*micros < 0 || *micros > maxMicros) {
			return false
		}
	}

	return limitWord.MatchString(l.Kind) && limitWord.MatchString(l.Reading) && l.Rounded != nil && l.Reached != nil &&
		l.UnknownCharges != nil && *l.UnknownCharges >= 0 && (l.WindowSeconds == nil || *l.WindowSeconds > 0) &&
		(l.LeftPercent == nil || *l.LeftPercent >= 0 && *l.LeftPercent <= 100)
}

// forget drops what the limit said is left: it is from before a reset or the
// end of a sign-in, and nothing is known since.
func (l *Limit) forget(reading string) {
	l.Reading, l.LeftPercent, l.LeftMicros, l.Reached = reading, nil, nil, new(false)
}

// readLimits is body, or nil when it is missing or not what hep expects: like
// usage, it never costs the person the rest of the answer.
func readLimits(body []byte) []LimitSource {
	var sources []LimitSource
	if len(body) == 0 || sonic.Unmarshal(body, &sources) != nil || len(sources) > maxLimits {
		return nil
	}

	for i := range sources {
		source := &sources[i]
		if !limitWord.MatchString(source.Provider) || !limitWord.MatchString(source.Status) || source.Limits == nil ||
			len(source.Limits) > maxLimits {
			return nil
		}

		for j := range source.Limits {
			limit := &source.Limits[j]
			if !limit.valid() {
				return nil
			}

			switch {
			case source.Status == SourceSignedOut:
				limit.forget(LimitResetPassed)
			case limit.Reading != LimitRead:
				limit.forget(limit.Reading)
			}
		}
	}

	return sources
}

// UsageDay is one UTC day with requests of the person's own.
type UsageDay struct {
	Day      string `json:"day"`
	Requests int64  `json:"requests"`
	// Charged is what hepos charged, BYOK what the requests on the person's own
	// connections and the workspace's keys cost there by estimate. Two bills,
	// never one sum.
	Charged *SpendingAmount `json:"charged"`
	BYOK    *SpendingAmount `json:"byok"`
}

// UsageActivity is the last 365 UTC days, From and To included. Days are only
// those with requests; one before RecordedFrom is not known.
type UsageActivity struct {
	From         string     `json:"from"`
	To           string     `json:"to"`
	RecordedFrom string     `json:"recorded_from"`
	Days         []UsageDay `json:"days"`
}

func (a *UsageActivity) valid() bool {
	if a == nil || a.Days == nil {
		return false
	}

	for _, day := range [...]string{a.From, a.To, a.RecordedFrom} {
		if _, err := time.Parse(time.DateOnly, day); err != nil {
			return false
		}
	}

	if a.RecordedFrom < a.From || a.To < a.From {
		return false
	}

	before := ""

	for i := range a.Days {
		day := &a.Days[i]
		if _, err := time.Parse(time.DateOnly, day.Day); err != nil || day.Day <= before || day.Day < a.RecordedFrom ||
			day.Day > a.To || day.Requests < 1 || day.Requests > maxCount/maxLimits/maxLimits ||
			!day.Charged.valid() || !day.BYOK.valid() {
			return false
		}

		before = day.Day
	}

	return true
}

// MyUsage is what is left on the person's own limits, and their last year.
type MyUsage struct {
	AsOf     time.Time
	Limits   []LimitSource
	Activity *UsageActivity
}

var errMyUsage = errors.New("invalid Gateway usage response")

// MyUsage reads the person's own limits and activity with an access token of
// their sign-in; the Gateway admits no key here and asks no provider.
func (s *Service) MyUsage(ctx context.Context, profile Profile, token string) (MyUsage, error) {
	body, status, err := s.dataRead(ctx, profile, "/session/usage", token)
	if err != nil {
		return MyUsage{}, err
	}

	if status != http.StatusOK {
		return MyUsage{}, &SpendingRefused{Status: status}
	}

	var answer struct {
		AsOf     time.Time       `json:"as_of"`
		Sources  json.RawMessage `json:"sources"`
		Activity *UsageActivity  `json:"activity"`
	}
	if sonic.Unmarshal(body, &answer) != nil || answer.AsOf.IsZero() || !answer.Activity.valid() {
		return MyUsage{}, errMyUsage
	}

	limits := readLimits(answer.Sources)
	if limits == nil {
		return MyUsage{}, errMyUsage
	}

	return MyUsage{AsOf: answer.AsOf, Limits: limits, Activity: answer.Activity}, nil
}
