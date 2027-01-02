package model

import "fmt"

// Story is the text and pictures of a module (kept in its settings, which someone with write
// access may change) or of a chapter (qkv8e): rows as in a room's content, but only markdown,
// box_text and image.
type Story []ContentItem

// StoryPatch: omit keeps what's there, null or an empty list clears it. So a page or a script
// that doesn't know of it can't lose it.
type StoryPatch = Patch[Story]

// Validate checks each row and keeps only what its type uses. Each needs an id of its own:
// two people's saves are merged by it.
func (s Story) Validate() error {
	seen := map[string]bool{}
	for i, c := range s {
		at := fmt.Sprintf("content[%d]", i)
		if c.ID == "" || seen[c.ID] {
			return fmt.Errorf("%s: id is required, and different in each row", at)
		}
		seen[c.ID] = true
		if err := c.Source.Validate(at + ": "); err != nil {
			return err
		}
		row := ContentItem{ID: c.ID, Type: c.Type, Source: c.Source}
		switch {
		case (c.Type == ContentMarkdown || c.Type == ContentBoxText) && c.Markdown != nil:
			row.Markdown = c.Markdown
		case c.Type == ContentImage && c.Image != nil:
			row.Image = &ImageBlock{Key: c.Image.Key, Caption: c.Image.Caption, Alt: c.Image.Alt} // not its read-only url
		case c.Type == ContentMarkdown || c.Type == ContentBoxText || c.Type == ContentImage:
			return fmt.Errorf("%s: %s needs its payload", at, c.Type)
		default:
			return fmt.Errorf("%s: type must be markdown, box_text or image, not %q", at, c.Type)
		}
		s[i] = row
	}
	return nil
}

// Patched is the story after the patch.
func (s Story) Patched(p StoryPatch) Story {
	if !p.Set {
		return s
	}
	if p.Value == nil {
		return nil
	}
	return *p.Value
}

func validateStoryPatch(p StoryPatch) error {
	if p.Value == nil {
		return nil
	}
	return p.Value.Validate()
}
