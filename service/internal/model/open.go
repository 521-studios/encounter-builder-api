package model

import (
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"
	"unicode/utf8"
)

// Example modules, open to everyone (r8kxw; 521-architect docs/architecture/module-sharing.md
// section 11). The story and pictures are CC BY 4.0, or CC BY-SA 4.0 for an
// adaptation of such a work (adapted.go). The rules' licence isn't stored: it
// follows from the content.

const (
	ViaOpen = "open"

	StoryLicence    = "CC-BY-4.0"
	ShareAlikeStory = "CC-BY-SA-4.0"
	RulesLicence    = "ORC"
	RulesLicenceURL = "https://azoralaw.com/orclicense/"

	// OpenTerms is the version of the text the owner ticks. The text itself is in the web
	// app; change this with it. A module stays under the version it was opened with.
	OpenTerms           = "2026-12-31"
	ShareAlikeOpenTerms = "2027-01-01-by-sa" // the one for a BY-SA story
)

// storyLicences are what a story can be published under, with the text to tick for each.
var storyLicences = map[string]struct{ url, terms string }{
	StoryLicence:    {ccURL + "licenses/by/4.0/", OpenTerms},
	ShareAlikeStory: {ccURL + "licenses/by-sa/4.0/", ShareAlikeOpenTerms},
}

// Open says a module is published, by whom and under what.
type Open struct {
	At        time.Time `json:"at"`
	Holder    string    `json:"holder"` // of the copyright
	Publisher string    `json:"publisher,omitempty"`
	Licence   string    `json:"licence"`
	Reserved  []string  `json:"reserved"` // the names in the story that are the owner's own
	Terms     string    `json:"terms"`
}

// OthersWork is something in a module that isn't its owner's to license, listed by hand.
// Licence "ORC" and "OGL" are those; anything else is as typed.
type OthersWork struct {
	Name    string `json:"name"`
	Licence string `json:"licence"`
	Credit  string `json:"credit"`
}

// Credit is the author of an open module that this one is a copy of. Its owner can't remove it.
type Credit struct {
	Module          string   `json:"module"`
	ModuleID        string   `json:"module_id,omitempty"` // a printed copy gives its address, which has the notices (x7072)
	Holder          string   `json:"holder"`
	Publisher       string   `json:"publisher,omitempty"`
	Year            int      `json:"year"`
	Licence         string   `json:"licence"`
	LicenceURL      string   `json:"licence_url"`
	RulesLicence    string   `json:"rules_licence"`
	RulesLicenceURL string   `json:"rules_licence_url"`
	Reserved        []string `json:"reserved"`
}

// CopyCredits is what a copy of m made by sub must carry: the authors before m's, oldest
// first, then m's own if it's open and someone else's.
func (m Module) CopyCredits(sub string) []Credit {
	out := slices.Clone(m.Credits)
	if m.Open == nil || m.OwnerSub == sub {
		return out
	}
	c := Credit{Module: m.Name, ModuleID: m.ID, Holder: m.Open.Holder, Publisher: m.Open.Publisher, Year: m.Open.At.UTC().Year(),
		Licence: m.Open.Licence, LicenceURL: storyLicences[m.Open.Licence].url, RulesLicence: RulesLicence, RulesLicenceURL: RulesLicenceURL, Reserved: m.Open.Reserved}
	if slices.ContainsFunc(out, c.same) {
		return out
	}
	return append(out, c)
}

func (c Credit) same(d Credit) bool {
	return c.Module == d.Module && c.Holder == d.Holder && c.Publisher == d.Publisher && c.Year == d.Year &&
		c.Licence == d.Licence && slices.Equal(c.Reserved, d.Reserved)
}

// OpenInput is what the owner fills in to open a module. Terms is the version of the text they ticked.
type OpenInput struct {
	Holder     string       `json:"holder"`
	Publisher  string       `json:"publisher"`
	Reserved   []string     `json:"reserved"`
	OthersWork []OthersWork `json:"others_work"`
	Terms      string       `json:"terms"`
	// Licence is the story's; left out, it's what the module is open under, or CC BY 4.0.
	Licence string `json:"licence"`
}

// Clean trims what was typed and checks it.
func (in *OpenInput) Clean() error {
	text := func(what string, s *string, longest int, need bool) error {
		*s = strings.TrimSpace(*s)
		if need && *s == "" {
			return fmt.Errorf("%s is required", what)
		}
		if utf8.RuneCountInString(*s) > longest {
			return fmt.Errorf("%s is too long (at most %d characters)", what, longest)
		}
		return nil
	}
	errs := []error{text("holder", &in.Holder, 200, true), text("publisher", &in.Publisher, 200, false)}
	if len(in.Reserved) > 200 { // none is for Publish to judge
		errs = append(errs, errors.New("reserved: at most 200"))
	}
	if _, ok := storyLicences[in.Licence]; !ok && in.Licence != "" {
		errs = append(errs, fmt.Errorf("licence must be %s or %s", StoryLicence, ShareAlikeStory))
	}
	for i := range in.Reserved {
		errs = append(errs, text("a name in reserved", &in.Reserved[i], 200, true))
	}
	if len(in.OthersWork) > 100 {
		errs = append(errs, errors.New("others_work: at most 100"))
	}
	for i := range in.OthersWork {
		w := &in.OthersWork[i]
		errs = append(errs, text("others_work name", &w.Name, 200, true), text("others_work licence", &w.Licence, 200, true),
			text("others_work credit", &w.Credit, 2000, true))
	}
	return errors.Join(errs...)
}
