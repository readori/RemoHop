package desktop

import (
	"context"
	"fmt"
	"net/url"
	"regexp"
	"slices"
	"sync"
	"time"
)

// A Section is a part of the app's Settings that another package adds
// with RegisterSection, for a feature the app itself does not know (RemoHop
// Teams: joining a team). The section says what to show and which actions
// it offers; the app draws it like its own and runs the actions through
// it. Its text comes in each language the app has.
type Section struct {
	// ID names the section: lower-case letters, digits and '-'.
	ID    string
	Title Text
	// State is what the section shows now, for the app's config
	// directory dir.
	State func(ctx context.Context, dir string) SectionState
	// Run performs one of the actions State offered, with the values the
	// user gave for its fields (a check box is "true" or "false").
	Run func(ctx context.Context, dir, action string, values map[string]string) (SectionResult, error)
}

// Text is a piece of a section's text in each language the app has.
type Text struct {
	En string `json:"en"`
	Zh string `json:"zh,omitempty"` // "" for En
}

// SectionState is what a section shows: lines of status, then buttons.
type SectionState struct {
	Lines   []SectionLine   `json:"lines"`
	Actions []SectionAction `json:"actions"`
}

// SectionLine is one line of a section's status, as Settings' own: a
// label, and a value beside it (a name or a number, in no language).
type SectionLine struct {
	Label Text   `json:"label"`
	Value string `json:"value,omitempty"`
	// Warn shows the line as a problem.
	Warn bool `json:"warn,omitempty"`
	// Copy, when set, puts a Copy button on the line that copies this
	// text: such as the whole of a key the line shows only as much of as
	// fits.
	Copy string `json:"copy,omitempty"`
}

// SectionAction is a button. With Fields, it first asks for their values
// in a dialog; with Confirm, it first asks whether to go on.
type SectionAction struct {
	ID      string         `json:"id"`
	Label   Text           `json:"label"`
	Danger  bool           `json:"danger,omitempty"`
	Confirm *Text          `json:"confirm,omitempty"`
	Fields  []SectionField `json:"fields,omitempty"`
}

// SectionField is a value an action asks for: a line of text, or a check
// box.
type SectionField struct {
	Name        string `json:"name"`
	Kind        string `json:"kind"` // "text" or "check"
	Label       Text   `json:"label"`
	Help        *Text  `json:"help,omitempty"` // shown in a box under the field
	Placeholder string `json:"placeholder,omitempty"`
	Default     string `json:"default,omitempty"`
}

// SectionResult is what running an action tells the user: a message, and
// a web page to open in the browser (http or https), such as a sign-in.
type SectionResult struct {
	Message *Text  `json:"message,omitempty"`
	Open    string `json:"-"`
}

var sections struct {
	mu   sync.Mutex
	list []Section
}

var sectionID = regexp.MustCompile(`^[a-z0-9][a-z0-9-]{0,31}$`)

// RegisterSection adds a section to Settings. Call it from init; a section
// with the ID of one registered before replaces it.
func RegisterSection(s Section) {
	if !sectionID.MatchString(s.ID) || s.State == nil || s.Run == nil {
		panic(fmt.Sprintf("desktop: bad section %q", s.ID))
	}
	sections.mu.Lock()
	defer sections.mu.Unlock()
	sections.list = slices.DeleteFunc(sections.list, func(o Section) bool { return o.ID == s.ID })
	sections.list = append(sections.list, s)
}

func registered() []Section {
	sections.mu.Lock()
	defer sections.mu.Unlock()
	return slices.Clone(sections.list)
}

// sectionOut is a section as the page gets it.
type sectionOut struct {
	ID    string `json:"id"`
	Title Text   `json:"title"`
	SectionState
}

// Sections is every registered section with what it shows now. A section
// whose State takes too long shows nothing that time.
func (a *App) Sections(ctx context.Context) []sectionOut {
	out := []sectionOut{}
	for _, s := range registered() {
		ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
		st := s.State(ctx, a.dirOrDefault())
		cancel()
		if st.Lines == nil {
			st.Lines = []SectionLine{}
		}
		if st.Actions == nil {
			st.Actions = []SectionAction{}
		}
		out = append(out, sectionOut{ID: s.ID, Title: s.Title, SectionState: st})
	}
	return out
}

// RunSection runs an action of a section, and opens the page it asks for.
func (a *App) RunSection(ctx context.Context, id, action string, values map[string]string) (SectionResult, error) {
	i := slices.IndexFunc(registered(), func(s Section) bool { return s.ID == id })
	if i < 0 {
		return SectionResult{}, Errorf("gone", "no such section")
	}
	s := registered()[i]
	ctx, cancel := context.WithTimeout(ctx, 60*time.Second)
	defer cancel()
	res, err := s.Run(ctx, a.dirOrDefault(), action, values)
	if err != nil {
		return SectionResult{}, Errorf("section", err.Error())
	}
	if res.Open != "" {
		if u, err := url.Parse(res.Open); err == nil && (u.Scheme == "https" || u.Scheme == "http") && u.Host != "" {
			openURL(u.String())
		}
	}
	a.invalidatePeers()
	return res, nil
}
