package model

import (
	"fmt"
	"net/url"
	"regexp"
	"slices"
	"strings"
	"time"
	"unicode/utf8"
)

// Modules adapted from someone else's adventure (x7072; 521-architect
// docs/architecture/module-sharing.md section 12).

// AdaptedFrom is one work a module is adapted from, as its own authors license it.
type AdaptedFrom struct {
	ID         string `json:"id"` // two saves are merged by it
	Title      string `json:"title"`
	Authors    string `json:"authors"` // as they ask to be named
	SourceURL  string `json:"source_url,omitempty"`
	Licence    string `json:"licence"`
	LicenceURL string `json:"licence_url,omitempty"`
	Notice     string `json:"notice,omitempty"` // its own copyright and licence lines, word for word
	Changes    string `json:"changes"`          // what we did to it
	// Locked came with a copy of someone else's module: its owner can't change or remove it.
	Locked bool `json:"locked,omitempty"`
}

// Refused is a change to a module its rules don't allow; the text says why, to the person.
type Refused string

func (r Refused) Error() string { return string(r) }

const ccURL = "https://creativecommons.org/"

// originals are the licences a work may have for us to adapt it, each with its address.
var originals = map[string]string{
	"CC-BY-SA-4.0": ccURL + "licenses/by-sa/4.0/", "CC-BY-SA-3.0": ccURL + "licenses/by-sa/3.0/",
	"CC-BY-SA-2.5": ccURL + "licenses/by-sa/2.5/", "CC-BY-SA-2.0": ccURL + "licenses/by-sa/2.0/",
	"CC-BY-4.0": ccURL + "licenses/by/4.0/", "CC-BY-3.0": ccURL + "licenses/by/3.0/", "CC-BY-2.5": ccURL + "licenses/by/2.5/",
	"CC-BY-2.0": ccURL + "licenses/by/2.0/", "CC-BY-1.0": ccURL + "licenses/by/1.0/",
	"CC0-1.0": ccURL + "publicdomain/zero/1.0/", "public-domain": "",
}

func shareAlike(licence string) bool { return strings.HasPrefix(licence, "CC-BY-SA-") }

const maxAdapted, maxAdaptedText = 20, 50_000

// CleanAdapted trims what was typed and checks it.
func CleanAdapted(rows []AdaptedFrom) error {
	if len(rows) > maxAdapted {
		return fmt.Errorf("adapted_from: at most %d", maxAdapted)
	}
	total, seen := 0, map[string]bool{}
	for i := range rows {
		a := &rows[i]
		at := fmt.Sprintf("adapted_from[%d]: ", i)
		if a.ID == "" || len(a.ID) > 100 || seen[a.ID] {
			return fmt.Errorf("%sid is required, and different in each row", at)
		}
		seen[a.ID] = true
		free := a.Licence == "CC0-1.0" || a.Licence == "public-domain"
		for _, f := range []struct {
			what string
			s    *string
			max  int
			need bool
		}{
			{"title", &a.Title, 200, true}, {"authors", &a.Authors, 2000, true}, {"changes", &a.Changes, 2000, true},
			{"notice", &a.Notice, 5000, !free}, {"source_url", &a.SourceURL, 2000, false}, {"licence_url", &a.LicenceURL, 2000, false},
		} {
			*f.s = strings.TrimSpace(*f.s)
			n := utf8.RuneCountInString(*f.s)
			if f.need && n == 0 {
				return fmt.Errorf("%s%s is required", at, f.what)
			}
			if n > f.max {
				return fmt.Errorf("%s%s is too long (at most %d characters)", at, f.what, f.max)
			}
			if f.what != "licence_url" { // one left out is filled in, and has to fit when it's sent back
				total += n
			}
		}
		own, ok := originals[a.Licence]
		if !ok {
			return fmt.Errorf("%slicence %q isn't one we can adapt from", at, a.Licence)
		}
		if a.LicenceURL == "" {
			a.LicenceURL = own
		}
		// They're drawn as links.
		if a.SourceURL != "" && !webURL(a.SourceURL) {
			return fmt.Errorf("%ssource_url must be a web address, http or https", at)
		}
		if a.LicenceURL != "" && !webURL(a.LicenceURL) {
			return fmt.Errorf("%slicence_url must be a web address, http or https", at)
		}
	}
	if total > maxAdaptedText {
		return fmt.Errorf("adapted_from is too long (at most %d characters in all)", maxAdaptedText)
	}
	return nil
}

func webURL(s string) bool {
	u, err := url.Parse(s)
	return err == nil && (u.Scheme == "https" || u.Scheme == "http") && u.Host != ""
}

// ShareAlike reports whether the story has to be under CC BY-SA: it, or what it was copied from,
// is adapted from such a work.
func (m Module) ShareAlike() bool {
	return slices.ContainsFunc(m.AdaptedFrom, func(a AdaptedFrom) bool { return shareAlike(a.Licence) }) ||
		slices.ContainsFunc(m.Credits, func(c Credit) bool { return shareAlike(c.Licence) })
}

// SetAdapted replaces the list, as far as the module's rules allow. rows are clean.
func (m *Module) SetAdapted(rows []AdaptedFrom) error {
	rows = slices.Clone(rows)
	at := func(id string) int { return slices.IndexFunc(rows, func(a AdaptedFrom) bool { return a.ID == id }) }
	for i := range rows {
		rows[i].Locked = false
	}
	for _, was := range m.AdaptedFrom {
		i := at(was.ID)
		switch {
		case was.Locked:
			if i >= 0 {
				rows[i].Locked = true
			}
			if i < 0 || rows[i] != was {
				return Refused(fmt.Sprintf("“%s” came with the module this was copied from, so it can't be changed or removed.", was.Title))
			}
		case m.Open == nil:
		case i < 0:
			return Refused(fmt.Sprintf("“%s” can't be removed while this module is open to everyone. Close it first.", was.Title))
		case rows[i].Licence != was.Licence:
			return Refused(fmt.Sprintf("The licence of “%s” can't be changed while this module is open to everyone. Close it first.", was.Title))
		}
	}
	if m.Open != nil && !shareAlike(m.Open.Licence) && slices.ContainsFunc(rows, func(a AdaptedFrom) bool { return shareAlike(a.Licence) }) {
		return Refused("This module is open under CC BY 4.0, and this source needs CC BY-SA. Close it, then open it again.")
	}
	m.AdaptedFrom = rows
	return nil
}

// CopyAdapted is the list a copy of m made by sub carries.
func (m Module) CopyAdapted(sub string) []AdaptedFrom {
	out := slices.Clone(m.AdaptedFrom)
	for i := range out {
		out[i].Locked = out[i].Locked || m.OwnerSub != sub
	}
	return out
}

// Listed is m as a list of modules has it: without the notices, which are long.
func (m Module) Listed() Module {
	m.AdaptedFrom = slices.Clone(m.AdaptedFrom)
	for i := range m.AdaptedFrom {
		m.AdaptedFrom[i].Notice = ""
	}
	return m
}

// Beside a BY-SA story, other people's work is rules, or may be shared as freely.
var besideShareAlike = regexp.MustCompile(`(?i)^(orc|ogl|(cc[ -]?)?by([ -]sa)?([ -]\d\.\d)?|cc[ -]?0([ -]1\.0)?|public[ -]domain)$`)

// Publish opens m, or changes what it says if it's open. in is clean. An open one keeps its date,
// its licence and the text it was opened under.
func (m *Module) Publish(in OpenInput, now time.Time) error {
	o := Open{At: now, Holder: in.Holder, Publisher: in.Publisher, Licence: in.Licence, Reserved: in.Reserved, Terms: in.Terms}
	if m.Open != nil {
		if o.Licence == "" {
			o.Licence = m.Open.Licence
		}
		if o.Licence != m.Open.Licence {
			return Refused("The licence can't be changed while this module is open to everyone. Close it first.")
		}
	} else if o.Licence == "" {
		o.Licence = StoryLicence
	}
	if want := storyLicences[o.Licence].terms; in.Terms != want {
		return Refused("terms must be " + want + ", the text to agree to; reload the page to see it")
	}
	switch {
	case m.ShareAlike() && !shareAlike(o.Licence):
		return Refused("This module is adapted from a work under CC BY-SA, so its story must be under CC BY-SA 4.0.")
	case shareAlike(o.Licence) && !m.ShareAlike(): // its text to tick says the original's licence requires it
		return Refused("CC BY-SA 4.0 is for a module adapted from a CC BY-SA work. Add that work under “Adapted from” first.")
	case len(in.Reserved) == 0 && len(m.AdaptedFrom) == 0:
		return Refused("reserved: name 1 to 200 of the characters, places and groups that are your own")
	}
	if shareAlike(o.Licence) {
		for _, w := range in.OthersWork {
			if !besideShareAlike.MatchString(w.Licence) {
				return Refused(fmt.Sprintf("“%s”: beside a CC BY-SA story, other people's work must be CC BY, CC BY-SA, CC0 or public domain.", w.Name))
			}
		}
	}
	if m.Open != nil {
		o.At, o.Terms = m.Open.At, m.Open.Terms
	}
	m.Open, m.OthersWork = &o, in.OthersWork
	return nil
}
